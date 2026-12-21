package wire

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"time"
	"unicode/utf8"
)

// BDP `export` (core.lumen#export): GET {base}/-/export, the scope as a
// stream of JSON lines: a begin record, one resource a line, an end record.
// A service may cut the stream across requests. A part that is not the last
// names where the next starts in the BDP-Cursor response header, and the
// next request sends that cursor and nothing of the selection
// (gastownhall/bdp#806).

// BDPExportPath is the scope-level `export` action.
const BDPExportPath = "-/export"

// BDPCursorHeader carries the resume cursor of a jsonl read.
const BDPCursorHeader = "BDP-Cursor"

// BDPHeadHeader says, beside a page sent as its items alone, whether the
// page reached the head of what it reads.
const BDPHeadHeader = "BDP-Head"

// ExportParams are the query parameters of one `export` request. A zero
// field is not sent.
type ExportParams struct {
	// History is the Core backup selector. An explicit false must survive.
	History *bool
	// Where is the flat-AND Filter, as JSON; Select the selector, as JSON.
	Where  json.RawMessage
	Select json.RawMessage
	// Revisions asks for every revision instead of the current state.
	Revisions bool
	// Limit caps the records of this part; 0 sends none.
	Limit int
	// After resumes after this cursor.
	After string
}

// ExportResult is the service's answer to `export`: on a 2xx the JSON lines
// as it wrote them and, when more parts remain, the cursor of the next;
// otherwise the Problem it answered with.
type ExportResult struct {
	Status  int
	Lines   []byte
	Cursor  string
	Problem json.RawMessage
}

// ExportStream is the service's answer to `export`, read as it arrives: on
// a 2xx, Lines is the body, unread, and Cursor the BDP-Cursor header, which
// names where the next part starts when more remain; otherwise the Problem
// it answered with, and Lines nil. The caller closes Lines.
type ExportStream struct {
	Status  int
	Lines   io.ReadCloser
	Cursor  string
	Problem json.RawMessage
}

// ExportStream reads one part of an export as a stream (gastownhall/bdp#809).
// An export has no upper size, so its 2xx body is handed to the caller
// unread and uncapped, with no client timeout: the caller copies it out as
// it comes, and its context ends it. The cursor is read from the headers,
// before the body. A refusal's body is a bounded Problem, read and capped as
// every other answer is. An error is returned only when no answer could be
// read. It is meaningful only for a ProtocolBDP client.
func (c *Client) ExportStream(ctx context.Context, p ExportParams) (*ExportStream, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("export: the client speaks %s, not %s", c.Protocol(), ProtocolBDP)
	}
	r, u, err := c.exportRequest(p)
	if err != nil {
		return nil, err
	}
	resp, err := c.exportDo(ctx, r, u)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized && c.creds != nil {
		_ = resp.Body.Close()
		retry, err := c.creds.Refresh(ctx)
		if err != nil {
			return nil, fmt.Errorf("export: refreshing the credential for the %s at %s: %w", bdpServer, c.base.Redacted(), err)
		}
		if !retry {
			return &ExportStream{Status: resp.StatusCode, Problem: exportProblem(resp.StatusCode, nil)}, nil
		}
		if resp, err = c.exportDo(ctx, r, u); err != nil {
			return nil, err
		}
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = resp.Body.Close()
		return nil, redirectRefused(r.Op, c.base.Redacted(), resp)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := checkExportMedia(resp.Header); err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
		cursor := resp.Header.Get(BDPCursorHeader)
		lines := resp.Body
		if p.After == "" && cursor == "" {
			// A legacy chunk can start or finish mid-file. Only a whole
			// response has both boundaries and an independently checkable count.
			if resp.ProtoMajor == 1 && resp.ContentLength < 0 && len(resp.TransferEncoding) == 0 {
				_ = resp.Body.Close()
				return nil, fmt.Errorf("export: connection close cannot establish completion")
			}
			lines = &exportReader{Closer: resp.Body, source: bufio.NewReader(resp.Body)}
		}
		return &ExportStream{Status: resp.StatusCode, Lines: lines, Cursor: cursor}, nil
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBytes+1))
	if err != nil {
		return nil, &ConnectError{Op: r.Op, ServerURL: c.base.Redacted(), Err: err}
	}
	if int64(len(raw)) > c.maxBytes {
		return nil, &ResponseTooLargeError{Op: r.Op, ServerURL: c.base.Redacted(), Limit: c.maxBytes}
	}
	return &ExportStream{Status: resp.StatusCode, Problem: exportProblem(resp.StatusCode, raw)}, nil
}

func checkExportMedia(h http.Header) error {
	media, _, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil || media != "application/jsonl" {
		return fmt.Errorf("export: expected application/jsonl")
	}
	return nil
}

// exportReader holds at most one record, without limiting the total
// export. Do not release export-end until the transport confirms EOF.
// A failed copy must not leave an apparently complete backup behind.
type exportReader struct {
	io.Closer
	source  *bufio.Reader
	pending []byte
	begun   bool
	ended   bool
	count   int
	line    int
}

func (r *exportReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.pending) == 0 {
		if r.ended {
			return 0, io.EOF
		}
		line, err := r.source.ReadBytes('\n')
		if err == io.EOF {
			return 0, fmt.Errorf("export: incomplete backup, expected LF-terminated export-end")
		}
		if err != nil {
			return 0, err
		}
		r.line++
		var row struct {
			Kind   string  `json:"kind"`
			Scope  string  `json:"scope"`
			Cursor *string `json:"cursor"`
			Count  *int    `json:"count"`
			ID     struct {
				ID string `json:"id"`
			} `json:"id"`
		}
		if !utf8.Valid(line) || json.Unmarshal(line, &row) != nil {
			return 0, fmt.Errorf("export: invalid JSONL at line %d", r.line)
		}
		switch {
		case !r.begun:
			u, err := url.Parse(row.Scope)
			if row.Kind != "export-begin" || err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || row.Cursor == nil {
				return 0, fmt.Errorf("export: expected export-begin with scope and cursor")
			}
			r.begun = true
		case row.Kind == "export-end":
			if row.Count == nil || *row.Count != r.count {
				return 0, fmt.Errorf("export: export-end must count exactly %d records", r.count)
			}
			if _, err := r.source.Peek(1); err != io.EOF {
				if err != nil {
					return 0, err
				}
				return 0, fmt.Errorf("export: data after export-end")
			}
			r.ended = true
		case row.Kind != "" || row.ID.ID == "":
			return 0, fmt.Errorf("export: expected a resource at line %d", r.line)
		default:
			r.count++
		}
		r.pending = line
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

// exportRequest is the one `export` request p asks for, and its URL.
func (c *Client) exportRequest(p ExportParams) (Request, *url.URL, error) {
	query := url.Values{}
	if p.History != nil {
		query.Set("history", strconv.FormatBool(*p.History))
	}
	if len(p.Where) > 0 {
		query.Set("where", string(p.Where))
	}
	if len(p.Select) > 0 {
		query.Set("select", string(p.Select))
	}
	if p.Revisions {
		query.Set("revisions", "true")
	}
	if p.Limit > 0 {
		query.Set("limit", strconv.Itoa(p.Limit))
	}
	if p.After != "" {
		query.Set("after", p.After)
	}
	var r Request
	r.Op = "export"
	r.Method = http.MethodGet
	r.Path = BDPExportPath
	r.Query = query
	r.Idempotent = true
	r.Header = http.Header{"Accept": {"application/jsonl, application/problem+json"}}
	u, err := c.resolve(r.Path, query)
	if err != nil {
		return r, nil, fmt.Errorf("export: %w", err)
	}
	return r, u, nil
}

// exportDo sends one stamped export request on the stream client, which
// keeps the client's transport and refused redirects but has no timeout.
func (c *Client) exportDo(ctx context.Context, r Request, u *url.URL) (*http.Response, error) {
	req, err := c.newRequest(ctx, r, u, nil)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	//nolint:gosec // G704: the URL is the workspace's configured server; dialing it IS the feature.
	resp, err := c.streamClient().Do(req)
	if err != nil {
		if de := dialFailure(r.Op, u.Host, err, time.Since(started)); de != nil && ctx.Err() == nil {
			return nil, &ConnectError{Op: r.Op, ServerURL: c.base.Redacted(), Err: de}
		}
		return nil, &ConnectError{Op: r.Op, ServerURL: c.base.Redacted(), Err: err}
	}
	return resp, nil
}

// exportProblem is a refusal's body as a Problem: the body itself when it is
// JSON, else one that carries the status and the body as its detail.
func exportProblem(status int, raw []byte) json.RawMessage {
	body := bytes.TrimSpace(raw)
	if json.Valid(body) && len(body) > 0 {
		return json.RawMessage(body)
	}
	quoted, _ := json.Marshal(string(body))
	return json.RawMessage(`{"status":` + strconv.Itoa(status) + `,"detail":` + string(quoted) + `}`)
}

// Export reads one part of an export. Any answer the service gives is an
// ExportResult; an error is returned only when no answer could be read. It
// is meaningful only for a ProtocolBDP client.
func (c *Client) Export(ctx context.Context, p ExportParams) (*ExportResult, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("export: the client speaks %s, not %s", c.Protocol(), ProtocolBDP)
	}
	r, u, err := c.exportRequest(p)
	if err != nil {
		return nil, err
	}
	res, err := c.roundTrip(ctx, r, u, nil)
	if err != nil {
		return nil, c.relabel(err)
	}
	if res.status == http.StatusUnauthorized && c.creds != nil {
		retry, err := c.creds.Refresh(ctx)
		if err != nil {
			return nil, fmt.Errorf("export: refreshing the credential for the %s at %s: %w", bdpServer, c.base.Redacted(), err)
		}
		if retry {
			if res, err = c.roundTrip(ctx, r, u, nil); err != nil {
				return nil, c.relabel(err)
			}
		}
	}
	out := &ExportResult{Status: res.status}
	if res.status >= 200 && res.status < 300 {
		if err := checkExportMedia(res.header); err != nil {
			return nil, err
		}
		out.Lines = res.body
		out.Cursor = res.header.Get(BDPCursorHeader)
		if p.After == "" && out.Cursor == "" {
			reader := &exportReader{source: bufio.NewReader(bytes.NewReader(out.Lines))}
			if _, err := io.Copy(io.Discard, reader); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	out.Problem = exportProblem(res.status, res.body)
	return out, nil
}
