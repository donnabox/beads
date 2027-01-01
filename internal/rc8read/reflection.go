package rc8read

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"unicode"

	"github.com/steveyegge/beads/internal/bdpbead"
)

// Reflected commands are valid for one discovery cut only.
type Reflected struct {
	Words         []string
	Modes         map[string]Reflected
	row           object
	About, Long   string
	Hidden        bool
	Parameters    []Parameter
	base, address string
	client        *http.Client
	caps          []byte
	success       scalarRule
}
type Parameter struct {
	Name, About, Short, File string
	Flags                    []string
	Required, Hidden         bool
	Positional               bool
	schema                   object
	rule                     scalarRule
}

func dashed(s string) string {
	var b strings.Builder
	var prev rune
	for _, r := range s {
		if (unicode.IsLower(prev) || unicode.IsDigit(prev)) && unicode.IsUpper(r) {
			b.WriteByte('-')
		}
		b.WriteRune(unicode.ToLower(r))
		prev = r
	}
	return b.String()
}

func simpleText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
}

var flagName = regexp.MustCompile("^[a-z0-9][a-z0-9-]*$")

func placements(raw any) [][]string {
	list, _ := raw.([]any)
	var paths [][]string
	for _, v := range list {
		p := obj(v)
		words, _ := p["words"].([]any)
		if _, ok := p["outside"].(bool); !ok || len(p) != 2 || len(words) == 0 {
			return nil
		}
		var path []string
		for _, item := range words {
			w := str(item)
			if !commandWord(w) {
				return nil
			}
			path = append(path, w)
		}
		paths = append(paths, path)
	}
	return paths
}

func parameters(signature object, safe bool) ([]Parameter, bool) {
	var result []Parameter
	positional := false
	shorts := map[string]bool{"h": true}
	seen := map[string]bool{"help": true, "select": true, "output-mode": true, "output-format": true, "request-metadata": true, "scope": true}
	names := map[string]bool{}
	params, ok := signature["parameters"].([]any)
	if !ok {
		return nil, false
	}
	for _, v := range params {
		p := obj(v)
		name := str(p["name"])
		hints := obj(obj(p["metadata"])["extern.cli"])
		if name == "" || names[name] || hints != nil && !hasOnly(hints, "flag aliases hidden positional source short") {
			return nil, false
		}
		names[name] = true
		param := Parameter{Name: name, About: simpleText(str(p["about"])), Required: p["required"] == true, Hidden: hints["hidden"] == true, schema: obj(p["type"]), rule: resultRule(obj(p["type"]), 0)}
		text := param.schema["kind"] == "scalar" && param.schema["of"] == "string"
		if raw, exists := hints["short"]; exists {
			s := str(raw)
			if len(s) != 1 || s[0] < 'a' || s[0] > 'z' || shorts[s] {
				return nil, false
			}
			shorts[s] = true
			param.Short = s
		}
		if source, exists := hints["source"]; exists {
			param.File = str(obj(source)["file"])
			if !text || len(obj(source)) != 1 || param.File == "" {
				return nil, false
			}
		}
		if pos, exists := hints["positional"]; exists {
			if pos != json.Number("0") || positional || !(len(params) == 1 && param.CSV() || text && str(hints["flag"]) != "") {
				return nil, false
			}
			param.Positional = true
			positional = true
		}
		if param.rule == nil {
			// Safe operations may omit optional operands with unsupported codecs.
			// Keep them in help and reject explicit values before dispatch.
			if !safe || p["required"] != false || obj(p["type"]) == nil {
				return nil, false
			}
			if name == "select" && hints == nil {
				continue
			}
		}
		key := dashed(name)
		if _, ok := hints["flag"]; ok {
			key = str(hints["flag"])
		}
		param.Flags = []string{key}
		aliases, _ := hints["aliases"].([]any)
		for _, a := range aliases {
			param.Flags = append(param.Flags, str(a))
		}
		if param.File != "" {
			param.Flags = append(param.Flags, param.File)
		}
		for _, f := range param.Flags {
			if !flagName.MatchString(f) || seen[f] {
				return nil, false
			}
			seen[f] = true
		}
		result = append(result, param)
	}
	return result, true
}

// Read a complete binding inventory only when an Operation lacks placement.
// Never derive an address from the binding, member name or command spelling.
// Finish the entire visible cut before resolving collisions or reading
// points. A later page can invalidate an apparently unique command.
func reflectedInventory(ctx context.Context, c *http.Client, base, route string, caps []byte, policy DiscoveryFields) ([]byte, error) {
	ceiling := ^uint64(0)
	if pages := obj(unpack(caps)["pages"]); pages != nil {
		k, e := keyFor(pages["maxPageSize"], true)
		if e != nil || k.num == nil || !k.num.IsInt() || k.num.Sign() <= 0 {
			return nil, invalidReply
		}
		if k.num.Num().IsUint64() {
			ceiling = k.num.Num().Uint64()
		}
	}
	address := base + route
	accept := jsonMedia + ", " + pageMedia + ";q=0.9"
	seen := map[string]bool{}
	remaining := 8 << 20
	rows := []json.RawMessage{}
	for len(seen) < 4096 && !seen[address] {
		seen[address] = true
		raw, h, err := proofReadAs(ctx, c, address, policy, accept)
		if err != nil {
			return nil, err
		}
		remaining -= len(raw)
		if remaining < 0 {
			return nil, invalidReply
		}
		_, params, _ := mime.ParseMediaType(h.Get("Content-Type"))
		if params["bdp"] != "page" {
			return raw, nil
		}
		var page map[string]json.RawMessage
		var items []json.RawMessage
		if json.Unmarshal(raw, &page) != nil || json.Unmarshal(page["items"], &items) != nil || items == nil || uint64(len(items)) > ceiling {
			return nil, invalidReply
		}
		rows = append(rows, items...)
		next, more := page["next"]
		if !more {
			return json.Marshal(rows)
		}
		if len(items) == 0 && strings.HasPrefix(route, "-/list?") || json.Unmarshal(next, &address) != nil || !pagePath(base, address) || strings.Contains(address, "?bdp-format=markdown") {
			return nil, invalidReply
		}
		accept = pageMedia
	}
	return nil, invalidReply
}

func bindingInventory(ctx context.Context, c *http.Client, base string, policy DiscoveryFields) []object {
	data, h, err := proofRead(ctx, c, base+"-/list?includeSystem=true&type=Package", policy)
	if err != nil || !finalLinks(h.Values("Link")) {
		return nil
	}
	var rows []object
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if dec.Decode(&rows) != nil {
		return nil
	}
	return rows
}

func localRef(base string, ref object) bool {
	if scope, ok := ref["scope"]; ok && scope != base {
		return false
	}
	for _, part := range strings.Split(str(ref["id"]), "/") {
		if !validSegment(part) {
			return false
		}
	}
	return true
}

// #1451 placement interpretation. Only an absent revision is valid on
// unversioned scopes. A local definition never carries a scope key.
func definitionRef(base, model string, ref object) bool {
	if !localRef(base, ref) || !hasOnly(ref, "id rev") || strings.TrimSpace(str(ref["id"])) == "" {
		return false
	}
	rev, present := ref["rev"]
	return model == "unversioned" && !present || model == "versioned" && strings.TrimSpace(str(rev)) != ""
}
func visiblePackage(base, model string, rows []object, op object) object {
	body := obj(op["body"])
	member := str(body["memberName"])
	def := obj(body["definition"])
	if !definitionRef(base, model, def) {
		return nil
	}
	var pkg object
	for _, row := range rows {
		b := obj(row["body"])
		ref := obj(obj(b["members"])[member])
		if str(ref["id"]) != rowID(op) || b["packageAuthority"] != body["packageAuthority"] {
			continue
		}
		pin := obj(b["definition"])
		if pkg != nil || row["current"] != nil || row["transaction"] != nil || row["retired"] == true || row["authority"] != op["authority"] || row["type"] != "Package" ||
			!localRef(base, obj(row["id"])) || !localRef(base, ref) || !definitionRef(base, model, pin) ||
			pin["id"] != def["id"] || pin["rev"] != def["rev"] ||
			ref["rev"] != nil && ref["rev"] != obj(op["id"])["rev"] ||
			!conforms("Resource", row) || !conforms("Package", b) {
			return nil
		}
		pkg = row
	}
	if pkg == nil {
		return nil
	}
	for _, other := range rows {
		if (rowID(other) == rowID(pkg) || obj(other["body"])["name"] == obj(pkg["body"])["name"]) && !reflect.DeepEqual(other, pkg) {
			return nil
		}
	}
	return pkg
}

func inferredPaths(base, model string, rows []object, op, hints object) [][]string {
	pkg := visiblePackage(base, model, rows, op)
	if pkg == nil {
		return nil
	}
	member := str(obj(op["body"])["memberName"])
	root := []string{str(obj(pkg["body"])["name"])}
	raw, set := obj(pkg["metadata"])["extern.cli"]
	cli := obj(raw)
	if set && cli == nil {
		return nil
	}
	if m, ok := cli["mount"]; ok {
		path, absolute := strings.CutPrefix(str(m), "/")
		if !absolute {
			return nil
		}
		root = nil
		if path != "" {
			root = strings.Split(path, "/")
		}
	}
	relative := strings.Split(member, "/")
	for i, word := range relative {
		relative[i] = dashed(word)
	}
	if name, ok := hints["name"]; ok {
		relative = strings.Split(str(name), " ")
	}
	paths := [][]string{append(append([]string{}, root...), relative...)}
	if raw, ok := hints["aliases"]; ok {
		aliases, valid := raw.([]any)
		if !valid {
			return nil
		}
		for _, alias := range aliases {
			name, absolute := strings.CutPrefix(str(alias), "/")
			words := strings.Split(name, "/")
			if !absolute {
				words = append(append([]string{}, root...), words...)
			}
			paths = append(paths, words)
		}
	}
	for _, path := range paths {
		for _, word := range path {
			if !commandWord(word) {
				return nil
			}
		}
	}
	return paths
}

func commandWord(w string) bool {
	return w != "" && !strings.HasPrefix(w, "-") && !strings.Contains(w, "/") && strings.IndexFunc(w, unicode.IsSpace) < 0 && simpleText(w) == w
}

// Reflect preserves explicit placement even when the Package is hidden.
func Reflect(ctx context.Context, c *http.Client, base string, caps []byte, rootHelp bool) ([]Reflected, bool, error) {
	policy, e := DiscoveryPolicy(caps)
	if e != nil || len(policy.request)+len(policy.reply) != 0 || obj(unpack(caps)["intrinsics"])["call"] == nil {
		return nil, false, invalidReply
	}
	data, e := reflectedInventory(ctx, c, base, "-/operations", caps, policy)
	conflicts := map[string]bool{}
	if e != nil || !validateInventory(base, "operations", caps, data, nil, false, conflicts) {
		return nil, false, invalidReply
	}
	var rows []object
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if dec.Decode(&rows) != nil {
		return nil, false, invalidReply
	}
	model := str(member("sys/packages/model")["authority"])
	system := map[string]bool{}
	for _, r := range descriptors() {
		if r["type"] == "Package" {
			system[str(obj(r["body"])["packageAuthority"])] = true
		}
	}
	var packages []object
	loaded := false
	var all, modes []Reflected
	counts := map[string]int{}
	for _, r := range rows {
		// Exclude every spelling before counting paths or reading points.
		if model == "" || r["authority"] != model {
			continue
		}
		body, md := obj(r["body"]), obj(r["metadata"])
		hints := obj(md["extern.cli"])
		_, mode := hints["modeOf"]
		// Count selectors from the inventory, even when a conflicting ID
		// or unavailable point prevents that claimant from executing.
		if mode {
			modes = append(modes, Reflected{row: r})
		}
		if conflicts[rowID(r)] {
			continue
		}
		_, hiddenOK := hints["hidden"].(bool)
		_, hasHidden := hints["hidden"]
		_, hasHints := md["extern.cli"]
		if hasHints && hints == nil || hasHidden && !hiddenOK || system[str(body["packageAuthority"])] {
			continue
		}
		raw, explicit := md["bdp.cli.paths"]
		paths := placements(raw)
		if !explicit && obj(unpack(caps)["intrinsics"])["list"] != nil {
			if !loaded {
				raw, err := reflectedInventory(ctx, c, base, "-/list?includeSystem=true&type=Package", caps, policy)
				if err != nil {
					return nil, false, err
				}
				decode := json.NewDecoder(bytes.NewReader(raw))
				decode.UseNumber()
				if decode.Decode(&packages) != nil || packages == nil {
					return nil, false, invalidReply
				}
				loaded = true
			}
			if !mode {
				paths = inferredPaths(base, str(obj(unpack(caps)["scope"])["revisionModel"]), packages, r, hints)
			}
		}
		if mode && explicit || !mode && len(paths) == 0 {
			continue
		}
		for _, path := range paths {
			counts[strings.Join(path, " ")]++
		}
		sig := obj(body["signature"])
		safe := body["safe"] == true
		params, ok := parameters(sig, safe)
		success := metadataType(obj(sig["success"]))
		if success == nil {
			success = resultRule(obj(sig["success"]), 0)
		}
		// A published command remains discoverable when its invocation
		// needs a richer type codec. Never submit a partial argument set.
		if !ok || success == nil {
			success = nil
			params = helpParameters(sig)
		}
		addr, _, err := target(base, []string{"show", rowID(r)})
		if err != nil {
			return nil, false, err
		}
		point, _, err := proofRead(ctx, c, base+addr, policy)
		if err != nil || !reflect.DeepEqual(unpack(point), r) {
			continue
		}
		entry := Reflected{row: r, About: simpleText(str(body["about"])), Long: simpleText(str(hints["longHelp"])), Hidden: hints["hidden"] == true, Parameters: params, base: base, address: addr, client: c, caps: caps, success: success}
		if mode {
			modes[len(modes)-1] = entry
			continue
		}
		for _, path := range paths {
			entry.Words = path
			all = append(all, entry)
		}
	}
	unique := all[:0]
	for _, op := range all {
		if counts[strings.Join(op.Words, " ")] == 1 {
			op.Modes = attachedModes(base, str(obj(unpack(caps)["scope"])["revisionModel"]), packages, op, modes)
			unique = append(unique, op)
		}
	}
	// Only saved root help needs the built-in Core group. An inventory
	// entry alone cannot establish its placement or authorize a Call.
	if rootHelp {
		if name := coreHelpCandidate(rows, conflicts); name != "" {
			info, err := ReadCoreHelp(ctx, c, base, name, caps)
			return unique, err == nil && info != nil, nil
		}
	}
	return unique, false, nil
}

func coreHelpCandidate(rows []object, conflicts map[string]bool) string {
	core := obj(member("sys/packages/core")["body"])["packageAuthority"]
	model := member("sys/packages/model")["authority"]
	for _, name := range []string{"show", "list"} {
		for _, row := range rows {
			body := obj(row["body"])
			if row["type"] == "Operation" && row["authority"] == model && body["packageAuthority"] == core && body["memberName"] == name && !conflicts[rowID(row)] {
				return name
			}
		}
	}
	return ""
}

// A mode belongs to one verified host member in the same visible binding.
// Its address and signature remain independent of the host and its aliases.
func attachedModes(base, model string, packages []object, host Reflected, modes []Reflected) map[string]Reflected {
	if len(modes) == 0 {
		return nil
	}
	pkg := visiblePackage(base, model, packages, host.row)
	if pkg == nil {
		return nil
	}
	name := str(obj(pkg["body"])["name"])
	members := obj(obj(pkg["body"])["members"])
	member := str(obj(host.row["body"])["memberName"])
	result := map[string]Reflected{}
	seen := map[string]bool{"help": true, "select": true, "output-mode": true, "scope": true}
	for _, p := range host.Parameters {
		for _, k := range p.Flags {
			seen[k] = true
		}
	}
	for _, op := range modes {
		hints := obj(obj(op.row["metadata"])["extern.cli"])
		spec := obj(hints["modeOf"])
		flag, of := str(spec["flag"]), str(spec["of"])
		_, named := hints["name"]
		_, aliased := hints["aliases"]
		// A binding-qualified name and a relative name can designate two
		// different members. Never let a failed point break that tie.
		short, qualified := strings.CutPrefix(of, name+"/")
		_, relative := members[of]
		_, local := members[short]
		if qualified && local {
			if relative {
				continue
			}
			of = short
		}
		if of != member || !flagName.MatchString(flag) || rowID(visiblePackage(base, model, packages, op.row)) != rowID(pkg) {
			continue
		}
		if seen[flag] {
			delete(result, flag)
			continue
		}
		seen[flag] = true
		if op.address != "" && !named && !aliased && len(spec) == 2 {
			result[flag] = op
		}
	}
	var options []string
	for _, op := range result {
		for _, p := range op.Parameters {
			options = append(options, p.Flags...)
		}
	}
	for _, k := range options {
		delete(result, k)
	}
	return result
}

func (op Reflected) ID() string { return rowID(op.row) }
func (p Parameter) CSV() bool {
	e := obj(p.schema["element"])
	return p.schema["kind"] == "array" && (e["kind"] == "ref" || e["kind"] == "scalar" && e["of"] == "string")
}

func argumentJSON(s string) (any, error) {
	if !bdpbead.UniqueJSON([]byte(s)) {
		return nil, badInput
	}
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var v any
	err := d.Decode(&v)
	return v, err
}

func (op Reflected) Invoke(ctx context.Context, values map[string]string, out io.Writer) (int, error) {
	supplied := map[string][]string{}
	for k, v := range values {
		supplied[k] = []string{v}
	}
	return op.InvokeFlags(ctx, supplied, nil, out)
}

func (op Reflected) InvokeFlags(ctx context.Context, values map[string][]string, fields map[string]any, out io.Writer) (int, error) {
	args := object{}
	for _, p := range op.Parameters {
		vs, ok := values[p.Name]
		if !ok {
			continue
		}
		if len(vs) == 0 || p.rule == nil {
			return 1, errors.New("unsupported --" + p.Flags[0])
		}
		var v any
		if p.CSV() {
			var items []any
			for _, raw := range vs {
				if p.Positional {
					items = append(items, raw)
					continue
				}
				reader := csv.NewReader(strings.NewReader(raw))
				rows, err := reader.ReadAll()
				if err != nil || len(rows) != 1 {
					return 1, badInput
				}
				for _, x := range rows[0] {
					if obj(p.schema["element"])["kind"] == "ref" {
						id, rev, pinned := strings.Cut(x, "@")
						if _, _, err := target("", []string{"show", id}); err != nil || pinned && rev == "" {
							return 1, badInput
						}
						ref := object{"id": id}
						if pinned {
							ref["rev"] = rev
						}
						items = append(items, ref)
					} else {
						items = append(items, x)
					}
				}
			}
			v = items
		} else {
			if len(vs) != 1 {
				return 1, badInput
			}
			v = vs[0]
			if p.schema["kind"] == "ref" && !strings.HasPrefix(vs[0], "{") {
				id, rev, pinned := strings.Cut(vs[0], "@")
				if _, _, err := target("", []string{"show", id}); err != nil || pinned && rev == "" {
					return 1, badInput
				}
				ref := object{"id": id}
				if pinned {
					ref["rev"] = rev
				}
				v = ref
			} else if p.schema["kind"] == "union" || p.schema["kind"] == "any" || !p.rule(v) {
				value, err := argumentJSON(vs[0])
				if err == nil {
					v = value
				} else if p.schema["kind"] != "union" || !p.rule(v) {
					return 1, badInput
				}
			}
		}
		args[p.Name] = v
	}
	if len(args) != len(values) {
		return 1, badInput
	}
	return op.invokeArgs(ctx, args, fields, out)
}

func (op Reflected) Literal(ctx context.Context, stringsOnly, typed []string, fields map[string]any, out io.Writer) (int, error) {
	args, err := literalArgs(stringsOnly, typed)
	if err != nil {
		return 1, err
	}
	return op.invokeArgs(ctx, args, fields, out)
}
func literalArgs(stringsOnly, typed []string) (object, error) {
	args := object{}
	for i, group := range [][]string{stringsOnly, typed} {
		for _, pair := range group {
			k, s, ok := strings.Cut(pair, "=")
			if _, exists := args[k]; !ok || exists || k == "" {
				return nil, badInput
			}
			var v any = s
			if i == 1 {
				var e error
				v, e = argumentJSON(s)
				if e != nil {
					return nil, e
				}
			}
			args[k] = v
		}
	}
	return args, nil
}

func LiteralRead(ctx context.Context, c *http.Client, base string, raw []byte, id string, plain, typed []string, out io.Writer) (int, error) {
	args, e := literalArgs(plain, typed)
	if e != nil {
		return 1, e
	}
	p, _, err := target(base, []string{"show", id})
	if err != nil {
		return 1, badInput
	}
	policy, err := DiscoveryPolicy(raw)
	if err != nil || len(policy.request)+len(policy.reply) > 0 {
		return 1, badInput
	}
	point, _, err := proofRead(ctx, c, base+p, policy)
	if err != nil {
		return proofFailure(err, out)
	}
	row := unpack(point)
	body := obj(row["body"])
	name := str(body["memberName"])
	if (name != "list" && name != "show") || rowID(row) != id || body["packageAuthority"] != obj(member("sys/packages/core")["body"])["packageAuthority"] || !conforms(name+".arguments", args) {
		return 1, badInput
	}
	verified, err := ordinaryBinding(ctx, c, base, name, raw, policy, id)
	if err != nil {
		return proofFailure(err, out)
	}
	if verified == nil || !reflect.DeepEqual(verified["body"], body) {
		return 1, badInput
	}
	if name == "list" && (!allowsTerms(body, args["where"]) || args["select"] != nil && obj(body["limits"])["selector"] == false) {
		return 1, badInput
	}
	var caps readCapabilities
	if json.Unmarshal(raw, &caps) != nil || caps.Intrinsics["call"] == nil {
		return 1, badInput
	}
	cmd := wireCommand{method: "POST", path: p + "/-/call", content: jsonMedia, media: jsonMedia, call: name, payload: encode(object{"arguments": args, "outputFormat": "json"})}
	return exchangeWorkspace(ctx, c, base, out, cmd, raw, caps, name)
}

// Preserve the parameter descriptions for help even when execution is unavailable.
func helpParameters(sig object) []Parameter {
	var result []Parameter
	seen := map[string]bool{"help": true, "select": true, "output-mode": true, "output-format": true, "request-metadata": true}
	fields, _ := sig["parameters"].([]any)
	for _, raw := range fields {
		p := obj(raw)
		name := str(p["name"])
		hints := obj(obj(p["metadata"])["extern.cli"])
		key := dashed(name)
		if flag, ok := hints["flag"]; ok {
			key = str(flag)
		}
		if !flagName.MatchString(key) || seen[key] || hints["source"] != nil || hints["positional"] != nil {
			continue
		}
		seen[key] = true
		result = append(result, Parameter{Name: name, Required: p["required"] == true, About: simpleText(str(p["about"])), Flags: []string{key}, Hidden: hints["hidden"] == true})
	}
	return result
}

// Normalize numeric leaves exactly. Wrap arrays too, so a number key
// can never collide with a literal array or a numeric-looking string.
func equalityKey(v any) (any, bool) {
	switch x := v.(type) {
	case json.Number:
		k, err := keyFor(x, true)
		if err != nil || k.num == nil {
			return nil, false
		}
		return []any{"number", k.num.RatString()}, true
	case []any:
		a := []any{"array"}
		for _, item := range x {
			p, ok := equalityKey(item)
			if !ok {
				return nil, false
			}
			a = append(a, p)
		}
		return a, true
	case object:
		o := object{}
		for name, item := range x {
			p, ok := equalityKey(item)
			if !ok {
				return nil, false
			}
			o[name] = p
		}
		return o, true
	default:
		return v, true
	}
}

// Compile finite result shapes independently of argument and metadata codecs.
// Unsupported subtypes keep the operation help-only.
func resultRule(t object, depth int) scalarRule {
	if depth > 32 || t["constraints"] != nil {
		return nil
	}
	if rule := metadataType(t); rule != nil {
		return rule
	}
	child := func(x any) scalarRule { return resultRule(obj(x), depth+1) }
	switch t["kind"] {
	case "any":
		return func(any) bool { return true }
	case "scalar":
		if t["of"] == "bytes" {
			return func(v any) bool {
				s, ok := v.(string)
				b, e := base64.StdEncoding.Strict().DecodeString(s)
				return ok && e == nil && base64.StdEncoding.EncodeToString(b) == s
			}
		}
	case "literal":
		if x, ok := t["value"]; ok {
			return func(v any) bool { return reflect.DeepEqual(v, x) }
		}
	case "ref":
		return func(v any) bool {
			r := obj(v)
			if !hasOnly(r, "id scope rev") || str(r["id"]) == "" {
				return false
			}
			for _, key := range []string{"scope", "rev"} {
				if x, ok := r[key]; ok && str(x) == "" {
					return false
				}
			}
			return true
		}
	case "array", "set":
		var keys []string
		if raw, has := t["on"]; has {
			names, ok := raw.([]any)
			if !ok || len(names) == 0 || t["kind"] != "set" {
				return nil
			}
			props, _ := obj(t["element"])["properties"].([]any)
			required := map[string]bool{}
			for _, p := range props {
				if obj(p)["required"] == true {
					required[str(obj(p)["name"])] = true
				}
			}
			for _, v := range names {
				k := str(v)
				if k == "" || !required[k] {
					return nil
				}
				keys = append(keys, k)
				delete(required, k)
			}
		}
		check := child(t["element"])
		if check == nil {
			return nil
		}
		return func(v any) bool {
			items, ok := v.([]any)
			if !ok {
				return false
			}
			seen := map[string]bool{}
			for _, item := range items {
				if t["kind"] == "set" {
					part := item
					if len(keys) > 0 {
						var tuple []any
						for _, name := range keys {
							field, ok := obj(item)[name]
							if !ok {
								return false
							}
							tuple = append(tuple, field)
						}
						part = tuple
					}
					norm, ok := equalityKey(part)
					if !ok {
						return false
					}
					k := string(encode(norm))
					if seen[k] {
						return false
					}
					seen[k] = true
				}
				if !check(item) {
					return false
				}
			}
			return true
		}
	case "union":
		choices, ok := t["options"].([]any)
		if !ok || len(choices) == 0 {
			return nil
		}
		var rules []scalarRule
		for _, c := range choices {
			r := child(c)
			if r == nil {
				return nil
			}
			rules = append(rules, r)
		}
		return func(v any) bool {
			for _, r := range rules {
				if r(v) {
					return true
				}
			}
			return false
		}
	case "record":
		fields, ok := t["properties"].([]any)
		var extra scalarRule
		if raw, present := t["additionalProperties"]; present {
			extra = child(raw)
			if extra == nil {
				return nil
			}
		}
		if _, legacy := t["open"]; !ok || legacy {
			return nil
		}
		rules := map[string]scalarRule{}
		var required []string
		for _, field := range fields {
			p := obj(field)
			key := str(p["name"])
			rule := child(p["type"])
			req, ok := p["required"].(bool)
			if key == "" || rules[key] != nil || rule == nil || !ok {
				return nil
			}
			rules[key] = rule
			if req {
				required = append(required, key)
			}
		}
		return func(v any) bool {
			data := obj(v)
			if data == nil {
				return false
			}
			for _, key := range required {
				if _, ok := data[key]; !ok {
					return false
				}
			}
			for key, val := range data {
				if r := rules[key]; r != nil {
					if !r(val) {
						return false
					}
				} else if extra == nil || !extra(val) {
					return false
				}
			}
			return true
		}
	}
	return nil
}

func (op Reflected) invokeArgs(ctx context.Context, args, fields object, out io.Writer) (int, error) {
	if op.success == nil {
		return 1, errors.New("unsupported installed command signature")
	}
	n := 0
	for _, p := range op.Parameters {
		v, ok := args[p.Name]
		if !ok && !p.Required {
			continue
		}
		if !ok || p.rule == nil || !p.rule(v) {
			return 1, errors.New("missing or invalid --" + p.Flags[0])
		}
		n++
	}
	if n != len(args) {
		return 1, badInput
	}
	req := object{"arguments": args, "outputFormat": "json"}
	for k, v := range fields {
		if k != "metadata" && k != "provenance" {
			return 1, badInput
		}
		req[k] = v
	}
	if prov, ok := req["provenance"]; ok {
		for _, pr := range slicePrincipals(prov) {
			x := obj(pr)
			if str(x["id"]) == "" && str(x["displayName"]) == "" {
				return 1, badInput
			}
			if id, ok := x["id"]; ok {
				u, e := url.Parse(str(id))
				if e != nil || !u.IsAbs() {
					return 1, badInput
				}
			}
		}
	}
	if !conforms("Request", req) {
		return 1, badInput
	}
	sig := obj(obj(op.row["body"])["signature"])
	cmd := wireCommand{method: "POST", path: op.address + "/-/call", content: jsonMedia, media: jsonMedia, call: "reflected", payload: encode(req), reflected: op.success, failure: resultRule(obj(sig["failure"]), 0)}
	return exchangeWorkspace(ctx, op.client, op.base, out, cmd, op.caps, readCapabilities{}, "call")
}
func slicePrincipals(prov any) []any { ps, _ := obj(prov)["principals"].([]any); return ps }

// Help separates the listing summary from the complete published description.
func (op Reflected) Help() (string, string) {
	short := strings.TrimSpace(op.About)
	for _, end := range []string{". ", "! ", "? "} {
		if i := strings.Index(short, end); i >= 0 {
			short = short[:i+1]
		}
	}
	long := strings.TrimSpace(op.About + "\n\n" + op.Long)
	if op.success == nil {
		long = strings.TrimSpace(long + "\n\nThis client can display this command but cannot invoke its signature.")
	}
	return short, long
}

// FlagHelp gives pflag an explicit value name before the operation's own text.
func (p Parameter) FlagHelp() (string, string) {
	value := "value"
	switch {
	case p.CSV():
		value = "csv"
	case p.schema["kind"] == "ref":
		value = "id[@rev]"
	case p.schema["kind"] == "scalar":
		switch str(p.schema["of"]) {
		case "string", "integer", "number", "boolean":
			value = str(p.schema["of"])
		}
	case p.schema != nil:
		value = "json"
	}
	text := p.About
	if p.Required {
		text += " (required)"
	}
	if p.rule == nil {
		text += " (unsupported input)"
	}
	return value, strings.ReplaceAll(strings.TrimSpace(text), "`", "'")
}
