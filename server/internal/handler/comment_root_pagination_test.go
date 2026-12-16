package handler

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestListComments_RootPagesBeyondDisplayCap(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	issueID := createIssueForTimeline(t, "root pages")
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second).Add(123456 * time.Microsecond)
	const pageSize = 100
	// Put every page boundary inside one timestamp tie. IDs must disambiguate
	// the rows and the cursor must retain the timestamp's fractional seconds.
	n := (commentHardCap/pageSize + 1) * pageSize
	body := strings.Repeat("x", summaryContentRunes+1)
	inserted, err := testPool.Query(t.Context(), `
		INSERT INTO comment (issue_id, workspace_id, author_type, author_id, content, type, created_at, updated_at)
		SELECT $1, $2, 'member', $3, $4, 'comment', $5, $5 FROM generate_series(1, $6::int)
		RETURNING id
	`, issueID, testWorkspaceID, testUserID, body, at, n)
	if err != nil {
		t.Fatal(err)
	}
	defer inserted.Close()
	roots := make([]string, 0, n)
	for inserted.Next() {
		var id string
		if err := inserted.Scan(&id); err != nil {
			t.Fatal(err)
		}
		roots = append(roots, id)
	}
	if inserted.Err() != nil || len(roots) != n {
		t.Fatalf("seeded %d of %d roots: %v", len(roots), n, inserted.Err())
	}
	slices.Sort(roots)

	// Descendants newer than the cursor must still count on the oldest page.
	reply := seedComment(t, issueID, at.Add(time.Minute), "reply", &roots[0])
	last := at.Truncate(time.Second).Add(2 * time.Minute)
	resolution := seedCommentRow(t, issueID, last, "resolved", &reply, &last)

	q := url.Values{}
	q.Set("roots_only", "true")
	q.Set("summary", "true")
	q.Set("root_limit", strconv.Itoa(pageSize))
	for end := len(roots); end > 0; end -= pageSize {
		w, rows := listComments(t, issueID, q.Encode())
		if w.Code != http.StatusOK || w.Header().Get(HeaderCommentsTruncated) != "" {
			t.Fatalf("unexpected root page status %d, headers %v", w.Code, w.Header())
		}
		eqIDs(t, ids(rows), roots[end-pageSize:end], "root page in chronological order")
		if rows[0].ContentTruncated == nil || !*rows[0].ContentTruncated {
			t.Fatal("expected summary projection on root page")
		}
		before, beforeID := nextThreadCursor(w)
		if end == pageSize {
			if before != "" || beforeID != "" {
				t.Fatal("an exactly full final page should have no continuation")
			}
			assertRootStat(t, rows[0], "oldest root", 2, last)
			if rows[0].ResolutionID == nil || *rows[0].ResolutionID != resolution {
				t.Fatalf("missing resolution %s on oldest root", resolution)
			}
			break
		}
		if before != at.Format(time.RFC3339Nano) || beforeID != rows[0].ID {
			t.Fatalf("unexpected cursor (%q, %q) for oldest root %s", before, beforeID, rows[0].ID)
		}
		q.Set("before", before)
		q.Set("before_id", beforeID)
	}
}

func TestListComments_RootLimitValidation(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	fx := newCommentListFixture(t)
	for _, query := range []string{
		"root_limit=1",
		"roots_only=false&root_limit=1",
		"roots_only=true&root_limit=",
		"roots_only=true&root_limit=0",
		"roots_only=true&root_limit=101",
		"roots_only=true&root_limit=invalid",
		"roots_only=true&root_limit=1&since=" + fx.Base.Format(time.RFC3339),
		"roots_only=true&root_limit=1&before_id=" + fx.Root1,
		"roots_only=true&root_limit=1&before=" + fx.Base.Format(time.RFC3339),
	} {
		if w, _ := listComments(t, fx.IssueID, query); w.Code != http.StatusBadRequest {
			t.Errorf("query %q returned %d, want 400", query, w.Code)
		}
	}
	for _, limit := range []string{"1", "100"} {
		w, rows := listComments(t, fx.IssueID, "roots_only=true&root_limit="+limit)
		if w.Code != http.StatusOK || len(rows) == 0 {
			t.Errorf("root_limit=%s returned %d with %d roots", limit, w.Code, len(rows))
		}
	}
}
