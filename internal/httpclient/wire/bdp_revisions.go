package wire

import (
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// GET {base}/{id}/-/revisions returns a JSON array with an optional
// Link continuation. Older providers return a page object.

// BDPRevisionsAction is `revisions`' action, right of the action fence.
const BDPRevisionsAction = "-/revisions"

// RevisionsParams are the query parameters of one `revisions` request. A
// zero field is not sent. revisions takes no Filter.
type RevisionsParams struct {
	Select []byte
	Limit  int
	// After resumes a window on the same resource.
	After string
}

// Revisions reads one page of the history of the resource at path id id.
// Any answer the service gives is a ListResult; an error is returned only
// when no answer could be read. It is meaningful only for a ProtocolBDP
// client.
func (c *Client) Revisions(ctx context.Context, id string, p RevisionsParams) (*ListResult, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("revisions: the client speaks %s, not %s", c.Protocol(), ProtocolBDP)
	}
	path, err := idPath(id)
	if err != nil {
		return nil, fmt.Errorf("revisions: %w", err)
	}
	query := url.Values{}
	if len(p.Select) > 0 {
		query.Set("select", string(p.Select))
	}
	if p.Limit > 0 {
		query.Set("limit", strconv.Itoa(p.Limit))
	}
	if p.After != "" {
		query.Set("after", p.After)
	}
	res, err := c.readPage(ctx, "revisions", path+"/"+BDPRevisionsAction, query)
	return res, c.relabel(err)
}

// revisionCursor extracts only the opaque cursor. Never send credentials to
// a server-selected URL, or resume a different history or window size.
func revisionCursor(request *url.URL, headers []string) (string, error) {
	// JoinPath on an empty base path may keep a relative Path even
	// though HTTP transmits an absolute path. Compare the wire spelling.
	requestPath := request.EscapedPath()
	if !strings.HasPrefix(requestPath, "/") {
		requestPath = "/" + requestPath
	}
	var cursor string
	for _, line := range headers {
		for line = strings.TrimSpace(line); line != ""; {
			target, rest, ok := strings.Cut(line, ">")
			if !ok || !strings.HasPrefix(target, "<") {
				return "", fmt.Errorf("revisions: malformed Link header")
			}
			// Split at a delimiter outside a quoted parameter. A comma
			// inside the URI reference was already consumed above.
			params := rest
			line = ""
			quoted := false
			for i := 0; i < len(rest); i++ {
				switch rest[i] {
				case '\\':
					if quoted {
						i++
					}
				case '"':
					quoted = !quoted
				case ',':
					if !quoted {
						params, line = rest[:i], strings.TrimSpace(rest[i+1:])
						i = len(rest)
					}
				}
			}
			_, attrs, err := mime.ParseMediaType("link" + params)
			if err != nil {
				return "", fmt.Errorf("revisions: invalid Link parameters: %w", err)
			}
			if !slices.Contains(strings.Fields(strings.ToLower(attrs["rel"])), "next") {
				continue
			}
			if cursor != "" || attrs["anchor"] != "" {
				return "", fmt.Errorf("revisions: ambiguous next link")
			}
			next, err := request.Parse(target[1:])
			if err != nil || next.User != nil || next.Fragment != "" || next.Scheme != request.Scheme || next.Host != request.Host || next.EscapedPath() != requestPath {
				return "", fmt.Errorf("revisions: next link changed resource or scope")
			}
			query, err := url.ParseQuery(next.RawQuery)
			if err != nil || len(query["after"]) != 1 || query.Get("after") == "" {
				return "", fmt.Errorf("revisions: invalid next cursor")
			}
			cursor = query.Get("after")
			prev := request.Query()
			if cursor == prev.Get("after") {
				return "", fmt.Errorf("revisions: next cursor did not advance")
			}
			prev.Del("after")
			query.Del("after")
			if prev.Encode() != query.Encode() {
				return "", fmt.Errorf("revisions: next link changed query")
			}
		}
	}
	return cursor, nil
}

// RevisionHistory completes a Protocol array walk before exposing any
// results. A refusal on a later window invalidates the whole walk. Legacy
// pages stay with the caller's existing compatibility path.
func (c *Client) RevisionHistory(ctx context.Context, id string, limit int) (*ListResult, error) {
	var items []json.RawMessage
	p := RevisionsParams{Limit: limit}
	seen := make(map[string]bool)
	for len(seen) < 1000 {
		res, err := c.Revisions(ctx, id, p)
		if err != nil || res.Page == nil {
			return res, err
		}
		if !res.RevisionWindow {
			if p.After == "" {
				return res, nil
			}
			return nil, fmt.Errorf("revisions: response format changed during traversal")
		}
		var page struct {
			Items  []json.RawMessage `json:"items"`
			Cursor string            `json:"cursor"`
		}
		if err := json.Unmarshal(res.Page, &page); err != nil {
			return nil, err
		}
		if p.After == "" {
			items = page.Items
		} else {
			items = append(items, page.Items...)
		}
		if page.Cursor == "" {
			res.Page, err = json.Marshal(map[string]any{"items": items})
			return res, err
		}
		if seen[page.Cursor] {
			return nil, fmt.Errorf("revisions: repeated cursor")
		}
		seen[page.Cursor] = true
		p.After = page.Cursor
	}
	return nil, fmt.Errorf("revisions: too many windows")
}
