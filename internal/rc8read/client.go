package rc8read

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/bdpbead"
	"github.com/steveyegge/beads/internal/httpapi"
)

var invalidReply = errors.New("invalid RC8 response")

func pagePath(base, raw string) bool {
	path, query, has := strings.Cut(raw, "?")
	if has && query != "bdp-format=page" && query != "bdp-format=markdown" {
		return false
	}
	token, ok := strings.CutPrefix(path, base+"-/pages/")
	if !ok || strings.ContainsAny(token, "# ") {
		return false
	}
	decoded, err := url.PathUnescape(token)
	return err == nil && decoded != "" && decoded != "." && decoded != ".." && !strings.ContainsAny(decoded, "/\\\\") && strings.IndexFunc(decoded, func(r rune) bool { return r < 32 || r == 127 }) < 0
}

func target(base string, args []string) (string, bool, error) {
	bad := errors.New("expected scope, types, operations, show ID, list [--include-system] [--limit N] [--page-size N], or page URL")
	if len(args) == 0 {
		return "", false, bad
	}
	switch args[0] {
	case "types", "operations":
		if len(args) == 1 {
			return "-/" + args[0], false, nil
		}
	case "scope":
		if len(args) == 1 {
			return "-/capabilities", false, nil
		}
	case "show":
		if len(args) != 2 {
			return "", false, bad
		}
		parts := strings.Split(args[1], "/")
		for i, p := range parts {
			if !validSegment(p) {
				return "", false, bad
			}
			parts[i] = url.PathEscape(p)

		}
		return strings.Join(parts, "/"), false, nil
	case "page":
		if len(args) == 2 && pagePath(base, args[1]) {
			return strings.TrimPrefix(args[1], base), true, nil
		}
	case "list":
		fs := flag.NewFlagSet("list", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		q := url.Values{}
		fs.BoolFunc("include-system", "", func(v string) error {
			if v != "true" || q.Has("includeSystem") {
				return bad
			}
			q.Set("includeSystem", "true")
			return nil
		})
		for name, key := range map[string]string{"limit": "limit", "page-size": "bdp-page-size"} {
			fs.Func(name, "", func(raw string) error {
				n, e := strconv.ParseUint(raw, 10, 32)
				if e != nil || q.Has(key) || (key == "bdp-page-size" && n == 0) {
					return bad
				}
				q.Set(key, raw)
				return nil
			})
		}
		if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
			return "", false, bad
		}
		path := "-/list"
		if len(q) > 0 {
			path += "?" + q.Encode()
		}
		return path, q.Has("bdp-page-size"), nil
	}
	return "", false, bad
}

func getWire(ctx context.Context, wire string, c *http.Client, address string, page bool) (json.RawMessage, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, 5, err
	}
	req.Header.Set("BDP-Version", wire)
	req.Header.Set("Accept", "application/json")
	if page {
		req.Header.Set("Accept", pageMedia)
	}
	if _, err := httpapi.ValidateBindAddr(req.URL.Host, false); err != nil {
		return nil, 1, err
	}
	// #nosec G704 -- literal loopback IP and port checked above. No proxy or redirects.
	res, err := c.Do(req)
	if err != nil {
		return nil, 5, err
	}
	defer func() { _ = res.Body.Close() }()
	const maxSize = 8 << 20
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxSize+1))
	if err != nil || len(raw) > maxSize || !json.Valid(raw) || wire == wire813 && !bdpbead.UniqueJSON(raw) || len(res.Header.Values("Content-Type")) != 1 {
		return nil, 5, invalidReply
	}
	mt, params, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil {
		return nil, 5, invalidReply
	}
	if res.StatusCode >= 400 && mt == "application/problem+json" {
		var p struct {
			Status int
			Code   string
		}
		if json.Unmarshal(raw, &p) != nil || p.Status != res.StatusCode || p.Code == "" {
			return nil, 5, invalidReply
		}
		if wire == Version {
			return raw, 4, nil
		}
		return raw, statusExit(res.StatusCode), nil
	}
	versions := res.Header.Values("BDP-Version")
	if res.StatusCode != 200 || len(versions) != 1 || versions[0] != wire || mt != "application/json" || page != (params["bdp"] == "page") {
		return nil, 5, invalidReply
	}
	return raw, 0, nil
}

type item struct {
	ID struct {
		ID    string
		Scope json.RawMessage
	}
	Type string
	// Current whole rows require a body. Both missing and JSON null decode to nil.
	Body *json.RawMessage
}

func (i item) valid() bool { return i.ID.ID != "" && i.Type != "" && i.Body != nil }

// Current intrinsic reads do not require history access. A versioned scope
// must retain identity and provenance even when it offers no history listing.
type readCapabilities struct {
	Scope struct {
		RevisionModel string `json:"revisionModel"`
		IDModel       string `json:"idModel"`
		Provenance    *bool  `json:"provenance"`
	}
	Intrinsics map[string]map[string]json.RawMessage
}

func (c readCapabilities) supports(command string) bool {
	s := c.Scope
	if s.Provenance == nil || c.Intrinsics["show"] == nil || c.Intrinsics["list"] == nil {
		return false
	}
	if (command == "types" || command == "operations") && c.Intrinsics[command] == nil {
		return false
	}
	switch s.RevisionModel {
	case "unversioned":
		return s.IDModel == "reusable" || s.IDModel == "permanent"
	case "versioned":
		return s.IDModel == "permanent" && *s.Provenance
	default:
		return false
	}
}

func read(ctx context.Context, base string, args []string) (json.RawMessage, int, error) {
	return readWire(ctx, Version, base, args)
}
func readWire(ctx context.Context, wire string, base string, args []string) (json.RawMessage, int, error) {
	return readDocument(ctx, wire, base, args, false)
}

func readDocument(ctx context.Context, wire string, base string, args []string, renderScope bool) (json.RawMessage, int, error) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" || u.User != nil || (u.Path != "/" && u.Path != "/v-bdp/") || base != "http://"+u.Host+u.Path {
		return nil, 1, errors.New("expected an explicit HTTP loopback scope ending in /")
	}
	if _, err = httpapi.ValidateBindAddr(u.Host, false); err != nil {
		return nil, 1, err
	}
	path, page, err := target(base, args)
	if err != nil {
		return nil, 1, err
	}
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	root, exit, err := getWire(ctx, wire, c, base, false)
	if exit != 0 {
		return root, exit, err
	}
	var discovery struct{ Version string }
	if json.Unmarshal(root, &discovery) != nil || discovery.Version != wire {
		return nil, 5, invalidReply
	}
	caps, exit, err := getWire(ctx, wire, c, base+"-/capabilities", false)
	if exit != 0 {
		return caps, exit, err
	}
	var ceiling uint64
	if wire == wire813 {
		capability := unpack(caps)
		if !conforms("Capabilities", capability) {
			return nil, 5, invalidReply
		}
		if pages := obj(capability["pages"]); pages != nil {
			k, e := keyFor(pages["maxPageSize"], true)
			if e != nil || k.num == nil || !k.num.IsInt() || k.num.Sign() <= 0 {
				return nil, 5, invalidReply
			}
			if k.num.Num().IsUint64() {
				ceiling = k.num.Num().Uint64()
			}
		}
	}
	var doc readCapabilities
	if json.Unmarshal(caps, &doc) != nil || !doc.supports(args[0]) {
		return nil, 5, invalidReply
	}
	if args[0] == "scope" {
		if renderScope {
			data, e := json.Marshal(map[string]json.RawMessage{"service": root, "capabilities": caps})
			if e != nil {
				return nil, 5, e
			}
			return data, 0, nil
		}
		return caps, 0, nil
	}
	raw, exit, err := getWire(ctx, wire, c, base+path, page)
	if exit != 0 {
		return raw, exit, err
	}
	var items []json.RawMessage
	more := false
	switch {
	case page:
		var p struct {
			Items []json.RawMessage
			Next  json.RawMessage
		}
		if json.Unmarshal(raw, &p) != nil {
			return nil, 5, invalidReply
		}
		var next string
		if p.Next != nil && (wire == wire813 && len(p.Items) == 0 || json.Unmarshal(p.Next, &next) != nil || !pagePath(base, next)) {
			return nil, 5, invalidReply
		}
		more = p.Next != nil
		items = p.Items
	case args[0] == "show":
		if len(args) != 2 {
			return nil, 5, invalidReply
		}
		items = []json.RawMessage{raw}
	default:
		if json.Unmarshal(raw, &items) != nil {
			return nil, 5, invalidReply
		}
	}
	hideSystem := false
	if wire == wire813 {
		n := uint64(len(items))
		if page && ceiling != 0 && n > ceiling {
			return nil, 5, invalidReply
		}
		// Only the initial request carries the logical limit. Do not decode
		// a continuation token or infer a remaining count from a short page.
		if args[0] == "list" {
			_, query, _ := strings.Cut(path, "?")
			q, e := url.ParseQuery(query)
			if e != nil {
				return nil, 5, invalidReply
			}
			hideSystem = q.Get("includeSystem") != "true"
			// target has already validated both decimal inputs.
			limit, _ := strconv.ParseUint(q.Get("limit"), 10, 32)
			size, _ := strconv.ParseUint(q.Get("bdp-page-size"), 10, 32)
			if size != 0 && n > size || limit != 0 && (n > limit || more && n == limit) {
				return nil, 5, invalidReply
			}
		}
	}
	if items == nil {
		return nil, 5, invalidReply
	}
	// Validate every row before returning the original bytes. An opaque
	// continuation does not reveal the initial system inclusion setting.
	seen := make(map[string]bool, len(items))
	for _, encoded := range items {
		if wire != wire813 {
			var i item
			if json.Unmarshal(encoded, &i) != nil || !i.valid() || args[0] == "show" && i.ID.ID != args[1] {
				return nil, 5, invalidReply
			}
			continue
		}
		row := unpack(encoded)
		id := rowID(row)
		if seen[id] || args[0] == "show" && id != args[1] || hideSystem && strings.HasPrefix(id, "sys/") ||
			!wholeAt(base, id, "", row, false, doc.Scope.RevisionModel == "versioned") {
			return nil, 5, invalidReply
		}
		seen[id] = true
	}
	return raw, 0, nil
}

func Run(ctx context.Context, args []string, out io.Writer) (int, error) {
	return runWire(ctx, Version, args, out)
}
func runWire(ctx context.Context, wire string, args []string, out io.Writer) (int, error) {
	if wire == Version && len(args) > 0 && args[0] == "serve" {
		if err := serve(ctx, args[1:], out); err != nil {
			return 1, err
		}
		return 0, nil
	}
	if len(args) < 3 || args[0] != "--scope" {
		return 1, errors.New("expected --scope URL COMMAND or serve")
	}
	raw, exit, err := readDocument(ctx, wire, args[1], args[2:], wire == wire813)
	if err == nil {
		if _, e := fmt.Fprintln(out, string(raw)); e != nil {
			return 5, e
		}
	}
	return exit, err
}

func statusExit(s int) int {
	switch {
	case s == 501:
		return 3
	case s >= 500:
		return 5
	case s >= 400:
		return 4
	case s == 200:
		return 0
	}
	return 5
}

// CurrentVersion is the exact contract embedded for ordinary discovery.
const CurrentVersion = wire813

// CheckService validates the selected contract before reading capabilities.
func CheckService(raw []byte) (string, error) {
	if !bdpbead.UniqueJSON(raw) {
		return "", invalidReply
	}
	doc := unpack(raw)
	if str(doc["version"]) != wire813 || !conforms("ServiceDescriptor", doc) {
		return "", invalidReply
	}
	if entries, ok := doc["supportedVersions"].([]any); ok {
		seen := map[string]bool{}
		for _, entry := range entries {
			version := str(obj(entry)["version"])
			if seen[version] {
				return "", invalidReply
			}
			seen[version] = true
		}
		if !seen[wire813] {
			return "", invalidReply
		}
	}
	return str(doc["revision"]), nil
}

// ValidCapabilities requires the complete mandatory surface and a consistent
// revision model without requiring optional history or Call support.
func ValidCapabilities(raw []byte) bool {
	var doc readCapabilities
	return bdpbead.UniqueJSON(raw) && conforms("Capabilities", unpack(raw)) &&
		json.Unmarshal(raw, &doc) == nil && doc.supports("types") && doc.supports("operations")
}

// ValidDiscoveryProblem checks a complete discovery refusal before rendering it.
func ValidDiscoveryProblem(raw []byte, status int) bool {
	if status < 400 || status > 599 || !bdpbead.UniqueJSON(raw) {
		return false
	}
	doc := unpack(raw)
	code := str(doc["code"])
	if code == "unsupported-version" && (status != 406 || doc["retry"] != "never") {
		return false
	}
	return code != "" && doc["status"] == json.Number(strconv.Itoa(status)) && doc["type"] == "tag:bdp.dev,2026:problem/"+code && conforms("Problem", doc)
}

// ValidInventory checks an entire unpaged index before showing any rows.
// A visible descriptor alone never establishes permission to invoke it.
func ValidInventory(base, index string, caps, data []byte, links []string) bool {
	return ValidInventoryFormat(base, index, caps, data, links, false)
}

// ValidInventoryFormat validates every complete descriptor before output.
// Never report a partial sequence as the complete inventory.
func ValidInventoryFormat(base, index string, caps, data []byte, links []string, lines bool) bool {
	return validateInventory(base, index, caps, data, links, lines, nil)
}

// Only command reflection supplies conflicts. Every claimant still needs a
// valid whole descriptor. Ordinary inventory and proof reads remain strict.
func validateInventory(base, index string, caps, data []byte, links []string, lines bool, conflicts map[string]bool) bool {
	if index != "types" && index != "operations" || !ValidCapabilities(caps) || !finalLinks(links) {
		return false
	}
	var rows []json.RawMessage
	if lines {
		for len(data) > 0 {
			line, rest, ok := bytes.Cut(data, []byte{'\n'})
			if !ok || !bdpbead.UniqueJSON(line) {
				return false
			}
			rows = append(rows, line)
			data = rest
		}
	} else if !bdpbead.UniqueJSON(data) || json.Unmarshal(data, &rows) != nil || rows == nil {
		return false
	}
	versioned := obj(unpack(caps)["scope"])["revisionModel"] == "versioned"
	seen := make(map[string]bool, len(rows))
	for _, raw := range rows {
		row := unpack(raw)
		kind := str(row["type"])
		if index == "operations" && kind != "Operation" || index == "types" && kind != "BeadType" && kind != "RelationshipType" {
			return false
		}
		schema := "rep__model.Operation"
		if index == "types" {
			schema = "rep__model.GraphType"
		}
		id := rowID(row)
		if seen[id] {
			if conflicts == nil || index != "operations" {
				return false
			}
			conflicts[id] = true
		}
		if !wholeAt(base, id, "", row, false, versioned) || !conforms(schema, row) || !conforms(kind, row["body"]) {
			return false
		}
		for _, seg := range strings.Split(id, "/") {
			if !validSegment(seg) {
				return false
			}
		}
		if _, ok := row["transaction"]; ok {
			return false
		}
		if _, ok := row["current"]; ok {
			return false
		}
		seen[id] = true
	}
	return true
}
