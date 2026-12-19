package main

import (
	"github.com/spf13/cobra"

	"github.com/spf13/pflag"

	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/types"
)

type coreListLimits struct {
	Conditions []string `json:"conditions"`
	Sort       *bool    `json:"sort"`
	Selector   *bool    `json:"selector"`
	MaxLimit   *int     `json:"maxLimit"`
}

var coreConditionKinds = []string{"compare", "matches", "has", "missing", "contains", "contains-any", "excludes", "is-type", "not"}

type coreRead struct {
	Name, Path string
	Limits     *coreListLimits
}

// An installation path is a locator, never evidence of Core identity.
// Compare the complete signature with the offline definition before using
// the installation's restrictions. Never fetch a remote authority URL.
func installedCoreRead(raw json.RawMessage) (*coreRead, error) {
	return installedRead(raw, false)
}

// A Model operation names its defining type and installed package separately.
// A locator alone conveys neither identity.
func modelOperation(raw json.RawMessage) bool {
	var rep struct {
		Type      string
		Authority map[string]string
	}
	if json.Unmarshal(raw, &rep) != nil || rep.Type != "Operation" {
		return false
	}
	a := rep.Authority
	return len(a) == 3 && a["scope"] == "uri" && a["id"] == bdpcatalog.ModelAuthorityID && a["rev"] == bdpcatalog.ModelAuthorityRevision
}

func installedCoreWriter(raw json.RawMessage) (name, path string, err error) {
	var rep struct {
		ID   wire.Ref
		Body struct {
			PackageAuthority struct{ Scope, ID, Rev string }
			MemberName       string
			Signature        json.RawMessage
			Safe, Pure       bool
		}
	}
	if !modelOperation(raw) || json.Unmarshal(raw, &rep) != nil {
		return "", "", nil
	}
	a := rep.Body.PackageAuthority
	if a.ID != bdpcatalog.CoreAuthorityID {
		return "", "", nil
	}
	switch rep.Body.MemberName {
	case "create", "update", "delete":
	default:
		return "", "", nil
	}
	name = "core/" + rep.Body.MemberName
	load := bdpcatalog.CoreWrites
	if a.Rev == bdpcatalog.GenericCoreRevision {
		load = bdpcatalog.GenericCore
	}
	cat, err := load()
	if err != nil {
		return "", "", err
	}
	var local struct {
		Body struct{ Signature json.RawMessage }
	}
	op := cat.Op(name)
	if a.Scope != "uri" || op == nil || a.Rev != op.Revision || rep.Body.Safe || rep.Body.Pure || json.Unmarshal(op.Member, &local) != nil || !compatibleSignature(name, local.Body.Signature, rep.Body.Signature) {
		return "", "", fmt.Errorf("unverified %s writer", name)
	}
	path, err = wire.NormalizeCallOp(rep.ID.ID)
	if err != nil || path != rep.ID.ID {
		return "", "", fmt.Errorf("invalid %s address", name)
	}
	return name, path, nil
}

func installedRead(raw json.RawMessage, stdlib bool) (*coreRead, error) {
	type authority struct{ Scope, ID, Rev string }
	type descriptor struct {
		ID   wire.Ref
		Type string
		Body struct {
			PackageAuthority authority
			MemberName       string
			Signature        json.RawMessage
			Safe, Pure       bool
			LimitsFor        string
			Limits           json.RawMessage
		}
	}
	var m descriptor
	if json.Unmarshal(raw, &m) != nil || (m.Type != "package/Operation" && m.Type != "Operation") {
		return nil, nil
	}
	b := m.Body
	prefix := "core/"
	load := bdpcatalog.CoreWrites
	if stdlib {
		if b.PackageAuthority.ID != "https://pkg.gastownhall.dev/stdlib" || (b.MemberName != "query" && b.MemberName != "count" && b.MemberName != "search" && b.MemberName != "graph") {
			return nil, nil
		}
		prefix = "stdlib/"
		load = bdpcatalog.StdlibReads
	} else if b.PackageAuthority.ID != bdpcatalog.CoreAuthorityID || (b.MemberName != "show" && b.MemberName != "list") {
		return nil, nil
	}
	if !stdlib && b.PackageAuthority.Rev == bdpcatalog.GenericCoreRevision {
		load = bdpcatalog.GenericCore
	}
	if m.Type == "Operation" && !modelOperation(raw) {
		return nil, fmt.Errorf("unverified Model authority for %s", prefix+b.MemberName)
	}
	if (m.Type == "package/Operation" && !strings.HasPrefix(m.ID.ID, wire.PackagesPath)) || (!b.Safe && !b.Pure) {
		return nil, fmt.Errorf("invalid %s installation", prefix+b.MemberName)
	}
	if _, err := wire.ParsePathID(m.ID.ID); err != nil {
		return nil, err
	}
	catalog, err := load()
	if err != nil {
		return nil, err
	}
	op := catalog.Op(prefix + b.MemberName)
	var known descriptor
	if op == nil || json.Unmarshal(op.Member, &known) != nil || known.Body.PackageAuthority != b.PackageAuthority {
		return nil, fmt.Errorf("unverified %s authority", prefix+b.MemberName)
	}
	if !compatibleSignature(prefix+b.MemberName, known.Body.Signature, b.Signature) {
		return nil, fmt.Errorf("inconsistent %s signature", prefix+b.MemberName)
	}
	read := &coreRead{Name: b.MemberName, Path: m.ID.ID}
	if b.MemberName == "list" {
		if b.LimitsFor == "" && (len(b.Limits) == 0 || string(b.Limits) == "null") {
			return read, nil
		}
		if b.LimitsFor != "0.2.3" || m.ID.Rev == "" {
			return nil, fmt.Errorf("unverified Core list limits")
		}
		read.Limits, err = parseCoreLimits(b.Limits)
		if err != nil {
			return nil, err
		}
	}
	return read, nil
}

// compatibleSignature checks a member of an already verified package revision.
// Parameter metadata describes the UI, and Model defines creates as informational.
// Keep order, requiredness, result types, faults and every other wire guarantee.
// Only the pinned inputs below also accept the structural Model expression
// when the native client produces a subset of its accepted values.
func compatibleSignature(member string, expected, offered json.RawMessage) bool {
	decode := func(raw json.RawMessage) (map[string]any, []any, bool) {
		var sig map[string]any
		if json.Unmarshal(raw, &sig) != nil {
			return nil, nil, false
		}
		if v, ok := sig["creates"]; ok {
			if _, ok := v.(bool); !ok {
				return nil, nil, false
			}
			delete(sig, "creates")
		}
		params, ok := sig["parameters"].([]any)
		delete(sig, "parameters")
		return sig, params, ok
	}
	want, wp, ok := decode(expected)
	if !ok {
		return false
	}
	got, gp, ok := decode(offered)
	if !ok || len(wp) != len(gp) || !reflect.DeepEqual(want, got) {
		return false
	}
	for i, raw := range wp {
		w, wok := raw.(map[string]any)
		g, gok := gp[i].(map[string]any)
		if !wok || !gok {
			return false
		}
		delete(w, "metadata")
		delete(g, "metadata")
		if reflect.DeepEqual(w, g) {
			continue
		}
		name, _ := w["name"].(string)
		alternative := structuralInput(member + "/" + name)
		if alternative == nil || !reflect.DeepEqual(g["type"], alternative) {
			return false
		}
		delete(g, "type")
		delete(w, "type")
		if !reflect.DeepEqual(w, g) {
			return false
		}
	}
	return true
}

func structuralInput(parameter string) map[string]any {
	scalar := func(of string) map[string]any { return map[string]any{"kind": "scalar", "of": of} }
	switch parameter {
	case "core/update/upsert", "core/delete/dryRun", "core/delete/cascade":
		return scalar("bool")
	case "stdlib/search/text", "stdlib/search/mode", "stdlib/graph/direction":
		return scalar("string")
	case "stdlib/graph/roots":
		return map[string]any{"kind": "array", "element": map[string]any{"kind": "ref"}}
	case "stdlib/graph/edgeTypes":
		return map[string]any{"kind": "array", "element": scalar("string")}
	}
	return nil
}

func parseCoreLimits(raw json.RawMessage) (*coreListLimits, error) {
	limits := &coreListLimits{}
	if len(raw) == 0 || string(raw) == "null" {
		return limits, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for k, v := range fields {
		if string(v) == "null" {
			return nil, fmt.Errorf("null Core list limit %s", k)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(limits); err != nil {
		return nil, err
	}
	if limits.MaxLimit != nil && *limits.MaxLimit < 0 {
		return nil, fmt.Errorf("invalid Core list maxLimit")
	}
	for i, kind := range limits.Conditions {
		if !slices.Contains(coreConditionKinds, kind) || slices.Contains(limits.Conditions[:i], kind) {
			return nil, fmt.Errorf("invalid Core list condition %q", kind)
		}
	}
	return limits, nil
}

func (l *coreListLimits) check(args []wire.CallArgument) error {
	if l == nil {
		return nil
	}
	for _, a := range args {
		raw, err := json.Marshal(a.Value)
		if err != nil {
			return err
		}
		switch a.Name {
		case "limit":
			var n int
			if json.Unmarshal(raw, &n) != nil || n < 0 || string(raw) == "null" {
				return fmt.Errorf("core/list requires a nonnegative integer limit")
			}
			if l.MaxLimit != nil && n > *l.MaxLimit {
				return fmt.Errorf("core/list limit %d exceeds maxLimit %d", n, *l.MaxLimit)
			}
		case "sort":
			if l.Sort != nil && !*l.Sort {
				return fmt.Errorf("core/list does not support sort")
			}
		case "select":
			if l.Selector != nil && !*l.Selector {
				return fmt.Errorf("core/list does not support select")
			}
		case "where":
			var tests []json.RawMessage
			if err := json.Unmarshal(raw, &tests); err != nil {
				return err
			}
			for _, test := range tests {
				for {
					var node struct {
						Kind      string
						Condition json.RawMessage
					}
					if err := json.Unmarshal(test, &node); err != nil {
						return err
					}
					if !slices.Contains(coreConditionKinds, node.Kind) || (l.Conditions != nil && !slices.Contains(l.Conditions, node.Kind)) {
						return fmt.Errorf("core/list does not support condition %q", node.Kind)
					}
					if node.Kind != "not" {
						break
					}
					test = node.Condition
				}
			}
		default:
			return fmt.Errorf("unknown Core list argument %q", a.Name)
		}
	}
	return nil
}

func coreShowTarget(args []wire.CallArgument) (wire.Ref, json.RawMessage, error) {
	var ref wire.Ref
	var sel json.RawMessage
	for _, a := range args {
		raw, err := json.Marshal(a.Value)
		if err != nil {
			return ref, nil, err
		}
		switch a.Name {
		case "target":
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&ref); err != nil {
				return ref, nil, fmt.Errorf("expected a local target: %w", err)
			}
		case "select":
			sel = raw
		default:
			return ref, nil, fmt.Errorf("unknown Core show argument %q", a.Name)
		}
	}
	if _, err := wire.ParsePathID(ref.ID); err != nil {
		return ref, nil, err
	}
	return ref, sel, nil
}

// Validate every operand before issuing the first GET. A miss is an
// individual result in a plural read. Never retry a pin at current.
func coreShow(ctx context.Context, conn *httpclient.Conn, out io.Writer, mode, service string, refs []wire.Ref, sel json.RawMessage) error {
	for _, ref := range refs {
		if _, err := wire.ParsePathID(ref.ID); err != nil {
			return err
		}
	}
	var rows []json.RawMessage
	for _, ref := range refs {
		res, err := conn.GetDocument(ctx, ref, sel, mode == "markdown" && len(refs) == 1)
		if err != nil {
			return bdpLocalError("%v", err)
		}
		if res.Markdown != nil {
			return bdpWriteMarkdown(out, res.Markdown)
		}
		if res.Representation == nil {
			if len(refs) == 1 || (res.Status != 404 && res.Status != 410) {
				return bdpReportProblem(out, mode, "get", service, res.Status, res.Problem)
			}
			miss, err := json.Marshal(map[string]any{"ref": ref, "status": res.Status, "problem": res.Problem})
			if err != nil {
				return err
			}
			rows = append(rows, miss)
			continue
		}
		if !bdpIsResource(res.Representation) {
			return bdpLocalError("core/show returned an invalid resource")
		}
		if len(refs) == 1 {
			return bdpPrint(out, mode, res.Representation, false)
		}
		rows = append(rows, res.Representation)
	}
	data, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	return bdpPrint(out, mode, data, false)
}

// Construct the native filter using only the installed operation's limits.
// An untyped inventory can satisfy a plain list, never an issue predicate.
func (l *coreListLimits) nativeArgs(in bdproute.Input) ([]wire.CallArgument, error) {
	if l == nil {
		return nil, fmt.Errorf("Core list restrictions are unknown")
	}
	if _, ok := in.Flags["cursor"]; ok {
		return nil, fmt.Errorf("core/list does not support --cursor")
	}
	conditions := l.Conditions
	if conditions == nil {
		conditions = coreConditionKinds
	}
	if !slices.Contains(conditions, "is-type") {
		var args []wire.CallArgument
		for k, v := range in.Flags {
			if k != "limit" || len(v) != 1 {
				return nil, fmt.Errorf("core/list lacks is-type for --%s", k)
			}
			n, err := strconv.Atoi(v[0])
			if err != nil {
				return nil, err
			}
			args = append(args, arg("limit", n))
		}
		return args, l.check(args)
	}
	caps, err := json.Marshal(map[string]any{"conditions": conditions, "sort": l.Sort == nil || *l.Sort, "selector": true})
	if err != nil {
		return nil, err
	}
	profile := bdproute.NewProfile("", map[string]json.RawMessage{"list": caps}, false, nil)
	req, err := bdproute.Lower(in, profile)
	if err != nil {
		return nil, err
	}
	coreIssueFilter(in, req.Where)
	args := []wire.CallArgument{arg("where", req.Where)}
	if len(req.Sort) > 0 {
		args = append(args, arg("sort", req.Sort))
	}
	if selectArgs := routedListSelector(req); len(selectArgs) > 0 {
		args = append(args, arg("select", selectArgs))
	}
	// The older primitive maps zero to a page size. Core list is a single
	// complete array; --all and explicit zero must request all matches.
	if values, ok := in.Flags["limit"]; ok {
		n, err := strconv.Atoi(values[len(values)-1])
		if err != nil {
			return nil, err
		}
		args = append(args, arg("limit", n))
	} else if _, all := in.Flags["all"]; !all {
		args = append(args, arg("limit", req.Limit))
	}
	return args, l.check(args)
}

func coreListResult(raw json.RawMessage) error {
	var rows []json.RawMessage
	if json.Unmarshal(raw, &rows) != nil || rows == nil {
		return fmt.Errorf("core/list returned a non-array result")
	}
	for _, row := range rows {
		if !bdpIsResource(row) {
			return fmt.Errorf("core/list returned an invalid resource")
		}
	}
	return nil
}

func (read *coreRead) run(ctx context.Context, conn *httpclient.Conn, mode, service string, in bdproute.Input) error {
	if read.Name == "show" {
		var refs []wire.Ref
		for _, id := range in.IDs {
			ref, err := wire.ParseRef(id)
			if err != nil {
				return bdpLocalError("%v", err)
			}
			refs = append(refs, ref)
		}
		for name := range in.Flags {
			if name == "include-dependents" {
				return fmt.Errorf("core/show does not support --%s", name)
			}
		}
		one := in
		one.IDs = in.IDs[:1]
		req, err := bdproute.Lower(one, bdproute.Profile{})
		if err != nil {
			return err
		}
		return coreShow(ctx, conn, os.Stdout, mode, service, refs, routedShowSelector(req))
	}
	args, err := read.Limits.nativeArgs(in)
	if err != nil {
		return bdpLocalError("%v", err)
	}
	res, err := conn.CallUnkeyed(ctx, read.Path, args, "")
	if err != nil {
		return bdpLocalError("%v", err)
	}
	if res.Kind != "success" {
		return reportCallResult(read.Path, service, res, mode)
	}
	var outcome struct{ Value json.RawMessage }
	if err := json.Unmarshal(res.Outcome, &outcome); err != nil {
		return err
	}
	if err := coreListResult(outcome.Value); err != nil {
		return err
	}
	if mode == "text" || mode == "markdown" {
		page, err := json.Marshal(map[string]any{"items": outcome.Value})
		if err != nil {
			return err
		}
		return bdpPrint(os.Stdout, mode, page, true)
	}
	return bdpPrint(os.Stdout, mode, outcome.Value, false)
}

// Native list and default export prepend an Issue root filter. Only that
// generated term uses the older bare package name. Keep user predicates
// verbatim, including an explicit --where on export --all.
func coreIssueFilter(in bdproute.Input, where []bdproute.Condition) {
	if len(where) == 0 {
		return
	}
	if _, all := in.Flags["all"]; in.Command == "export" && all {
		return
	}
	first := where[0]
	if typ, ok := first["type"].(map[string]any); ok && first["kind"] == "is-type" && typ["type"] == bdproute.IssueType {
		typ["type"] = "issue/issue"
	}
}

// The pinned Stdlib predicate contract supplies its own condition vocabulary.
// Legacy enumeration capabilities do not limit a Call.
func stdlibReadProfile() bdproute.Profile {
	caps, _ := json.Marshal(map[string]any{"conditions": coreConditionKinds, "sort": true})
	return bdproute.NewProfile("", map[string]json.RawMessage{"list": caps}, false, nil)
}

func stdlibIssueFrame(req *bdproute.Request) {
	// Both lowering paths generate this first term before user expressions.
	terms, _ := req.Query["of"].([]bdproute.Node)
	if len(terms) > 0 {
		if cond, ok := terms[0]["condition"].(bdproute.Condition); ok {
			coreIssueFilter(bdproute.Input{}, []bdproute.Condition{cond})
		}
	}
}

// A positive, mandatory issue subtype already supplies the domain of the
// native query, as it does for list --type. A provider can store issue/task
// without installing the Issue package's inheritance graph. Never infer the
// domain from a negation or one arm of a disjunction.
func requiresIssueSubtype(n bdproute.Node) bool {
	switch n["kind"] {
	case "all":
		terms, _ := n["of"].([]bdproute.Node)
		return slices.ContainsFunc(terms, requiresIssueSubtype)
	case "cond":
		cond, _ := n["condition"].(bdproute.Condition)
		typ, _ := cond["type"].(map[string]any)
		name, _ := typ["type"].(string)
		return cond["kind"] == "is-type" && strings.HasPrefix(name, "issue/") && name != "issue/issue"
	}
	return false
}

func stdlibQueryFrame(req *bdproute.Request) {
	stdlibIssueFrame(req)
	terms, _ := req.Query["of"].([]bdproute.Node)
	if len(terms) < 2 || req.Query["kind"] != "all" || !requiresIssueSubtype(terms[len(terms)-1]) {
		return
	}
	c, _ := terms[0]["condition"].(bdproute.Condition)
	typ, _ := c["type"].(map[string]any)
	if c["kind"] == "is-type" && typ["type"] == "issue/issue" {
		req.Query["of"] = terms[1:]
	}
}

func runStdlibQuery(ctx context.Context, conn *httpclient.Conn, mode, service, path string, in bdproute.Input) error {
	if _, ok := in.Flags["cursor"]; ok {
		return bdpLocalError("Stdlib query returns a complete array and has no cursor")
	}
	req, err := bdproute.Lower(in, stdlibReadProfile())
	if err != nil {
		return bdpLocalError("%v", err)
	}
	stdlibQueryFrame(&req)
	args := []wire.CallArgument{arg("where", req.Query), arg("sort", sortArgument(req.Sort))}
	if req.Limit > 0 {
		args = append(args, arg("limit", req.Limit))
	}
	result, err := conn.CallUnkeyed(ctx, path, args, "")
	if err != nil {
		return bdpLocalError("%v", err)
	}
	if result.Kind != "success" {
		return reportCallResult(path, service, result, mode)
	}
	var out struct{ Value json.RawMessage }
	if err := json.Unmarshal(result.Outcome, &out); err != nil {
		return err
	}
	if err := coreListResult(out.Value); err != nil {
		return err
	}
	if mode == "text" || mode == "markdown" {
		return routedPrintQueryPage(mode, req, out.Value, "")
	}
	return bdpPrint(os.Stdout, mode, out.Value, false)
}

// A single graph asks for the entire connected component. For --all,
// query the open issues first and use every one as a root. One outgoing
// hop then captures every edge between open issues, including cycles,
// while the query preserves isolated issues.
func stdlibGraph(ctx context.Context, target httpclient.Target, ids []string) (*TemplateSubgraph, error) {
	conn, err := httpclient.Dial(target, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
	if err != nil {
		return nil, err
	}
	rec, err := discoverRoutedProfile(ctx, conn, target.String())
	if err != nil {
		return nil, err
	}
	call := func(name string, args []wire.CallArgument, out any) error {
		path := rec.stdlibReads[name]
		if path == "" {
			return fmt.Errorf("missing installed Stdlib %s", name)
		}
		res, err := conn.CallUnkeyed(ctx, path, args, "")
		if err != nil {
			return err
		}
		if res.Kind != "success" {
			return fmt.Errorf("%s returned HTTP %d: %s", name, res.Status, res.Outcome)
		}
		var value struct{ Value json.RawMessage }
		if err := json.Unmarshal(res.Outcome, &value); err != nil {
			return err
		}
		if string(value.Value) == "null" {
			return fmt.Errorf("empty Stdlib %s result", name)
		}
		return json.Unmarshal(value.Value, out)
	}
	graph := &TemplateSubgraph{IssueMap: map[string]*types.Issue{}}
	addIssue := func(rep proposedIssueResource) error {
		var issue types.Issue
		if err := rep.decode(&issue); err != nil {
			return err
		}
		if graph.IssueMap[issue.ID] != nil {
			return fmt.Errorf("duplicate graph member %q", issue.ID)
		}
		if len(ids) == 0 && !isOpenStatus(issue.Status) {
			return nil
		}
		graph.Issues = append(graph.Issues, &issue)
		graph.IssueMap[issue.ID] = &issue
		return nil
	}
	type graphRef struct {
		wire.Ref
		Scope json.RawMessage
	}

	type edge struct {
		Source, Target graphRef
		Edge           graphRef
		Type           string
	}
	var result struct {
		Nodes []struct{ Resource graphRef }
		Edges []edge
	}
	var roots []wire.Ref
	direction, depth := "both", 2147483647
	if len(ids) == 0 {
		where := bdproute.Node{"kind": "cond", "condition": bdproute.Condition{"kind": "is-type", "type": map[string]any{"type": "issue/issue"}}}
		var rows []proposedIssueResource
		if err := call("query", []wire.CallArgument{arg("where", where)}, &rows); err != nil {
			return nil, err
		}
		for _, rep := range rows {
			if err := addIssue(rep); err != nil {
				return nil, err
			}
		}

		if len(graph.Issues) == 0 {
			return graph, nil
		}
		for _, issue := range graph.Issues {
			roots = append(roots, wire.Ref{ID: issue.ID})
		}
		direction, depth = "out", 1
	} else {
		root, err := wire.ParseRef(ids[0])
		if err != nil || root.Pinned() {
			return nil, fmt.Errorf("expected an unpinned issue ID")
		}
		roots = []wire.Ref{root}
	}
	args := []wire.CallArgument{arg("roots", roots), arg("direction", direction), arg("depth", depth)}
	if err := call("graph", args, &result); err != nil {
		return nil, err
	}
	if result.Edges == nil || result.Nodes == nil {
		return nil, fmt.Errorf("graph omitted nodes or edges")
	}
	reached := make(map[string]bool, len(result.Nodes))
	for _, n := range result.Nodes {
		if len(n.Resource.Scope) > 0 {
			return nil, fmt.Errorf("scoped graph node requires cross-service resolution")
		}
		ref := n.Resource.Ref
		if _, err := wire.ParsePathID(ref.ID); err != nil {
			return nil, err
		}
		if reached[ref.ID] {
			return nil, fmt.Errorf("duplicate graph node %q", ref.ID)
		}
		reached[ref.ID] = true
		if len(ids) == 0 {
			if ref.Pinned() {
				return nil, fmt.Errorf("cannot combine pinned graph node %s with current issue data", ref)
			}
			continue
		}
		response, err := conn.GetRef(ctx, ref)
		if err != nil {
			return nil, err
		}
		var rep proposedIssueResource
		if response.Status != 200 || json.Unmarshal(response.Representation, &rep) != nil || rep.ID.ID != ref.ID || ref.Pinned() && rep.ID.Rev != ref.Rev {
			return nil, fmt.Errorf("invalid graph node %s (HTTP %d)", ref.ID, response.Status)
		}
		if err := addIssue(rep); err != nil {
			return nil, err
		}
	}

	for _, root := range roots {
		if !reached[root.ID] {
			return nil, fmt.Errorf("graph omitted root %q", root.ID)
		}
	}
	if len(ids) > 0 {
		graph.Root = graph.IssueMap[roots[0].ID]
	}
	for _, e := range result.Edges {
		if !reached[e.Source.ID] || !reached[e.Target.ID] || len(e.Edge.Scope) > 0 {
			return nil, fmt.Errorf("invalid dependency %q", e.Edge.ID)
		}
		kind, ok := bdpcatalog.DependencyKind(e.Type)
		if !ok || len(e.Source.Scope) > 0 || len(e.Target.Scope) > 0 || e.Edge.ID == "" || e.Source.ID == "" || e.Target.ID == "" || e.Source.Pinned() || e.Target.Pinned() {
			return nil, fmt.Errorf("unrepresentable dependency %s", e.Edge.ID)
		}
		if graph.IssueMap[e.Source.ID] == nil || graph.IssueMap[e.Target.ID] == nil {
			if len(ids) == 0 {
				continue
			}
			return nil, fmt.Errorf("missing endpoint of %s", e.Edge.ID)
		}
		graph.Dependencies = append(graph.Dependencies, &types.Dependency{IssueID: e.Source.ID, DependsOnID: e.Target.ID, Type: types.DependencyType(kind)})
	}
	return graph, nil
}

// installedOSS verifies the declaration independently of its local address.
// The pilot authority identifies disposable fixtures only.
func installedOSS(raw json.RawMessage) (string, string, error) {
	var rep struct {
		ID   wire.Ref
		Body struct {
			PackageAuthority struct{ ID, Scope, Rev string }
			MemberName       string
			Safe             *bool
			Pure             bool
			Signature        json.RawMessage
		}
	}
	if !modelOperation(raw) || json.Unmarshal(raw, &rep) != nil || rep.Body.PackageAuthority.ID != bdpcatalog.OSSAuthority {
		return "", "", nil
	}
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		return "", "", err
	}
	route := "beads-oss/" + rep.Body.MemberName
	op := cat.Op(route)
	var local struct {
		Body struct{ Signature json.RawMessage }
	}
	a := rep.Body.PackageAuthority
	if a.Scope != "uri" || op == nil || a.Rev != op.Revision || rep.Body.Safe == nil || *rep.Body.Safe != op.Safe || !op.Safe && rep.Body.Pure || json.Unmarshal(op.Member, &local) != nil || !compatibleSignature(route, local.Body.Signature, rep.Body.Signature) {
		return "", "", fmt.Errorf("unverified pilot operation %s", route)
	}
	id, err := wire.NormalizeCallOp(rep.ID.ID)
	if err != nil || id != rep.ID.ID {
		return "", "", fmt.Errorf("invalid %s address", route)
	}
	return route, id, nil
}

func ossByRef(ctx context.Context, target httpclient.Target, ref string) ([]types.ProvenanceEvent, error) {
	return ossReadEvents(ctx, target, "byRef", []wire.CallArgument{{Name: "ref", Value: ref}})
}

func ossLog(ctx context.Context, target httpclient.Target, issue, kind string) ([]types.ProvenanceEvent, error) {
	args := []wire.CallArgument{{Name: "issue", Value: issue}}
	if kind != "" {
		args = append(args, wire.CallArgument{Name: "kind", Value: kind})
	}
	return ossReadEvents(ctx, target, "log", args)
}

func ossReadEvents(ctx context.Context, target httpclient.Target, member string, args []wire.CallArgument) ([]types.ProvenanceEvent, error) {
	return ossRead[[]types.ProvenanceEvent](ctx, target, "provenance/"+member, args)
}

func ossRead[T any](ctx context.Context, target httpclient.Target, member string, args []wire.CallArgument) (T, error) {
	return ossCall[T](ctx, target, member, args, false)
}

func ossCall[T any](ctx context.Context, target httpclient.Target, member string, args []wire.CallArgument, write bool) (T, error) {

	var zero T
	if os.Getenv("BD_EXPERIMENTAL_BEADS_OSS") != "1" {
		return zero, fmt.Errorf("%s requires the Beads OSS pilot", member)
	}
	conn, err := httpclient.Dial(target, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
	if err != nil {
		return zero, err
	}
	if target.ExpectProjectID != "" {
		if _, err := conn.Handshake(ctx); err != nil {
			return zero, err
		}
	}
	rows, err := conn.Installed(ctx, "operations")
	if err != nil {
		return zero, err
	}
	var path string
	for _, row := range rows {
		name, id, err := installedOSS(row)
		if err != nil {
			return zero, err
		}
		if name == "beads-oss/"+member {
			if path != "" {
				return zero, fmt.Errorf("ambiguous %s installation", member)
			}
			path = id
		}
	}
	if path == "" {
		return zero, ossMissingInstallation(member)
	}
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		return zero, err
	}
	op := cat.Op("beads-oss/" + member)
	if op == nil || op.Safe == write {
		return zero, fmt.Errorf("unexpected safety declaration for %s", member)
	}
	actor := ""
	if write {
		if target.ExpectProjectID == "" {
			if !target.V0NotOffered {
				return zero, fmt.Errorf("writes require a verified project")
			}
			if _, err := conn.Discover(ctx); err != nil {
				return zero, err
			}
		}
		actor = currentActor()
		if actor == "" && !target.V0NotOffered {
			return zero, fmt.Errorf("writes require an actor (set BEADS_ACTOR)")
		}
	}
	var metadata map[string]any
	if write && member == "todo/add" {
		if owner := getOwner(); owner != "" {
			metadata = map[string]any{"beads-oss.owner": owner}
		}
	}
	res, err := conn.CallUnkeyedWithMetadata(ctx, path, args, actor, metadata)
	if err != nil {
		return zero, ossCallTransportError{err}
	}
	if res.Kind != "success" {
		return zero, fmt.Errorf("%s refused (HTTP %d)", member, res.Status)
	}
	var result struct{ Value json.RawMessage }
	if err := json.Unmarshal(res.Outcome, &result); err != nil || len(result.Value) == 0 {
		return zero, fmt.Errorf("invalid %s result", member)
	}
	_, void := any(zero).(ossVoid)
	if bytes.Equal(result.Value, []byte("null")) != void {
		return zero, fmt.Errorf("unexpected %s result type", member)
	}
	var value T
	if err := json.Unmarshal(result.Value, &value); err != nil {
		return zero, fmt.Errorf("invalid %s result: %w", member, err)
	}
	return value, nil
}

func ossHumanList(ctx context.Context, target httpclient.Target, status string) ([]*types.Issue, error) {
	var args []wire.CallArgument
	if status != "" {
		args = append(args, wire.CallArgument{Name: "status", Value: status})
	}
	return ossRead[[]*types.Issue](ctx, target, "human/list", args)
}

func ossTodos(ctx context.Context, target httpclient.Target, all bool) ([]*types.Issue, error) {
	return ossRead[[]*types.Issue](ctx, target, "todo/list", []wire.CallArgument{{Name: "all", Value: all}})
}

func ossDetailTarget() (httpclient.Target, bool) {
	if os.Getenv("BD_EXPERIMENTAL_BEADS_OSS") != "1" {
		return httpclient.Target{}, false
	}
	return packageTarget()
}

type ossStateResult struct {
	IssueID string            `json:"issue_id"`
	States  map[string]string `json:"states"`
}

func ossStateList(ctx context.Context, target httpclient.Target, input string) (ossStateResult, error) {
	result, err := ossRead[ossStateResult](ctx, target, "state/list", []wire.CallArgument{{Name: "issueId", Value: input}})
	if err == nil && (result.IssueID == "" || result.States == nil) {
		return ossStateResult{}, fmt.Errorf("invalid state list result")
	}
	return result, err
}

func ossWorkflowRead[T any](target httpclient.Target, member string, params ...wire.CallArgument) (T, error) {
	return ossRead[T](rootCtx, target, member, params)
}
func ossArg(name string, value any) wire.CallArgument {
	return wire.CallArgument{Name: name, Value: value}
}

type ossRecordReceipt struct {
	ID       string
	Inserted *bool
	IssueID  string `json:"issue_id"`
	Kind     types.ProvKind
}

func ossRecord(ctx context.Context, target httpclient.Target, ev types.ProvenanceEvent) (ossRecordReceipt, error) {
	args := []wire.CallArgument{{Name: "issue", Value: ev.IssueID}, {Name: "kind", Value: string(ev.Kind)}, {Name: "source", Value: ev.Source}}
	for _, field := range []struct {
		name string
		v    *string
	}{{"actor", ev.Actor}, {"ref", ev.Ref}, {"refKind", ev.RefKind}, {"payload", ev.Payload}} {
		if field.v != nil {
			args = append(args, wire.CallArgument{Name: field.name, Value: *field.v})
		}
	}
	if ev.OccurredAt != nil {
		args = append(args, wire.CallArgument{Name: "at", Value: *ev.OccurredAt})
	}
	reply, err := ossCall[ossRecordReceipt](ctx, target, "provenance/record", args, true)
	if err != nil {
		return reply, err
	}
	if reply.ID == "" || reply.IssueID == "" || reply.Inserted == nil || reply.Kind != ev.Kind {
		return reply, fmt.Errorf("invalid provenance receipt")
	}
	return reply, nil
}

// An unanswered Call may already have committed. Keep the native error
// rendering, but give scripts the same transport status as the projection.
type ossCallTransportError struct{ error }

type ossMissingInstallation string

func (e ossMissingInstallation) Error() string {
	if strings.HasPrefix(string(e), "synchronization/") && ossTrackerWriteMember(strings.ReplaceAll(strings.TrimPrefix(string(e), "synchronization/"), "/", " ")) != "" {
		return fmt.Sprintf("tracker writes are unavailable for %s on this service", string(e))
	}
	return "missing installed " + string(e)
}

func ossCallFailure(err error) error {
	reported := HandleErrorRespectJSON("%v", err)
	if _, ok := err.(ossMissingInstallation); ok {
		return &exitError{Code: bdpExitNotSupported}
	}
	if _, ok := err.(ossCallTransportError); ok {
		return &exitError{Code: bdpExitLocal}
	}
	return reported
}

// Only an explicit JSON null satisfies a declared void operation.
type ossVoid struct{}

func ossWriteWorkflow[T any](target httpclient.Target, member string, params ...wire.CallArgument) (T, error) {
	return ossCall[T](rootCtx, target, member, params, true)
}

// Only explicit native commands may use these routes. Discovery verifies the
// installed address, never decides which native command gets replaced.
var ossNativeMembers = map[string]string{
	"admin cleanup":          "admin/cleanup",
	"admin compact":          "admin/compact",
	"backup init":            "backup/init",
	"backup remove":          "backup/remove",
	"backup restore":         "backup/restore",
	"backup sync":            "backup/sync",
	"compact":                "compact",
	"conflicts resolve":      "conflicts/resolve",
	"dolt commit":            "dolt/commit",
	"dolt pull":              "dolt/pull",
	"dolt push":              "dolt/push",
	"dolt remote add":        "dolt/remote/add",
	"dolt remote remove":     "dolt/remote/remove",
	"events prune":           "events/prune",
	"federation add-peer":    "federation/addPeer",
	"federation remove-peer": "federation/removePeer",
	"federation status":      "federation/status",
	"federation sync":        "federation/sync",
	"flatten":                "flatten",
	"gc":                     "gc",
	"migrate issues":         "migrate/issues",
	"migrate schema":         "migrate/schema",
	"migrate sync":           "migrate/sync",
	"prune":                  "prune",
	"repo add":               "repo/add",
	"repo remove":            "repo/remove",
	"repo sync":              "repo/sync",
	"restore":                "restore",
	"sql":                    "sql",
	"sync":                   "sync",
	"vc commit":              "vc/commit",
	"vc merge":               "vc/merge",
	"audit label":            "audit/label",
	"audit record":           "audit/record",
	"epic close-eligible":    "epic/closeEligible",
	"gate discover":          "gate/discover",
	"mol bond":               "mol/bond",
	"mol pour":               "mol/pour",
	"mol ready":              "mol/ready",
	"mol wisp create":        "mol/wisp/create",
	"mol wisp gc":            "mol/wisp/gc",
	"rename":                 "rename",
	"rename-prefix":          "renamePrefix",
	"orphans":                "orphans",
	"recompute-blocked":      "recomputeBlocked",
}

// Bind after workspace selection and before opening a local store. The pinned
// client declaration handles positionals, defaults and file hints. A missing
// installation or rejected call ends this invocation.
func bindOSSNative(cmd *cobra.Command) (bool, error) {
	path := commandRegistryPath(cmd)
	member, ok := ossNativeMembers[path]
	if !ok {
		return false, nil
	}
	target, ok := ossDetailTarget()
	if !ok {
		return false, nil
	}
	if err := bdpFlagGate(cmd, path); err != nil {
		return true, err
	}
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		return true, err
	}
	op := cat.Op("beads-oss/" + member)
	if op == nil {
		return true, fmt.Errorf("missing beads-oss declaration for %s", path)
	}
	if !op.Safe && (readonlyMode || cmd.Flags().Changed("actor")) {
		return true, fmt.Errorf("bd %s requires write access and a service principal", path)
	}
	rows, err := operationDeclarations([]json.RawMessage{op.Member}, false)
	if err != nil {
		return true, err
	}
	for _, row := range rows {
		if row.route != op.Path || row.Metadata.Extern.CLI.Path != "bd "+path {
			continue
		}
		// Validate before binding a target. Cobra otherwise performs these
		// checks only after the persistent hook returns.
		if err := cmd.ValidateRequiredFlags(); err != nil {
			return true, err
		}
		if err := cmd.ValidateFlagGroups(); err != nil {
			return true, err
		}
		if !op.Safe {
			if err := migrationFreezeGateFor(cmd, path); err != nil {
				return true, err
			}
		}
		previous := cmd.RunE
		cmd.RunE = func(c *cobra.Command, args []string) error {
			defer func() { c.RunE = previous }()
			params, err := ossNativeParameters(c, row, args)
			if err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			raw, err := ossCall[json.RawMessage](rootCtx, target, member, params, !op.Safe)
			if err != nil {
				return ossCallFailure(err)
			}
			if op.ValidateResult(raw) != nil {
				return HandleErrorRespectJSON("invalid result for %s", path)
			}
			if jsonOutput {
				err = outputJSON(raw)
			} else {
				err = bdpPrint(c.OutOrStdout(), "text", raw, false)
			}
			if err != nil {
				return err
			}
			if member == "sync" {
				var result struct{ Status string }
				if err := json.Unmarshal(raw, &result); err != nil {
					return err
				}
				return syncStatusExit(result.Status)
			}
			return nil
		}
		return true, nil
	}
	return true, fmt.Errorf("no matching beads-oss binding for %s", path)
}

func ossNativeParameters(cmd *cobra.Command, row liveMember, args []string) ([]wire.CallArgument, error) {
	leaf := &cobra.Command{Use: cmd.Name()}
	leaf.SetIn(cmd.InOrStdin())
	bind, err := liveParameters(leaf, row)
	if err != nil {
		return nil, err
	}
	if err := leaf.Args(leaf, args); err != nil {
		return nil, err
	}
	stdin := false
	cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
		if err != nil || !f.Changed {
			return
		}
		if f.Name == "stdin" && (row.route == "beads-oss/vc/commit" || row.route == "beads-oss/audit/record") {
			stdin, err = cmd.Flags().GetBool(f.Name)
			return
		}
		if leaf.Flags().Lookup(f.Name) == nil {
			err = fmt.Errorf("unsupported --%s on %s", f.Name, row.route)
			return
		}
		if values, ok := f.Value.(pflag.SliceValue); ok {
			b, e := json.Marshal(values.GetSlice())
			if e != nil {
				err = e
				return
			}
			err = leaf.Flags().Set(f.Name, string(b))
			return
		}
		err = leaf.Flags().Set(f.Name, f.Value.String())
	})
	if err != nil {
		return nil, err
	}
	if row.route == "beads-oss/audit/record" && !stdin && leaf.Flags().NFlag() == 0 {
		if f, ok := cmd.InOrStdin().(*os.File); ok {
			if info, e := f.Stat(); e == nil && info.Mode()&os.ModeCharDevice == 0 {
				stdin = true
			}
		}
	}
	if stdin {
		if leaf.Flags().NFlag() != 0 {
			return nil, fmt.Errorf("cannot combine --stdin with inline fields")
		}
		b, err := liveFile(leaf, "-", true)
		if err != nil {
			return nil, err
		}
		if row.route == "beads-oss/vc/commit" {
			msg := strings.TrimRight(string(b), "\n")
			if msg == "" {
				return nil, fmt.Errorf("commit message is required")
			}
			if err := leaf.Flags().Set("message", msg); err != nil {
				return nil, err
			}
		} else {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(b, &fields); err != nil {
				return nil, err
			}
			for key, value := range fields {
				flag := strings.ReplaceAll(key, "_", "-")
				if flag != "kind" && flag != "model" && flag != "prompt" && flag != "response" && flag != "error" && flag != "issue-id" && flag != "tool-name" && flag != "exit-code" {
					return nil, fmt.Errorf("unsupported audit input field")
				}
				var text string
				if flag == "exit-code" {
					var n int
					if err := json.Unmarshal(value, &n); err != nil {
						return nil, err
					}
					text = strconv.Itoa(n)
				} else if err := json.Unmarshal(value, &text); err != nil {
					return nil, err
				}
				if err := leaf.Flags().Set(flag, text); err != nil {
					return nil, err
				}
			}
		}
	}
	return bind(args)
}
