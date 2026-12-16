package handler

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/multica-ai/multica/server/internal/testutil"
)

func TestPublicMCPCommentText(t *testing.T) {
	read := func(userID, issueRef, commentID string) *testutil.Response {
		t.Helper()
		req := newRequestAs(userID, http.MethodGet, "/api/issues/"+issueRef+"/comments/"+commentID+"/text", nil)
		return testutil.Call(t, testHandler.GetIssueCommentText, withURLParams(req, "id", issueRef, "comment_id", commentID))
	}

	issue := createIssueForTest(t, map[string]any{"title": "Read comment text"})
	root := dbfx.Comment(t, issue.ID, "Thread root")
	body := strings.Repeat("Long reply 🌏\n", 4000)
	reply := dbfx.Comment(t, issue.ID, body, testutil.Cols{"parent_id": root, "revision": 7})
	for _, ref := range []string{issue.ID, issue.Identifier} {
		got := read(testUserID, ref, reply).Want(http.StatusOK).Map()
		if len(got) != 2 || got["content"] != body || got["revision"] != float64(7) {
			t.Fatalf("unexpected text or revision for %q", ref)
		}
	}

	read(testUserID, issue.ID, "invalid").Want(http.StatusBadRequest)
	read(testUserID, issue.ID, uuid.NewString()).Want(http.StatusNotFound)
	other := dbfx.Issue(t, "Other issue")
	read(testUserID, other, reply).Want(http.StatusNotFound)
	deleted := dbfx.Comment(t, issue.ID, "deleted", testutil.Cols{"deleted_at": testutil.Raw("now()")})
	read(testUserID, issue.ID, deleted).Want(http.StatusNotFound)
	hidden := dbfx.Comment(t, issue.ID, "recovery", testutil.Cols{
		"author_type": "system", "type": "progress_update", "source_task_id": uuid.NewString(),
	})
	read(testUserID, issue.ID, hidden).Want(http.StatusNotFound)

	// A mismatched workspace must fail even when the issue ID matches.
	ws := dbfx.Workspace(t, "Other workspace", "other-"+uuid.NewString())
	foreign := dbfx.Comment(t, issue.ID, "foreign", testutil.Cols{"workspace_id": ws})
	read(testUserID, issue.ID, foreign).Want(http.StatusNotFound)

	// Only a reply in this issue and workspace makes a recovery row visible.
	dbfx.Comment(t, other, "other issue reply", testutil.Cols{"parent_id": hidden})
	dbfx.Comment(t, issue.ID, "foreign reply", testutil.Cols{"parent_id": hidden, "workspace_id": ws})
	read(testUserID, issue.ID, hidden).Want(http.StatusNotFound)
	dbfx.Comment(t, issue.ID, "legacy reply", testutil.Cols{"parent_id": hidden})
	if got := read(testUserID, issue.ID, hidden).Want(http.StatusOK).Map(); got["content"] != "recovery" {
		t.Fatal("expected text of recovery comment with a visible reply")
	}

	f := newPrivateProjectFixture(t)
	read(f.insider, f.secretIssue, f.secretComment).Want(http.StatusOK)
	read(f.outsideAdmin, f.secretIssue, f.secretComment).Want(http.StatusNotFound)
	read(f.outsider, f.publicIssue, f.secretComment).Want(http.StatusNotFound)
}

func TestListComments_ThreadTailRecoveryParentsAcrossPages(t *testing.T) {
	issue := dbfx.Issue(t, "Paged recovery comments")
	base := time.Now().UTC().Add(-time.Hour)
	root := dbfx.Comment(t, issue, "root", testutil.Cols{"created_at": base})
	recovery := func(offset time.Duration) string {
		t.Helper()
		return dbfx.Comment(t, issue, "recovery", testutil.Cols{
			"author_type": "system", "type": "progress_update", "source_task_id": uuid.NewString(),
			"parent_id": root, "created_at": base.Add(offset),
		})
	}
	parent := recovery(time.Minute)
	hidden := recovery(2 * time.Minute)
	reply := dbfx.Comment(t, issue, "legacy reply", testutil.Cols{"parent_id": parent, "created_at": base.Add(3 * time.Minute)})

	// The middle page has no visible replies but must still advance to the
	// recovery parent whose child was returned on the first page.
	q := url.Values{"thread": {root}, "tail": {"1"}}
	for i, page := range []struct {
		want []string
		next string
	}{
		{[]string{root, reply}, reply},
		{[]string{root}, hidden},
		{[]string{root, parent}, ""},
	} {
		w, rows := listComments(t, issue, q.Encode())
		eqIDs(t, ids(rows), page.want, "single reply page")
		before, id := nextThreadCursor(w)
		if id != page.next || (before == "") != (id == "") {
			t.Fatalf("unexpected cursor on page %d: (%q, %q)", i+1, before, id)
		}
		q.Set("before", before)
		q.Set("before_id", id)
	}
	_, rows := listComments(t, issue, "thread="+root+"&tail=3")
	eqIDs(t, ids(rows), []string{root, parent, reply}, "full tail")
}
