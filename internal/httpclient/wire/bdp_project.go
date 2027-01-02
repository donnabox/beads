package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"slices"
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
	return c.ProjectShowSelected(ctx, id, ProjectSelector{})
}

// ProjectSelector preserves literal operand order. Nil means absent, while
// a non-nil empty Include requests only the identity and type.
type ProjectSelector struct {
	Include, Omit, Expand []string
}

// Validate checks pointer syntax and local expansion names before discovery.
func (s ProjectSelector) Validate() error {
	for _, paths := range [][]string{s.Include, s.Omit} {
		for _, path := range paths {
			if !utf8.ValidString(path) || path != "" && path[0] != '/' {
				return errors.New("expected a JSON Pointer")
			}
			for i := 0; i < len(path); i++ {
				if path[i] == '~' {
					i++
					if i == len(path) || path[i] != '0' && path[i] != '1' {
						return errors.New("invalid JSON Pointer escape")
					}
				}
			}
		}
	}
	for _, name := range s.Expand {
		if name == "" {
			return errors.New("missing expansion name")
		}
		for i, r := range name {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || i > 0 && (r == '_' || r == '-' || r >= '0' && r <= '9') {
				continue
			}
			return errors.New("invalid expansion name")
		}
	}
	return nil
}

// In this projection body.id is a scalar. Only the pointer itself or
// one of its ancestors can include or remove it.
func (s ProjectSelector) includesBodyID() bool {
	covers := func(paths []string) bool {
		return slices.Contains(paths, "") || slices.Contains(paths, "/body") || slices.Contains(paths, "/body/id")
	}
	return (s.Include == nil || covers(s.Include)) && !covers(s.Omit)
}

// ProjectShowSelected delegates selection to direct Show without local filtering.
func (c *Client) ProjectShowSelected(ctx context.Context, id string, sel ProjectSelector) (json.RawMessage, error) {
	rows, err := c.ProjectShowMany(ctx, []string{id}, sel)
	if err != nil {
		return nil, err
	}
	if rows[0].Fault != nil {
		return nil, rows[0].Fault
	}
	return rows[0].Body, nil
}

// ProjectShowResult carries either one whole or selected resource or a
// validated Problem from that specific application request.
type ProjectShowResult struct {
	Body  json.RawMessage
	Fault *ProjectFault
}

// ProjectShowMany checks all operands before discovery and uses a single
// binding for the entire sequence. Only application Problems are per-ID
// results. Discovery and malformed responses never yield a partial array.
func (c *Client) ProjectShowMany(ctx context.Context, ids []string, sel ProjectSelector) ([]ProjectShowResult, error) {
	if len(ids) == 0 {
		return nil, errors.New("missing project ID")
	}
	if err := sel.Validate(); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if !ValidProjectID(id) {
			return nil, errors.New("invalid project ID")
		}
	}
	fields := map[string][]string{}
	if sel.Include != nil {
		fields["include"] = sel.Include
	}
	if sel.Omit != nil {
		fields["omit"] = sel.Omit
	}
	if sel.Expand != nil {
		fields["expand"] = sel.Expand
	}
	var q url.Values
	if len(fields) > 0 {
		raw, err := json.Marshal(fields)
		if err != nil {
			return nil, err
		}
		q = url.Values{"select": {string(raw)}}
	}
	binding, err := c.projectBinding(ctx, "show")
	if err != nil {
		return nil, err
	}
	if len(sel.Expand) > 0 && binding.offer["expand"] != true {
		return nil, ErrProjectExpansion
	}
	rows := make([]ProjectShowResult, 0, len(ids))
	for _, id := range ids {
		parts := strings.Split(id, "/")
		for i, part := range parts {
			parts[i] = url.PathEscape(part)
		}
		body, err := c.projectRead(ctx, "show", strings.Join(parts, "/"), q, id, 0, sel)
		var fault *ProjectFault
		if err != nil && !errors.As(err, &fault) {
			return nil, err
		}
		rows = append(rows, ProjectShowResult{Body: body, Fault: fault})
	}
	return rows, nil
}

// ValidProjectID checks a decoded ID against the mounted Issue reader and Protocol path rules.
func ValidProjectID(id string) bool {
	return utf8.RuneCountInString(id) <= types.MaxFieldLen && strings.TrimSpace(id) == id && !strings.ContainsAny(id, ",\\\u2028\u2029") &&
		!strings.ContainsFunc(id, unicode.IsControl) && ValidProjectBoundary(id)
}

// ValidProjectBoundary checks a decoded local ID. A boundary need not
// exist or fit in the backing Issue table.
func ValidProjectBoundary(id string) bool {
	if !utf8.ValidString(id) || strings.Contains(id, "@") {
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
	return c.projectList(ctx, limit, false, "", false)
}

// ProjectScan asks the service for ascending decoded IDs. Empty after
// starts at the first match. The boundary is exclusive.
func (c *Client) ProjectScan(ctx context.Context, limit int, after string) (json.RawMessage, error) {
	if after != "" && !ValidProjectBoundary(after) {
		return nil, fmt.Errorf("invalid scan boundary")
	}
	return c.projectList(ctx, limit, true, after, false)
}

// ErrProjectExpansion means a nonempty --expand cannot be honored by direct Show.
var ErrProjectExpansion = errors.New("direct Show does not advertise expansion")

// ErrProjectLimit means the caller requested more than the advertised
// intrinsic maximum. No application read was sent.
var ErrProjectLimit = errors.New("limit exceeds the intrinsic List maximum")

const projectPageMedia = "application/json;bdp=page"

// ProjectListPage requests one bounded delivery and leaves next untouched.
func (c *Client) ProjectListPage(ctx context.Context, limit int, scan bool, after string) (json.RawMessage, error) {
	if after != "" && (!scan || !ValidProjectBoundary(after)) {
		return nil, errors.New("invalid page boundary")
	}
	return c.projectList(ctx, limit, scan, after, true)
}

func (c *Client) projectList(ctx context.Context, limit int, scan bool, after string, page bool) (json.RawMessage, error) {
	if limit < 0 {
		return nil, fmt.Errorf("negative list limit")
	}
	q := url.Values{}
	if scan {
		q.Set("orderById", "true")
		if after != "" {
			q.Set("afterId", after)
		}
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	binding, err := c.projectBinding(ctx, "list")
	if err != nil {
		return nil, err
	}
	limit, err = projectListLimit(binding.offer, limit)
	if err != nil {
		return nil, err
	}
	if page {
		return c.projectPage(ctx, q, limit, binding)
	}
	return c.projectRead(ctx, "list", BDPListPath, q, "", limit, ProjectSelector{})
}

// Logical limits are independent of pages.maxPageSize.
func projectListLimit(offer map[string]any, limit int) (int, error) {
	if raw, present := offer["maxResultSize"]; present {
		n, _ := raw.(json.Number)
		// Model integers include exact decimal and exponent spellings.
		maxRows, valid := new(big.Rat).SetString(string(n))
		if !valid || !maxRows.IsInt() || maxRows.Sign() <= 0 {
			return 0, fmt.Errorf("invalid intrinsic List maximum")
		}
		if maxRows.Num().Cmp(big.NewInt(int64(limit))) < 0 {
			return 0, ErrProjectLimit
		}
		if limit == 0 && maxRows.Num().IsInt64() && maxRows.Num().Int64() <= int64(^uint(0)>>1) {
			limit = int(maxRows.Num().Int64())
		}
	}
	return limit, nil
}

type projectOffers struct {
	offer        map[string]any
	capabilities map[string]any
}

func (c *Client) projectCapabilities(ctx context.Context, check func(http.Header) bool) (map[string]any, error) {
	if c.protocol != ProtocolBDP {
		return nil, fmt.Errorf("project reads require BDP")
	}
	_, root, err := c.projectRequest(ctx, "/", nil, "application/json", check)
	if err != nil {
		return nil, err
	}
	service, _ := root.(map[string]any)
	if service["version"] != projectReadVersion || service["revision"] != projectReadRevision {
		return nil, fmt.Errorf("incompatible BDP service")
	}
	_, raw, err := c.projectRequest(ctx, "-/capabilities", nil, "application/json", check)
	if err != nil {
		return nil, err
	}
	caps, _ := raw.(map[string]any)
	return caps, nil
}

// Only the unversioned projection without installed operations is staged
// here. A general client must resolve installed bindings before choosing
// a transport. Never fall back to an intrinsic after a failed Call.
func (c *Client) projectBinding(ctx context.Context, op string) (*projectOffers, error) {
	caps, err := c.projectCapabilities(ctx, nil)
	if err != nil {
		return nil, err
	}
	scope, _ := caps["scope"].(map[string]any)
	intrinsics, _ := caps["intrinsics"].(map[string]any)
	binding, reads := intrinsics[op].(map[string]any)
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
	return &projectOffers{offer: binding, capabilities: caps}, nil
}

func (c *Client) projectRead(ctx context.Context, op, path string, q url.Values, id string, limit int, sel ProjectSelector) (json.RawMessage, error) {
	result, data, err := c.projectJSON(ctx, path, q)
	if err != nil {
		return nil, err
	}
	return validateProjectRows(result, data, op, q, id, limit, sel)
}

func validateProjectRows(result json.RawMessage, data any, op string, q url.Values, id string, limit int, sel ProjectSelector) (json.RawMessage, error) {
	rows := []any{data}
	if op == "list" {
		var ok bool
		rows, ok = data.([]any)
		if !ok || limit > 0 && len(rows) > limit {
			return nil, fmt.Errorf("invalid BDP List array")
		}
	}
	previous := q.Get("afterId")
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		resource, _ := row.(map[string]any)
		local, _ := resource["id"].(map[string]any)
		got, _ := local["id"].(string)
		typ, _ := resource["type"].(string)
		rawBody, hasBody := resource["body"]
		body, validBody := rawBody.(map[string]any)
		bodyID, hasID := body["id"]
		_, retired := resource["retired"]
		if len(local) != 1 || !ValidProjectID(got) || id != "" && got != id || seen[got] || op == "list" && strings.HasPrefix(got, "sys/") {
			return nil, fmt.Errorf("invalid project resource identity")
		}
		if typ != "v0/Issue" || retired || hasBody && !validBody || hasID != sel.includesBodyID() || hasID && bodyID != got {
			return nil, fmt.Errorf("invalid project resource identity")
		}
		if q.Has("orderById") && got <= previous {
			return nil, fmt.Errorf("out-of-order project scan")
		}
		previous = got
		seen[got] = true
	}
	return result, nil
}

func projectCeiling(caps map[string]any) (*big.Int, error) {
	var ceiling *big.Int
	if policy, present := caps["pages"]; present {
		fields, _ := policy.(map[string]any)
		for _, k := range []string{"maxPageSize", "minLifetimeSeconds"} {
			n, _ := fields[k].(json.Number)
			value, ok := new(big.Rat).SetString(string(n))
			if !ok || !value.IsInt() || value.Sign() <= 0 {
				return nil, errors.New("invalid Page policy")
			}
			if k == "maxPageSize" {
				ceiling = value.Num()
			}
		}
	}
	return ceiling, nil
}

func (c *Client) projectPage(ctx context.Context, q url.Values, limit int, binding *projectOffers) (json.RawMessage, error) {
	ceiling, err := projectCeiling(binding.capabilities)
	if err != nil {
		return nil, err
	}
	raw, value, err := c.projectRequest(ctx, BDPListPath, q, projectPageMedia, nil)
	if err != nil {
		return nil, err
	}
	page, _ := value.(map[string]any)
	items, ok := page["items"].([]any)
	if !ok || ceiling != nil && ceiling.Cmp(big.NewInt(int64(len(items)))) < 0 {
		return nil, errors.New("invalid Page items")
	}
	if v, has := page["next"]; has {
		next, _ := v.(string)
		if len(items) == 0 || limit > 0 && len(items) >= limit || !c.projectNext(next) {
			return nil, errors.New("invalid List continuation")
		}
	}
	return validateProjectRows(raw, items, "list", q, "", limit, ProjectSelector{})
}

// Check the original URL without resolving relative paths or cleaning dot segments.
func (c *Client) projectNext(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || strings.ContainsAny(raw, " #") || u.Scheme != c.base.Scheme || !strings.EqualFold(u.Hostname(), c.base.Hostname()) {
		return false
	}
	// Validate percent escapes and decoded UTF-8 only. The query is
	// opaque and a literal plus must not go through form decoding.
	query, err := url.PathUnescape(u.RawQuery)
	if err != nil || !utf8.ValidString(query) {
		return false
	}
	port := func(u *url.URL) string {
		if u.Port() != "" {
			return u.Port()
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	if port(u) != port(c.base) || strings.HasSuffix(u.Host, ":") {
		return false
	}
	token, ok := strings.CutPrefix(u.EscapedPath(), strings.TrimSuffix(c.base.EscapedPath(), "/")+"/-/pages/")
	decoded, err := url.PathUnescape(token)
	return ok && err == nil && decoded != "" && decoded != "." && decoded != ".." && utf8.ValidString(decoded) && !strings.ContainsAny(decoded, "/\\") && !strings.ContainsFunc(decoded, unicode.IsControl)
}

func (c *Client) projectJSON(ctx context.Context, path string, q url.Values) (json.RawMessage, any, error) {
	return c.projectRequest(ctx, path, q, "application/json", nil)
}

// Match literal HTTP parameter names. MIME continuations must not
// synthesize a Page marker. Keep ordinary JSON discovery unchanged.
func projectResponseMedia(raw, accept string) bool {
	if accept == packageMedia {
		return raw == "application/json" || projectResponseMedia(raw, projectPageMedia)
	}
	if accept != projectPageMedia {
		return raw == accept
	}
	parts := strings.Split(raw, ";")
	if !strings.EqualFold(strings.TrimSpace(parts[0]), "application/json") {
		return false
	}
	var page, charset bool
	for _, part := range parts[1:] {
		name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return false
		}
		switch strings.ToLower(name) {
		case "bdp":
			if page || value != "page" && value != `"page"` {
				return false
			}
			page = true
		case "charset":
			if charset || !strings.EqualFold(value, "utf-8") && !strings.EqualFold(value, `"utf-8"`) {
				return false
			}
			charset = true
		default:
			return false
		}
	}
	return page
}

func (c *Client) projectRequest(ctx context.Context, path string, q url.Values, accept string, check func(http.Header) bool) (json.RawMessage, any, error) {
	u, err := c.resolve(path, q)
	if err != nil {
		return nil, nil, err
	}
	// Intrinsic queries use literal plus, unlike form-encoded Calls.
	u.RawQuery = strings.ReplaceAll(u.RawQuery, "+", "%20")
	return c.projectReadURL(ctx, path, q, u, accept, check)
}

func (c *Client) projectReadURL(ctx context.Context, path string, q url.Values, u *url.URL, accept string, check func(http.Header) bool) (json.RawMessage, any, error) {
	// As in readPage and discover, this is a protocol read with no v0
	// operation or AsBuilt equivalent. TestProjectWireReads pins its requests.
	var r Request
	r.Op, r.Method, r.Path, r.Query = "BDP project read", http.MethodGet, path, q
	r.Header = make(http.Header)
	r.Header.Set("Accept", accept)
	if path != "/" {
		r.Header.Set("BDP-Version", projectReadVersion)
	}
	res, err := c.discoveryRead(ctx, r, u)
	if err != nil {
		return nil, nil, c.relabel(err)
	}
	if res.status != http.StatusOK {
		if fault := projectFault(res); fault != nil {
			return nil, nil, fault
		}
		return nil, nil, c.relabel(mapProblem(c.target(r), res.status, res.header, res.body, c.maxRetry))
	}
	versions := res.header.Values("BDP-Version")
	media := res.header.Values("Content-Type")
	if len(versions) != 1 || versions[0] != projectReadVersion || len(media) != 1 || !projectResponseMedia(media[0], accept) || !utf8.Valid(res.body) || !json.Valid(res.body) {
		return nil, nil, fmt.Errorf("invalid BDP project response")
	}
	dec := json.NewDecoder(bytes.NewReader(res.body))
	dec.UseNumber()
	value, ok := projectValue(dec)
	if !ok {
		return nil, nil, fmt.Errorf("ambiguous BDP JSON")
	}
	if accept == packageMedia {
		_, array := value.([]any)
		if array != (media[0] == "application/json") {
			return nil, nil, errors.New("invalid Package media framing")
		}
	}
	if check != nil && (!projectEscapes(string(res.body)) || !check(res.header)) {
		return nil, nil, ErrReplyMetadata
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
		arr := []any{}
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

// ProjectFault carries a validated JSON Problem without re-encoding it.
// The CLI needs both the original body and the HTTP status for its exit.
type ProjectFault struct {
	Status int
	Body   json.RawMessage
}

func (e *ProjectFault) Error() string {
	return fmt.Sprintf("BDP project read refused (HTTP %d)", e.Status)
}

func projectFault(res *response) *ProjectFault {
	media := res.header.Values("Content-Type")
	if res.status < 400 || res.status > 599 || len(media) != 1 || media[0] != "application/problem+json" || !utf8.Valid(res.body) || !json.Valid(res.body) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(res.body))
	dec.UseNumber()
	value, ok := projectValue(dec)
	p, _ := value.(map[string]any)
	code, _ := p["code"].(string)
	if !ok || code == "" || p["status"] != json.Number(strconv.Itoa(res.status)) {
		return nil
	}
	title, _ := p["title"].(string)
	status, retry := projectProblemRule(code)
	if status != res.status || retry != p["retry"] || title == "" || p["type"] != "tag:bdp.dev,2026:problem/"+code {
		return nil
	}
	if instance, exists := p["instance"]; exists && !absoluteProblemURI(instance) {
		return nil
	}
	if detail, exists := p["detail"]; exists {
		if _, ok := detail.(string); !ok {
			return nil
		}
	}
	versions := res.header.Values("BDP-Version")
	if code == "unsupported-version" {
		// No contract was selected, so there is no response version.
		if len(versions) != 0 {
			return nil
		}
	} else if len(versions) != 1 || versions[0] != projectReadVersion {
		return nil
	}
	return &ProjectFault{Status: res.status, Body: bytes.TrimSpace(res.body)}
}

func absoluteProblemURI(value any) bool {
	raw, ok := value.(string)
	if !ok || strings.ContainsFunc(raw, unicode.IsSpace) {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.IsAbs()
}

// Protocol §3.6 Problem table (16a58ee2). Ordinary reads never use the
// protected Call pending-recovery exception.
func projectProblemRule(code string) (int, string) {
	switch code {
	case "malformed-request", "invalid-parameter", "validation-failed":
		return 400, "never"
	case "unauthenticated":
		return 401, "after-state-change"
	case "forbidden":
		return 403, "after-state-change"
	case "resource-not-found":
		return 404, "after-state-change"
	case "method-not-allowed":
		return 405, "never"
	case "not-acceptable", "unsupported-version":
		return 406, "never"
	case "identity-taken", "referential-integrity":
		return 409, "after-state-change"
	case "resource-retired":
		return 410, "after-state-change"
	case "cursor-expired":
		return 410, "never"
	case "revision-mismatch", "precondition-failed":
		return 412, "after-state-change"
	case "request-too-large":
		return 413, "never"
	case "unsupported-media-type":
		return 415, "never"
	case "limit-exceeded":
		return 422, "never"
	case "rate-limited":
		return 429, "after-delay"
	case "capability-not-supported":
		return 501, "never"
	case "upstream-failure":
		return 502, "never"
	case "temporarily-unavailable":
		return 503, "after-delay"
	case "outcome-unknown", "committed-result-unavailable":
		return 503, "never"
	}
	return 0, ""
}

// ProjectDescriptors contains both complete index walks. These are inputs
// to schema and installation checks, never authorization to dispatch.
type ProjectDescriptors struct {
	check             func(http.Header) bool
	ReplyMetadata     []any
	Operations, Types []json.RawMessage
	source            *Client
	operationIDs      []string
	packageWalk       *descriptorWalk
	callVersion       string
	versioned         bool
}

// ErrReplyMetadata invalidates the discovery as a whole, including
// explicit siblings that did not themselves need Package inference.
var ErrReplyMetadata = errors.New("invalid discovery reply metadata")

// ProjectInventory is independent of Call and the existing-Issue profile.
// A failure on either walk invalidates the entire discovery result.
func (c *Client) ProjectInventory(ctx context.Context, validator func([]any) (func(http.Header) bool, error)) (*ProjectDescriptors, error) {
	// Hold the root fields locally until this mount's capabilities validate.
	var pending []http.Header
	caps, err := c.projectCapabilities(ctx, func(h http.Header) bool {
		pending = append(pending, h.Clone())
		return true
	})
	if err != nil {
		return nil, err
	}
	scope, _ := caps["scope"].(map[string]any)
	model, _ := scope["revisionModel"].(string)
	intrinsics, _ := caps["intrinsics"].(map[string]any)
	_, ops := intrinsics["operations"].(map[string]any)
	_, types := intrinsics["types"].(map[string]any)
	if !ops || !types || model != "versioned" && model != "unversioned" {
		return nil, errors.New("invalid discovery offers")
	}
	ceiling, err := projectCeiling(caps)
	if err != nil {
		return nil, err
	}
	walk := descriptorWalk{ceiling: ceiling, versioned: model == "versioned", seen: make(map[string]bool)}
	var result ProjectDescriptors
	if raw, has := caps["replyMetadata"]; has {
		var valid bool
		if result.ReplyMetadata, valid = raw.([]any); !valid {
			return nil, errors.New("invalid reply metadata declarations")
		}
	}

	if validator == nil || len(pending) != 2 {
		return nil, ErrReplyMetadata
	}
	check, err := validator(result.ReplyMetadata)
	if err != nil {
		return nil, err
	}
	if check == nil || !check(pending[1]) || !check(pending[0]) {
		return nil, ErrReplyMetadata
	}
	result.check = check
	walk.check = check
	result.Operations, err = walk.collect(ctx, c, "operations")
	if err != nil {
		return nil, err
	}
	result.Types, err = walk.collect(ctx, c, "types")
	if err != nil {
		return nil, err
	}
	result.versioned = walk.versioned
	if offer, ok := intrinsics["call"].(map[string]any); ok && len(offer) == 0 {
		result.callVersion = projectReadVersion
	}
	if list, ok := intrinsics["list"].(map[string]any); ok {
		walk.list = list
		result.packageWalk = &walk
	}
	if _, ok := intrinsics["show"].(map[string]any); ok {
		result.source = c
		result.operationIDs = walk.operationIDs
	}
	return &result, nil
}

// CallVersion returns the selected version only for a valid Call offer.
// Discovery for help remains independent of this optional capability.
func (d *ProjectDescriptors) CallVersion() string { return d.callVersion }

// Versioned reports the revision model observed on this inventory walk.
func (d *ProjectDescriptors) Versioned() bool { return d.versioned }

// OperationPoint reads the current descriptor, never a pin that might
// conceal a replacement. Only IDs observed on this mount are addressable.
func (d *ProjectDescriptors) OperationPoint(ctx context.Context, pos int) (json.RawMessage, error) {
	if d.source == nil || pos < 0 || pos >= len(d.operationIDs) {
		return nil, errors.New("indexed Operation Show unavailable")
	}
	id := d.operationIDs[pos]
	parts := strings.Split(id, "/")
	for j, part := range parts {
		parts[j] = url.PathEscape(part)
	}
	raw, value, err := d.source.projectRequest(ctx, strings.Join(parts, "/"), nil, "application/json", d.check)
	if err != nil {
		return nil, err
	}
	row, _ := value.(map[string]any)
	walk := descriptorWalk{versioned: d.versioned, seen: make(map[string]bool)}
	if !walk.accept(d.source, "operations", row) || walk.operationIDs[0] != id {
		return nil, fmt.Errorf("Operation %q: invalid point identity", id)
	}
	return raw, nil
}

type descriptorWalk struct {
	check        func(http.Header) bool
	list         map[string]any
	operationIDs []string
	ceiling      *big.Int
	versioned    bool
	seen         map[string]bool
}

const packageMedia = "application/json, application/json;bdp=page;q=0.9"

// Packages reads the visible local bindings without changing List defaults.
func (d *ProjectDescriptors) Packages(ctx context.Context) ([]json.RawMessage, error) {
	if d.source == nil || d.packageWalk == nil {
		return nil, errors.New("Package discovery unavailable")
	}
	w := *d.packageWalk
	w.seen = make(map[string]bool, len(d.packageWalk.seen))
	for id := range d.packageWalk.seen {
		w.seen[id] = true
	}
	return w.collect(ctx, d.source, "packages")
}

func (w *descriptorWalk) collect(ctx context.Context, c *Client, index string) ([]json.RawMessage, error) {
	path := "-/" + index
	var q url.Values
	var limit int
	accept := projectPageMedia
	if index == "packages" {
		var err error
		limit, err = projectListLimit(w.list, 0)
		if err != nil {
			return nil, err
		}
		path = BDPListPath
		q = url.Values{"includeSystem": {"true"}, "type": {"Package"}}
		accept = packageMedia
	}
	u, err := c.resolve(path, q)
	if err != nil {
		return nil, err
	}
	visited := map[string]bool{}
	rows := []json.RawMessage{}
	// Local resource budgets per index. Never return a truncated inventory.
	remaining := 8 << 20
	for len(visited) < 4096 && !visited[u.String()] {
		visited[u.String()] = true
		raw, value, err := c.projectReadURL(ctx, path, q, u, accept, w.check)
		if err != nil {
			return nil, err
		}
		remaining -= len(raw)
		if accept == packageMedia {
			if array, ok := value.([]any); ok {
				if remaining < 0 || limit > 0 && len(array) > limit {
					return nil, errors.New("excessive Package inventory")
				}
				for _, item := range array {
					row, _ := item.(map[string]any)
					if !w.accept(c, index, row) {
						return nil, errors.New("invalid or duplicate Package")
					}
				}
				if err := json.Unmarshal(raw, &rows); err != nil {
					return nil, err
				}
				return rows, nil
			}
		}
		page, _ := value.(map[string]any)
		items, ok := page["items"].([]any)
		if remaining < 0 || !ok || limit > 0 && len(rows)+len(items) > limit || w.ceiling != nil && w.ceiling.Cmp(big.NewInt(int64(len(items)))) < 0 {
			return nil, errors.New("invalid or excessive descriptor Page")
		}
		// Keep the original numbers and member order for later schema checks.
		var original map[string]json.RawMessage
		var rawItems []json.RawMessage
		if json.Unmarshal(raw, &original) != nil || json.Unmarshal(original["items"], &rawItems) != nil || len(rawItems) != len(items) {
			return nil, errors.New("invalid descriptor Page")
		}
		for j, item := range items {
			row, _ := item.(map[string]any)
			if !w.accept(c, index, row) {
				return nil, errors.New("invalid or duplicate installed descriptor")
			}
			rows = append(rows, rawItems[j])
		}
		v, more := page["next"]
		if !more {
			return rows, nil
		}
		next, _ := v.(string)
		if index == "packages" && (len(items) == 0 || limit > 0 && len(rows) >= limit) || !c.projectNext(next) {
			return nil, errors.New("invalid descriptor continuation")
		}
		// The checked absolute URL is opaque. Never use JoinPath or form
		// encoding on its path or query.
		u, err = url.Parse(next)
		if err != nil {
			return nil, err
		}
		path = "-/pages"
		q = nil
		accept = projectPageMedia
	}
	return nil, errors.New("cyclic or excessive descriptor walk")
}

func (w *descriptorWalk) accept(c *Client, index string, row map[string]any) bool {
	ref, _ := row["id"].(map[string]any)
	id, _ := ref["id"].(string)
	kind, _ := row["type"].(string)
	_, body := row["body"].(map[string]any)
	if index == "packages" && kind != "Package" {
		return false
	}
	if !body || !ValidProjectBoundary(id) || w.seen[id] || index == "operations" && kind != "Operation" || index == "types" && kind != "BeadType" && kind != "RelationshipType" {
		return false
	}
	for field := range ref {
		if field != "scope" && field != "id" && field != "rev" {
			return false
		}
	}
	// CLI §3 treats omitted, null and exact local scope alike on an
	// inventory ResourceId. Package.definition has stricter rules.
	if scope := ref["scope"]; scope != nil && scope != c.base.String()+"/" {
		return false
	}
	for _, key := range []string{"current", "transaction"} {
		if _, ok := row[key]; ok {
			return false
		}
	}
	if retired, ok := row["retired"]; ok && retired != false {
		return false
	}
	rev, present := ref["rev"]
	pin, _ := rev.(string)
	if present && (!w.versioned || pin == "") {
		return false
	}
	// Intrinsic computed descriptors can have no retained revision.
	if w.versioned && !present && (index == "packages" || row["storageClass"] != "intrinsic" || row["createdAt"] != nil || row["provenance"] != nil) {
		return false
	}
	if index == "operations" {
		w.operationIDs = append(w.operationIDs, id)
	}
	w.seen[id] = true
	return true
}

// ProjectVersion is the pinned version selected by staged discovery.
const ProjectVersion = projectReadVersion

// ProjectObject decodes a single JSON object, preserving numbers and
// rejecting duplicate decoded keys even in nested extension data.
func ProjectObject(raw []byte) (map[string]any, bool) {
	if !ValidProjectJSON(raw) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	value, ok := projectValue(dec)
	obj, isObject := value.(map[string]any)
	return obj, ok && isObject
}

// ProjectProblemMatches checks cross-field rules after schema validation
// for ordinary unprotected Calls only.
func ProjectProblemMatches(p map[string]any, status int) bool {
	code, _ := p["code"].(string)
	want, retry := projectProblemRule(code)
	n, _ := p["status"].(json.Number)
	v, ok := new(big.Rat).SetString(n.String())
	if want == 0 || status != want || !ok || v.Cmp(big.NewRat(int64(want), 1)) != 0 || p["type"] != "tag:bdp.dev,2026:problem/"+code || p["retry"] != retry {
		return false
	}
	instance, has := p["instance"]
	return !has || absoluteProblemURI(instance)
}

// ValidProjectJSON rejects ill-formed Unicode instead of silently replacing
// unpaired surrogate escapes with U+FFFD during JSON decoding.
func ValidProjectJSON(raw []byte) bool {
	return utf8.Valid(raw) && json.Valid(raw) && projectEscapes(string(raw))
}

// projectEscapes requires syntactically valid JSON.
func projectEscapes(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			continue
		}
		i++
		if s[i] != 'u' {
			continue
		}
		code, _ := strconv.ParseUint(s[i+1:i+5], 16, 16)
		i += 4
		if code < 0xd800 || code > 0xdfff {
			continue
		}
		if code >= 0xdc00 || !strings.HasPrefix(s[i+1:], "\\u") {
			return false
		}
		low, _ := strconv.ParseUint(s[i+3:i+7], 16, 16)
		if low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}
