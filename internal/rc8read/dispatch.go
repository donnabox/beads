package rc8read

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/bdpbead"
)

// RunWorkspace runs only on explicit selection of the dedicated profile.
func RunWorkspace(ctx context.Context, args []string, in io.Reader, out io.Writer) (int, error) {
	if len(args) < 3 {
		return 1, usage81
	}
	var format string
	filtered := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--output-format" || strings.HasPrefix(a, "--output-format=") {
			if format != "" {
				return 1, usage81
			}
			if a == "--output-format" {
				i++
				if i >= len(args) {
					return 1, usage81
				}
				format = args[i]
			} else {
				format = strings.TrimPrefix(a, "--output-format=")
			}
			if format != "json" && format != "jsonl" && format != "sse" && format != "markdown" {
				return 1, usage81
			}
		} else if a == "--output-mode" || strings.HasPrefix(a, "--output-mode=") {
			return 1, usage81
		} else {
			filtered = append(filtered, a)
		}
	}
	args = filtered
	if len(args) < 3 {
		return 1, usage81
	}
	if args[0] == "--scope" {
		return runRemote(ctx, args[1], args[2:], in, out, format)
	}
	if format != "" {
		return 1, usage81
	}
	return startWorkspace(ctx, args, out)
}

func runRemote(ctx context.Context, base string, args []string, in io.Reader, out io.Writer, format string) (int, error) {
	mapping, digest := "", ""
	if len(args) >= 3 && args[0] == "--core-map" {
		mapping = args[1]
		args = args[2:]
		if len(args) >= 3 && args[0] == "--core-map-sha256" {
			digest = args[1]
			args = args[2:]
			if len(digest) != 64 {
				return 1, usage81
			}
		}
		if mapping == "" || args[0] != "core" {
			return 1, usage81
		}
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "core-") {
		return 1, usage81
	}
	op := args[0]
	args = args[1:]
	if op == "core" && len(args) > 0 {
		op = "core-" + args[0]
		args = args[1:]
	}
	file := op == "changes" || op == "core-changes" || op == "core-export" || op == "export"
	if format == "sse" && op != "changes" && op != "core-changes" || format != "" && file != (format == "jsonl" || format == "sse") {
		return 1, usage81
	}
	markdown := format == "markdown"
	if markdown {
		switch op {
		case "show", "core-show", "core-list", "types", "operations", "list", "page", "core-types", "core-operations":
		default:
			return 1, usage81
		}
	}
	safe := len(args) > 0 && args[0] == "--get" && (op == "core-list" || op == "core-show")
	if safe {
		args = args[1:]
	}
	if op == "core-list" && !safe {
		rest, sel, err := parseSelection(args)
		if err != nil {
			return 1, err
		}
		args = rest
		if sel != nil {
			args = append(args, "--select", string(encode(sel)))
		}
	}
	if (op == "core-show" && !safe) || op == "show" {
		rest, sel, err := parseSelection(args)
		if err != nil {
			return 1, err
		}
		args = rest
		if len(args) == 2 && args[0] == "--target" {
			args = args[1:]
		}
		return selectedShow(ctx, base, args, out, mapping, digest, sel, op == "core-show" && sel != nil, markdown)
	}
	switch op {
	case "scope", "types", "operations", "list", "page":
		if markdown {
			path, _, err := target(base, append([]string{op}, args...))
			if err != nil {
				return 1, err
			}
			return dispatchWorkspace(ctx, base, out, wireCommand{op: op, method: "GET", media: mdMedia, path: path})
		}
		return runWire(ctx, wire811, append([]string{"--scope", base, op}, args...), out)
	}
	if markdown {
		format = ""
	}
	cmd, e := planWorkspace(base, op, format, args, safe, in)
	if e != nil {
		return 1, e
	}
	if markdown {
		cmd.media = mdMedia
		if cmd.method == "POST" {
			request := unpack(cmd.payload)
			delete(request, "outputFormat")
			cmd.payload = encode(request)
		}
	}
	cmd.mapping, cmd.digest = mapping, digest
	return dispatchWorkspace(ctx, base, out, cmd)
}

func dispatchWorkspace(ctx context.Context, base string, out io.Writer, cmd wireCommand) (int, error) {
	op, args, mapping, digest := cmd.op, cmd.args, cmd.mapping, cmd.digest
	path, media, call, payload, safe := cmd.path, cmd.media, cmd.call, cmd.payload, cmd.safe
	raw, exit, err := readWire(ctx, wire811, base, []string{"scope"})
	if exit != 0 {
		if err == nil {
			_, err = fmt.Fprintln(out, string(raw))
		}
		return exit, err
	}
	var caps readCapabilities
	if json.Unmarshal(raw, &caps) != nil {
		return 5, invalidReply
	}
	offer := strings.TrimPrefix(op, "core-")
	if call != "" {
		offer = "call"
	}
	if offer == "page" {
		if obj(unpack(raw)["pages"]) == nil {
			return 3, errors.New("pages unavailable")
		}
	} else if caps.Intrinsics[offer] == nil {
		return 3, errors.New("intrinsic unavailable")
	}
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if (media == pageMedia || strings.Contains(path, "bdp-page-size=")) && obj(unpack(raw)["pages"]) == nil {
		return 3, errors.New("pages unavailable")
	}
	if call != "" || strings.HasPrefix(op, "core-") {
		bindings, err := loadBindings(mapping, base, digest)
		if err != nil {
			return 5, err
		}
		name := strings.TrimPrefix(op, "core-")
		if name == "invoke" {
			call = ""
			for _, key := range []string{"show", "list", "create", "update", "delete"} {
				want := member("sys/packages/core/" + key)
				if bindings != nil {
					want = bindings.operations[key]
				}
				if want != nil && rowID(want) == args[0] {
					call = key
					break
				}
			}
			if call == "" {
				return 3, errors.New("unverified or specialized Call target")
			}
			a := obj(unpack(payload)["arguments"])
			if (call == "update" || call == "delete") && obj(a["target"])["rev"] != nil {
				return 1, usage81
			}
			if !conforms(call+".arguments", a) {
				return 1, usage81
			}
			name = call
		}
		p, code, e := resolveCore(ctx, c, base, name, bindings)

		if code != 0 {
			return code, e
		}
		if call == "list" && obj(unpack(payload)["arguments"])["select"] != nil {
			want := member("sys/packages/core/list")
			if bindings != nil {
				want = bindings.operations["list"]
			}
			if obj(obj(want["body"])["limits"])["selector"] == false {
				return 3, errors.New("selection unavailable")
			}
		}
		if safe {
			want := member("sys/packages/core/" + call)
			if bindings != nil {
				want = bindings.operations[call]
			}
			b := obj(want["body"])
			if b["safe"] != true {
				return 3, errors.New("GET unavailable")
			}
			params, ok := obj(b["signature"])["parameters"].([]any)
			if !ok {
				return 5, invalidReply
			}
			for _, param := range params {
				if obj(obj(param)["metadata"])["sensitive"] == true {
					return 3, errors.New("GET unavailable")
				}
			}
		}
		if call != "" {
			path = p + path
		}
	}
	if cmd.follow != nil {
		if string(caps.Intrinsics["changes"]["sse"]) != "true" {
			return 3, errors.New("SSE follow unavailable")
		}
		// Follow can idle indefinitely. Retain a deadline for response headers.
		c.Timeout = 0
		c.Transport = &http.Transport{DisableKeepAlives: true, ResponseHeaderTimeout: 20 * time.Second}
		defer c.CloseIdleConnections()
	}
	cmd.path, cmd.call = path, call
	return exchangeWorkspace(ctx, c, base, out, cmd, raw, caps, offer)
}

func exchangeWorkspace(ctx context.Context, c *http.Client, base string, out io.Writer, cmd wireCommand, raw []byte, caps readCapabilities, offer string) (int, error) {
	args, path, media, method, content, call, payload, safe := cmd.args, cmd.path, cmd.media, cmd.method, cmd.content, cmd.call, cmd.payload, cmd.safe
	req, e := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(payload))
	if e != nil {
		return 1, e
	}
	req.Header.Set("BDP-Version", wire811)
	req.Header.Set("Accept", media)
	if cmd.follow != nil && cmd.follow.resume != "" {
		req.Header.Set("Last-Event-ID", cmd.follow.resume)
	}
	if method == "POST" {
		req.Header.Set("Content-Type", content)
	}
	unknown := func(err error) error {
		if method == "POST" || safe {
			return fmt.Errorf("unknown outcome after dispatch: %w", err)
		}
		return err
	}
	// #nosec G704 -- scope checked by read, operation path escaped, redirects and proxies disabled.
	res, e := c.Do(req)
	if e != nil {
		return 5, unknown(e)
	}
	defer func() { _ = res.Body.Close() }()
	mt, params, e := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if e != nil || len(res.Header.Values("Content-Type")) != 1 || len(res.Header.Values("BDP-Version")) != 1 || res.Header.Get("BDP-Version") != wire811 {
		return 5, unknown(invalidReply)
	}
	if cmd.follow != nil && res.StatusCode == http.StatusOK {
		if mt != eventMedia || params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8") {
			return 5, invalidReply
		}
		if err := cmd.follow.consume(base, res, out, caps.Scope.RevisionModel == "versioned"); err != nil {
			return 5, err
		}
		return 0, nil
	}
	body, e := io.ReadAll(io.LimitReader(res.Body, (16<<20)+1))
	if e != nil || len(body) > 16<<20 {
		return 5, unknown(invalidReply)
	}
	// A whole GET Call returns the Outcome directly, including on fault.
	// Use the same validation as POST without changing what the caller receives.
	settlement := func(value object) object {
		if !safe {
			return value
		}
		header := func(name string) string {
			raw := res.Header.Get(name)
			if len(res.Header.Values(name)) != 1 {
				return ""
			}
			for i := 0; i < len(raw); i++ {
				if raw[i] > 127 {
					return ""
				}
			}
			var v string
			if json.Unmarshal([]byte(raw), &v) != nil {
				return ""
			}
			return v
		}
		return object{"outcome": value, "callId": header("BDP-Call-Id"), "cause": header("BDP-Cause")}
	}
	code := statusExit(res.StatusCode)
	versioned := caps.Scope.RevisionModel == "versioned"
	if code != 0 {
		if res.StatusCode < 400 {
			return 5, unknown(invalidReply)
		}
		fault := unpack(body)
		if mt == "application/json" {
			fault = settlement(fault)
			o := obj(fault["outcome"])
			if call == "" || !conforms("Reply", fault) || str(fault["cause"]) == "" || str(fault["callId"]) == "" || o["kind"] != "fault" {
				return 5, unknown(invalidReply)
			}
			fault = obj(o["problem"])
		}
		if !conforms("Problem", fault) || str(fault["code"]) == "" || fault["status"] != json.Number(strconv.Itoa(res.StatusCode)) || mt != "application/problem+json" && mt != "application/json" || !bdpbead.UniqueJSON(body) {
			return 5, unknown(invalidReply)
		}
	} else if media == mdMedia && mt == jsonMedia && call != "" {
		r := settlement(unpack(body))
		if !bdpbead.UniqueJSON(body) || !json.Valid(body) || params["bdp"] != "" || !conforms("Reply", r) || str(r["callId"]) == "" || str(r["cause"]) == "" || obj(r["outcome"])["kind"] != "canceled" {
			return 5, unknown(invalidReply)
		}
	} else if media == mdMedia {
		if mt != mdMedia || params["bdp"] != "" || params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8") || !validMarkdown(base, cmd, req, body, raw, versioned) {
			return 5, unknown(invalidReply)
		}
		return printMarkdown(out, body)
	} else if media == pageMedia && mt == jsonMedia && params["bdp"] == "page" {
		page := unpack(body)
		items, array := page["items"].([]any)
		next, has := page["next"]
		if !array || has && !pagePath(base, str(next)) || !bdpbead.UniqueJSON(body) || !validCallList(base, req, payload, raw, items, has, true) {
			return 5, unknown(invalidReply)
		}
	} else if mt != media && !(media == pageMedia && mt == jsonMedia && params["bdp"] == "") {
		return 5, unknown(invalidReply)
	} else if mt == jsonMedia {
		if !json.Valid(body) || !bdpbead.UniqueJSON(body) {
			return 5, unknown(invalidReply)
		}
		if offer == "revisions" {
			body, e = revisionWalk(ctx, c, base, req.URL, args[0], res.Header, body)
			if e != nil {
				return 5, unknown(e)
			}
		}
		if method == "POST" && call == "" && !conforms("ImportReport", unpack(body)) {
			return 5, unknown(invalidReply)
		}
		if call != "" {
			r := settlement(unpack(body))
			o := obj(r["outcome"])
			if !conforms("Reply", r) || str(r["callId"]) == "" || str(r["cause"]) == "" {
				return 5, unknown(invalidReply)
			}
			if o["kind"] == "canceled" {
				_, err := out.Write(body)
				if err != nil {
					return 5, err
				}
				return 0, nil
			}
			if media == pageMedia || !conforms(call+".success", o["value"]) {
				return 5, unknown(invalidReply)
			}
			v := obj(o["value"])
			switch call {
			case "show":
				a := obj(unpack(payload)["arguments"])
				ref := obj(a["target"])
				id, pin := str(ref["id"]), str(ref["rev"])
				if safe {
					id, pin, _ = strings.Cut(args[0], "@")
				}
				if !selectedAt(base, id, pin, v, obj(a["select"]), versioned) {
					return 5, unknown(invalidReply)
				}
			case "create", "update":
				a := obj(unpack(payload)["arguments"])
				expected := str(obj(a["target"])["id"])
				if requested := obj(a["requestedId"]); requested["kind"] == "exact" {
					expected = str(requested["value"])
				}
				if expected != "" && rowID(v) != expected || !wholeAt(base, rowID(v), "", v, false, versioned) {
					return 5, unknown(invalidReply)
				}
			case "delete":
				a := obj(unpack(payload)["arguments"])
				dry := a["dryRun"] == true
				if v["dryRun"] != dry {
					return 5, unknown(invalidReply)
				}
				seen := map[string]bool{}
				affected, _ := v["affected"].([]any)
				if len(affected) == 0 || v["cascadeRequired"] != (len(affected) > 1) {
					return 5, unknown(invalidReply)
				}
				for i, ref := range affected {
					id := obj(ref)
					_, pinned := id["rev"]
					if str(id["id"]) == "" || id["scope"] != nil && id["scope"] != base || pinned != (!dry && versioned) || pinned && str(id["rev"]) == "" {
						return 5, unknown(invalidReply)
					}
					key := str(id["id"])
					if seen[key] || i == 0 && key != obj(a["target"])["id"] {
						return 5, unknown(invalidReply)
					}
					seen[key] = true
				}
			case "list":
				rows, ok := o["value"].([]any)
				if !ok || !validCallList(base, req, payload, raw, rows, false, false) {
					return 5, unknown(invalidReply)
				}
			}
			if o["kind"] != "success" {
				return 5, unknown(invalidReply)
			}
		}
	} else if offer == "changes" {
		var epoch string
		var after uint64
		if len(args) > 0 {
			epoch = args[1]
			after, _ = strconv.ParseUint(args[3], 10, 64)
		}
		if !checkChanges(base, res, body, epoch, after, versioned) {
			return 5, unknown(invalidReply)
		}
	} else if !checkBackup(base, res, body, caps.Intrinsics["changes"] != nil, versioned) {
		return 5, unknown(invalidReply)
	}
	_, err := out.Write(body)
	if err != nil {
		return 5, err
	}
	return code, nil
}

func validCallList(base string, req *http.Request, payload, raw []byte, rows []any, more, page bool) bool {
	a := obj(unpack(payload)["arguments"])
	q := req.URL.Query()
	limit := q.Get("limit")
	if n, ok := a["limit"].(json.Number); ok {
		limit = string(n)
	}
	n := uint64(len(rows))
	if limit != "" {
		k, e := strconv.ParseUint(limit, 10, 64)
		if e != nil || k > 0 && (n > k || n == k && more) {
			return false
		}
	}
	if page {
		maxSize := obj(unpack(raw)["pages"])["maxPageSize"]
		k, e := keyFor(maxSize, true)
		size, err := strconv.ParseUint(q.Get("bdp-page-size"), 10, 64)
		if err != nil || e != nil || k.num == nil || !k.num.IsInt() || k.num.Sign() <= 0 || k.num.Num().IsUint64() && n > k.num.Num().Uint64() || n > size || more && n == 0 {
			return false
		}
	}
	versioned := obj(unpack(raw)["scope"])["revisionModel"] == "versioned"
	for _, x := range rows {
		m := obj(x)
		id := obj(m["id"])
		if rowID(m) == "" || str(m["type"]) == "" || id["scope"] != nil && id["scope"] != base || a["select"] == nil && !wholeAt(base, rowID(m), "", m, false, versioned) {
			return false
		}
	}
	return true
}
