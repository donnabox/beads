package rc8read

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"text/tabwriter"
	"unicode"

	"github.com/steveyegge/beads/internal/bdpbead"
)

// The alternate projection is the 22 public Model and Core descriptors
// from the independently reviewed inline installation of the same two
// package documents. SHA-256 over encoding/json's ID-keyed map, including
// IDs, revisions, signatures, metadata and limits. No extension is trusted.
const inlineProjection = "48b8f1a2f100a017b6b67ec5e1d86c76357b940bd2e821e7dc46bb10110ad602"

func ordinaryClosure(name string, rows []object) (map[string]object, error) {
	points, expected, observed := map[string]object{}, map[string]object{}, map[string]object{}
	authorities := map[string]bool{}
	for _, r := range descriptors() {
		id := rowID(r)
		points[id] = r
		if r["type"] == "Package" {
			authorities[str(obj(r["body"])["packageAuthority"])] = true
		}
		if !protected(r) {
			expected[id] = r
		}
	}
	core := obj(points["sys/packages/core"]["body"])["packageAuthority"]
	seen := map[string]bool{}
	visible := 0
	for _, r := range rows {
		id := rowID(r)
		if id == "" || seen[id] {
			return nil, invalidReply
		}
		seen[id] = true
		b := obj(r["body"])
		if b["packageAuthority"] == core && b["memberName"] == name && r["type"] == "Operation" {
			visible++
		}
		if b["packageAuthority"] == core && r["type"] == "Operation" && (b["memberName"] == "show" || b["memberName"] == "list") {
			canonical := "sys/packages/core/" + str(b["memberName"])
			if id != canonical {
				if points[id] != nil || observed[canonical] != nil || expected[canonical] == nil {
					return nil, invalidReply
				}
				x := expected[canonical]
				delete(expected, canonical)
				delete(points, canonical)
				obj(x["id"])["id"] = id
				expected[id] = x
				obj(obj(obj(points["sys/packages/core"]["body"])["members"])[str(b["memberName"])])["id"] = id
			}
		}
		if authorities[str(b["packageAuthority"])] || points[id] != nil {
			if expected[id] == nil || expected[id]["type"] != r["type"] || obj(expected[id]["body"])["packageAuthority"] != b["packageAuthority"] || obj(expected[id]["body"])["memberName"] != b["memberName"] {
				return nil, invalidReply
			}
			observed[id] = r
		}
	}
	if visible == 0 {
		return nil, nil
	}
	if visible != 1 || len(expected) != len(observed) || !reflect.DeepEqual(expected, observed) && shaHex(encode(observed)) != inlineProjection && !equivalentDeclarations(expected, observed) {
		return nil, errors.New("unverified Core inventory")
	}
	for id, r := range observed {
		points[id] = r
	}
	return points, nil
}

type proofProblem struct {
	status int
	raw    []byte
}

func (p *proofProblem) Error() string { return "installation proof refused" }

// No proof read carries the caller's application metadata. Reject a partial
// body and validate declared response fields on every successful proof.
func proofRead(ctx context.Context, c *http.Client, address string, policy DiscoveryFields) ([]byte, http.Header, error) {
	return proofReadAs(ctx, c, address, policy, jsonMedia)
}

func proofReadAs(ctx context.Context, c *http.Client, address string, policy DiscoveryFields, accept string) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("BDP-Version", wire813)
	// #nosec G704 -- fixed or verified relative paths under the saved base, redirects disabled.
	res, err := c.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	h := res.Header
	mt, p, e := mime.ParseMediaType(h.Get("Content-Type"))
	kind, present := p["bdp"]
	if present && (kind != "page" || accept == jsonMedia || mt != jsonMedia || res.StatusCode != http.StatusOK) {
		return nil, nil, invalidReply
	}
	if e != nil || len(h.Values("Content-Type")) != 1 || len(h.Values("BDP-Version")) != 1 || h.Get("BDP-Version") != wire813 {
		return nil, nil, invalidReply
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, (8<<20)+1))
	if err != nil || len(body) > 8<<20 || !bdpbead.UniqueJSON(body) {
		return nil, nil, invalidReply
	}
	if res.StatusCode != http.StatusOK {
		if mt == "application/problem+json" && ValidDiscoveryProblem(body, res.StatusCode) {
			return nil, nil, &proofProblem{res.StatusCode, body}
		}
		return nil, nil, invalidReply
	}
	if mt != jsonMedia || accept == pageMedia && !present || policy.CheckReply(h) != nil || !finalLinks(h.Values("Link")) {
		return nil, nil, invalidReply
	}
	return body, h, nil
}

func readCoreInventory(ctx context.Context, c *http.Client, base string, caps []byte, policy DiscoveryFields) ([]object, error) {
	var all []object
	for _, index := range []string{"operations", "types"} {
		raw, h, e := proofRead(ctx, c, base+"-/"+index, policy)
		if e != nil {
			return nil, e
		}
		if !ValidInventory(base, index, caps, raw, h.Values("Link")) {
			return nil, errors.New("invalid or incomplete " + index)
		}
		var rows []object
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if dec.Decode(&rows) != nil {
			return nil, invalidReply
		}
		all = append(all, rows...)
	}
	return all, nil
}
func readDurable(ctx context.Context, c *http.Client, base, name string, caps []byte, policy DiscoveryFields, all []object) (map[string]object, error) {
	intr := obj(unpack(caps)["intrinsics"])
	if intr["list"] == nil || intr["show"] == nil || intr["call"] == nil {
		return nil, invalidReply
	}
	data, err := reflectedInventory(ctx, c, base, "-/list?includeSystem=true&type=Package", caps, policy)
	if err != nil {
		return nil, err
	}
	var packages []object
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if dec.Decode(&packages) != nil {
		return nil, invalidReply
	}
	return durablePoints(base, name, str(obj(unpack(caps)["scope"])["revisionModel"]), all, packages, func(id string) (object, error) {
		path, _, err := target(base, []string{"show", id})
		if err != nil {
			return nil, invalidReply
		}
		data, _, err := proofRead(ctx, c, base+path, policy)
		if err != nil {
			return nil, err
		}
		return unpack(data), nil
	})
}
func ordinaryBinding(ctx context.Context, c *http.Client, base, name string, caps []byte, policy DiscoveryFields, targetID ...string) (object, error) {
	all, e := readCoreInventory(ctx, c, base, caps, policy)
	if e != nil {
		return nil, e
	}
	points, e := ordinaryClosure(name, all)
	durable := false
	scope := obj(unpack(caps)["scope"])
	unversioned := scope["revisionModel"] == "unversioned" && scope["provenance"] == false
	if e != nil && (name == "show" || name == "list") && (unversioned || scope["revisionModel"] == "versioned") {
		for _, row := range all {
			if obj(row["body"])["memberName"] == name && row["type"] == "Operation" && durableDefinition(row) && (unversioned || row["provenance"] != nil) && obj(row["body"])["packageAuthority"] == obj(member("sys/packages/core")["body"])["packageAuthority"] {
				durable = true
				break
			}
		}
		if durable {
			points, e = readDurable(ctx, c, base, name, caps, policy, all)
		}
	}
	if e != nil || points == nil {
		return nil, e
	}
	core := points["sys/packages/core"]
	if durable {
		for _, p := range points {
			if p["type"] == "Package" && obj(p["body"])["name"] == "core" {
				core = p
			}
		}
	} else if !reflect.DeepEqual(core, member("sys/packages/core")) {
		data, _, err := proofRead(ctx, c, base+"sys/packages/core", policy)
		if err != nil {
			return nil, err
		}
		pin := obj(unpack(data)["id"])["rev"]
		if str(pin) == "" {
			return nil, invalidReply
		}
		obj(core["id"])["rev"] = pin
	}
	var proofErr error
	if !verifyPointsForScope(base, points, durable && unversioned, func(address string) ([]byte, error) {
		raw, _, err := proofRead(ctx, c, address, policy)
		proofErr = err
		return raw, err
	}) {
		if proofErr != nil {
			return nil, proofErr
		}
		return nil, errors.New("unverified installed Core points")
	}
	// A sibling may gain an alias or change its mount while point proofs
	// are in flight. Recompute placement against a fresh inventory and keep
	// the exact Core and Model points that passed both reads.
	if durable {
		fresh, err := readCoreInventory(ctx, c, base, caps, policy)
		if err != nil {
			return nil, err
		}
		current, err := readDurable(ctx, c, base, name, caps, policy, fresh)
		if err != nil {
			return nil, err
		}
		if !reflect.DeepEqual(current, points) {
			return nil, invalidReply
		}
	}
	address := str(obj(obj(obj(core["body"])["members"])[name])["id"])
	if len(targetID) > 0 {
		if address != targetID[0] {
			return nil, invalidReply
		}
	} else if name != "show" && name != "list" && address != "sys/packages/core/"+name {
		return nil, invalidReply
	}
	member := obj(points[address]["body"])
	if member == nil || member["memberName"] != name {
		return nil, invalidReply
	}
	return points[address], nil
}

// Application is a single validated ordinary command. Construction does
// not access a workspace, consult a provider or make a request.
type Application struct {
	scan                       bool
	afterID                    string
	RenderShow, MarkdownShow   bool
	TerminalList, MarkdownList bool
	LinesList                  bool
	Page                       bool
	targets                    []showTarget
	name, id, pin              string
	Explicit                   bool
	Filters                    []FilterOperand
	Input                      string
	upload                     []byte
	args                       object
}

func PlanApplication(name string, operands []string, flags map[string]string, where ...string) (Application, error) {
	flags = maps.Clone(flags)
	a := Application{name: name, args: object{}}
	bad := func() error {
		return errors.New("invalid or unsupported BDP " + name + " arguments")
	}
	allowed := map[string]string{"export": "history data-only", "import": "file input conflict dry-run", "show": "target", "delete": "target if-revision dry-run if-affected cascade", "revisions": "target after limit", "list": "limit", "create": "id id-prefix authority type properties body", "update": "target if-revision properties replace-properties"}
	if _, ok := allowed[name]; !ok || len(where) > 0 && name != "list" {
		return Application{}, bad()
	}
	if name == "show" || name == "list" {
		sel := object{}
		for _, k := range []string{"include", "omit", "expand"} {
			if raw, ok := flags[k]; ok {
				var values []string
				if json.Unmarshal([]byte(raw), &values) != nil || len(values) == 0 {
					return Application{}, bad()
				}
				for _, val := range values {
					if val == "" || k != "expand" && !strings.HasPrefix(val, "/") {
						return Application{}, bad()
					}
				}
				sel[k] = values
				delete(flags, k)
			}
		}
		if len(sel) > 0 {
			a.args["select"] = sel
		}
	}
	if name == "list" {
		if scan, ok := flags["scan"]; ok {
			if scan != "true" {
				return Application{}, bad()
			}
			a.scan = true
			delete(flags, "scan")
		}
		if id, ok := flags["after-id"]; ok {
			if !a.scan {
				return Application{}, bad()
			}
			for segment := range strings.SplitSeq(id, "/") {
				if !validSegment(segment) {
					return Application{}, bad()
				}
			}
			a.afterID = id
			delete(flags, "after-id")
		}
		if v, ok := flags["include-system"]; ok {
			if v != "true" && v != "false" {
				return Application{}, bad()
			}
			a.args["includeSystem"] = v == "true"
			delete(flags, "include-system")
		}
	}
	if name == "create" || name == "update" {
		for _, field := range []string{"body", "metadata"} {
			many, one := "properties", "property"
			if field == "metadata" {
				many, one = "metadata", "metadata"
			}
			var edit any
			for _, key := range []string{many, "replace-" + many, "patch-" + many, "set-" + one, "unset-" + one} {
				v, has := flags[key]
				if !has {
					continue
				}
				if edit != nil || v == "" {
					return Application{}, bad()
				}
				delete(flags, key)
				if strings.HasPrefix(key, "set-") || strings.HasPrefix(key, "unset-") {
					var values []string
					if json.Unmarshal([]byte(v), &values) != nil || len(values) == 0 {
						return Application{}, bad()
					}
					m := object{}
					var patch []any
					for _, item := range values {
						k, value, pair := strings.Cut(item, "=")
						if k == "" || pair != strings.HasPrefix(key, "set-") {
							return Application{}, bad()
						}
						if _, dup := m[k]; dup {
							return Application{}, bad()
						}
						m[k] = value
						if !pair {
							patch = append(patch, object{"op": "remove", "path": "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(k)})
						}
					}
					if len(patch) > 0 {
						if name != "update" {
							return Application{}, bad()
						}
						edit = object{"kind": "jsonpatch", "operations": patch}
						continue
					}
					v = string(encode(m))
				}
				val, e := argumentJSON(v)
				if e != nil {
					return Application{}, bad()
				}
				if strings.HasPrefix(key, "patch-") {
					if name != "update" {
						return Application{}, bad()
					}
					edit = object{"kind": "jsonpatch", "operations": val}
					continue
				}
				if obj(val) == nil {
					return Application{}, bad()
				}
				if name == "create" {
					if strings.HasPrefix(key, "replace-") {
						return Application{}, bad()
					}
					edit = val
				} else {
					kind := "merge"
					if strings.HasPrefix(key, "replace-") {
						kind = "replace"
					}
					edit = object{"kind": kind, "value": val}
				}
			}
			if edit != nil {
				a.args[field] = edit
			}
		}
	}
	for key, value := range flags {
		if value == "" || !strings.Contains(" "+allowed[name]+" ", " "+key+" ") {
			return Application{}, bad()
		}
	}
	switch name {
	case "export":
		if v, ok := flags["data-only"]; ok {
			if v != "true" && v != "false" {
				return Application{}, bad()
			}
			if v == "true" && flags["history"] == "true" {
				return Application{}, errors.New("--history and --data-only cannot both be true")
			}
			a.args["dataOnly"] = v == "true"
		}
		if len(operands) != 0 || flags["history"] != "" && flags["history"] != "false" {
			return Application{}, bad()
		}
		if flags["history"] != "" {
			a.args["history"] = false
		}
		return a, nil
	case "import":
		for _, k := range []string{"file", "input"} {
			if source, ok := flags[k]; ok {
				operands = append(operands, source)
			}
		}
		if len(operands) == 0 {
			operands = []string{"-"}
		}
		if len(operands) != 1 || operands[0] == "" {
			return Application{}, bad()
		}
		a.Input = operands[0]
		if dry, ok := flags["dry-run"]; ok {
			if dry != "true" && dry != "false" {
				return Application{}, bad()
			}
			a.args["dryRun"] = dry
		}
		if conflict, ok := flags["conflict"]; ok {
			if conflict != "fail" && conflict != "skip" && conflict != "replace" {
				return Application{}, bad()
			}
			a.args["conflict"] = conflict
		}
		return a, nil
	case "show", "update", "delete", "revisions":
		if t, ok := flags["target"]; ok {
			if len(operands) != 0 {
				return Application{}, bad()
			}
			operands = []string{t}
		}
		if len(operands) == 0 || name != "show" && len(operands) != 1 {
			return Application{}, bad()
		}
		// Validate the entire sequence before discovery or any application I/O.
		for _, operand := range operands {
			id, pin, pinned := strings.Cut(operand, "@")
			if _, _, e := target("", []string{"show", id}); e != nil || strings.HasPrefix(operand, "--") || pinned && (pin == "" || name != "show") {
				return Application{}, bad()
			}
			if len(operands) > 1 {
				a.targets = append(a.targets, showTarget{id, pin})
			} else {
				a.id, a.pin = id, pin
			}
		}
		if name == "show" {
			return a, nil
		}
		if name == "revisions" {
			if limit, ok := flags["limit"]; ok {
				n, e := strconv.ParseUint(limit, 10, 32)
				if e != nil || n == 0 {
					return Application{}, bad()
				}
				a.args["limit"] = strconv.FormatUint(n, 10)
			}
			if after, ok := flags["after"]; ok {
				a.args["after"] = after
			}
			return a, nil
		}
		if name == "delete" {
			if token, has := flags["if-affected"]; has {
				if flags["dry-run"] != "false" {
					return Application{}, bad()
				}
				a.args["ifAffected"] = token
			}
			if v, has := flags["cascade"]; has {
				if v != "true" && v != "false" {
					return Application{}, bad()
				}
				a.args["cascade"] = v == "true"
			}
			switch flags["dry-run"] {
			case "", "true":
				a.args["dryRun"] = true
			case "false":
				a.args["dryRun"] = false
			default:
				return Application{}, bad()
			}
		}
		a.args["target"] = object{"id": a.id}
		if rev, has := flags["if-revision"]; has {
			a.args["ifRevision"] = rev
		}
	case "create":
		if len(operands) != 0 || flags["type"] == "" {
			return Application{}, bad()
		}
		a.args["type"] = flags["type"]
		if authority, ok := flags["authority"]; ok {
			a.args["authority"] = authority
		}
		if prefix, ok := flags["id-prefix"]; ok {
			if _, has := flags["id"]; has {
				return Application{}, errors.New("--id and --id-prefix are mutually exclusive")
			}
			a.args["requestedId"] = object{"kind": "prefix", "value": prefix}
		}
		if id, ok := flags["id"]; ok {
			if _, _, err := target("", []string{"show", id}); err != nil {
				return Application{}, bad()
			}
			a.args["requestedId"] = object{"kind": "exact", "value": id}
		}
	case "list":
		if len(where) > 0 {
			terms, err := parseWhere(where)
			if err != nil {
				return Application{}, errors.New("invalid --where comparison, expected PATH OP JSON")
			}
			a.args["where"] = terms
		}
		if len(operands) != 0 {
			return Application{}, bad()
		}
		if limit, ok := flags["limit"]; ok {
			n, err := strconv.ParseUint(limit, 10, 32)
			if err != nil {
				return Application{}, bad()
			}
			a.args["limit"] = json.Number(strconv.FormatUint(n, 10))
		}
	}
	if body, ok := flags["body"]; ok {
		if a.args["body"] != nil || !bdpbead.UniqueJSON([]byte(body)) || unpack([]byte(body)) == nil {
			return Application{}, bad()
		}
		a.args["body"] = unpack([]byte(body))
	}
	if name == "update" && a.args["body"] == nil && a.args["metadata"] == nil {
		return Application{}, bad()
	}
	if !conforms(name+".arguments", unpack(encode(a.args))) {
		return Application{}, bad()
	}
	return a, nil
}

// Execute verifies the visible member before choosing a route. There is
// no second application request after a refusal or unknown settlement.
func proofFailure(err error, out io.Writer) (int, error) {
	var problem *proofProblem
	if errors.As(err, &problem) {
		if _, e := out.Write(problem.raw); e != nil {
			return 5, e
		}
		return statusExit(problem.status), nil
	}
	return 5, err
}

func (a Application) Execute(ctx context.Context, c *http.Client, base string, raw []byte, out io.Writer) (int, error) {
	var caps readCapabilities
	policy, err := DiscoveryPolicy(raw)
	if err != nil || !ValidCapabilities(raw) || json.Unmarshal(raw, &caps) != nil {
		return 5, invalidReply
	}
	if len(policy.reply) != 0 || len(policy.request) != 0 {
		return 3, errors.New("application metadata declarations unsupported")
	}
	descriptor, err := ordinaryBinding(ctx, c, base, a.name, raw, policy)
	if err != nil {
		return proofFailure(err, out)
	}
	member := obj(descriptor["body"])
	installed := descriptor != nil
	if a.LinesList && (a.name != "list" || installed || a.Page || a.MarkdownList) {
		return 3, errors.New("JSONL requires intrinsic List")
	}
	if (a.Page || a.MarkdownList) && (a.name != "list" || installed || obj(unpack(raw)["pages"]) == nil) {
		return 3, errors.New("intrinsic BDP List pages unavailable")
	}
	if len(a.Filters) > 0 {
		terms, e := listConditions(ctx, c, base, raw, policy, member, a.Filters)
		if e != nil {
			return 1, e
		}
		a.args["where"] = terms
		if !conforms("list.arguments", unpack(encode(a.args))) {
			return 1, badInput
		}
	}
	if a.name == "list" {
		limits := obj(member["limits"])
		if !installed {
			limits = obj(obj(unpack(raw)["intrinsics"])["list"])
		}
		if err := a.listWindow(limits, installed); err != nil {
			return 1, err
		}
	}
	if a.args["select"] != nil && a.name == "list" && (!installed || obj(member["limits"])["selector"] == false) {
		return 1, badInput
	}
	if a.args["select"] != nil && a.name == "show" && !a.Explicit && obj(a.args["select"])["expand"] != nil && obj(obj(unpack(raw)["intrinsics"])["show"])["expand"] != true {
		return 1, badInput
	}
	if a.Explicit && !installed && a.name != "import" && a.name != "export" {
		return 1, badInput
	}
	if a.name == "delete" {
		cmdSupports := obj(member["limits"])["ifAffected"] == true
		if a.args["ifAffected"] != nil && !cmdSupports {
			return 1, badInput
		}
	}
	if a.MarkdownShow && (a.Explicit || len(a.targets) > 0) {
		return 1, badInput
	}
	if len(a.targets) == 0 {
		return a.executeOne(ctx, c, base, raw, out, caps, descriptor)
	}
	// Resolve the binding once. Each read retains its own status and payload,
	// including a missing pin or retired resource. Never coalesce duplicates.
	var presentation bytes.Buffer
	rows := make([]json.RawMessage, 0, len(a.targets))
	exit := 0
	for _, ref := range a.targets {
		a.id, a.pin = ref.id, ref.pin
		var buf bytes.Buffer
		code, err := a.executeOne(ctx, c, base, raw, &buf, caps, descriptor)
		if err != nil {
			return code, err
		}
		exit = max(exit, code)
		if a.RenderShow {
			if code != 0 {
				label := ref.id
				if ref.pin != "" {
					label += "@" + ref.pin
				}
				presentation.WriteString(terminalField(label) + "  " + terminalField(strings.TrimSpace(buf.String())) + "\n")
			} else {
				presentation.Write(buf.Bytes())
			}
			continue
		}
		if !json.Valid(buf.Bytes()) {
			return 5, invalidReply
		}
		rows = append(rows, json.RawMessage(buf.Bytes()))
	}
	if a.RenderShow {
		if _, err := presentation.WriteTo(out); err != nil {
			return 5, err
		}
		return exit, nil
	}
	if err := json.NewEncoder(out).Encode(rows); err != nil {
		return 5, err
	}
	return exit, nil
}

type showTarget struct{ id, pin string }

func (a Application) executeOne(ctx context.Context, c *http.Client, base string, raw []byte, out io.Writer, caps readCapabilities, descriptor object) (int, error) {
	member := obj(descriptor["body"])
	installed := descriptor != nil
	var err error
	if a.name == "show" && a.Explicit {
		a.args = maps.Clone(a.args)
		a.args["target"] = object{"id": a.id}
		if a.pin != "" {
			obj(a.args["target"])["rev"] = a.pin
		}
	}

	cmd := wireCommand{media: jsonMedia, method: "GET", membership: obj(member["limits"])["ifAffected"] == true}
	if installed && a.args["where"] != nil && !allowsTerms(member, a.args["where"]) {
		return 1, errors.New("installed BDP List does not support this filter")
	}
	switch {
	case a.name == "export" || a.name == "import":
		transfer, exit, e := a.transfer(caps)
		if e != nil {
			return exit, e
		}
		cmd = transfer
	case a.name == "revisions":
		if caps.Intrinsics["revisions"] == nil || caps.Scope.RevisionModel != "versioned" {
			return 3, errors.New("BDP revisions unavailable")
		}
		p, _, e := target(base, []string{"show", a.id})
		if e != nil {
			return 1, e
		}
		cmd.path = p + "/-/revisions"
		sep := "?"
		for _, key := range []string{"limit", "after"} {
			if v := str(a.args[key]); v != "" {
				cmd.path += sep + key + "=" + intrinsicScalar(v)
				sep = "&"
			}
		}
		cmd.args = []string{a.id}
	case a.name == "show" && !a.Explicit:
		if a.MarkdownShow || a.RenderShow {
			cmd.media = mdMedia
		}
		cmd.path, _, err = target(base, []string{"show", a.id})
		if err != nil {
			return 1, err
		}
		if a.pin != "" {
			cmd.path += "?revision=" + intrinsicScalar(a.pin)
		}
		if sel := a.args["select"]; sel != nil {
			sep := "?"
			if a.pin != "" {
				sep = "&"
			}
			cmd.path += sep + "select=" + url.QueryEscape(string(encode(sel)))
		}
		cmd.args = []string{a.id, a.pin}
	case !installed && a.name == "list":
		cmd.path = "-/list"
		if a.LinesList {
			cmd.media = linesMedia
		}
		if a.MarkdownList {
			cmd.media = mdMedia
		}
		if a.Page {
			cmd.media = pageMedia
		}
		sep := "?"
		if terms, ok := a.args["where"].([]any); ok {
			query, err := intrinsicComparisons(terms)
			if err != nil {
				return 1, err
			}
			cmd.path += "?" + query
			sep = "&"
		}
		if a.scan {
			cmd.path += sep + "orderById=true"
			sep = "&"
			if a.afterID != "" {
				cmd.path += "&afterId=" + intrinsicScalar(a.afterID)
			}
		}
		if n, ok := a.args["limit"].(json.Number); ok {
			cmd.path += sep + "limit=" + n.String()
			sep = "&"
		}
		if include, ok := a.args["includeSystem"].(bool); ok {
			cmd.path += sep + "includeSystem=" + strconv.FormatBool(include)
		}
	case !installed || caps.Intrinsics["call"] == nil:
		return 3, errors.New("installed Core operation unavailable")
	default:
		cmd.method, cmd.content, cmd.call = "POST", jsonMedia, a.name
		path, _, e := target(base, []string{"show", rowID(descriptor)})
		if e != nil {
			return 5, invalidReply
		}
		cmd.path = path + "/-/call"
		cmd.payload = encode(object{"arguments": a.args, "outputFormat": "json"})
	}
	if cmd.call != "" && (a.RenderShow || a.TerminalList) {
		var result bytes.Buffer
		status, e := exchangeWorkspace(ctx, c, base, &result, cmd, raw, caps, a.name)
		if e != nil {
			return status, e
		}
		outcome := obj(unpack(result.Bytes())["outcome"])
		if status != 0 || outcome["kind"] != "success" {
			if _, e = io.WriteString(out, terminalField(strings.TrimSpace(result.String()))+"\n"); e != nil {
				return 5, e
			}
			return status, nil
		}
		if a.name == "list" {
			e = renderIntrinsicList(out, encode(outcome["value"]))
		} else {
			e = renderResource(out, obj(outcome["value"]))
		}
		if e != nil {
			return 5, e
		}
		return 0, nil
	}
	if cmd.media == mdMedia && a.RenderShow {
		var result bytes.Buffer
		status, err := exchangeWorkspace(ctx, c, base, &result, cmd, raw, caps, a.name)
		if err != nil {
			return status, err
		}
		if status != 0 {
			if _, err = result.WriteTo(out); err != nil {
				return 5, err
			}
			return status, nil
		}
		row, ok := resourceFrontMatter(result.Bytes())
		if !ok {
			return 5, invalidReply
		}
		if err = renderResource(out, row); err != nil {
			return 5, err
		}
		return 0, nil
	}
	if a.TerminalList && !a.LinesList && !a.Page && a.name == "list" && !installed {
		var result bytes.Buffer
		status, err := exchangeWorkspace(ctx, c, base, &result, cmd, raw, caps, a.name)
		if err != nil {
			return status, err
		}
		if status != 0 {
			if _, err = result.WriteTo(out); err != nil {
				return 5, err
			}
			return status, nil
		}
		data := result.Bytes()
		var next string
		if a.MarkdownList {
			front, ok := IndexFrontMatter(data)
			if !ok {
				return 5, invalidReply
			}
			page := unpack(front)
			data = encode(page["items"])
			next = str(page["next"])
		}
		if next == "" || !bytes.Equal(data, []byte("[]")) {
			if err = renderIntrinsicList(out, data); err != nil {
				return 5, err
			}
		}
		if next != "" {
			if _, err = io.WriteString(out, "Next: "+terminalField(next)+"\n"); err != nil {
				return 5, err
			}
		}
		return 0, nil
	}
	return exchangeWorkspace(ctx, c, base, out, cmd, raw, caps, a.name)
}

// LoadBackup consumes a single bounded current file before any discovery or
// dispatch. Keep the original bytes, including numeric spelling and CRLF.
func (a *Application) LoadBackup(in io.Reader) error {
	if a.name != "import" || a.upload != nil {
		return invalidReply
	}
	data, err := io.ReadAll(io.LimitReader(in, (8<<20)+1))
	if err != nil {
		return err
	}
	if len(data) > 8<<20 || !currentBackup("", data, false, false) {
		return errors.New("expected a complete current BDP JSONL backup up to 8 MiB")
	}
	a.upload = data
	return nil
}

func (a Application) transfer(caps readCapabilities) (wireCommand, int, error) {
	offer := caps.Intrinsics[a.name]
	if offer == nil {
		return wireCommand{}, 3, errors.New("BDP transfer unavailable")
	}
	if a.name == "export" {
		if a.args["dataOnly"] == true && string(offer["dataOnly"]) != "true" {
			return wireCommand{}, 3, errors.New("BDP service does not offer --data-only export")
		}
		path, sep := "-/export", "?"
		for _, key := range []string{"history", "dataOnly"} {
			if a.args[key] != nil {
				path += sep + key + "=" + strconv.FormatBool(a.args[key] == true)
				sep = "&"
			}
		}
		return wireCommand{path: path, method: "GET", media: "application/jsonl", op: a.name}, 0, nil
	}
	if a.upload == nil {
		return wireCommand{}, 5, errors.New("missing current backup")
	}
	if !withinDataOffer(a.upload, offer) {
		return wireCommand{}, 3, errors.New("data-only import unavailable or exceeds advertised limits")
	}
	if string(offer["atomic"]) != "true" {
		return wireCommand{}, 3, errors.New("atomic BDP import unavailable")
	}
	for key, size := range map[string]int{"maxBytes": len(a.upload), "maxRecords": bytes.Count(a.upload, []byte("\n")) - 2} {
		if b, ok := offer[key]; ok {
			n, e := strconv.ParseUint(string(b), 10, 64)
			if e != nil || n == 0 {
				return wireCommand{}, 5, invalidReply
			}
			if uint64(size) > n {
				return wireCommand{}, 3, errors.New("backup exceeds advertised single import limit")
			}
		}
	}
	path, sep := "-/import", "?"
	for _, key := range []string{"conflict", "dryRun"} {
		if v := str(a.args[key]); v != "" {
			path += sep + key + "=" + v
			sep = "&"
		}
	}
	return wireCommand{path: path, method: "POST", media: jsonMedia, content: "application/jsonl", payload: a.upload, op: a.name}, 0, nil
}

// On a complete atomic current import each row has exactly one outcome.
// Conflicts refer to input positions, not the order of the conflict list.
func transferReport(cmd wireCommand, report object) bool {
	lines := bytes.Split(cmd.payload, []byte("\n"))
	if len(lines) < 3 {
		return false
	}
	records := lines[1 : len(lines)-2]
	counts := map[string]int{}
	for _, k := range []string{"acceptedThrough", "identities", "revisions"} {
		if _, has := report[k]; has {
			return false
		}
	}
	for _, k := range []string{"imported", "created", "updated", "unchanged", "skipped"} {
		token, ok := report[k].(json.Number)
		n, e := strconv.Atoi(string(token))
		if !ok || e != nil || n < 0 || n > len(records) {
			return false
		}
		counts[k] = n
	}
	if counts["imported"] != counts["created"]+counts["updated"]+counts["unchanged"] {
		return false
	}
	conflicts, ok := report["conflicts"].([]any)
	if !ok {
		return false
	}
	seen := map[int]bool{}
	for _, v := range conflicts {
		c := obj(v)
		o, _ := c["ordinal"].(json.Number)
		n, e := strconv.Atoi(string(o))
		if e != nil || n < 1 || n > len(records) || seen[n] {
			return false
		}
		seen[n] = true
		if _, has := c["id"]; has && rowID(c) != rowID(unpack(records[n-1])) {
			return false
		}
	}
	skip := strings.Contains(cmd.path, "conflict=skip")
	replace := strings.Contains(cmd.path, "conflict=replace")
	// A stopped atomic evaluation is still a completed report. Even
	// earlier records have zero applied counts after rollback.
	if !skip && !replace && len(conflicts) > 0 {
		return len(conflicts) == 1 && counts["imported"] == 0 && counts["skipped"] == 0
	}
	if counts["imported"]+counts["skipped"] != len(records) {
		return false
	}
	switch {
	case skip:
		return counts["updated"] == 0 && counts["skipped"] == len(conflicts)
	case replace:
		return counts["skipped"] == 0 && counts["updated"] == len(conflicts)
	default:
		return counts["updated"] == 0 && counts["skipped"] == 0 && len(conflicts) == 0
	}
}

// Parse values before separators so quoted text and nested JSON stay intact.
// Check each condition, including negation operands, against the resolved limits.
const whereSpace = " \t\r\n"

func whereValue(s string) (any, string, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil || !bdpbead.UniqueJSON([]byte(s[:dec.InputOffset()])) {
		return nil, "", badInput
	}
	return v, s[dec.InputOffset():], nil
}

func wherePath(s string) ([]any, string, error) {
	var path []any
	bracket := strings.HasPrefix(s, "[")
	for {
		if strings.HasPrefix(s, "[") {
			value, tail, err := whereValue(s[1:])
			key, ok := value.(string)
			if err != nil || !ok || !strings.HasPrefix(tail, "]") {
				return nil, "", badInput
			}
			path = append(path, key)
			s = tail[1:]
		} else {
			n := strings.IndexAny(s, ".["+whereSpace)
			if n <= 0 || !localName.MatchString(s[:n]) {
				return nil, "", badInput
			}
			path = append(path, s[:n])
			s = s[n:]
		}
		if strings.HasPrefix(s, "[") {
			continue
		}
		if !strings.HasPrefix(s, ".") {
			break
		}
		s = s[1:]
		if strings.HasPrefix(s, "[") {
			return nil, "", badInput
		}
	}
	if _, err := fieldPath(path); bracket || err != nil {
		path = append([]any{"body"}, path...)
	}
	if s == strings.TrimLeft(s, whereSpace) {
		return nil, "", badInput
	}
	return path, strings.TrimLeft(s, whereSpace), nil
}

func parseWhere(expressions []string) ([]any, error) {
	operators := map[string]string{"=": "eq", "!=": "ne", "<": "lt", "<=": "le", ">": "gt", ">=": "ge", "in": "in"}
	var terms []any
	for _, expr := range expressions {
		rest := strings.Trim(expr, whereSpace)
		for {
			neg := strings.HasPrefix(rest, "not ")
			if neg {
				rest = strings.TrimLeft(rest[3:], whereSpace)
			}
			path, tail, err := wherePath(rest)
			n := strings.IndexAny(tail, whereSpace)
			if err != nil || n <= 0 || operators[tail[:n]] == "" {
				return nil, badInput
			}
			op := operators[tail[:n]]
			value, after, err := whereValue(strings.TrimLeft(tail[n:], whereSpace))
			if err != nil {
				return nil, badInput
			}
			if _, ok := value.([]any); op == "in" && !ok {
				return nil, badInput
			}
			terms = append(terms, object{"kind": "compare", "field": path, "op": op, "value": value})
			if neg {
				terms[len(terms)-1] = object{"kind": "not", "condition": terms[len(terms)-1]}
			}
			if after == "" {
				break
			}
			join := strings.TrimLeft(after, whereSpace)
			if join == after || strings.IndexAny(join, whereSpace) != 3 || !strings.HasPrefix(join, "and") {
				return nil, badInput
			}
			rest = strings.TrimLeft(join[3:], whereSpace)
		}
	}
	return terms, nil
}

// Only inspect limits after validating the entire installed family and points.
func allowsComparisons(member object) bool {
	kinds, _ := obj(member["limits"])["conditions"].([]any)
	for _, kind := range kinds {
		if kind == "compare" {
			return true
		}
	}
	return false
}

func intrinsicComparisons(terms []any) (string, error) {
	seen := map[string]bool{}
	parts := make([]string, 0, len(terms))
	unavailable := errors.New("intrinsic BDP List requires distinct direct body scalar equalities for --where")
	for _, term := range terms {
		m := obj(term)
		if m["kind"] == "is-type" {
			ref := obj(m["type"])
			if m["match"] != "exact" || ref["authority"] != nil || seen[""] {
				return "", unavailable
			}
			seen[""] = true
			parts = append(parts, "type="+url.QueryEscape(str(ref["type"])))
			continue
		}
		path, err := fieldPath(m["field"])
		if err != nil || m["op"] != "eq" || len(path) != 2 || path[0] != "body" || !localName.MatchString(path[1]) || seen[path[1]] {
			return "", unavailable
		}
		switch m["value"].(type) {
		case nil, bool, string, json.Number:
		default:
			return "", unavailable
		}
		seen[path[1]] = true
		parts = append(parts, "body."+path[1]+"="+intrinsicScalar(string(encode(m["value"]))))
	}
	return strings.Join(parts, "&"), nil
}

// Compare inline JSON schema objects independent of key order. Keep the
// original records for current and pinned point verification.
func equivalentDeclarations(expected, observed map[string]object) bool {
	for id, want := range expected {
		got := observed[id]
		if reflect.DeepEqual(want, got) {
			continue
		}
		if got == nil || got["type"] != "Operation" && got["type"] != "BeadType" || str(obj(got["id"])["rev"]) == "" || extensionRevision(got) != obj(got["id"])["rev"] {
			return false
		}
		a, b := unpack(encode(want)), unpack(encode(got))
		for _, row := range []object{a, b} {
			delete(obj(row["id"]), "rev")
			body := obj(row["body"])
			if row["type"] == "Operation" {
				md := obj(row["metadata"])
				// A peer can omit display text without changing the signature.
				if _, present := obj(got["body"])["about"]; !present {
					delete(body, "about")
				}
				if _, present := obj(got["metadata"])["extern.cli"]; !present {
					delete(md, "extern.cli")
				}
				if md["bdp.path"] == "core/"+str(body["memberName"]) {
					delete(md, "bdp.path")
				}
				switch body["memberName"] {
				case "list":
					if body["limitsFor"] != "0.2.3" || !conforms("ListLimits", body["limits"]) {
						return false
					}
					delete(body, "limits")
				case "delete":
					limits := obj(body["limits"])
					if _, ok := limits["ifAffected"].(bool); !ok {
						return false
					}
					delete(limits, "ifAffected")
				}
				if body["memberName"] != "delete" && body["memberName"] != "create" && body["memberName"] != "update" {
					if _, has := obj(got["body"])["atomic"]; !has {
						delete(body, "atomic")
					}
				}
				params, _ := obj(body["signature"])["parameters"].([]any)
				for _, raw := range params {
					param := obj(raw)
					delete(param, "about")
					if hints := obj(param["metadata"]); hints != nil && hasOnly(hints, "extern.cli") && obj(hints["extern.cli"]) != nil {
						delete(param, "metadata")
					}
				}
			}
			if !canonicalSchemas(body) {
				return false
			}
		}
		if !reflect.DeepEqual(a, b) {
			return false
		}
	}
	return true
}
func canonicalSchemas(v any) bool {
	switch m := v.(type) {
	case object:
		if m["kind"] == "inline" {
			raw := []byte(str(m["text"]))
			if !bdpbead.UniqueJSON(raw) || unpack(raw) == nil {
				return false
			}
			m["text"] = unpack(raw)
			return true
		}
		for _, x := range m {
			if !canonicalSchemas(x) {
				return false
			}
		}
	case []any:
		for _, x := range m {
			if !canonicalSchemas(x) {
				return false
			}
		}
	}
	return true
}

func allowsTerms(member object, raw any) bool {
	limits := obj(member["limits"])
	kinds, _ := limits["conditions"].([]any)

	terms, _ := raw.([]any)
	for _, v := range terms {
		m := obj(v)
		allowed := limits["conditions"] == nil
		for _, kind := range kinds {
			if kind == m["kind"] {
				allowed = true
			}
		}
		if !allowed {
			return false
		}
		if m["kind"] == "not" && !allowsTerms(member, []any{m["condition"]}) {
			return false
		}

	}
	return true
}

// Validate inline expressions before any network activity. Generated flags
// need live declarations, so their values are checked after discovery.
func (a *Application) SetFilters(filters []FilterOperand) error {
	for _, f := range filters {
		if f.Name == "where" {
			if _, err := parseWhere([]string{f.Value}); err != nil {
				return err
			}
		}
	}
	a.Filters = filters
	return nil
}

type FilterOperand struct{ Name, Value string }

func listConditions(ctx context.Context, c *http.Client, base string, caps []byte, policy DiscoveryFields, member object, operands []FilterOperand) ([]any, error) {
	var typ, authority string
	needProps := false
	for _, f := range operands {
		switch f.Name {
		case "type", "exact-type":
			if typ != "" {
				return nil, badInput
			}
			typ = f.Value
		case "authority":
			if authority != "" {
				return nil, badInput
			}
			authority = f.Value
		case "where":
		default:
			needProps = true
		}
	}
	if authority != "" && typ == "" {
		return nil, badInput
	}
	props := map[string][]object{}
	if needProps {
		selected := typ
		if selected == "" {
			ps, _ := obj(member["signature"])["parameters"].([]any)
			for _, param := range ps {
				p := obj(param)
				if p["name"] == "where" {
					selected = str(obj(obj(obj(p["metadata"])["extern.cli"])["filters"])["from"])
				}
			}
		}
		if selected == "" {
			return nil, badInput
		}
		raw, h, e := proofRead(ctx, c, base+"-/types", policy)
		if e != nil || !ValidInventory(base, "types", caps, raw, h.Values("Link")) {
			return nil, badInput
		}
		var types []object
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if d.Decode(&types) != nil {
			return nil, badInput
		}
		var bindings []object
		if strings.Contains(selected, "/") {
			bindings = bindingInventory(ctx, c, base, policy)
		}
		var found object
		rank := 0
		for _, t := range types {
			body := obj(t["body"])
			if t["type"] != "BeadType" || authority != "" && body["packageAuthority"] != authority {
				continue
			}
			path := str(body["memberName"])
			score := 0
			if selected == path || strings.HasSuffix(path, "/"+selected) {
				score = 1
			}
			for _, pkg := range bindings {
				b := obj(pkg["body"])
				if selected == str(b["name"])+"/"+path && b["packageAuthority"] == body["packageAuthority"] && str(obj(obj(b["members"])[path])["id"]) == rowID(t) && reflect.DeepEqual(b["definition"], body["definition"]) {
					score = 2
				}
			}
			if selected == rowID(t) {
				score = 3
			}
			if score > rank {
				rank = score
				found = t
			} else if score == rank {
				found = nil
			}
		}
		if found == nil {
			return nil, badInput
		}
		seen := map[string]bool{}
		var visit func(object)
		visit = func(t object) {
			if seen[rowID(t)] {
				return
			}
			seen[rowID(t)] = true
			body := obj(t["body"])
			fields, _ := obj(body["bodySchema"])["properties"].([]any)
			for _, f := range fields {
				field := obj(f)
				k := str(field["name"])
				name := dashed(k)
				hints, _ := obj(obj(field["metadata"])["extern.cli"])["filters"].([]any)
				if len(hints) == 0 {
					hints = []any{object{"flag": name, "op": "eq", "arm": "compare"}}
				}
				for _, rawHint := range hints {
					hint := obj(rawHint)
					if hint["arm"] != "compare" {
						continue
					}
					key := str(hint["flag"])
					props[key] = append(props[key], object{"property": k, "op": hint["op"], "type": field["type"]})
				}
			}
			parents, _ := body["supertypes"].([]any)
			for _, parent := range parents {
				for _, candidate := range types {
					b := obj(candidate["body"])
					if b["memberName"] == obj(parent)["memberName"] && b["packageAuthority"] == obj(parent)["authority"] {
						visit(candidate)
					}
				}
			}
		}
		visit(found)
	}
	var terms []any
	for _, f := range operands {
		switch f.Name {
		case "where":
			more, e := parseWhere([]string{f.Value})
			if e != nil {
				return nil, e
			}
			terms = append(terms, more...)
		case "authority":
			continue
		case "type", "exact-type":
			ref := object{"type": typ}
			if authority != "" {
				ref["authority"] = authority
			}
			match := "is-a"
			if f.Name == "exact-type" {
				match = "exact"
			}
			terms = append(terms, object{"kind": "is-type", "type": ref, "match": match})
		default:
			if len(props[f.Name]) != 1 {
				return nil, badInput
			}
			p := props[f.Name][0]
			t := obj(p["type"])
			rule := metadataType(t)
			if rule == nil || t["kind"] != "scalar" {
				return nil, badInput
			}
			var v any = f.Value
			if t["of"] != "string" {
				value, e := argumentJSON(f.Value)
				if e != nil {
					return nil, e
				}
				v = value
			}
			if !rule(v) {
				return nil, badInput
			}
			terms = append(terms, object{"kind": "compare", "field": []any{"body", p["property"]}, "op": p["op"], "value": v})
		}
	}
	return terms, nil
}

// Intrinsic List has no verified presentation roles. Preserve the complete
// reference and label all other returned fields without guessing a title.
func renderIntrinsicList(out io.Writer, data []byte) error {
	var rows []object
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if dec.Decode(&rows) != nil || rows == nil {
		return invalidReply
	}
	if len(rows) == 0 {
		_, err := io.WriteString(out, "No results.\n")
		return err
	}
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if _, err := io.WriteString(table, "ID\tType\tFields\n"); err != nil {
		return err
	}
	for _, row := range rows {
		id, typ := rowID(row), str(row["type"])
		if id == "" || typ == "" {
			return invalidReply
		}
		if len(obj(row["id"])) == 1 {
			delete(row, "id")
		}
		delete(row, "type")
		if _, err := io.WriteString(table, terminalField(id)+"\t"+terminalField(typ)+"\t"+terminalField(string(encode(row)))+"\n"); err != nil {
			return err
		}
	}
	return table.Flush()
}

func terminalField(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			q := strconv.QuoteRuneToASCII(r)
			b.WriteString(q[1 : len(q)-1])
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func renderResource(out io.Writer, row object) error {
	const rule = "----------------------------------------\n"
	var b strings.Builder
	b.WriteString(rule)
	for _, key := range []string{"id", "type"} {
		b.WriteString(key + ": " + terminalField(string(encode(row[key]))) + "\n")
		delete(row, key)
	}
	data, err := json.MarshalIndent(row, "", "  ")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(data), "\n") {
		b.WriteString(terminalField(line) + "\n")
	}
	b.WriteString(rule)
	_, err = io.WriteString(out, b.String())
	return err
}

// CoreHelp is display information from the same verified installation that
// dispatch checks. Missing support and failed verification remain distinct.
type CoreHelp struct {
	Short, Long          string
	Parameters           map[string]string
	MaxLimit             string
	Selector, IfAffected bool
	Compare, Not, IsType bool
}

// ReadCoreHelp performs only discovery and point reads. It cannot call an operation.
func ReadCoreHelp(ctx context.Context, c *http.Client, base, name string, caps []byte) (*CoreHelp, error) {
	policy, err := DiscoveryPolicy(caps)
	if err != nil || len(policy.request) != 0 || len(policy.reply) != 0 {
		return nil, invalidReply
	}
	if obj(obj(unpack(caps)["intrinsics"])["call"]) == nil {
		return nil, nil
	}
	row, err := ordinaryBinding(ctx, c, base, name, caps, policy)
	if err != nil || row == nil {
		return nil, err
	}
	return coreHelp(row), nil
}

func coreHelp(row object) *CoreHelp {
	body := obj(row["body"])
	limits := obj(body["limits"])
	hints := obj(obj(row["metadata"])["extern.cli"])
	info := &CoreHelp{Short: simpleText(str(body["about"])), Long: simpleText(str(hints["longHelp"])), Parameters: map[string]string{}, Selector: limits["selector"] != false, IfAffected: limits["ifAffected"] == true}
	// Keep displayed filter flags aligned with invocation on this installation.
	info.Compare = allowsTerms(body, []any{object{"kind": "compare"}})
	info.Not = allowsTerms(body, []any{object{"kind": "not", "condition": object{"kind": "compare"}}})
	info.IsType = allowsTerms(body, []any{object{"kind": "is-type"}})
	if n, ok := limits["maxResultSize"].(json.Number); ok {
		info.MaxLimit = n.String()
	}
	params, _ := obj(body["signature"])["parameters"].([]any)
	for _, raw := range params {
		p := obj(raw)
		if text := simpleText(str(p["about"])); text != "" {
			info.Parameters[dashed(str(p["name"]))] = strings.ReplaceAll(text, "`", "'")
		}
	}
	return info
}

// listWindow applies only the selected binding's ceiling. Page size bounds
// delivery and cannot authorize a larger logical result.
func (a Application) listWindow(limits object, installed bool) error {
	if raw, ok := limits["maxResultSize"]; ok {
		ceiling, err := keyFor(raw, true)
		if err != nil || ceiling.num == nil || !ceiling.num.IsInt() || ceiling.num.Sign() <= 0 {
			return invalidReply
		}
		if n, ok := a.args["limit"]; ok {
			requested, err := keyFor(n, true)
			if err != nil || requested.num == nil || requested.num.Cmp(ceiling.num) > 0 {
				return errors.New("requested limit exceeds maxResultSize")
			}
		}
	}
	if !a.scan || !installed {
		return nil
	}
	if limits["sort"] == false {
		return errors.New("installed List does not support ID ordering")
	}
	field := []any{"id", "id"}
	a.args["sort"] = []any{object{"field": field, "direction": "asc"}}
	if a.afterID != "" {
		terms, _ := a.args["where"].([]any)
		a.args["where"] = append(terms, object{"kind": "compare", "field": field, "op": "gt", "value": a.afterID})
	}
	if !conforms("list.arguments", unpack(encode(a.args))) {
		return badInput
	}
	return nil
}
