package publicmcp

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/middleware"
)

func TestReadTextRoundTrip(t *testing.T) {
	const commentID = "22222222-2222-4222-8222-222222222222"
	for _, tc := range []struct {
		name     string
		args     map[string]any
		path     string
		text     string
		revision int
		limit    int
	}{
		{
			"document with escaping", map[string]any{"doc_id": "doc-1", "max_bytes": 60_000},
			"/api/docs/doc-1", strings.Repeat("AЖ🌍\n\x01\"\\", 5000), 7, 60_000,
		},
		{
			"description at initial revision", map[string]any{"issue": "ACM-42", "max_bytes": 4},
			"/api/issues/ACM-42", "a🌍Жz界\n", 0, 4,
		},
		{
			"long comment", map[string]any{"issue": "ACM-42", "comment_id": commentID},
			"/api/issues/ACM-42/comments/" + commentID + "/text", strings.Repeat("🌍", 50<<10), 3, 32 << 10,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/workspaces" {
					_ = json.NewEncoder(w).Encode([]workspaceSummary{{ID: "ws-1", Slug: "acme"}})
					return
				}
				if r.Method != http.MethodGet || r.URL.Path != tc.path || r.Header.Get("X-Workspace-ID") != "ws-1" {
					t.Fatalf("unexpected text lookup: %s %s", r.Method, r.URL.Path)
				}
				if tc.path == "/api/issues/ACM-42" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"description": tc.text, "description_revision": tc.revision, "revision": 19,
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"content": tc.text, "revision": tc.revision})
			})
			svc := New(Config{Backend: backend})
			pat := middleware.PATAuth{UserID: "u", Scopes: []string{auth.PATScopeMCPRead}}
			var full strings.Builder
			for {
				rec := postMCP(t, svc, "/w/acme/mcp", pat, map[string]any{
					"jsonrpc": "2.0", "id": 1, "method": "tools/call",
					"params": map[string]any{"name": "read_text", "arguments": tc.args},
				})
				page, isErr := decodeToolPayload(t, rec)
				if isErr {
					t.Fatalf("read_text failed: %v", page["error"])
				}
				if _, err := encodeWithinBudget(page); err != nil {
					t.Fatalf("encoded page exceeds budget: %v", err)
				}
				if page["workspace"] != "acme" || page["revision"] != float64(tc.revision) ||
					page["offset"] != float64(full.Len()) || page["total_bytes"] != float64(len(tc.text)) {
					t.Fatalf("wrong page metadata at byte %d", full.Len())
				}
				part := stringVal(page["text"])
				if part == "" || len(part) > tc.limit || !utf8.ValidString(part) {
					t.Fatalf("invalid part of %d bytes", len(part))
				}
				full.WriteString(part)
				if full.Len() >= len(tc.text) {
					if page["truncated"] != false || page["next_offset"] != nil {
						t.Fatal("terminal page must not advertise more text")
					}
					break
				}
				if page["truncated"] != true || page["next_offset"] != float64(full.Len()) || stringVal(page["continuation"]) == "" {
					t.Fatalf("invalid continuation at byte %d", full.Len())
				}
				tc.args["offset"], tc.args["revision"] = page["next_offset"], page["revision"]
			}
			if full.String() != tc.text {
				t.Fatal("assembled text differs from original")
			}
		})
	}
}

func TestReadTextValidatesArguments(t *testing.T) {
	svc := New(Config{Backend: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("invalid arguments should not reach the backend")
	})})
	for _, args := range []map[string]any{
		{}, {"doc_id": "d", "issue": "i"}, {"doc_id": "d", "comment_id": "c"},
		{"comment_id": "c"}, {"issue": "i", "comment_id": 1}, {"doc_id": " "},
		{"issue": "i", "offset": 1}, {"issue": "i", "offset": -1},
		{"issue": "i", "revision": -1}, {"doc_id": "d", "max_bytes": 3},
		{"doc_id": "d", "max_bytes": 60_001}, {"doc_id": "d", "max_bytes": 5.5},
	} {
		if _, err := svc.handleReadText(t.Context(), &callContext{}, workspaceSummary{}, args); err == nil {
			t.Errorf("accepted invalid arguments: %v", args)
		}
	}
}

func TestReadTextOffsetAndRevision(t *testing.T) {
	revision := 9
	svc := New(Config{Backend: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"revision": revision, "content": "🌍"})
	})})
	read := func(offset int) (any, error) {
		return svc.handleReadText(t.Context(), &callContext{}, workspaceSummary{}, map[string]any{
			"doc_id": "d", "offset": offset, "revision": 9,
		})
	}
	for _, offset := range []int{1, 2, 3, 5} {
		if _, err := read(offset); err == nil {
			t.Errorf("accepted invalid offset %d", offset)
		}
	}
	end, err := read(4)
	if err != nil || end.(map[string]any)["text"] != "" || end.(map[string]any)["truncated"] != false {
		t.Fatalf("unexpected page at EOF: %v, %v", end, err)
	}
	revision++
	if _, err := read(4); err != errTextRevisionConflict {
		t.Fatalf("changed revision must stop continuation, got %v", err)
	}
}

func TestReadTextRevisionConflictResult(t *testing.T) {
	var calls []recordedCall
	base := newFakeBackend(t, &calls)
	svc := New(Config{Backend: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/docs/doc-1" {
			_ = json.NewEncoder(w).Encode(map[string]any{"content": "changed", "revision": 8})
			return
		}
		base.ServeHTTP(w, r)
	})})
	rec := postMCP(t, svc, "/w/acme/mcp", middleware.PATAuth{UserID: "u", Scopes: []string{auth.PATScopeMCPRead}}, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "read_text", "arguments": map[string]any{"doc_id": "doc-1", "offset": 4, "revision": 7}},
	})
	payload, isErr := decodeToolPayload(t, rec)
	var conflict struct{ Code, Error string }
	if !isErr || json.Unmarshal([]byte(stringVal(payload["error"])), &conflict) != nil ||
		conflict.Code != "revision_conflict" || !strings.Contains(conflict.Error, "offset 0") {
		t.Fatalf("expected a structured revision conflict, got %v", payload)
	}
}

func TestPagedReadAuditMetadata(t *testing.T) {
	for _, tc := range []struct {
		name              string
		args              map[string]any
		target, id, issue string
	}{
		{toolListThreads, map[string]any{"issue": "acm-42"}, "issue", "", "ACM-42"},
		{toolGetThread, map[string]any{"issue": "acm-42"}, "issue", "", "ACM-42"},
		{toolReadText, map[string]any{"issue": "acm-42"}, "issue", "", "ACM-42"},
		{toolReadText, map[string]any{"doc_id": "doc-1"}, "doc", "doc-1", ""},
		{toolReadText, map[string]any{"issue": "acm-42", "comment_id": "reply"}, "comment", "reply", "ACM-42"},
	} {
		meta := extractCallMetadata(tc.name, tc.args, map[string]any{"text": "private body"})
		if meta.TargetType != tc.target || meta.TargetID != tc.id || meta.IssueIdentifier != tc.issue || meta.Summary != "" {
			t.Errorf("%s: unexpected audit metadata %+v", tc.name, meta)
		}
	}
}
