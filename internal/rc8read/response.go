package rc8read

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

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

// Buffer every window before emitting any output. Only follow an opaque
// continuation of this exact intrinsic, never an alternate authority.
func revisionWalk(ctx context.Context, c *http.Client, base string, first *url.URL, id string, h http.Header, body []byte) ([]byte, error) {
	var all []json.RawMessage
	seen := map[string]bool{}
	windows := map[string]bool{}
	total := 0
	for {
		total += len(body)
		var rows []json.RawMessage
		if total > 16<<20 || !bdpbead.UniqueJSON(body) || json.Unmarshal(body, &rows) != nil || len(rows) == 0 {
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
		if len(h.Values("Link")) == 0 {
			return encode(all), nil
		}
		raw, ok := strings.CutSuffix(h.Get("Link"), `>; rel="next"`)
		if !ok || len(h.Values("Link")) != 1 || !strings.HasPrefix(raw, "<") {
			return nil, invalidReply
		}
		u, e := first.Parse(raw[1:])
		if e != nil || u.User != nil || u.Scheme != first.Scheme || u.Host != first.Host || u.EscapedPath() != first.EscapedPath() || u.Fragment != "" {
			return nil, invalidReply
		}
		q, e := url.ParseQuery(u.RawQuery)
		if e != nil || len(q) != 1 || len(q["after"]) != 1 || q.Get("after") == "" || windows[u.RawQuery] {
			return nil, invalidReply
		}
		windows[u.RawQuery] = true
		req, e := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if e != nil {
			return nil, e
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("BDP-Version", wire811)
		// #nosec G704 -- exact same loopback authority and resource, redirects disabled.
		res, e := c.Do(req)
		if e != nil {
			return nil, e
		}
		body, e = io.ReadAll(io.LimitReader(res.Body, (16<<20)+1))
		_ = res.Body.Close()
		h = res.Header
		mt, _, err := mime.ParseMediaType(h.Get("Content-Type"))
		if e != nil || err != nil || mt != "application/json" || res.StatusCode != 200 || len(h.Values("Content-Type")) != 1 || len(h.Values("BDP-Version")) != 1 || h.Get("BDP-Version") != wire811 {
			return nil, invalidReply
		}
	}
}

func showMany(ctx context.Context, base string, args []string, out io.Writer, mapping, digest string) (int, error) {
	return selectedShow(ctx, base, args, out, mapping, digest, nil, false, false)
}

func selectedShow(ctx context.Context, base string, args []string, out io.Writer, mapping, digest string, sel object, installed, markdown bool) (int, error) {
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
		if sel != nil && !installed {
			sep := "?"
			if pin {
				sep = "&"
			}
			p += sep + "select=" + intrinsicScalar(string(encode(sel)))
		}
		paths[i] = p
	}
	raw, exit, e := readWire(ctx, wire811, base, []string{"scope"})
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
	var caps readCapabilities
	if json.Unmarshal(raw, &caps) != nil {
		return 5, invalidReply
	}
	if installed && caps.Intrinsics["call"] == nil {
		return 3, errors.New("Call unavailable")
	}
	if expand, _ := sel["expand"].([]any); !installed && len(expand) > 0 && string(caps.Intrinsics["show"]["expand"]) != "true" {
		return 3, errors.New("expansion unavailable")
	}
	var callPath string
	if mapping != "" || installed {
		binding, err := loadBindings(mapping, base, digest)
		if err != nil {
			return 5, err
		}
		var code int
		callPath, code, e = resolveCore(ctx, c, base, "show", binding)
		if code != 0 {
			return code, e
		}
	}
	results := []json.RawMessage{}
	for i, p := range paths {
		var body json.RawMessage
		var code int
		var err error
		id, rev, pin := strings.Cut(args[i], "@")
		if installed || markdown {
			ref := object{"id": id}
			if pin {
				ref["rev"] = rev
			}
			payload := encode(object{"arguments": object{"target": ref, "select": sel}})
			cmd := wireCommand{op: "core-show", method: "POST", call: "show", media: jsonMedia, content: jsonMedia, path: callPath, payload: payload}
			if markdown {
				cmd.media = mdMedia
				if !installed {
					cmd.method = "GET"
					cmd.call = ""
					cmd.op = "show"
					cmd.path = p
					cmd.payload = nil
					cmd.args = []string{args[i]}
				}
			}
			var buf bytes.Buffer
			code, err = exchangeWorkspace(ctx, c, base, &buf, cmd, raw, caps, "call")
			body = buf.Bytes()
		} else {
			body, code, err = getWire(ctx, wire811, c, base+p, false)
		}
		if err != nil {
			return 5, err
		}
		if code != 0 {
			if code != 4 || str(unpack(body)["code"]) != "resource-not-found" && str(unpack(body)["code"]) != "resource-erased" {
				_, err = out.Write(body)
				return code, err
			}
			exit = 4
		} else if !installed && !markdown {
			if !selectedAt(base, id, rev, unpack(body), sel, versioned) {
				return 5, invalidReply
			}
		}
		results = append(results, body)
	}
	if markdown {
		var docs bytes.Buffer
		for i, item := range results {
			if i > 0 {
				docs.WriteByte('\n')
			}
			docs.Write(item)
		}
		if _, err := printMarkdown(out, docs.Bytes()); err != nil {
			return 5, err
		}
		return exit, nil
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

func selectedAt(base, id, pin string, row, sel object, versioned bool) bool {
	include, provided := sel["include"].([]any)
	omit, _ := sel["omit"].([]any)
	if !provided && len(omit) == 0 {
		return wholeAt(base, id, pin, row, false, versioned)
	}
	ref := obj(row["id"])
	if id == "" || rowID(row) != id || str(row["type"]) == "" || ref["scope"] != nil && ref["scope"] != base {
		return false
	}
	rev, has := ref["rev"]
	if has && (!versioned || str(rev) == "") || pin != "" && rev != pin {
		return false
	}
	if versioned && !has {
		if row["type"] != "Operation" && row["type"] != "BeadType" && row["type"] != "RelationshipType" {
			return false
		}
		// A projection can hide the evidence of intrinsic storage. Only
		// tolerate uncertainty when the selector actually removed that field.
		fields, err := selector(sel)
		class, present := row["storageClass"]
		visible := (fields.include == nil || fields.include[""] || fields.include["/storageClass"]) && !fields.omit[""] && !fields.omit["/storageClass"]
		if err != nil || (present || visible) && class != "intrinsic" || row["createdAt"] != nil || row["provenance"] != nil {
			return false
		}
	}
	if provided && len(include) == 0 && !hasOnly(row, "id type") {
		return false
	}
	_, current := row["current"]
	_, tx := row["transaction"]
	return !current && !tx
}

// This client accepts the JSON subset of YAML emitted by the workspace
// renderer. Validate the envelope without reserializing the delivered bytes.
func validMarkdown(base string, cmd wireCommand, req *http.Request, body, raw []byte, versioned bool) bool {
	data, start := bytes.CutPrefix(body, []byte("---\n"))
	front, prose, end := bytes.Cut(data, []byte("\n---\n"))
	if !start || !end || !utf8.Valid(body) || !json.Valid(front) || !bdpbead.UniqueJSON(front) {
		return false
	}
	op := strings.TrimPrefix(cmd.op, "core-")
	if op == "show" {
		row := markdownResource(unpack(front), prose)
		var id, pin string
		var sel object
		if cmd.method == "POST" {
			args := obj(unpack(cmd.payload)["arguments"])
			target := obj(args["target"])
			id, pin, sel = str(target["id"]), str(target["rev"]), obj(args["select"])
		} else {
			id, pin, _ = strings.Cut(cmd.args[0], "@")
			if req.URL.Query().Has("select") {
				// Direct selectors use strict percent decoding rather than form rules.
				q, err := scalarQuery(req.URL.RawQuery, false)
				if err != nil {
					return false
				}
				sel = unpack([]byte(q.Get("select")))
			}
		}
		return selectedAt(base, id, pin, row, sel, versioned)
	}
	var doc any
	decoder := json.NewDecoder(bytes.NewReader(front))
	decoder.UseNumber()
	if decoder.Decode(&doc) != nil {
		return false
	}
	page := obj(doc)
	rows, ok := doc.([]any)
	more := false
	q := req.URL.Query()
	wantPage := cmd.op == "list" || op == "page" || q.Has("bdp-page-size")
	if (page != nil) != wantPage {
		return false
	}
	if page != nil {
		rows, ok = page["items"].([]any)
		if next, has := page["next"]; has {
			more = true
			if !pagePath(base, str(next)) || len(rows) == 0 {
				return false
			}
		}
		k, e := keyFor(obj(unpack(raw)["pages"])["maxPageSize"], true)
		if e != nil || k.num == nil || !k.num.IsInt() || k.num.Sign() <= 0 || k.num.Num().IsUint64() && uint64(len(rows)) > k.num.Num().Uint64() {
			return false
		}
	}
	if !ok || !validCallList(base, req, cmd.payload, raw, rows, more, q.Has("bdp-page-size")) {
		return false
	}
	seen := map[string]bool{}
	for _, item := range rows {
		id := rowID(obj(item))
		if seen[id] || cmd.op == "list" && q.Get("includeSystem") != "true" && strings.HasPrefix(id, "sys/") {
			return false
		}
		seen[id] = true
	}
	return true
}

func markdownResource(front object, prose []byte) object {
	env := obj(front["$bdp"])
	if env == nil || str(front["type"]) == "" {
		return nil
	}
	if _, duplicate := env["type"]; duplicate {
		return nil
	}
	env["type"] = front["type"]
	delete(front, "type")
	delete(front, "$bdp")
	if escaped, ok := env["fields"]; ok {
		if len(obj(escaped)) == 0 || !hasOnly(obj(escaped), "type $bdp") {
			return nil
		}
		for key, v := range obj(escaped) {
			front[key] = v
		}
		delete(env, "fields")
	}
	if name, ok := env["bodyProperty"]; ok {
		key := str(name)
		// Model NameSegment is already decoded. A literal %40 stays literal.
		if _, dup := front[key]; dup || key == "" || key == "." || key == ".." || key == "-" || strings.ContainsAny(key, "/@") || env["retired"] == true {
			return nil
		}
		front[key] = string(prose)
		delete(env, "bodyProperty")
	}
	literal, has := env["body"]
	if omitted, ok := env["bodyOmitted"]; ok {
		if omitted != true || has || len(front) != 0 {
			return nil
		}
		delete(env, "bodyOmitted")
	} else if has {
		if len(front) != 0 || obj(literal) != nil || env["retired"] == true && len(prose) > 0 {
			return nil
		}
	} else {
		env["body"] = front
	}
	return env
}

func terminalMarkdown(body []byte) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return '\uFFFD'
		}
		return r
	}, string(body))
}

func printMarkdown(out io.Writer, body []byte) (int, error) {
	if f, ok := out.(*os.File); ok {
		if info, e := f.Stat(); e == nil && info.Mode()&os.ModeCharDevice != 0 {
			body = []byte(terminalMarkdown(body))
		}
	}
	if _, e := out.Write(body); e != nil {
		return 5, e
	}
	return 0, nil
}
