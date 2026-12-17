package main

import (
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
	return installedCatalogOperation(raw, false)
}

func installedCatalogOperation(raw json.RawMessage, stdlib bool) (*coreRead, error) {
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
	if json.Unmarshal(raw, &m) != nil || m.Type != "package/Operation" {
		return nil, nil
	}
	b := m.Body
	prefix := "core/"
	load := bdpcatalog.CoreWrites
	link := stdlib && b.MemberName == "relationship/create"
	if stdlib {
		if b.PackageAuthority.ID != "https://pkg.gastownhall.dev/stdlib" {
			return nil, nil
		}
		prefix = "stdlib/"
		switch b.MemberName {
		case "query", "count", "search":
			load = bdpcatalog.StdlibReads
		case "relationship/create", "relationship/list", "relationship/graph":
			load = bdpcatalog.StdlibLinks
		default:
			return nil, nil
		}
	} else if b.PackageAuthority.ID != bdpcatalog.CoreAuthorityID || (b.MemberName != "show" && b.MemberName != "list") {
		return nil, nil
	}
	if !strings.HasPrefix(m.ID.ID, wire.PackagesPath) || (b.Safe || b.Pure) == link {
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
	var want, got any
	if json.Unmarshal(known.Body.Signature, &want) != nil || json.Unmarshal(b.Signature, &got) != nil || !reflect.DeepEqual(want, got) {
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
		res, err := conn.GetSelect(ctx, ref, sel)
		if err != nil {
			return bdpLocalError("%v", err)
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
	res, err := conn.Call(ctx, read.Path, args)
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

func runStdlibQuery(ctx context.Context, conn *httpclient.Conn, mode, service, path string, in bdproute.Input) error {
	if _, ok := in.Flags["cursor"]; ok {
		return bdpLocalError("Stdlib query returns a complete array and has no cursor")
	}
	req, err := bdproute.Lower(in, stdlibReadProfile())
	if err != nil {
		return bdpLocalError("%v", err)
	}
	stdlibIssueFrame(&req)
	args := []wire.CallArgument{arg("where", req.Query), arg("sort", sortArgument(req.Sort))}
	if req.Limit > 0 {
		args = append(args, arg("limit", req.Limit))
	}
	result, err := conn.Call(ctx, path, args)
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

// runStdlibLink preserves bare bd link. Always rediscover the installed
// address for this write, including on workspaces with a cached read profile.
func runStdlibLink(ctx context.Context, target httpclient.Target, ids []string, kind string) error {
	typ, ok := bdpcatalog.DependencyType(kind)
	if !ok {
		return bdpLocalError("unsupported dependency type %q", kind)
	}
	args := make([]wire.CallArgument, 0, 3)
	var refs [2]wire.Ref
	for i, name := range []string{"source", "target"} {
		ref, err := wire.ParseRef(ids[i])
		if err != nil || ref.Pinned() {
			return bdpLocalError("link requires an unpinned local %s issue", name)
		}
		refs[i] = ref
		args = append(args, arg(name, ref))
	}
	args = append(args, arg("type", typ))
	conn, err := httpclient.Dial(target, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
	if err != nil {
		return err
	}
	if _, err := conn.Discover(ctx); err != nil {
		return err
	}
	rec, err := discoverRoutedProfile(ctx, conn, target.String())
	if err != nil {
		return err
	}
	path := rec.linkPath
	if path == "" {
		return bdpLocalError("missing installed Stdlib relationship/create")
	}
	res, err := conn.CallAs(ctx, path, args, currentActor())
	if err != nil {
		return err
	}
	if res.Kind != "success" {
		return reportCallResult(path, target.String(), res, "text")
	}
	var out struct{ Value json.RawMessage }
	if err := json.Unmarshal(res.Outcome, &out); err != nil {
		return err
	}
	if err := validateDesiredEdgeKind("stdlib/relationship/create", out.Value, refs[0], refs[1], typ); err != nil {
		return err
	}
	if jsonOutput {
		return outputJSON(map[string]string{"issue_id": refs[0].ID, "depends_on_id": refs[1].ID, "type": kind, "status": "added"})
	}
	fmt.Printf("✓ Linked: %s depends on %s (%s)\n", refs[0].ID, refs[1].ID, kind)
	return nil
}

// A single native graph is the whole connected component. A graph of all
// open issues additionally includes isolated issues, so use query and the
// edge inventory for that case. Neither read should consult a local store.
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
		res, err := conn.Call(ctx, path, args)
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
	type endpoints struct{ Source, Target graphRef }
	type edge struct {
		endpoints
		Edge wire.Ref
		Type string
	}
	var edges []edge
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
		var links []struct {
			ID   wire.Ref
			Type string
			Body endpoints
		}
		if err := call("relationship/list", nil, &links); err != nil {
			return nil, err
		}
		for _, link := range links {
			edges = append(edges, edge{link.Body, link.ID, link.Type})
		}
	} else {
		root, err := wire.ParseRef(ids[0])
		if err != nil || root.Pinned() {
			return nil, fmt.Errorf("expected an unpinned issue ID")
		}
		var result struct {
			Nodes []struct{ Resource graphRef }
			Edges []edge
		}
		// The provider walks a visited set. A large finite bound covers
		// the native component without dropping far-side dependencies.
		args := []wire.CallArgument{arg("roots", []wire.Ref{root}), arg("direction", "both"), arg("depth", 2147483647)}
		if err := call("relationship/graph", args, &result); err != nil {
			return nil, err
		}
		if result.Edges == nil {
			return nil, fmt.Errorf("graph omitted edges")
		}
		for _, n := range result.Nodes {
			if len(n.Resource.Scope) > 0 {
				return nil, fmt.Errorf("scoped graph node requires cross-service resolution")
			}
			ref := n.Resource.Ref
			if _, err := wire.ParsePathID(ref.ID); err != nil {
				return nil, err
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
		graph.Root = graph.IssueMap[root.ID]
		if graph.Root == nil {
			return nil, fmt.Errorf("graph omitted root %q", root.ID)
		}
		edges = result.Edges
	}
	for _, e := range edges {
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
