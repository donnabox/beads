package rc8read

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/steveyegge/beads/internal/bdpbead"
	"golang.org/x/mod/semver"
)

// live is private to one anonymous, exclusive journal. Its immutable view
// and planner share the same complete installation.
type live struct {
	view
	journal   *bdpbead.Journal
	binding   leafType
	mount     string
	mu        sync.Mutex
	committed chan struct{}
}

func failure(e error) (int, object) {
	f := refusal{503, "temporarily-unavailable", ""}
	_ = errors.As(e, &f)
	retry := "never"
	switch f.status {
	case 403, 404, 409, 412:
		retry = "after-state-change"
	case 503:
		retry = "after-delay"
	}
	if f.code == "resource-erased" {
		retry = "after-state-change"
	}
	p := object{"type": "tag:bdp.dev,2026:problem/" + f.code, "status": f.status, "title": f.code, "code": f.code, "retry": retry}
	if f.detail != "" {
		p["detail"] = f.detail
	}
	return f.status, p
}
func (h *live) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Vary", "Accept, BDP-Version")
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.IsAbs() || h.base != "http://"+r.Host+h.mount || !strings.HasPrefix(r.URL.EscapedPath(), h.mount) {
		missing(w)
		return
	}
	vs := r.Header.Values("BDP-Version")
	if len(vs) > 1 {
		invalid(w)
		return
	}
	if len(vs) == 1 {
		v := "v" + vs[0]
		if !semver.IsValid(v) || semver.Canonical(v)+semver.Build(v) != v {
			invalid(w)
			return
		}
	}
	if len(vs) == 1 && vs[0] != wire812 {
		problem(w, 406, "unsupported-version")
		return
	}
	w.Header().Set("BDP-Version", wire812)
	path, valid := resolvePath(strings.TrimPrefix(r.URL.EscapedPath(), h.mount))
	if !valid {
		invalid(w)
		return
	}
	// Match the raw scope fence and exactly one opaque segment. This
	// profile recognizes the route but never accepts an upload position.
	if token, continuation := strings.CutPrefix(path, "-/imports/"); continuation {
		switch {
		case token == "" || strings.Contains(token, "/"):
			missing(w)
		case r.Method != "POST":
			w.Header().Set("Allow", "POST")
			problem(w, 405, "method-not-allowed")
		case len(r.Header.Values("BDP-Import-Key")) != 0:
			invalid(w)
		default:
			problem(w, 501, "capability-not-supported")
		}
		return
	}
	if !knownAction(path) {
		missing(w)
		return
	}
	op := ""
	if m, ok := strings.CutSuffix(path, "/-/call"); ok {
		row := h.member(m)
		if row == nil {
			if !writableID(m) {
				missing(w)
				return
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			err := h.journal.Apply(r.Context(), true, func(c bdpbead.Cut) ([]bdpbead.Entry, error) {
				if _, ok := c.Heads[m]; ok {
					return nil, nil
				}
				for _, entry := range c.History {
					if entry.ID == m {
						return nil, refusal{410, "resource-erased", ""}
					}
				}
				return nil, refusal{404, "resource-not-found", ""}
			})
			if err != nil {
				status, p := failure(err)
				send(w, status, "application/problem+json", p)
				return
			}
		}
		b := obj(row["body"])
		core := obj(h.member("sys/packages/core")["body"])
		if row["type"] == "Operation" && b["packageAuthority"] == core["packageAuthority"] {
			op = str(b["memberName"])
		}
		if h.binding.surveyID != "" && m == h.binding.surveyID && row["type"] == "Operation" {
			op = "surveyEcho"
		}
		switch op {
		case "surveyEcho", "create", "update", "delete", "list", "show":
		default:
			w.Header().Set("Allow", "")
			problem(w, 405, "method-not-allowed")
			return
		}
	}
	method := "GET"
	if op != "" || path == "-/import" {
		method = "POST"
	}
	safeGet := r.Method == "GET" && (op == "show" || op == "list")
	if safeGet {
		if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			invalid(w)
			return
		}
		method = "GET"
	}
	if r.Method != method {
		if op == "show" || op == "list" {
			method = "GET, POST"
		}
		w.Header().Set("Allow", method)
		problem(w, 405, "method-not-allowed")
		return
	}
	// Method and target refusals take precedence. Even a kernel without
	// Import must reject misuse of the retry key before declining an upload.
	keys := r.Header.Values("BDP-Import-Key")
	if path != "-/import" && len(keys) > 0 {
		invalid(w)
		return
	}
	if h.emptyKernel && path == "-/import" {
		q, err := scalarQuery(r.URL.RawQuery, false)
		if err != nil || !validImportKey(q, keys) {
			invalid(w)
			return
		}
		problem(w, http.StatusNotImplemented, "capability-not-supported")
		return
	}
	var req object
	var data []byte
	if method == "POST" {
		mt, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
		want := "application/json"
		if path == "-/import" {
			want = "application/jsonl"
		}
		if e != nil || mt != want || len(r.Header.Values("Content-Type")) != 1 {
			problem(w, 415, "unsupported-media-type")
			return
		}
		data, e = io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
		if e != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(e, &tooLarge) {
				problem(w, 413, "request-too-large")
			} else {
				problem(w, 400, "malformed-request")
			}
			return
		}
	}
	// Resolve target and method first. Invalid input media and malformed
	// POST envelopes take precedence over metadata and response preferences.
	if op != "" && !safeGet {
		req = unpack(data)
		if !bdpbead.UniqueJSON(data) || !conforms("Request", req) {
			problem(w, 400, "malformed-request")
			return
		}
	}
	if !validMetadata(r.Header) {
		invalid(w)
		return
	}
	q, err := scalarQuery(r.URL.RawQuery, r.Method == "GET" && op != "")
	if err != nil {
		invalid(w)
		return
	}

	if path == "-/import" {
		if !validImportKey(q, keys) {
			invalid(w)
			return
		}
		if _, err := importPolicy(q); err != nil {
			status, p := failure(err)
			send(w, status, "application/problem+json", p)
			return
		}
	}

	h.mu.Lock()
	locked := true
	defer func() {
		if locked {
			h.mu.Unlock()
		}
	}()
	media, status := h.negotiate(r, path, op, q, data)
	if status == 400 {
		invalid(w)
		return
	}
	if status == 406 {
		problem(w, 406, "not-acceptable")
		return
	}
	override := q.Get("bdp-format")
	q.Del("bdp-format")
	if path == "-/changes" && media == eventMedia {
		// Even a bounded follow can wait for future events. Opening the
		// stream does not establish that the observation will complete.
		if len(r.Header.Values("If-None-Match")) != 0 {
			invalid(w)
			return
		}
		h.mu.Unlock()
		locked = false
		h.follow(w, r, q)
		return
	}
	b := batch{binding: h.binding}
	if op != "" {
		if safeGet {
			a := object{}
			for k, vs := range q {
				v := vs[0]
				if !utf8.ValidString(v) {
					invalid(w)
					return
				}
				switch {
				case op == "show" && k == "target":
					id, rev, pin := strings.Cut(v, "@")
					ref := object{"id": id}
					if pin {
						ref["rev"] = rev
					}
					a[k] = ref
				case op == "list" && k == "includeSystem" && (v == "true" || v == "false"):
					a[k] = v == "true"
				case op == "list" && k == "limit" && number(q, "limit", -1) >= 0:
					a[k] = json.Number(strconv.Itoa(number(q, "limit", 0)))
				case op == "list" && k == "bdp-page-size":
				default:
					invalid(w)
					return
				}
			}
			req = object{"arguments": a}
		} else {
			if !allowed(q, "bdp-page-size") {
				invalid(w)
				return
			}

		}
		if op == "surveyEcho" {
			args := obj(req["arguments"])
			if _, ok := args["sampleName"].(string); !ok || len(args) != 1 || len(q) != 0 {
				invalid(w)
				return
			}
		} else if !conforms(op+".arguments", req["arguments"]) {
			invalid(w)
			return
		}
		if err := admitCore(op, obj(req["arguments"])); err != nil {
			status, p := failure(err)
			send(w, status, "application/problem+json", p)
			return
		}
		if !hasOnly(req, "arguments outputFormat provenance") {
			problem(w, 501, "capability-not-supported")
			return
		}
		if v, ok := req["provenance"]; ok {
			p := obj(v)
			if !hasOnly(p, "message metadata") {
				invalid(w)
				return
			}
			if s, yes := p["message"]; yes {
				if _, ok := s.(string); !ok {
					invalid(w)
					return
				}
			}
			if m, yes := p["metadata"]; yes && obj(m) == nil {
				invalid(w)
				return
			}
			b.provenance = p
		}
		b.call = rand.Text()
		b.cause = b.call
	}
	var value any
	history := op != "list" && (path == "-/changes" || path == "-/import" || path != "" && !strings.HasPrefix(path, "-/"))
	err = h.journal.Apply(r.Context(), history, func(c bdpbead.Cut) ([]bdpbead.Entry, error) {
		b.cut = c
		var e error
		switch {
		case op == "surveyEcho":
			value = obj(req["arguments"])["sampleName"]
		case op == "show":
			a := obj(req["arguments"])
			ref := obj(a["target"])
			id := str(ref["id"])
			if _, ok := ref["scope"]; ok {
				return nil, unsupported
			}
			for segment := range strings.SplitSeq(id, "/") {
				if !validSegment(segment) {
					return nil, badInput
				}
			}
			params := url.Values{}
			if rev, ok := ref["rev"]; ok {
				if str(rev) == "" {
					return nil, badInput
				}
				params.Set("revision", str(rev))
			}
			if sel, ok := a["select"]; ok {
				params.Set("select", string(encode(sel)))
			}
			value, e = h.show(w, id, params, c, true)
			w.Header().Del("Link")
		case op == "list":
			value, e = h.list(path, q, obj(req["arguments"]), c)
		case op != "":
			value, e = b.mutate(op, obj(req["arguments"]))
		case path == "-/import":
			value, e = b.restore(q, data)
		default:
			value, e = h.get(w, path, q, c)
		}
		return b.finish(), e
	})
	if err != nil {
		status, p := failure(err)
		// A well-typed edit can still propose an invalid resource after dispatch.
		if op != "" && (op != "show" || status != 404 && status != 410 && status != 403) && (status != 400 || errors.Is(err, invalidState)) && status != 501 {
			if safeGet {
				w.Header().Set("BDP-Call-Id", string(encode(b.call)))
				w.Header().Set("BDP-Cause", string(encode(b.cause)))
				send(w, status, jsonMedia, object{"kind": "fault", "problem": p})
				return
			}
			send(w, status, "application/json", object{"cause": b.cause, "callId": b.call, "outcome": object{"kind": "fault", "problem": p}})
		} else {
			send(w, status, "application/problem+json", p)
		}
		return
	}
	if len(b.changes) > 0 && h.committed != nil {
		close(h.committed)
		h.committed = nil
	}
	// This no-store profile issues no entity tags. Only the wildcard
	// matches, and only after the authorized finite GET has succeeded.
	// Return before assigning any fresh Call correlation headers.
	if r.Method == "GET" {
		if values := r.Header.Values("If-None-Match"); len(values) == 1 && strings.Trim(values[0], " \t") == "*" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if page := obj(value); page != nil && (media == pageMedia || media == mdMedia && (q.Has("bdp-page-size") || strings.HasPrefix(path, "-/pages/"))) {
		h.linkPage(page, media, override)
	}
	if op != "" && media == jsonMedia {
		outcome := object{"kind": "success", "value": value}
		if safeGet {
			w.Header().Set("BDP-Call-Id", string(encode(b.call)))
			w.Header().Set("BDP-Cause", string(encode(b.cause)))
			value = outcome
		} else {
			reply := object{"cause": b.cause, "callId": b.call, "outcome": outcome}
			if b.transaction != "" {
				reply["transaction"] = b.transaction
			}
			value = reply
		}
	}
	if media == mdMedia || media == linesMedia || media == eventMedia {
		h.present(w, path, op, media, value)
		return
	}
	send(w, 200, media, value)
}

// Resolve the action fence before assigning an allowed method.
func knownAction(path string) bool {
	if path == "-" || strings.HasSuffix(path, "/-") {
		return false
	}
	id, action, fence := strings.Cut("/"+path, "/-/")
	if !fence {
		return true
	}
	if id != "" {
		return action == "call" || action == "revisions"
	}
	switch action {
	case "capabilities", "list", "types", "operations", "changes", "export", "import":
		return true
	}
	token, page := strings.CutPrefix(action, "pages/")
	return page && token != "" && !strings.Contains(token, "/")
}

func resolvePath(raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	parts := strings.Split(raw, "/")
	for i, part := range parts {
		if part == "-" {
			break
		}
		decoded, err := url.PathUnescape(part)
		if err != nil || !utf8.ValidString(decoded) || !validSegment(decoded) {
			return "", false
		}
		parts[i] = decoded
	}
	return strings.Join(parts, "/"), true
}

func scalarQuery(raw string, form bool) (url.Values, error) {
	q := url.Values{}
	if raw == "" {
		return q, nil
	}
	decode := url.PathUnescape
	if form {
		decode = url.QueryUnescape
	}
	for pair := range strings.SplitSeq(raw, "&") {
		k, v, _ := strings.Cut(pair, "=")
		key, e := decode(k)
		if e != nil || key == "" || !utf8.ValidString(key) || q.Has(key) {
			return nil, badInput
		}
		value, e := decode(v)
		if e != nil || !utf8.ValidString(value) {
			return nil, badInput
		}
		q.Set(key, value)
	}
	return q, nil
}

// follow uses the journal as the source of truth. Each cut and subscription
// are taken under the writer lock, which is released before any socket I/O.
func (h *live) follow(w http.ResponseWriter, r *http.Request, q url.Values) {
	if ids := r.Header.Values("Last-Event-ID"); len(ids) > 0 {
		epoch, pos, found := strings.Cut(ids[0], ":")
		if len(ids) != 1 || !found || epoch == "" || pos == "" {
			invalid(w)
			return
		}
		q.Set("epoch", epoch)
		q.Set("after", pos)
	}
	if !allowed(q, "after epoch limit") {
		invalid(w)
		return
	}
	after, limit := number(q, "after", 0), number(q, "limit", 0)
	if q.Has("epoch") && !validEpoch.MatchString(q.Get("epoch")) || after < 0 || limit < 0 || q.Has("limit") && limit == 0 || after > 0 && !q.Has("epoch") {
		invalid(w)
		return
	}
	control := http.NewResponseController(w)
	started := false
	sent := 0
	for {
		var pending []bdpbead.Entry
		var epoch string
		h.mu.Lock()
		if h.committed == nil {
			h.committed = make(chan struct{})
		}
		wake := h.committed
		err := h.journal.Apply(r.Context(), true, func(c bdpbead.Cut) ([]bdpbead.Entry, error) {
			epoch = c.Epoch
			if q.Has("epoch") && q.Get("epoch") != epoch {
				return nil, refusal{410, "cursor-expired", ""}
			}
			if after > len(c.History) {
				return nil, badInput
			}
			pending = c.History[after:]
			return nil, nil
		})
		h.mu.Unlock()
		if err != nil {
			if started {
				panic(http.ErrAbortHandler)
			}
			status, p := failure(err)
			send(w, status, "application/problem+json", p)
			return
		}
		if !started {
			// Bind even a tail opened without a checkpoint to its initial log.
			q.Set("epoch", epoch)
			w.Header().Set("Content-Type", eventMedia)
			w.Header().Set("BDP-Change-Epoch", epoch)
			if control.Flush() != nil {
				return
			}
			started = true
		}
		for _, entry := range pending {
			if control.SetWriteDeadline(time.Now().Add(30*time.Second)) != nil {
				return
			}
			after++
			event := unpack(entry.Event)
			if str(event["epoch"]) != epoch || event["ordinal"] != json.Number(strconv.Itoa(after)) || strings.ContainsAny(epoch, "\r\n:") {
				panic(http.ErrAbortHandler)
			}
			var frame bytes.Buffer
			frame.WriteString("id: ")
			frame.WriteString(epoch)
			frame.WriteByte(':')
			frame.WriteString(strconv.Itoa(after))
			frame.WriteString("\ndata: ")
			if err := json.NewEncoder(&frame).Encode(event); err != nil {
				panic(http.ErrAbortHandler)
			}
			frame.WriteByte('\n')
			if _, err := w.Write(frame.Bytes()); err != nil {
				return
			}
			if control.Flush() != nil {
				return
			}
			sent++
			if sent == limit {
				return
			}
		}
		if control.SetWriteDeadline(time.Time{}) != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-wake:
		}
	}
}
