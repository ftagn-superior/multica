package publicmcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The backend supplies the exact timestamp and UUID of the oldest row it
// scanned. The public created_at field may have lost sub-second precision.
type threadCursor struct {
	Workspace string `json:"w"`
	Issue     string `json:"i"`
	Thread    string `json:"t,omitempty"`
	Before    string `json:"before"`
	ID        string `json:"id"`
}

func (c threadCursor) validPosition() bool {
	_, err := time.Parse(time.RFC3339Nano, c.Before)
	return err == nil && isUUIDString(c.ID)
}

func (s *Service) handleThreadPage(ctx context.Context, cc *callContext, ws workspaceSummary, name string, args map[string]any) (any, error) {
	issue := strings.TrimSpace(stringArg(args, "issue"))
	if issue == "" {
		return nil, fmt.Errorf("issue is required")
	}
	limit, err := optionalInt(args, "limit", 20, 1, 50)
	if err != nil {
		return nil, err
	}
	query := url.Values{"compact": {"true"}}
	scope := threadCursor{Workspace: ws.ID, Issue: issue}
	if name == toolGetThread {
		scope.Thread = strings.TrimSpace(stringArg(args, "thread_id"))
		if !isUUIDString(scope.Thread) {
			return nil, fmt.Errorf("thread_id must be a root comment UUID")
		}
		query.Set("thread", scope.Thread)
		query.Set("tail", strconv.Itoa(limit))
	} else {
		query.Set("roots_only", "true")
		query.Set("summary", "true")
		query.Set("root_limit", strconv.Itoa(limit))
	}
	raw, paged := args["cursor"]
	if paged {
		token := stringVal(raw)
		if len(token) == 0 || len(token) > 2048 {
			return nil, fmt.Errorf("invalid cursor")
		}
		data, err := base64.RawURLEncoding.DecodeString(token)
		var prev threadCursor
		if err != nil || json.Unmarshal(data, &prev) != nil || prev.Workspace != scope.Workspace ||
			prev.Issue != issue || prev.Thread != scope.Thread || !prev.validPosition() {
			return nil, fmt.Errorf("invalid cursor for this issue or thread")
		}
		query.Set("before", prev.Before)
		query.Set("before_id", prev.ID)
	}

	var rows []map[string]any
	path := "/api/issues/" + url.PathEscape(issue) + "/comments?" + query.Encode()
	headers, err := s.invokeJSONWithHeaders(ctx, cc, http.MethodGet, path, ws.ID, nil, nil, &rows)
	if err != nil {
		return nil, err
	}

	out := map[string]any{"workspace": ws.Slug, "issue": issue}
	scope.Before = headers.Get("X-Multica-Next-Before")
	scope.ID = headers.Get("X-Multica-Next-Before-Id")
	if scope.Before != "" || scope.ID != "" || headers.Get("X-Comments-Truncated") == "true" {
		if !scope.validPosition() {
			return nil, fmt.Errorf("incomplete comments page without a usable cursor")
		}
		data, err := json.Marshal(scope)
		if err != nil {
			return nil, err
		}
		out["next_cursor"] = base64.RawURLEncoding.EncodeToString(data)
	}

	field := "threads"
	var root map[string]any
	if name == toolGetThread {
		field = "replies"
		out["thread_id"] = scope.Thread
		if len(rows) == 0 || !strings.EqualFold(stringVal(rows[0]["id"]), scope.Thread) {
			return nil, fmt.Errorf("thread_id must identify the root comment")
		}
		// The REST tail always repeats the root. Only emit it on page one.
		if !paged {
			root = discussionRow(rows[0])
			out["root"] = root
		}
		rows = rows[1:]
	}
	slices.Reverse(rows)
	for i, row := range rows {
		rows[i] = discussionRow(row)
	}
	out[field] = nonNilSlice(rows)
	return fitDiscussionPage(out, field, root, rows, scope.Before != "")
}

func discussionRow(row map[string]any) map[string]any {
	return pickFields(row, "id", "parent_id", "author_type", "author_id", "content", "type", "created_at", "updated_at", "revision",
		"deleted_at", "reply_count", "last_activity_at", "thread_resolved", "resolution_id", "resolution_content", "resolution_content_truncated", "content_truncated")
}

// Never drop rows to fit a cursor-bearing page. The continuation points past
// every row the backend returned, even when previews need to be shortened.
func fitDiscussionPage(page map[string]any, field string, root map[string]any, rows []map[string]any, more bool) (map[string]any, error) {
	for limit := maxToolResultBytes; ; limit /= 2 {
		var fields []string
		if shortenDiscussionText(root, limit) {
			fields = append(fields, "root")
		}
		partial := more
		for _, row := range rows {
			if shortenDiscussionText(row, limit) {
				partial = true
			}
		}
		if partial {
			fields = append(fields, field)
		}
		page["truncated"] = len(fields) > 0
		if len(fields) > 0 {
			page["truncated_fields"] = fields
			page["continuation"] = "Pass next_cursor as cursor for older entries when present. For clipped text, call read_text from offset 0 with issue and comment_id (resolution_id for a resolution)."
		}
		if _, err := encodeWithinBudget(page); err != errResultTooLarge || limit == 0 {
			return page, err
		}
	}
}

func shortenDiscussionText(row map[string]any, limit int) bool {
	for _, key := range []string{"content", "resolution_content"} {
		if text := stringVal(row[key]); len(text) > limit {
			row[key] = truncateUTF8(text, limit)
			row[key+"_truncated"] = true
		}
	}
	return row["content_truncated"] == true || row["resolution_content_truncated"] == true
}
