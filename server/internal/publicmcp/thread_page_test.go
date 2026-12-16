package publicmcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/multica-ai/multica/server/internal/auth"
	"github.com/multica-ai/multica/server/internal/middleware"
)

func callDiscussionTool(t *testing.T, svc *Service, name string, args map[string]any) map[string]any {
	t.Helper()
	pat := middleware.PATAuth{UserID: "u", Scopes: []string{auth.PATScopeMCPRead}}
	rec := postMCP(t, svc, "/w/acme/mcp", pat, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	page, isErr := decodeToolPayload(t, rec)
	if isErr {
		t.Fatalf("%s failed: %v", name, page["error"])
	}
	if _, err := encodeWithinBudget(page); err != nil {
		t.Fatalf("%s returned an oversized page: %v", name, err)
	}
	return page
}

func TestThreadPageRoundTrip(t *testing.T) {
	const root = "22222222-2222-4222-8222-222222222222"
	const before = "2026-01-02T03:04:05.123456Z"
	const path = "/api/issues/ACM-42/comments"
	// All rows share a timestamp. The public created_at loses microseconds.
	// The root alone cannot fit in a page, even with no replies.
	bodies := map[string]string{root: strings.Repeat("🌍", 50<<10)}
	ids := make([]string, 23)
	for i := range ids {
		ids[i] = fmt.Sprintf("33333333-3333-4333-8333-%012d", i)
		bodies[ids[i]] = strconv.Itoa(i) + strings.Repeat("Ж<>&\\\"\n", 2000)
	}
	row := func(id string) map[string]any {
		return map[string]any{"id": id, "revision": 7, "content": bodies[id], "created_at": "2026-01-02T03:04:05Z"}
	}
	for _, limit := range []int{20, 3} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/workspaces" {
					_ = json.NewEncoder(w).Encode([]workspaceSummary{{ID: "ws-1", Slug: "acme"}})
					return
				}
				if r.Method != http.MethodGet || r.Header.Get("X-Workspace-ID") != "ws-1" {
					t.Fatalf("unexpected request %s %s", r.Method, r.URL)
				}
				if id, ok := strings.CutPrefix(strings.TrimSuffix(r.URL.Path, "/text"), path+"/"); ok && bodies[id] != "" {
					_ = json.NewEncoder(w).Encode(row(id))
					return
				}
				q := r.URL.Query()
				if r.URL.Path != path || q.Get("thread") != root || q.Get("tail") != strconv.Itoa(limit) {
					t.Fatalf("unexpected thread query: %s", r.URL)
				}
				end := len(ids)
				if q.Has("before") || q.Has("before_id") {
					end = slices.Index(ids, q.Get("before_id"))
					if q.Get("before") != before || end < 1 {
						t.Fatalf("bad cursor: %s", r.URL)
					}
				}
				start := max(0, end-limit)
				if start > 0 {
					w.Header().Set("X-Multica-Next-Before", before)
					w.Header().Set("X-Multica-Next-Before-Id", ids[start])
				}
				rows := []map[string]any{row(root)}
				for _, id := range ids[start:end] {
					reply := row(id)
					reply["parent_id"] = root
					rows = append(rows, reply)
				}
				_ = json.NewEncoder(w).Encode(rows)
			})
			svc := New(Config{Backend: backend})
			checkText := func(item map[string]any, wantID string) {
				t.Helper()
				if item["id"] != wantID || item["revision"] != float64(7) {
					t.Fatalf("expected %s at revision 7, got %v at %v", wantID, item["id"], item["revision"])
				}
				full := stringVal(item["content"])
				if item["content_truncated"] == true {
					args := map[string]any{"issue": "ACM-42", "comment_id": wantID, "revision": item["revision"]}
					full = ""
					for {
						part := callDiscussionTool(t, svc, toolReadText, args)
						full += stringVal(part["text"])
						if part["next_offset"] == nil {
							break
						}
						if intVal(part["next_offset"]) <= intVal(args["offset"]) || len(full) > len(bodies[wantID]) {
							t.Fatal("invalid text continuation")
						}
						args["offset"] = part["next_offset"]
					}
				}
				if full != bodies[wantID] {
					t.Fatalf("incomplete text for %s", wantID)
				}
			}
			args := map[string]any{"issue": "ACM-42", "thread_id": root, "limit": limit}
			for end := len(ids); end > 0; end -= limit {
				page := callDiscussionTool(t, svc, toolGetThread, args)
				if end == len(ids) {
					checkText(page["root"].(map[string]any), root)
				} else if page["root"] != nil {
					t.Fatal("repeated thread root")
				}
				replies := page["replies"].([]any)
				if len(replies) != min(end, limit) {
					t.Fatalf("lost rows before position %d: got %d", end, len(replies))
				}
				for i, reply := range replies {
					checkText(reply.(map[string]any), ids[end-1-i])
				}
				// Three escaped replies exceed the budget; two fit on the final page.
				if (stringVal(page["next_cursor"]) != "") != (end > limit) || page["truncated"] != (end >= 3) {
					t.Fatalf("incorrect continuation before position %d", end)
				}
				args["cursor"] = page["next_cursor"]
			}
		})
	}
}

func TestThreadSummaryCursorScope(t *testing.T) {
	const id = "22222222-2222-4222-8222-222222222222"
	const before = "2026-01-02T03:04:05.123456Z"
	ws := workspaceSummary{ID: "ws-1", Slug: "acme"}
	calls := 0
	svc := New(Config{Backend: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		q := r.URL.Query()
		if q.Get("roots_only") != "true" || q.Get("summary") != "true" || q.Get("root_limit") != "20" {
			t.Fatalf("unexpected query %s", r.URL)
		}
		if calls == 1 {
			w.Header().Set("X-Multica-Next-Before", before)
			w.Header().Set("X-Multica-Next-Before-Id", id)
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": id}, {"id": "newer"}})
			return
		}
		if calls != 2 || q.Get("before") != before || q.Get("before_id") != id {
			t.Fatalf("unexpected cursor request: %s", r.URL)
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{{"id": "older", "resolution_id": id, "resolution_content_truncated": true}})
	})})
	call := func(ws workspaceSummary, name string, args map[string]any) (map[string]any, error) {
		v, err := svc.handleThreadPage(t.Context(), &callContext{}, ws, name, args)
		page, _ := v.(map[string]any)
		return page, err
	}
	first, err := call(ws, toolListThreads, map[string]any{"issue": "ACM-42"})
	if err != nil || first["truncated"] != true || first["threads"].([]map[string]any)[0]["id"] != "newer" {
		t.Fatalf("unexpected first page: %v %v", first, err)
	}
	cursor := first["next_cursor"]
	next := map[string]any{"issue": "ACM-42", "cursor": cursor}
	for _, args := range []map[string]any{
		{"issue": "ACM-41", "cursor": cursor}, {"issue": "ACM-42", "cursor": "@@@"},
		{"issue": "ACM-42", "cursor": nil}, {"issue": "ACM-42", "limit": 0},
		{"issue": "ACM-42", "limit": 1.5}, {"issue": "ACM-42", "limit": 51},
	} {
		if _, err := call(ws, toolListThreads, args); err == nil {
			t.Fatalf("accepted invalid arguments: %v", args)
		}
	}
	if _, err := call(workspaceSummary{ID: "ws-2"}, toolListThreads, next); err == nil {
		t.Fatal("accepted another workspace's cursor")
	}
	if _, err := call(ws, toolGetThread, map[string]any{"issue": "ACM-42", "thread_id": id, "cursor": cursor}); err == nil {
		t.Fatal("accepted a summary cursor for replies")
	}
	last, err := call(ws, toolListThreads, next)
	if err != nil || last["next_cursor"] != nil || last["truncated"] != true || !strings.Contains(stringVal(last["continuation"]), "resolution_id") {
		t.Fatalf("expected a clipped resolution on the final page: %v %v", last, err)
	}
}

func TestThreadPageRequiresUsableContinuation(t *testing.T) {
	for _, header := range []string{"X-Multica-Next-Before", "X-Multica-Next-Before-Id", "X-Comments-Truncated"} {
		svc := New(Config{Backend: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(header, "true")
			_ = json.NewEncoder(w).Encode([]any{})
		})})
		if _, err := svc.handleThreadPage(t.Context(), &callContext{}, workspaceSummary{}, toolListThreads, map[string]any{"issue": "ACM-42"}); err == nil {
			t.Fatalf("accepted an incomplete page with only %s", header)
		}
	}
}
