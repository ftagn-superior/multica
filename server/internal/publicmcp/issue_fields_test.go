package publicmcp

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/middleware"
)

func callGetIssueFields(t *testing.T, args map[string]any, pinText string, wantReads ...string) (map[string]any, bool) {
	t.Helper()
	var reads []string
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/workspaces" {
			_ = json.NewEncoder(w).Encode([]workspaceSummary{{ID: "ws-1", Slug: "acme"}})
			return
		}
		if r.Method != http.MethodGet || r.Header.Get("X-Workspace-ID") != "ws-1" {
			t.Fatalf("unexpected issue lookup: %s %s", r.Method, r.URL)
		}
		reads = append(reads, r.URL.RequestURI())
		switch r.URL.Path {
		case "/api/issues/ACM-42":
			issue := map[string]any{
				"id": "iss-1", "identifier": "ACM-42", "status": "todo", "description": "Details",
			}
			if r.URL.Query().Get("include") == "pinned_comments" {
				issue["pinned_comments"] = []map[string]any{{"id": "pin", "revision": 7, "content": pinText}}
			}
			_ = json.NewEncoder(w).Encode(issue)
		case "/api/issues/iss-1/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "root"}})
		default:
			t.Fatalf("unexpected backend path: %s", r.URL)
		}
	})
	svc := New(Config{Backend: backend, AppURL: "https://multica.ai"})
	pat := middleware.PATAuth{UserID: "u", Scopes: []string{auth.PATScopeMCPRead}}
	args["issue"] = "ACM-42"
	rec := postMCP(t, svc, "/w/acme/mcp", pat, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "get_issue", "arguments": args},
	})
	if !slices.Equal(reads, wantReads) {
		t.Fatalf("backend reads = %v, want %v", reads, wantReads)
	}
	return decodeToolPayload(t, rec)
}

func TestGetIssueFields(t *testing.T) {
	const issue = "/api/issues/ACM-42"
	const withPins = issue + "?include=pinned_comments"
	const summaries = "/api/issues/iss-1/comments?compact=true&roots_only=true&summary=true"
	const thread = "/api/issues/iss-1/comments?compact=true&tail=2&thread=root"
	const link = "https://multica.ai/acme/issues/ACM-42"
	full := map[string]any{"id": "iss-1", "identifier": "ACM-42", "status": "todo", "description": "Details", "url": link}
	pins := []any{map[string]any{"id": "pin", "revision": float64(7), "content": "Decision"}}
	roots := []any{map[string]any{"id": "root"}}
	for _, tc := range []struct {
		name  string
		args  map[string]any
		reads []string
		want  map[string]any
	}{
		{
			"defaults preserve description pins and threads",
			map[string]any{}, []string{withPins, summaries},
			map[string]any{"issue": full, "pinned_comments": pins, "comment_threads": roots},
		},
		{
			"legacy comments opt out also omits pins",
			map[string]any{"include_comments": false}, []string{issue},
			map[string]any{"issue": full},
		},
		{
			"selected fields skip all comment reads",
			map[string]any{"fields": []string{"identifier", "status"}}, []string{issue},
			map[string]any{"issue": map[string]any{"identifier": "ACM-42", "status": "todo"}},
		},
		{
			"description opt out overrides selection and pins are independent",
			map[string]any{"fields": []string{"description", "url"}, "include_description": false, "include_pinned": true},
			[]string{withPins},
			map[string]any{"issue": map[string]any{"url": link}, "pinned_comments": pins},
		},
		{
			"explicit comments use unprojected issue ID without pins",
			map[string]any{"fields": []string{"description"}, "include_comments": true}, []string{issue, summaries},
			map[string]any{"issue": map[string]any{"description": "Details"}, "comment_threads": roots},
		},
		{
			"explicit thread expands without projecting ID",
			map[string]any{"fields": []string{"status"}, "thread_id": "root", "comment_limit": 2}, []string{issue, thread},
			map[string]any{"issue": map[string]any{"status": "todo"}, "thread_id": "root", "comments": roots},
		},
		{
			"pins opt out leaves summaries intact",
			map[string]any{"include_pinned": false}, []string{issue, summaries},
			map[string]any{"issue": full, "comment_threads": roots},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, isErr := callGetIssueFields(t, tc.args, "Decision", tc.reads...)
			tc.want["workspace"] = "acme"
			if isErr || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("get_issue = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestGetIssueInvalidFieldsSkipIssueReads(t *testing.T) {
	for _, args := range []map[string]any{
		{"fields": nil}, {"fields": "title"}, {"fields": []string{}}, {"fields": []any{"id", 1}},
		{"fields": []string{"unknown"}}, {"fields": []string{"status", "pinned_comments"}},
		{"include_description": "false"}, {"include_pinned": 1}, {"include_comments": "false"},
	} {
		got, isErr := callGetIssueFields(t, args, "")
		if !isErr || stringVal(got["error"]) == "" {
			t.Errorf("expected a tool error for %v, got %v", args, got)
		}
	}
}

func TestGetIssueOversizedPin(t *testing.T) {
	body := strings.Repeat("Decision 🌍\n", 10_000)
	got, isErr := callGetIssueFields(t, map[string]any{
		"fields": []string{"identifier"}, "include_pinned": true,
	}, body, "/api/issues/ACM-42?include=pinned_comments")
	if _, err := encodeWithinBudget(got); err != nil || isErr {
		t.Fatalf("expected a bounded get_issue result, got %v, %v", err, got["error"])
	}
	fields, _ := got["truncated_fields"].([]any)
	issue, _ := got["issue"].(map[string]any)
	pins, _ := got["pinned_comments"].([]any)
	hint := stringVal(got["continuation"])
	if len(issue) != 1 || issue["identifier"] != "ACM-42" || len(pins) != 1 ||
		got["truncated"] != true || !slices.Contains(fields, any("pinned_comments")) ||
		!strings.Contains(hint, "read_text") || !strings.Contains(hint, "comment_id") {
		t.Fatal("expected a projected issue, one pin and a continuation for pinned_comments")
	}
	pin, _ := pins[0].(map[string]any)
	preview := stringVal(pin["content"])
	if pin["id"] != "pin" || pin["revision"] != float64(7) || pin["content_truncated"] != true ||
		preview == "" || len(preview) >= len(body) || !strings.HasPrefix(body, preview) {
		t.Fatal("expected a shorter UTF-8 prefix with the pin ID and revision intact")
	}
}

func TestGetIssuePreservesBackendTruncation(t *testing.T) {
	var calls []recordedCall
	base := newFakeBackend(t, &calls)
	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/issues/ACM-42":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "iss-1", "description": strings.Repeat("x", 70000)})
		case "/api/issues/iss-1/comments":
			w.Header().Set("X-Comments-Truncated", "true")
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "root"}})
		default:
			base.ServeHTTP(w, r)
		}
	})
	for _, omit := range []bool{false, true} {
		page := callTruncatedTool(t, backend, toolGetIssue, "comment_threads", map[string]any{
			"issue": "ACM-42", "include_description": !omit, "include_pinned": false,
		})
		fields := page["truncated_fields"].([]any)
		if slices.Contains(fields, any("issue")) == omit || !strings.Contains(stringVal(page["continuation"]), "list_threads") {
			t.Fatalf("unexpected truncation fields %v or continuation %v", fields, page["continuation"])
		}
	}
}
