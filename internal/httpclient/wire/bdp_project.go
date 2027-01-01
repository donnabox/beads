package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/steveyegge/beads/internal/types"
)

// These are development inputs for the isolated project projection. Do not
// use the legacy bridge's discovery or infer compatibility from a minor.
const projectReadVersion = "0.2.3-rc.8.1.3"
const projectReadRevision = "db8d9f78f0b7dd55ae11afba614b3c210d430424"

// ProjectShow reads one whole resource by decoded, local ID.
func (c *Client) ProjectShow(ctx context.Context, id string) (json.RawMessage, error) {
	if !projectID(id) {
		return nil, fmt.Errorf("invalid project ID")
	}
	parts := strings.Split(id, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return c.projectRead(ctx, "show", strings.Join(parts, "/"), nil, id, 0)
}

// Match the mounted Issue reader as well as the Protocol path rules.
func projectID(id string) bool {
	if !utf8.ValidString(id) || utf8.RuneCountInString(id) > types.MaxFieldLen || strings.TrimSpace(id) != id || strings.ContainsAny(id, "@,\\\u2028\u2029") || strings.ContainsFunc(id, unicode.IsControl) {
		return false
	}
	for _, s := range strings.Split(id, "/") {
		switch s {
		case "", ".", "..", "-":
			return false
		}
	}
	return true
}

// ProjectList requests a complete JSON array, with an optional logical
// limit. This is deliberately separate from the RC4 Page/cursor decoder.
func (c *Client) ProjectList(ctx context.Context, limit int) (json.RawMessage, error) {
	if limit < 0 {
		return nil, fmt.Errorf("negative list limit")
	}
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	return c.projectRead(ctx, "list", BDPListPath, q, "", limit)
}

// Only the unversioned projection without installed operations is staged
// here. A general client must resolve installed bindings before choosing
// a transport. Never fall back to an intrinsic after a failed Call.
func (c *Client) projectRead(ctx context.Context, op, path string, q url.Values, id string, limit int) (json.RawMessage, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("project reads require BDP")
	}
	_, root, err := c.projectJSON(ctx, "/", nil)
	if err != nil {
		return nil, err
	}
	service, _ := root.(map[string]any)
	if service["version"] != projectReadVersion || service["revision"] != projectReadRevision {
		return nil, fmt.Errorf("incompatible BDP service")
	}
	_, raw, err := c.projectJSON(ctx, "-/capabilities", nil)
	if err != nil {
		return nil, err
	}
	caps, _ := raw.(map[string]any)
	scope, _ := caps["scope"].(map[string]any)
	intrinsics, _ := caps["intrinsics"].(map[string]any)
	_, reads := intrinsics[op].(map[string]any)
	_, indexes := intrinsics["operations"].(map[string]any)
	if scope["revisionModel"] != "unversioned" || !reads || !indexes {
		return nil, fmt.Errorf("unsupported BDP projection")
	}
	if _, ok := intrinsics["call"]; ok {
		return nil, fmt.Errorf("installed operation resolution required")
	}
	_, inventory, err := c.projectJSON(ctx, "-/operations", nil)
	if err != nil {
		return nil, err
	}
	operations, ok := inventory.([]any)
	if !ok || len(operations) != 0 {
		return nil, fmt.Errorf("expected an empty Operations inventory")
	}
	result, data, err := c.projectJSON(ctx, path, q)
	if err != nil {
		return nil, err
	}
	rows := []any{data}
	if op == "list" {
		rows, ok = data.([]any)
		if !ok || limit > 0 && len(rows) > limit {
			return nil, fmt.Errorf("invalid BDP List array")
		}
	}
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		resource, _ := row.(map[string]any)
		local, _ := resource["id"].(map[string]any)
		got, _ := local["id"].(string)
		typ, _ := resource["type"].(string)
		body, _ := resource["body"].(map[string]any)
		_, retired := resource["retired"]
		if len(local) != 1 || !projectID(got) || id != "" && got != id || seen[got] || op == "list" && strings.HasPrefix(got, "sys/") {
			return nil, fmt.Errorf("invalid project resource identity")
		}
		if typ != "v0/Issue" || retired || body["id"] != got {
			return nil, fmt.Errorf("invalid project resource identity")
		}
		seen[got] = true
	}
	return result, nil
}

func (c *Client) projectJSON(ctx context.Context, path string, q url.Values) (json.RawMessage, any, error) {
	u, err := c.resolve(path, q)
	if err != nil {
		return nil, nil, err
	}
	// As in readPage and discover, this is a protocol read with no v0
	// operation or AsBuilt equivalent. TestProjectWireReads pins its requests.
	var r Request
	r.Op, r.Method, r.Path, r.Query = "BDP project read", http.MethodGet, path, q
	r.Header = make(http.Header)
	r.Header.Set("Accept", "application/json")
	if path != "/" {
		r.Header.Set("BDP-Version", projectReadVersion)
	}
	res, err := c.discoveryRead(ctx, r, u)
	if err != nil {
		return nil, nil, c.relabel(err)
	}
	if res.status != http.StatusOK {
		return nil, nil, c.relabel(mapProblem(c.target(r), res.status, res.header, res.body, c.maxRetry))
	}
	versions := res.header.Values("BDP-Version")
	media := res.header.Values("Content-Type")
	if len(versions) != 1 || versions[0] != projectReadVersion || len(media) != 1 || media[0] != "application/json" || !utf8.Valid(res.body) || !json.Valid(res.body) {
		return nil, nil, fmt.Errorf("invalid BDP project response")
	}
	dec := json.NewDecoder(bytes.NewReader(res.body))
	dec.UseNumber()
	value, ok := projectValue(dec)
	if !ok {
		return nil, nil, fmt.Errorf("ambiguous BDP JSON")
	}
	return bytes.TrimSpace(res.body), value, nil
}

// Parse one validated JSON value with exact member names. Never let a
// duplicate overwrite the version, binding, or identity used to admit a read.
func projectValue(dec *json.Decoder) (any, bool) {
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	switch tok {
	case json.Delim('{'):
		obj := map[string]any{}
		for dec.More() {
			key, err := dec.Token()
			name, ok := key.(string)
			if err != nil || !ok {
				return nil, false
			}
			if _, dup := obj[name]; dup {
				return nil, false
			}
			obj[name], ok = projectValue(dec)
			if !ok {
				return nil, false
			}
		}
		_, err = dec.Token()
		return obj, err == nil
	case json.Delim('['):
		var arr []any
		for dec.More() {
			item, ok := projectValue(dec)
			if !ok {
				return nil, false
			}
			arr = append(arr, item)
		}
		_, err = dec.Token()
		return arr, err == nil
	default:
		return tok, true
	}
}
