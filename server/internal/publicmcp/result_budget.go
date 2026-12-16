package publicmcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
)

var errResultTooLarge = errors.New("result_too_large")

const maxPreviewRows = 256

// Reduce the source data, never the serialized JSON. Keep the original result
// for audit metadata and for callers that also render it as a resource.
func encodeToolResult(name string, payload any) (string, bool, error) {
	fields, ok := payload.(map[string]any)
	text, err := encodeWithinBudget(payload)
	if err != errResultTooLarge {
		return text, fields["truncated"] == true, err
	}
	if !ok {
		return "", false, errResultTooLarge
	}

	// Progressively lower both caps. Each attempt starts from the original
	// data so a long field cannot accumulate truncation markers.
	for rows := maxPreviewRows; rows > 0; rows /= 2 {
		short := maps.Clone(fields)
		var changed []string
		for key, value := range fields {
			if v, clipped := compactResultField(key, value, rows); clipped {
				short[key] = v
				changed = append(changed, key)
			}
		}
		if len(changed) == 0 {
			continue
		}
		// The backend may already have limited a different part of the result.
		previous, _ := fields["truncated_fields"].([]string)
		changed = append(changed, previous...)
		slices.Sort(changed)
		short["truncated"] = true
		short["truncated_fields"] = slices.Compact(changed)
		short["continuation"] = resultContinuation(name, short)
		text, err = encodeWithinBudget(short)
		if err != errResultTooLarge {
			return text, true, err
		}
	}
	return "", false, errResultTooLarge
}

func encodeWithinBudget(v any) (string, error) {
	// Encoder buffers the whole value before writing. Reject obviously
	// oversized inputs before it allocates a second copy of a large thread.
	if remainingResultBytes(v, maxToolResultBytes) < 0 {
		return "", errResultTooLarge
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", fmt.Errorf("failed to encode tool result: %w", err)
	}
	// Encode appends a newline which is not part of the text block.
	data := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	if len(data) > maxToolResultBytes {
		return "", errResultTooLarge
	}
	return string(data), nil
}

// Count a lower bound for the JSON shapes returned by the tools. Escaping,
// numbers and any other types are accounted for by the final encoder.
func remainingResultBytes(v any, left int) int {
	switch v := v.(type) {
	case string:
		return left - len(v) - 2
	case map[string]any:
		for key, value := range v {
			left = remainingResultBytes(value, left-len(key)-3)
			if left < 0 {
				break
			}
		}
	case []map[string]any:
		for _, row := range v {
			left = remainingResultBytes(row, left-1)
			if left < 0 {
				break
			}
		}
	case []any:
		for _, item := range v {
			left = remainingResultBytes(item, left-1)
			if left < 0 {
				break
			}
		}
	case []workspaceSummary:
		for _, ws := range v {
			left -= 1 + len(ws.ID) + len(ws.Name) + len(ws.Slug) + len(ws.IssuePrefix)
			if left < 0 {
				break
			}
		}
	}
	return left
}

func compactResultField(key string, value any, rows int) (any, bool) {
	switch v := value.(type) {
	case map[string]any:
		return compactRecord(v, rows)
	case []map[string]any:
		n := min(rows, len(v))
		out := make([]map[string]any, n)
		changed := n < len(v)
		for i := range n {
			j := i
			// A thread is the root followed by a chronological tail. Retain
			// the root and the most recent replies in their original order.
			if key == "comments" && i > 0 {
				j += len(v) - n
			}
			row, clipped := compactRecord(v[j], rows)
			out[i] = row
			changed = changed || clipped
		}
		return out, changed
	case []any:
		return v[:min(len(v), rows)], len(v) > rows
	case []workspaceSummary:
		return v[:min(len(v), rows)], len(v) > rows
	}
	return value, false
}

func compactRecord(row map[string]any, rows int) (map[string]any, bool) {
	// If even a small preview is too large (e.g. many attachments), keep
	// the identity and revisions of the object, especially after a write.
	if rows == 1 && stringVal(row["id"]) != "" {
		return pickFields(row, "id", "identifier", "issue_id", "parent_id", "revision", "issue_revision", "description_revision", "status", "url"), true
	}
	limit := maxToolResultBytes / 2 * rows / maxPreviewRows
	var out map[string]any
	for _, key := range []string{"description", "content", "resolution_content", "excerpt", "matched_snippet"} {
		if s := stringVal(row[key]); len(s) > limit {
			if out == nil {
				out = maps.Clone(row)
			}
			out[key] = truncateUTF8(s, limit)
			if key == "content" || key == "resolution_content" {
				out[key+"_truncated"] = true
			}
		}
	}
	if out != nil {
		return out, true
	}
	return row, false
}

func resultContinuation(name string, result map[string]any) string {
	switch name {
	case toolGetIssue:
		if _, ok := result["thread_id"]; ok {
			return "Start get_thread with issue and thread_id for all replies. Use read_text with issue for the description or add comment_id for a comment."
		}
		return "Use list_threads with issue, then get_thread with the root ID as thread_id. Use read_text with issue for the description or add comment_id for a comment."
	case toolListIssues:
		items, _ := result["issues"].([]map[string]any)
		next := intVal(result["offset"]) + len(items)
		if len(items) > 0 && next <= 10000 && next < intVal(result["total"]) {
			return fmt.Sprintf("Call list_issues with the same filters and offset=%d.", next)
		}
		return "Narrow the list_issues filters or open the issue list in Multica."
	case toolSearch:
		return "Narrow the search query or types, or open a matching item in Multica."
	case toolGetDoc:
		return "Call read_text with doc_id to read the full document."
	case toolCreateDoc, toolEditDoc:
		return "The write succeeded. Do not retry. Call read_text with doc_id to read the full document."
	case toolAddComment:
		return "The write succeeded. Do not retry. Call read_text with issue and comment_id to read the full comment."
	case toolCreateIssue, toolUpdateIssue:
		return "The write succeeded. Do not retry. Call read_text with issue to read the full description."
	case toolGetProjectContext:
		return "Open the project in Multica for the full context or use list_issues with project_id."
	default:
		return "Open the corresponding list in Multica to see the remaining items."
	}
}
