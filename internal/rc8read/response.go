package rc8read

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/bdpbead"
)

// Stored versioned reads require an exact nonempty revision. A retired
// representation can occur only in history or at an explicit pin.
func wholeAt(base, id, pin string, row object, history, versioned bool) bool {
	ref := obj(row["id"])
	if id == "" || rowID(row) != id || ref["scope"] != nil && ref["scope"] != base || str(row["type"]) == "" {
		return false
	}
	rev := str(ref["rev"])
	_, present := ref["rev"]
	// A computed descriptor may have no retained state. This is a read
	// check only. Application dispatch additionally verifies the installation.
	if versioned && (!validInstalledRevision(row) || history && !present) || !versioned && present || pin != "" && rev != pin {
		return false
	}
	body, hasBody := row["body"]
	if !hasBody {
		return false
	}
	if retired, exists := row["retired"]; exists && retired != false {
		return retired == true && (history || pin != "") && body == nil
	}
	return body != nil
}

// Compare only the resource segments after decoding once. The mount and
// intrinsic fence stay literal. Reject dot segments before ResolveReference
// can remove them, and preserve the service's original successor spelling.
func revisionSuccessor(base, id string, current *url.URL, next string) (*url.URL, bool) {
	link, err := url.Parse(next)
	if err != nil || link.User != nil || link.Opaque != "" || strings.Contains(next, "#") {
		return nil, false
	}
	for _, part := range strings.Split(link.EscapedPath(), "/") {
		decoded, e := url.PathUnescape(part)
		if e != nil || decoded == "." || decoded == ".." || strings.Contains(decoded, "/") {
			return nil, false
		}
	}
	u := current.ResolveReference(link)
	root, err := url.Parse(base)
	if err != nil || u.Scheme != root.Scheme || u.Host != root.Host || u.User != nil {
		return nil, false
	}
	tail, ok := strings.CutPrefix(u.EscapedPath(), root.EscapedPath())
	if !ok {
		return nil, false
	}
	path, ok := strings.CutSuffix(tail, "/-/revisions")
	if !ok {
		return nil, false
	}
	parts := strings.Split(path, "/")
	for i, part := range parts {
		value, e := url.PathUnescape(part)
		if e != nil || !validSegment(value) {
			return nil, false
		}
		parts[i] = value
	}
	return u, strings.Join(parts, "/") == id
}

// Buffer every window before emitting any output. Only follow an opaque
// continuation of this exact intrinsic, never an alternate authority.
func revisionWalk(ctx context.Context, c *http.Client, base string, first *url.URL, id string, h http.Header, body []byte) ([]byte, error) {
	var all []json.RawMessage
	current := first
	limit := first.Query().Get("limit")
	maxRows, err := strconv.ParseUint(limit, 10, 32)
	if limit != "" && (err != nil || maxRows == 0) {
		return nil, invalidReply
	}
	seen := map[string]bool{}
	windows := map[string]bool{first.Query().Get("after"): true}
	total := 0
	for {
		total += len(body)
		var rows []json.RawMessage
		if total > 16<<20 || !bdpbead.UniqueJSON(body) || json.Unmarshal(body, &rows) != nil || len(rows) == 0 || maxRows > 0 && uint64(len(rows)) > maxRows {
			return nil, invalidReply
		}
		for _, row := range rows {
			m := unpack(row)
			rev := str(obj(m["id"])["rev"])
			if seen[rev] || !wholeAt(base, id, "", m, true, true) {
				return nil, invalidReply
			}
			seen[rev] = true
		}
		all = append(all, rows...)
		next, ok := nextLink(h.Values("Link"))
		if !ok {
			return nil, invalidReply
		}
		if next == "" {
			return encode(all), nil
		}
		u, valid := revisionSuccessor(base, id, current, next)
		if !valid {
			return nil, invalidReply
		}
		q, e := scalarQuery(u.RawQuery, false)
		if e != nil || !allowed(q, "limit after") || q.Has("limit") != (limit != "") || q.Get("limit") != limit || q.Get("after") == "" || windows[q.Get("after")] {
			return nil, invalidReply
		}
		windows[q.Get("after")] = true
		current = u
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if e != nil {
			return nil, e
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("BDP-Version", wire813)
		// #nosec G704 -- exact same loopback authority and resource, redirects disabled.
		res, e := c.Do(req)
		if e != nil {
			return nil, e
		}
		body, e = io.ReadAll(io.LimitReader(res.Body, (16<<20)+1))
		_ = res.Body.Close()
		h = res.Header
		mt, params, err := mime.ParseMediaType(h.Get("Content-Type"))
		if e != nil || err != nil || mt != "application/json" || params["bdp"] != "" || res.StatusCode != 200 || len(h.Values("Content-Type")) != 1 || len(h.Values("BDP-Version")) != 1 || h.Get("BDP-Version") != wire813 {
			return nil, invalidReply
		}
	}
}

func showMany(ctx context.Context, base string, args []string, out io.Writer, mapping, digest string) (int, error) {
	if len(args) == 0 {
		return 1, usage81
	}
	paths := make([]string, len(args))
	for i, a := range args {
		if strings.HasPrefix(a, "--") {
			return 1, usage81
		}
		id, rev, pin := strings.Cut(a, "@")
		p, _, e := target(base, []string{"show", id})
		if e != nil || pin && rev == "" {
			return 1, usage81
		}
		if pin {
			p += "?revision=" + intrinsicScalar(rev)
		}
		paths[i] = p
	}
	raw, exit, e := readWire(ctx, wire813, base, []string{"scope"})
	if exit != 0 {
		if e == nil {
			_, e = out.Write(raw)
		}
		return exit, e
	}
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	versioned := obj(unpack(raw)["scope"])["revisionModel"] == "versioned"
	if mapping != "" {
		binding, err := loadBindings(mapping, base, digest)
		if err != nil {
			return 5, err
		}
		if _, code, e := resolveCore(ctx, c, base, "show", binding); code != 0 {
			return code, e
		}
	}
	results := []json.RawMessage{}
	for i, p := range paths {
		body, code, err := getWire(ctx, wire813, c, base+p, false)
		if err != nil {
			return 5, err
		}
		if code != 0 {
			if code != 4 || str(unpack(body)["code"]) != "resource-not-found" && str(unpack(body)["code"]) != "resource-retired" {
				_, err = out.Write(body)
				return code, err
			}
			exit = 4
		} else {
			id, rev, _ := strings.Cut(args[i], "@")
			if !wholeAt(base, id, rev, unpack(body), false, versioned) {
				return 5, invalidReply
			}
		}
		results = append(results, body)
	}
	if len(results) == 1 {
		_, e = out.Write(results[0])
	} else {
		_, e = out.Write(encode(results))
	}
	if e != nil {
		return 5, e
	}
	return exit, nil
}
