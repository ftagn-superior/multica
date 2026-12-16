package publicmcp

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"
)

var errTextRevisionConflict = errors.New("revision_conflict")

func (s *Service) handleReadText(ctx context.Context, cc *callContext, ws workspaceSummary, args map[string]any) (any, error) {
	for _, key := range []string{"doc_id", "issue", "comment_id"} {
		if _, set := args[key]; set && strings.TrimSpace(stringArg(args, key)) == "" {
			return nil, fmt.Errorf("%s must be a non-empty string", key)
		}
	}
	docID := strings.TrimSpace(stringArg(args, "doc_id"))
	issue := strings.TrimSpace(stringArg(args, "issue"))
	commentID := strings.TrimSpace(stringArg(args, "comment_id"))
	if (docID == "") == (issue == "") || (commentID != "" && issue == "") {
		return nil, errors.New("provide either doc_id or issue, with an optional comment_id for an issue")
	}
	offset, err := optionalInt(args, "offset", 0, 0, math.MaxInt)
	if err != nil {
		return nil, err
	}
	limit, err := optionalInt(args, "max_bytes", 32<<10, utf8.UTFMax, maxToolResultBytes)
	if err != nil {
		return nil, err
	}
	expected, err := optionalInt(args, "revision", 0, 0, math.MaxInt)
	if err != nil {
		return nil, err
	}
	_, hasRevision := args["revision"]
	if offset > 0 && !hasRevision {
		return nil, errors.New("revision is required when offset is greater than zero")
	}

	// Recheck access on every page, including the comment's membership in the issue.
	path := "/api/issues/" + url.PathEscape(issue)
	if docID != "" {
		path = "/api/docs/" + url.PathEscape(docID)
	} else if commentID != "" {
		path += "/comments/" + url.PathEscape(commentID) + "/text"
	}
	var item struct {
		Content             string `json:"content"`
		Revision            *int64 `json:"revision"`
		Description         string `json:"description"`
		DescriptionRevision *int64 `json:"description_revision"`
	}
	if err := s.invokeJSON(ctx, cc, http.MethodGet, path, ws.ID, nil, nil, &item); err != nil {
		return nil, err
	}
	text, revision := item.Content, item.Revision
	if issue != "" && commentID == "" {
		// Editing unrelated issue fields must not invalidate an in-progress read.
		text, revision = item.Description, item.DescriptionRevision
	}
	if revision == nil {
		return nil, errors.New("missing text revision")
	}
	if hasRevision && int64(expected) != *revision {
		return nil, errTextRevisionConflict
	}
	if offset > len(text) || (offset < len(text) && !utf8.RuneStart(text[offset])) {
		return nil, errors.New("offset must be a UTF-8 byte boundary within the text")
	}
	return textChunk(ws.Slug, text, *revision, offset, limit)
}

func textChunk(workspace, text string, revision int64, offset, limit int) (map[string]any, error) {
	// The requested size counts source bytes. Escaping and continuation metadata
	// can take more space, so verify the actual JSON before advancing the offset.
	for {
		part := truncateUTF8(text[offset:], limit)
		next := offset + len(part)
		page := map[string]any{
			"workspace":   workspace,
			"text":        part,
			"offset":      offset,
			"total_bytes": len(text),
			"revision":    revision,
			"truncated":   next < len(text),
		}
		if next < len(text) {
			page["next_offset"] = next
			page["truncated_fields"] = []string{"text"}
			page["continuation"] = "Call read_text for the same item with this revision and next_offset as offset."
		}
		if _, err := encodeWithinBudget(page); err != errResultTooLarge || limit <= utf8.UTFMax {
			return page, err
		}
		limit = max(utf8.UTFMax, limit/2)
	}
}
