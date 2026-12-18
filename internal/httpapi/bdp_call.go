package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/steveyegge/beads/internal/httpapi/spec"
	"gopkg.in/yaml.v3"
)

// BDP `call` on bd serve (v0 bridge, slice 2; plan:
// docs/plans/2026-12-07-bd-serve-bdp-call.md).
//
// Every v0 operation is callable as `sys/packages/asbuilt/<operationId>`:
// POST /v-bdp/sys/packages/asbuilt/<operationId>/-/call (gastownhall/bdp#727
// rules package members onto /sys/packages/<binding>/<name>). The call carries no semantics of its
// own. Its arguments are turned back into the v0 request the operation
// documents, and that request runs through the operation's own route row
// (s.route), so a call gets exactly the checks, limits and answers the v0
// operation gets: the credential, the Bd-Project-Id stamp, the wire floor, the
// database slot, and the handler's own validation.
//
// Which argument is which part of the request is read from the embedded
// OpenAPI document, never from a hand-written table, so a new v0 operation is
// callable the day it is documented. The mapping is the one bd's own BDP
// client encodes with (internal/httpclient/wire/bdp_call.go):
//
//   - a path parameter is a string, filled into the template as one escaped
//     segment;
//   - a query or header parameter is a scalar, or an array of scalars where
//     the document's schema is an array;
//   - any other declared name is a member of the JSON request body,
//     verbatim. Nested values (including open metadata) stay opaque.
//
// The answer is a Core Reply (core.lumen#Reply):
//
//   - a 2xx is `success`, its value the v0 response body;
//   - a 409 whose v0 code the operation declares (`x-bd-codes`) is
//     `failure`, its error the v0 problem verbatim: the operation's own "no";
//   - anything else is `fault`, a Core Problem at the closest Core code by
//     status (bdpFaultCode) with the v0 problem verbatim in its `v0` member.
//
// A request that cannot run at all (an unknown operation, a malformed body,
// an argument the operation does not declare) is a bare Core Problem with no
// Reply: the operation never ran.
//
// watchEvents is not callable: it streams, and `call` answers once. Change
// events reach BDP through the changefeed instead (slice 4).

// bdpCallPrefix is the call address prefix every v0 operation is called on:
// the asbuilt binding under /sys/packages. The client spells the same prefix
// as wire.AsbuiltCallPrefix.
const bdpCallPrefix = "sys/packages/asbuilt/"

// bdpCallOp is one callable v0 operation, as the call layer needs it.
type bdpCallOp struct {
	id       string
	method   string
	template string
	// pathParams are the template's parameters, in template order.
	pathParams []string
	// params maps each non-path parameter the document declares to where it
	// goes and whether its schema is an array.
	params map[string]bdpParam
	// hasBody reports whether the operation declares a JSON request body.
	hasBody bool
	// failureCodes are the v0 codes the operation declares on its 409: the
	// refusals that are the operation's own answer rather than a fault.
	failureCodes map[string]bool
}

type bdpParam struct {
	in    string // "query" or "header"
	array bool
}

var bdpTemplateParamRe = regexp.MustCompile(`\{([^}]+)\}`)

// bdpCallTable is every callable v0 operation, by operationId, parsed from the
// embedded document on first use.
var bdpCallTable = sync.OnceValues(func() (map[string]*bdpCallOp, error) {
	return buildBDPCallTable(spec.OpenAPIV0(), routeTable)
})

type bdpSpecSchema struct {
	Ref  string `yaml:"$ref"`
	Type string `yaml:"type"`
}

type bdpSpecParam struct {
	Ref    string        `yaml:"$ref"`
	Name   string        `yaml:"name"`
	In     string        `yaml:"in"`
	Schema bdpSpecSchema `yaml:"schema"`
}

type bdpSpecOperation struct {
	OperationID string         `yaml:"operationId"`
	Parameters  []bdpSpecParam `yaml:"parameters"`
	RequestBody map[string]any `yaml:"requestBody"`
	Responses   map[string]struct {
		Codes []string `yaml:"x-bd-codes"`
	} `yaml:"responses"`
}

var bdpSpecMethods = map[string]bool{
	"get": true, "put": true, "post": true, "delete": true, "patch": true,
}

// buildBDPCallTable reads the v0 document into the call table. An operation
// is callable when a route row answers it and that row does not stream. A
// $ref to components/parameters and a schema $ref to components/schemas are
// each resolved one level, which is every indirection the document uses.
func buildBDPCallTable(doc []byte, rows []route) (map[string]*bdpCallOp, error) {
	var d struct {
		Paths      map[string]map[string]yaml.Node `yaml:"paths"`
		Components struct {
			Parameters map[string]bdpSpecParam  `yaml:"parameters"`
			Schemas    map[string]bdpSpecSchema `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(doc, &d); err != nil {
		return nil, fmt.Errorf("parsing the v0 document: %w", err)
	}
	streaming := map[string]bool{}
	routed := map[string]bool{}
	for _, rt := range rows {
		routed[rt.op] = true
		streaming[rt.op] = rt.streaming
	}
	resolve := func(p bdpSpecParam) (bdpSpecParam, error) {
		if p.Ref == "" {
			return p, nil
		}
		name, ok := strings.CutPrefix(p.Ref, "#/components/parameters/")
		rp, found := d.Components.Parameters[name]
		if !ok || !found {
			return p, fmt.Errorf("unresolved parameter $ref %q", p.Ref)
		}
		return rp, nil
	}
	isArray := func(s bdpSpecSchema) bool {
		if name, ok := strings.CutPrefix(s.Ref, "#/components/schemas/"); ok {
			s = d.Components.Schemas[name]
		}
		return s.Type == "array"
	}

	out := map[string]*bdpCallOp{}
	for template, item := range d.Paths {
		var shared []bdpSpecParam
		if n, ok := item["parameters"]; ok {
			if err := n.Decode(&shared); err != nil {
				return nil, fmt.Errorf("%s: parameters: %w", template, err)
			}
		}
		for method, node := range item {
			if !bdpSpecMethods[method] {
				continue
			}
			var o bdpSpecOperation
			if err := node.Decode(&o); err != nil {
				return nil, fmt.Errorf("%s %s: %w", method, template, err)
			}
			if o.OperationID == "" {
				return nil, fmt.Errorf("%s %s: no operationId", method, template)
			}
			if !routed[o.OperationID] || streaming[o.OperationID] {
				continue
			}
			op := &bdpCallOp{
				id:           o.OperationID,
				method:       strings.ToUpper(method),
				template:     template,
				params:       map[string]bdpParam{},
				hasBody:      o.RequestBody != nil,
				failureCodes: map[string]bool{},
			}
			for _, m := range bdpTemplateParamRe.FindAllStringSubmatch(template, -1) {
				op.pathParams = append(op.pathParams, m[1])
			}
			for _, raw := range append(append([]bdpSpecParam(nil), shared...), o.Parameters...) {
				p, err := resolve(raw)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", o.OperationID, err)
				}
				if p.In == "query" || p.In == "header" {
					op.params[p.Name] = bdpParam{in: p.In, array: isArray(p.Schema)}
				}
			}
			for _, code := range o.Responses["409"].Codes {
				op.failureCodes[code] = true
			}
			out[o.OperationID] = op
		}
	}
	return out, nil
}

// bdpCallRequest is core.lumen#Request. Keep the original argument order
// only for rebuilding asbuilt JSON bodies; binding is by exact name.
type bdpCallRequest struct {
	Arguments      map[string]json.RawMessage `json:"arguments"`
	CausedBy       string                     `json:"causedBy,omitempty"`
	CalledBy       string                     `json:"calledBy,omitempty"`
	Provenance     json.RawMessage            `json:"provenance,omitempty"`
	Metadata       map[string]json.RawMessage `json:"metadata,omitempty"`
	IdempotencyKey string                     `json:"idempotencyKey,omitempty"`
	Async          bool                       `json:"async,omitempty"`
	order          []string
	actor          string
}

// bdpObjectFields reads a single object from an already syntax-checked JSON
// value. Token unescapes names before comparison, so "a" and "\u0061" are
// duplicates even though their wire representations differ.
func bdpObjectFields(raw []byte) (map[string]json.RawMessage, []string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, nil, errors.New("expected a JSON object")
	}
	fields := make(map[string]json.RawMessage)
	var order []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		name, ok := tok.(string)
		if !ok {
			return nil, nil, errors.New("expected a property name")
		}
		if _, exists := fields[name]; exists {
			return nil, nil, fmt.Errorf("%q is given more than once", name)
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, nil, err
		}
		fields[name] = value
		order = append(order, name)
	}
	_, err := dec.Token()
	return fields, order, err
}

func (req *bdpCallRequest) UnmarshalJSON(data []byte) error {
	fields, order, err := bdpObjectFields(data)
	if err != nil {
		return err
	}
	var v bdpCallRequest
	for _, name := range order {
		raw := fields[name]
		if name == "arguments" {
			v.Arguments, v.order, err = bdpObjectFields(raw)
			if err != nil {
				return fmt.Errorf("arguments: %w", err)
			}
			continue
		}
		if name == "provenance" {
			v.Provenance = raw
			continue
		}
		var dest any
		switch name {
		case "causedBy":
			dest = &v.CausedBy
		case "calledBy":
			dest = &v.CalledBy
		case "idempotencyKey":
			dest = &v.IdempotencyKey
		case "metadata":
			dest = &v.Metadata
		case "async":
			dest = &v.Async // report the sync-only refusal consistently
		default:
			return fmt.Errorf("unknown Request property %q", name)
		}
		if string(raw) == "null" {
			return fmt.Errorf("%s must not be null", name)
		}
		if err := json.Unmarshal(raw, dest); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	if v.Arguments == nil {
		return errors.New("a Request requires arguments")
	}
	if fields["idempotencyKey"] != nil && !validBDPIdempotencyKey(v.IdempotencyKey) {
		return errors.New("invalid idempotencyKey")
	}
	*req = v
	return nil
}

// bdpCallContextKey carries the caller's entire envelope through package
// dispatch without copying request metadata onto the reply or HTTP headers.
type bdpCallContextKey struct{}

func (req *bdpCallRequest) attach(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), bdpCallContextKey{}, req))
}

// bdpCallActor accepts only caller-supplied fields. displayName is a label,
// never an identity. The native client wraps bare actors in an escaped URN.
func bdpCallActor(raw json.RawMessage) (string, error) {
	if err := bdpCatalog().ValidateType("CallerProvenance", raw); err != nil {
		return "", err
	}
	var prov struct {
		Principals []struct {
			ID string `json:"id"`
		} `json:"principals"`
	}
	if err := json.Unmarshal(raw, &prov); err != nil || len(prov.Principals) == 0 {
		return "", err
	}
	id := prov.Principals[0].ID
	if escaped, ok := strings.CutPrefix(id, "urn:beads:actor:"); ok {
		actor, err := url.PathUnescape(escaped)
		if err != nil {
			return "", err
		}
		id = actor
	}
	actor, refusal := validateNameMember("actor", id)
	if refusal != nil {
		return "", errors.New(bdpResultDetail(*refusal))
	}
	return actor, nil
}

// All call routes share one pre-dispatch envelope check, with a smaller
// size limit on reflection. Unmarshal rejects a second trailing JSON value.
func (s *Server) bdpReadCallRequest(w http.ResponseWriter, r *http.Request, limit int64) (bdpCallRequest, bool) {
	return s.bdpReadCallEnvelope(w, r, limit, bdpCatalog().Pack == "core")
}

func (s *Server) bdpReadCallEnvelope(w http.ResponseWriter, r *http.Request, limit int64, core bool) (bdpCallRequest, bool) {
	var req bdpCallRequest
	if r.URL.Query().Get("mode") == "async" {
		s.failBDP(w, r, "invalid-parameter", "mode: this scope is sync-only (core.call.async is false)")
		return req, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err == nil {
		err = json.Unmarshal(body, &req)
	}
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.failBDP(w, r, "request-too-large", fmt.Sprintf("the call body is larger than %d bytes", limit))
			return req, false
		}
		s.failBDP(w, r, "malformed-request", "the call body is not a Request: "+err.Error())
		return req, false
	}
	if !core && req.IdempotencyKey == "" {
		s.failBDP(w, r, "malformed-request", "the call body is not a Request: a Request requires arguments and idempotencyKey")
		return req, false
	}
	if req.Async {
		s.failBDP(w, r, "invalid-parameter", "async: this scope is sync-only (core.call.async is false)")
		return req, false
	}
	if r.Header.Get("BDP-Provenance") != "" {
		s.failBDP(w, r, "invalid-parameter", "call takes provenance in its Request body")
		return req, false
	}
	if req.Provenance != nil {
		req.actor, err = bdpCallActor(req.Provenance)
		if err != nil {
			s.failBDP(w, r, "invalid-parameter", "provenance: "+err.Error())
			return req, false
		}
	}
	// No operation in the Core profile offers durable duplicate suppression.
	// Its optional keys must never enter the legacy in-process replay cache.
	if core && req.IdempotencyKey != "" {
		s.failBDPUnsupported(w, r, "idempotencyKey is not supported by this operation")
		return req, false
	}
	return req, true
}

// maxBDPCallBodyBytes bounds a call's body: the largest v0 request body, plus
// room for the envelope around its members.
const maxBDPCallBodyBytes = maxApplyBatchBodyBytes + 1<<20

// bdpCall answers POST /v-bdp/sys/packages/asbuilt/{op}/-/call. It runs behind bdpRoute, so the
// credential has been checked; the v0 row checks it again, on the same header.
//
// The v0 request goes to its route row directly, not through a router (the
// one router is handler()'s, TestNothingIsMountedOutsideTheMountTable): the
// row's pipeline (s.route), with the path values a router would have left, and
// for a custom-method row the dispatcher that bounds its id first.
func (s *Server) bdpCall(w http.ResponseWriter, r *http.Request) {
	table, err := bdpCallTable()
	if err != nil {
		panic("httpapi: the embedded v0 document does not parse: " + err.Error())
	}
	name := r.PathValue("op")
	op, ok := table[name]
	if !ok {
		s.failBDP(w, r, "resource-not-found", "no callable operation "+bdpCallPrefix+name)
		return
	}
	rec := requestInfo(r.Context())
	rec.op = "bdpCall:" + bdpCallPrefix + op.id

	req, ok := s.bdpReadCallRequest(w, r, maxBDPCallBodyBytes)
	if !ok {
		return
	}
	r = req.attach(r)

	v0, pathVals, problem := op.v0Request(r, req)
	if problem != "" {
		s.failBDP(w, r, "invalid-parameter", problem)
		return
	}

	// The v0 request gets its own request record, so the row books its
	// operation and wait times there and the request line keeps this
	// call's. The id is shared: one request, one id.
	innerRec := &reqInfo{id: rec.id, status: http.StatusOK}
	v0 = v0.WithContext(context.WithValue(r.Context(), reqInfoKey{}, innerRec))
	cw := &bdpCaptureWriter{header: http.Header{}}
	rt := bdpRouteRow(op.id)
	var h http.Handler
	if rt.customMethod != "" {
		// The row's pattern holds `{id}:verb` as one wildcard; the
		// dispatcher splits it and bounds the id as it does on /v0.
		v0.SetPathValue(customMethodPathValue, pathVals[op.pathParams[0]]+rt.customMethod)
		h = s.dispatchCustomMethod([]route{rt})
	} else {
		for name, v := range pathVals {
			v0.SetPathValue(name, v)
		}
		h = s.route(rt)
	}
	s.bdpServeV0(h, cw, v0)
	rec.semWait, rec.uowWait = innerRec.semWait, innerRec.uowWait

	s.bdpSettle(w, r, op, req, cw)
}

// bdpServeV0 runs the v0 request. A panic in it is what it is on /v0 (see
// panicked): logged with its stack, and answered as v0's 500 internal, which
// the call then settles as a fault like any other v0 500.
func (s *Server) bdpServeV0(h http.Handler, cw *bdpCaptureWriter, v0 *http.Request) {
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		if p == http.ErrAbortHandler {
			panic(p)
		}
		rec := requestInfo(v0.Context())
		s.event("panic",
			"request_id", rec.id,
			"op", rec.op,
			"method", v0.Method,
			"path", v0.URL.Path,
			"error", fmt.Sprint(p),
			"stack", string(debug.Stack()),
		)
		*cw = bdpCaptureWriter{header: http.Header{}}
		s.fail(cw, v0, newResult(CodeInternal, ""))
	}()
	h.ServeHTTP(cw, v0)
}

// BDPCallTarget is the v0 request a BDP call on sys/packages/asbuilt/<operationId> stands for:
// its method, its request target (the escaped path and query) and its JSON
// body, or nil for an operation that declares none. It is the rebuild the
// call layer dispatches, exported for test harnesses that sit between bd's
// client and bd serve and judge calls as the v0 requests they carry (the
// served corpus's reference proxy). A call that cannot run is an error.
func BDPCallTarget(operationID string, callBody []byte) (method, target string, body []byte, err error) {
	table, err := bdpCallTable()
	if err != nil {
		return "", "", nil, err
	}
	op, ok := table[operationID]
	if !ok {
		return "", "", nil, fmt.Errorf("no callable operation %s%s", bdpCallPrefix, operationID)
	}
	var req bdpCallRequest
	if err := json.Unmarshal(callBody, &req); err != nil {
		return "", "", nil, fmt.Errorf("the call body is not a Request: %w", err)
	}
	if req.IdempotencyKey == "" {
		return "", "", nil, errors.New("the call body is not a Request: a Request requires arguments and idempotencyKey")
	}
	carrier, err := http.NewRequest(http.MethodPost, "/", nil)
	if err != nil {
		return "", "", nil, err
	}
	v0, _, problem := op.v0Request(carrier, req)
	if problem != "" {
		return "", "", nil, errors.New(problem)
	}
	if op.hasBody {
		if body, err = io.ReadAll(v0.Body); err != nil {
			return "", "", nil, err
		}
	}
	return v0.Method, v0.RequestURI, body, nil
}

// bdpRouteRow is the route row answering op. The call table holds only ops a
// row answers (buildBDPCallTable).
func bdpRouteRow(op string) route {
	for _, rt := range routeTable {
		if rt.op == op {
			return rt
		}
	}
	panic("httpapi: no route row answers " + op)
}

// The reflected signature is also the binding contract. In particular,
// having a v0 body does not admit arbitrary top-level argument names.
var bdpAsbuiltArguments = sync.OnceValues(func() (map[string]map[string]bool, error) {
	members, err := bdpAsbuiltMembers()
	if err != nil {
		return nil, err
	}
	out := make(map[string]map[string]bool, len(members))
	for _, m := range members {
		params := make(map[string]bool, len(m.Signature.Parameters))
		for _, p := range m.Signature.Parameters {
			params[p.Name] = string(p.Type) == bdpAnyArraySchema
		}
		out[m.MemberName] = params
	}
	return out, nil
})

// v0Request rebuilds the v0 request a call's arguments stand for. A non-empty
// problem is why it cannot: the call never runs.
func (op *bdpCallOp) v0Request(r *http.Request, req bdpCallRequest) (*http.Request, map[string]string, string) {
	declared, err := bdpAsbuiltArguments()
	if err != nil {
		return nil, nil, fmt.Sprintf("cannot read reflected arguments: %v", err)
	}
	pathVals := map[string]string{}
	query := url.Values{}
	headers := http.Header{}
	body := map[string]json.RawMessage{}
	var bodyOrder []string
	for _, name := range req.order {
		value := req.Arguments[name]
		array, declaredName := declared[op.id][name]
		if !declaredName {
			return nil, nil, fmt.Sprintf("v0 operation %s declares no argument %q", op.id, name)
		}
		if array && (len(value) == 0 || value[0] != '[') {
			return nil, nil, fmt.Sprintf("argument %q must be an array", name)
		}
		if isPathParam(op, name) {
			v, ok := bdpScalarText(value)
			if !ok {
				return nil, nil, fmt.Sprintf("argument %q: a path argument is a scalar", name)
			}
			pathVals[name] = v
			continue
		}
		if p, ok := op.params[name]; ok {
			var texts []string
			var items []json.RawMessage
			if p.array && json.Unmarshal(value, &items) == nil {
				for _, it := range items {
					v, ok := bdpScalarText(it)
					if !ok {
						return nil, nil, fmt.Sprintf("argument %q: each item is a scalar", name)
					}
					texts = append(texts, v)
				}
			} else {
				v, ok := bdpScalarText(value)
				if !ok {
					return nil, nil, fmt.Sprintf("argument %q: a %s argument is a scalar, or an array of scalars where the operation declares one", name, p.in)
				}
				texts = []string{v}
			}
			for _, t := range texts {
				if p.in == "query" {
					query.Add(name, t)
				} else {
					headers.Add(name, t)
				}
			}
			continue
		}
		if !op.hasBody {
			return nil, nil, fmt.Sprintf("v0 operation %s declares no argument %q", op.id, name)
		}
		body[name] = value
		bodyOrder = append(bodyOrder, name)
	}

	var path strings.Builder
	rest := op.template
	for _, name := range op.pathParams {
		i := strings.Index(rest, "{"+name+"}")
		v, ok := pathVals[name]
		if !ok {
			return nil, nil, fmt.Sprintf("argument %q: required path argument missing", name)
		}
		path.WriteString(rest[:i])
		path.WriteString(bdpEscapeSegment(v))
		rest = rest[i+len(name)+2:]
	}
	path.WriteString(rest)
	target := path.String()
	if len(query) > 0 {
		target += "?" + query.Encode()
	}

	var payload []byte
	if op.hasBody {
		// Every body-declaring operation is sent a body, `{}` when no member
		// was given, so the handler answers a missing required member.
		var buf bytes.Buffer
		buf.WriteByte('{')
		for i, name := range bodyOrder {
			if i > 0 {
				buf.WriteByte(',')
			}
			k, _ := json.Marshal(name)
			buf.Write(k)
			buf.WriteByte(':')
			buf.Write(body[name])
		}
		buf.WriteByte('}')
		payload = buf.Bytes()
	}

	u, err := url.ParseRequestURI(target)
	if err != nil {
		return nil, nil, fmt.Sprintf("the arguments do not make a v0 request target: %v", err)
	}
	v0 := r.Clone(r.Context())
	v0.Method = op.method
	v0.URL = u
	v0.RequestURI = target
	v0.Pattern = ""
	// The caller's own headers ride along (the credential, Bd-Project-Id,
	// Bd-Wire-Revision, User-Agent): the v0 row checks them as it would on
	// /v0. The call's own entity headers do not.
	v0.Header = r.Header.Clone()
	v0.Header.Del("Content-Length")
	v0.Header.Del("Content-Type")
	for name, vals := range headers {
		v0.Header[name] = vals
	}
	if payload != nil {
		v0.Body = io.NopCloser(bytes.NewReader(payload))
		v0.ContentLength = int64(len(payload))
		v0.Header.Set("Content-Type", "application/json")
	} else {
		v0.Body = http.NoBody
		v0.ContentLength = 0
	}
	return v0, pathVals, ""
}

func isPathParam(op *bdpCallOp, name string) bool {
	for _, p := range op.pathParams {
		if p == name {
			return true
		}
	}
	return false
}

// bdpScalarText is a scalar argument as request text: a string as itself, a
// number or a boolean as its JSON spelling. Null, objects and arrays have no
// spelling in a path, query or header.
func bdpScalarText(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "", false
	}
	switch raw[0] {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return "", false
		}
		return s, true
	case 't', 'f':
		var b bool
		if json.Unmarshal(raw, &b) != nil {
			return "", false
		}
		return string(raw), true
	case 'n', '{', '[':
		return "", false
	default:
		var n json.Number
		if json.Unmarshal(raw, &n) != nil {
			return "", false
		}
		return string(raw), true
	}
}

// bdpEscapeSegment escapes a path argument as ONE segment, the way bd's client
// does (wire.escapeSegment): no literal '/' or ':' survives, and a dot segment
// is escaped so no router cleans it away.
func bdpEscapeSegment(s string) string {
	seg := strings.ReplaceAll(url.PathEscape(s), ":", "%3A")
	switch seg {
	case ".":
		return "%2E"
	case "..":
		return "%2E%2E"
	}
	return seg
}

// bdpCaptureWriter holds a v0 response so it can be settled into a Reply.
type bdpCaptureWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *bdpCaptureWriter) Header() http.Header { return c.header }

func (c *bdpCaptureWriter) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *bdpCaptureWriter) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.body.Write(p)
}

// bdpReply is core.lumen#Reply.
type bdpReply struct {
	Outcome  any            `json:"outcome"`
	Cause    string         `json:"cause"`
	CallID   string         `json:"callId"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

type bdpSuccess struct {
	Kind  string          `json:"kind"`
	Value json.RawMessage `json:"value"`
}

type bdpFailure struct {
	Kind  string          `json:"kind"`
	Error json.RawMessage `json:"error"`
}

type bdpFault struct {
	Kind    string        `json:"kind"`
	Problem bdpV0Upstream `json:"problem"`
}

// bdpV0Upstream is a Core Problem carrying the v0 problem it stands for in
// its `v0` extension member.
type bdpV0Upstream struct {
	bdpProblem
	V0 json.RawMessage `json:"v0,omitempty"`
}

// bdpFaultCode is the Core (status, code) a v0 answer at v0Status faults as:
// the closest Core code by status. It is the table bdp-rs's rust:v0 bridge
// uses (gastownhall/bdp#672, question 2), so the two bridges agree. The 5xx
// band is off-surface in Core (Appendix D.8); temporarily-unavailable is its
// convention shape.
func bdpFaultCode(v0Status int) (int, string) {
	switch v0Status {
	case 400:
		return 400, "invalid-parameter"
	case 401:
		return 401, "unauthenticated"
	case 403:
		return 403, "forbidden"
	case 404:
		return 404, "resource-not-found"
	case 405:
		return 405, "capability-not-supported"
	case 409:
		return 409, "identity-taken"
	case 410:
		return 410, "cursor-expired"
	case 412:
		return 412, "precondition-failed"
	case 413:
		return 413, "request-too-large"
	case 429:
		return 429, "rate-limited"
	}
	if v0Status >= 400 && v0Status < 500 {
		return 400, "malformed-request"
	}
	return 503, "temporarily-unavailable"
}

// bdpRetry is the Core retry hint for a fault at status.
func bdpRetry(status int) string {
	switch {
	case status == 429 || status >= 500:
		return "after-delay"
	case status == 409 || status == 412:
		return "after-state-change"
	}
	return "never"
}

// bdpSettle writes the Reply for a v0 response.
func (s *Server) bdpSettle(w http.ResponseWriter, r *http.Request, op *bdpCallOp, req bdpCallRequest, cw *bdpCaptureWriter) {
	rec := requestInfo(r.Context())
	status := cw.status
	if status == 0 {
		status = http.StatusOK
	}
	raw := bytes.TrimSpace(cw.body.Bytes())
	callID := bdpNewCallID()
	reply := bdpReply{Cause: req.CausedBy, CallID: callID}
	if reply.Cause == "" {
		// Cause is required on a Reply: a call that names none initiates a
		// chain, and its own id is the cause (gastownhall/bdp#680).
		reply.Cause = callID
	}

	httpStatus := http.StatusOK
	switch {
	case status >= 200 && status < 300 && json.Valid(raw):
		reply.Outcome = bdpSuccess{Kind: "success", Value: json.RawMessage(raw)}
	case status == http.StatusConflict && op.failureCodes[bdpV0Code(raw)]:
		httpStatus = http.StatusConflict
		rec.code = Code(bdpV0Code(raw))
		reply.Outcome = bdpFailure{Kind: "failure", Error: json.RawMessage(raw)}
	default:
		v0Status := status
		if status < 400 {
			// A 2xx that is not JSON breaks the document's own contract: it
			// is bd's fault, not the caller's.
			v0Status = http.StatusInternalServerError
		}
		code := ""
		httpStatus, code = bdpFaultCode(v0Status)
		rec.code = Code(code)
		var v0 struct {
			Title  string `json:"title"`
			Detail string `json:"detail"`
		}
		payload := json.RawMessage(raw)
		if json.Unmarshal(raw, &v0) != nil || !json.Valid(raw) {
			quoted, _ := json.Marshal(string(raw))
			payload = quoted
		}
		title := v0.Title
		if title == "" {
			title = "v0 fault"
		}
		reply.Outcome = bdpFault{Kind: "fault", Problem: bdpV0Upstream{
			bdpProblem: bdpProblem{
				Type:   bdpProblemTypePrefix + code,
				Title:  title,
				Status: httpStatus,
				Code:   code,
				Retry:  bdpRetry(httpStatus),
				Detail: v0.Detail,
			},
			V0: payload,
		}}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(httpStatus)
	_ = json.NewEncoder(w).Encode(reply)
}

// bdpV0Code is the `code` of a v0 problem body, or "".
func bdpV0Code(raw []byte) string {
	var p struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(raw, &p)
	return p.Code
}

// bdpNewCallID mints a CallId: 128 random bits, base64url without padding.
func bdpNewCallID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// Check the bounded ASCII alphabet directly. Compiling a counted repetition
// at package init expands all 256 copies on every bd invocation.
func validBDPIdempotencyKey(key string) bool {
	if len(key) == 0 || len(key) > 256 {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// Compound operations can write several records before returning a failure.
// Reserve the key before dispatch and publish a complete reply before trying
// to write it to the socket. Never re-enter the operation after a lost reply.
// This window belongs to one server process, not to durable workspace state.
const (
	bdpReplayWindow  = 10 * time.Minute
	bdpReplayEntries = 8192
	bdpReplayBytes   = 64 << 20
)

type bdpReplayKey struct{ operation, key string }
type bdpReplayEntry struct {
	fingerprint [sha256.Size]byte
	done        chan struct{}
	expires     time.Time
	status      int
	code        Code
	reply       []byte
}
type bdpReplays struct {
	mu      sync.Mutex
	entries map[bdpReplayKey]*bdpReplayEntry
	size    int
}

func (m *bdpReplays) reserve(key bdpReplayKey, fingerprint [sha256.Size]byte, now time.Time) (*bdpReplayEntry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.entries == nil {
		m.entries = make(map[bdpReplayKey]*bdpReplayEntry)
	}
	expired := func(e *bdpReplayEntry) bool { return !e.expires.IsZero() && !now.Before(e.expires) }
	if e := m.entries[key]; e != nil && !expired(e) {
		return e, false
	}
	// Never evict an in-flight or unexpired key to make room for a write.
	if m.entries[key] != nil || len(m.entries) >= bdpReplayEntries || m.size >= bdpReplayBytes {
		for k, e := range m.entries {
			if expired(e) {
				m.size -= len(e.reply)
				delete(m.entries, k)
			}
		}
	}
	if len(m.entries) >= bdpReplayEntries || m.size >= bdpReplayBytes {
		return nil, false
	}
	e := &bdpReplayEntry{fingerprint: fingerprint, done: make(chan struct{})}
	m.entries[key] = e
	return e, true
}

func (m *bdpReplays) finish(e *bdpReplayEntry, w *bdpCaptureWriter, code Code) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Even a panic or oversized reply must leave a reservation. A retry
	// cannot safely infer that the original operation had no effects.
	if w != nil && w.body.Len() > 0 && w.body.Len() <= bdpReplayBytes-m.size {
		e.status, e.code = w.status, code
		e.reply = bytes.Clone(w.body.Bytes())
		m.size += len(e.reply)
	}
	e.expires = time.Now().Add(bdpReplayWindow)
	close(e.done)
}

func (s *Server) bdpPackageWrite(w http.ResponseWriter, r *http.Request, req bdpCallRequest, call *bdpPkgCall) {
	// Marshal the decoded envelope to ignore the order of named arguments.
	// Include provenance and metadata so callers cannot borrow another reply.
	data, err := json.Marshal(req)
	if err != nil {
		s.failBDP(w, r, "malformed-request", "invalid request envelope")
		return
	}
	hash := sha256.Sum256(data)
	key := bdpReplayKey{call.op.Path, req.IdempotencyKey}
	entry, owner := s.bdpReplays.reserve(key, hash, time.Now())
	if entry == nil {
		s.failBDP(w, r, "temporarily-unavailable", "call replay window is full")
		return
	}
	if !owner {
		if entry.fingerprint != hash {
			s.failBDP(w, r, "invalid-parameter", "idempotencyKey already used with a different request")
			return
		}
		select {
		case <-r.Context().Done():
			s.failBDP(w, r, "temporarily-unavailable", "original call still in progress")
			return
		case <-entry.done:
		}
		if entry.reply == nil {
			s.failBDP(w, r, "temporarily-unavailable", "original call may have taken effect but its reply is unavailable")
			return
		}
		requestInfo(r.Context()).code = entry.code
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(entry.status)
		_ = json.NewEncoder(w).Encode(json.RawMessage(entry.reply))
		return
	}
	var complete *bdpCaptureWriter
	func() {
		defer func() { s.bdpReplays.finish(entry, complete, requestInfo(r.Context()).code) }()
		value, err := s.bdpInvoke(req.attach(r), call)
		out := &bdpCaptureWriter{header: http.Header{}}
		s.bdpAnswer(out, r, req, value, err)
		complete = out
	}()
	w.Header().Set("Content-Type", complete.header.Get("Content-Type"))
	w.WriteHeader(complete.status)
	_, _ = w.Write(complete.body.Bytes())
}
