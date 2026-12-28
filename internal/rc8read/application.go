package rc8read

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/steveyegge/beads/internal/bdpbead"
)

// The alternate projection is the 22 public Model and Core descriptors
// from the independently reviewed inline installation of the same two
// package documents. SHA-256 over encoding/json's ID-keyed map, including
// IDs, revisions, signatures, metadata and limits. No extension is trusted.
const inlineProjection = "7508f022a5b9a1faf15bd03b84c08c1d858d3ab67a8dd796f5344f7fcb668d14"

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
	if visible != 1 || len(expected) != len(observed) || !reflect.DeepEqual(expected, observed) && shaHex(encode(observed)) != inlineProjection {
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", jsonMedia)
	req.Header.Set("BDP-Version", wire811)
	// #nosec G704 -- fixed or verified relative paths under the saved base, redirects disabled.
	res, err := c.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = res.Body.Close() }()
	h := res.Header
	mt, p, e := mime.ParseMediaType(h.Get("Content-Type"))
	if e != nil || p["bdp"] != "" || len(h.Values("Content-Type")) != 1 || len(h.Values("BDP-Version")) != 1 || h.Get("BDP-Version") != wire811 {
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
	if mt != jsonMedia || policy.CheckReply(h) != nil || !finalLinks(h.Values("Link")) {
		return nil, nil, invalidReply
	}
	return body, h, nil
}

func ordinaryBinding(ctx context.Context, c *http.Client, base, name string, caps []byte, policy DiscoveryFields) (bool, error) {
	var all []object
	for _, index := range []string{"operations", "types"} {
		raw, h, e := proofRead(ctx, c, base+"-/"+index, policy)
		if e != nil {
			return false, e
		}
		if !ValidInventory(base, index, caps, raw, h.Values("Link")) {
			return false, errors.New("invalid or incomplete " + index)
		}
		var rows []object
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if dec.Decode(&rows) != nil {
			return false, invalidReply
		}
		all = append(all, rows...)
	}
	points, e := ordinaryClosure(name, all)
	if e != nil || points == nil {
		return false, e
	}
	var proofErr error
	if !verifyPoints(base, points, func(address string) ([]byte, error) {
		raw, _, err := proofRead(ctx, c, address, policy)
		proofErr = err
		return raw, err
	}) {
		if proofErr != nil {
			return false, proofErr
		}
		return false, errors.New("unverified installed Core points")
	}
	return true, nil
}

// Application is a single validated ordinary command. Construction does
// not access a workspace, consult a provider or make a request.
type Application struct {
	name, id, pin string
	Input         string
	upload        []byte
	args          object
}

func PlanApplication(name string, operands []string, flags map[string]string) (Application, error) {
	a := Application{name: name, args: object{}}
	bad := func() (Application, error) {
		return Application{}, errors.New("invalid or unsupported BDP " + name + " arguments")
	}
	allowed := map[string]string{"export": "history", "import": "file input conflict dry-run", "show": "target", "delete": "target if-revision dry-run", "revisions": "target after limit", "list": "limit", "create": "id authority type properties body", "update": "target if-revision properties"}
	if _, ok := allowed[name]; !ok {
		return bad()
	}
	for key, value := range flags {
		if value == "" || !strings.Contains(" "+allowed[name]+" ", " "+key+" ") {
			return bad()
		}
	}
	switch name {
	case "export":
		if len(operands) != 0 || flags["history"] != "" && flags["history"] != "false" {
			return bad()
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
		if len(operands) != 1 || operands[0] == "" {
			return bad()
		}
		a.Input = operands[0]
		if dry, ok := flags["dry-run"]; ok {
			if dry != "true" && dry != "false" {
				return bad()
			}
			a.args["dryRun"] = dry
		}
		if conflict, ok := flags["conflict"]; ok {
			if conflict != "fail" && conflict != "skip" && conflict != "replace" {
				return bad()
			}
			a.args["conflict"] = conflict
		}
		return a, nil
	case "show", "update", "delete", "revisions":
		if t, ok := flags["target"]; ok {
			if len(operands) != 0 {
				return bad()
			}
			operands = []string{t}
		}
		if len(operands) != 1 || strings.HasPrefix(operands[0], "--") {
			return bad()
		}
		id, pin, pinned := strings.Cut(operands[0], "@")
		if _, _, e := target("", []string{"show", id}); e != nil || pinned && (pin == "" || name != "show") {
			return bad()
		}
		a.id, a.pin = id, pin
		if name == "show" {
			return a, nil
		}
		if name == "revisions" {
			if limit, ok := flags["limit"]; ok {
				n, e := strconv.ParseUint(limit, 10, 32)
				if e != nil || n == 0 {
					return bad()
				}
				a.args["limit"] = strconv.FormatUint(n, 10)
			}
			if after, ok := flags["after"]; ok {
				a.args["after"] = after
			}
			return a, nil
		}
		if name == "delete" {
			switch flags["dry-run"] {
			case "", "true":
				a.args["dryRun"] = true
			case "false":
				a.args["dryRun"] = false
			default:
				return bad()
			}
		}
		a.args["target"] = object{"id": id}
		if rev, has := flags["if-revision"]; has {
			a.args["ifRevision"] = rev
		}
	case "create":
		if len(operands) != 0 || flags["type"] == "" {
			return bad()
		}
		a.args["type"] = flags["type"]
		if authority, ok := flags["authority"]; ok {
			a.args["authority"] = authority
		}
		if id, ok := flags["id"]; ok {
			if _, _, err := target("", []string{"show", id}); err != nil {
				return bad()
			}
			a.args["requestedId"] = object{"kind": "exact", "value": id}
		}
	case "list":
		if len(operands) != 0 {
			return bad()
		}
		if limit, ok := flags["limit"]; ok {
			n, err := strconv.ParseUint(limit, 10, 32)
			if err != nil {
				return bad()
			}
			a.args["limit"] = json.Number(strconv.FormatUint(n, 10))
		}
	}
	value, present := flags["properties"]
	if body, ok := flags["body"]; ok {
		if present {
			return bad()
		}
		value, present = body, true
	}
	if present {
		raw := []byte(value)
		if !bdpbead.UniqueJSON(raw) || unpack(raw) == nil {
			return bad()
		}
		a.args["body"] = json.RawMessage(raw)
		if name == "update" {
			a.args["body"] = object{"kind": "merge", "value": json.RawMessage(raw)}
		}
	} else if name == "update" {
		return bad()
	}
	if !conforms(name+".arguments", unpack(encode(a.args))) {
		return bad()
	}
	return a, nil
}

// Execute verifies the visible member before choosing a route. There is
// no second application request after a refusal or unknown settlement.
func (a Application) Execute(ctx context.Context, c *http.Client, base string, raw []byte, out io.Writer) (int, error) {
	var caps readCapabilities
	policy, err := DiscoveryPolicy(raw)
	if err != nil || !ValidCapabilities(raw) || json.Unmarshal(raw, &caps) != nil {
		return 5, invalidReply
	}
	if len(policy.reply) != 0 || len(policy.request) != 0 {
		return 3, errors.New("application metadata declarations unsupported")
	}
	installed, err := ordinaryBinding(ctx, c, base, a.name, raw, policy)
	if err != nil {
		var problem *proofProblem
		if errors.As(err, &problem) {
			if _, e := out.Write(problem.raw); e != nil {
				return 5, e
			}
			return statusExit(problem.status), nil
		}
		return 5, err
	}
	cmd := wireCommand{media: jsonMedia, method: "GET"}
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
	case a.name == "show":
		cmd.path, _, err = target(base, []string{"show", a.id})
		if err != nil {
			return 1, err
		}
		if a.pin != "" {
			cmd.path += "?revision=" + intrinsicScalar(a.pin)
		}
		cmd.args = []string{a.id, a.pin}
	case !installed && a.name == "list":
		cmd.path = "-/list"
		if n, ok := a.args["limit"].(json.Number); ok {
			cmd.path += "?limit=" + n.String()
		}
	case !installed || caps.Intrinsics["call"] == nil:
		return 3, errors.New("installed Core operation unavailable")
	default:
		cmd.method, cmd.content, cmd.call = "POST", jsonMedia, a.name
		cmd.path = "sys/packages/core/" + a.name + "/-/call"
		cmd.payload = encode(object{"arguments": a.args, "outputFormat": "json"})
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
		path := "-/export"
		if a.args["history"] != nil {
			path += "?history=false"
		}
		return wireCommand{path: path, method: "GET", media: "application/jsonl", op: a.name}, 0, nil
	}
	if a.upload == nil {
		return wireCommand{}, 5, errors.New("missing current backup")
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
