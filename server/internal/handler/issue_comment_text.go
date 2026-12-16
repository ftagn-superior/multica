package handler

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// GetIssueCommentText serves the in-process MCP router. Read the text and
// revision together so a client can detect edits between chunks.
func (h *Handler) GetIssueCommentText(w http.ResponseWriter, r *http.Request) {
	issue, ok := h.loadIssueForUser(w, r, chi.URLParam(r, "id"))
	if !ok {
		return
	}
	id, ok := parseUUIDOrBadRequest(w, chi.URLParam(r, "comment_id"), "comment_id")
	if !ok {
		return
	}
	comment, err := h.Queries.GetCommentInWorkspace(r.Context(), db.GetCommentInWorkspaceParams{
		ID:          id,
		WorkspaceID: issue.WorkspaceID,
	})
	if err != nil && !isNotFound(err) {
		if !writeQueryCancellation(w, r, err) {
			writeError(w, http.StatusInternalServerError, "failed to load comment")
		}
		return
	}
	if err != nil || comment.IssueID != issue.ID || comment.DeletedAt.Valid {
		writeError(w, http.StatusNotFound, "comment not found")
		return
	}
	if service.IsDelegatedFailureRecoveryComment(comment) {
		parents, err := h.recoveryParentsWithReplies(r.Context(), issue, []pgtype.UUID{comment.ID})
		if err != nil {
			if !writeQueryCancellation(w, r, err) {
				writeError(w, http.StatusInternalServerError, "failed to load comment")
			}
			return
		}
		if len(parents) == 0 {
			writeError(w, http.StatusNotFound, "comment not found")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"content": comment.Content, "revision": comment.Revision})
}
