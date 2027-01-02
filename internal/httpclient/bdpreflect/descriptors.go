// Package bdpreflect stages discovery for BDP command projection.
package bdpreflect

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"math/big"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// Unmodified specs/generated/combined/set1.schema.json from donnabox/bdp
// 16a58ee29853e60b9f44732263a338e604d502ab. This development input is
// independent of the active bridge pin in third_party/bdp.
//
//go:embed set1.schema.json
var contract []byte

var schemas = sync.OnceValues(func() (map[string]*jsonschema.Schema, error) {
	const uri = "urn:bdp:local:set1"
	compiler := jsonschema.NewCompiler()
	compiler.UseLoader(jsonschema.SchemeURLLoader{})
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(contract))
	if err != nil {
		return nil, err
	}
	if err = compiler.AddResource(uri, doc); err != nil {
		return nil, err
	}
	out := make(map[string]*jsonschema.Schema)
	for _, key := range []string{"model.ParameterDeclaration", "core.Problem", "core.Outcome__any__any", "core.Reply", "core.Resource", "model.Package", "core.rep__model.Operation", "core.rep__model.GraphType", "model.Operation", "model.BeadType", "model.RelationshipType"} {
		schema, err := compiler.Compile(uri + "#/$defs/" + key)
		if err != nil {
			return nil, fmt.Errorf("compile %s: %w", key, err)
		}
		out[key] = schema
	}
	return out, nil
})

// Read collects both indexes before checking descriptor shapes. A schema
// match alone does not establish package membership or a callable binding.
func Read(ctx context.Context, c *wire.Client) (*wire.ProjectDescriptors, error) {
	rows, err := c.ProjectInventory(ctx, discoveryValidator)
	if err != nil {
		return nil, err
	}
	set, err := schemas()
	if err != nil {
		return nil, err
	}
	if err = checkIndex(set, rows.Operations, "Operation"); err != nil {
		return nil, err
	}
	if err = checkIndex(set, rows.Types, "GraphType"); err != nil {
		return nil, err
	}
	return rows, nil
}

func checkIndex(set map[string]*jsonschema.Schema, rows []json.RawMessage, index string) error {
	envelope := set["core.rep__model."+index]
	for i, raw := range rows {
		value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil || envelope.Validate(value) != nil {
			return fmt.Errorf("invalid %s representation at position %d", index, i+1)
		}
		row, _ := value.(map[string]any)
		kind, _ := row["type"].(string)
		body := set["model."+kind]
		if body == nil || body.Validate(row["body"]) != nil {
			return fmt.Errorf("invalid %s descriptor at position %d", index, i+1)
		}
	}
	return nil
}

// ReadForHelp verifies current visible Operations before help projection.
// It does not grant invocation rights or infer any Package bindings.
func ReadForHelp(ctx context.Context, c *wire.Client) (*wire.ProjectDescriptors, error) {
	rows, err := Read(ctx, c)
	if err != nil {
		return nil, err
	}
	set, err := schemas()
	if err != nil {
		return nil, err
	}
	indexed := make([]map[string]any, len(rows.Operations))
	for j, raw := range rows.Operations {
		indexed[j], err = memberValue(raw, rows.Versioned())
		if err != nil {
			return nil, fmt.Errorf("Operation %d: %w", j+1, err)
		}
	}
	for j, want := range indexed {
		raw, err := rows.OperationPoint(ctx, j)
		if err != nil {
			return nil, fmt.Errorf("Operation %d: %w", j+1, err)
		}
		if err = checkIndex(set, []json.RawMessage{raw}, "Operation"); err != nil {
			return nil, fmt.Errorf("Operation %d point: %w", j+1, err)
		}
		got, err := memberValue(raw, rows.Versioned())
		if err != nil {
			return nil, fmt.Errorf("Operation %d point: %w", j+1, err)
		}
		if !sameJSON(want, got) {
			return nil, fmt.Errorf("Operation %d: current representation differs from inventory", j+1)
		}
	}
	return rows, nil
}

// The wire layer has already resolved the outer scope to the selected
// mount. Definition references instead require an absent scope key.
func memberValue(raw json.RawMessage, versioned bool) (map[string]any, error) {
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	row, _ := value.(map[string]any)
	ref, _ := row["id"].(map[string]any)
	delete(ref, "scope")
	body, _ := row["body"].(map[string]any)
	definition, _ := body["definition"].(map[string]any)
	id, _ := definition["id"].(string)
	if !wire.ValidProjectBoundary(id) {
		return nil, fmt.Errorf("body.definition.id: expected local ID")
	}
	if _, ok := definition["scope"]; ok {
		return nil, fmt.Errorf("body.definition.scope: must be omitted")
	}
	rev, has := definition["rev"]
	pin, _ := rev.(string)
	if versioned != has || has && pin == "" {
		return nil, fmt.Errorf("body.definition.rev: incompatible with revision model")
	}
	return row, nil
}

// Compare decoded JSON without rounding numbers or conflating missing
// fields with null. Only the outer ResourceId scope was normalized.
func sameJSON(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			other, present := y[k]
			if !present || !sameJSON(v, other) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for j, v := range x {
			if !sameJSON(v, y[j]) {
				return false
			}
		}
		return true
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		left, l := new(big.Rat).SetString(string(x))
		right, r := new(big.Rat).SetString(string(y))
		return l && r && left.Cmp(right) == 0
	default:
		return a == b
	}
}

// Binding keeps the exact observed Operation and the Package used for
// inference. Explicit paths require no Package. A failed placement is
// local to this operation and must never be repaired by guessing.
type Binding struct {
	reply              metadataRules
	callVersion        string
	localScope         string
	versioned          bool
	Operation, Package json.RawMessage
	Err                error
}

type memberKey struct{ authority, definition, revision, member, target string }

func keyFor(body map[string]any, member, target string) memberKey {
	def, _ := body["definition"].(map[string]any)
	id, _ := def["id"].(string)
	rev, _ := def["rev"].(string)
	authority, _ := body["packageAuthority"].(string)
	return memberKey{authority, id, rev, member, target}
}

func packageMembers(rows []json.RawMessage, versioned bool) (map[memberKey]json.RawMessage, error) {
	set, err := schemas()
	if err != nil {
		return nil, err
	}
	out := map[memberKey]json.RawMessage{}
	names := map[string]bool{}
	for i, raw := range rows {
		row, err := memberValue(raw, versioned)
		if err != nil {
			return nil, fmt.Errorf("Package %d: %w", i+1, err)
		}
		body, _ := row["body"].(map[string]any)
		if set["core.Resource"].Validate(row) != nil || set["model.Package"].Validate(body) != nil {
			return nil, fmt.Errorf("invalid Package %d", i+1)
		}
		name, _ := body["name"].(string)
		if names[name] {
			return nil, fmt.Errorf("duplicate Package name %q", name)
		}
		names[name] = true
		members, _ := body["members"].(map[string]any)
		for member, v := range members {
			ref, _ := v.(map[string]any)
			target, _ := ref["id"].(string)
			if !wire.ValidProjectBoundary(member) || !wire.ValidProjectBoundary(target) {
				return nil, fmt.Errorf("Package %d: invalid body.members[%q]", i+1, member)
			}
			key := keyFor(body, member, target)
			if _, seen := out[key]; seen {
				out[key] = nil
			} else {
				out[key] = raw
			}
		}
	}
	return out, nil
}

// ReadBindings checks membership before deriving command spellings. Never
// consult a Package to replace a present path list, even a malformed one.
func ReadBindings(ctx context.Context, c *wire.Client) ([]Binding, error) {
	index, err := ReadForHelp(ctx, c)
	if err != nil {
		return nil, err
	}
	rules, err := checkReplyDeclarations(index.ReplyMetadata)
	if err != nil {
		return nil, err
	}
	result := make([]Binding, len(index.Operations))
	members := sync.OnceValues(func() (map[memberKey]json.RawMessage, error) {
		rows, err := index.Packages(ctx)
		if err != nil {
			return nil, err
		}
		return packageMembers(rows, index.Versioned())
	})
	for i, raw := range index.Operations {
		entry := &result[i]
		entry.Operation = raw
		entry.localScope = c.BaseURL().String() + "/"
		entry.versioned = index.Versioned()
		entry.callVersion = index.CallVersion()
		entry.reply = rules
		row, err := memberValue(raw, index.Versioned())
		if err != nil {
			return nil, err
		}
		body, _ := row["body"].(map[string]any)
		authority, _ := body["packageAuthority"].(string)
		member, _ := body["memberName"].(string)
		if authority == "" || !wire.ValidProjectBoundary(member) {
			entry.Err = fmt.Errorf("Operation %d: invalid body.packageAuthority or body.memberName", i+1)
			continue
		}
		md, _ := row["metadata"].(map[string]any)
		if paths, present := md["bdp.cli.paths"]; present {
			if explicitPaths(paths) == nil {
				entry.Err = fmt.Errorf("Operation %d: invalid bdp.cli.paths", i+1)
			}
			continue
		}
		table, err := members()
		if err == wire.ErrReplyMetadata {
			return nil, err
		}
		if err != nil {
			entry.Err = err
			continue
		}
		ref, _ := row["id"].(map[string]any)
		target, _ := ref["id"].(string)
		entry.Package = table[keyFor(body, member, target)]
		if entry.Package == nil {
			entry.Err = fmt.Errorf("Operation %q: no unique Package binding for body.memberName %q", target, member)
		}
	}
	return result, nil
}

// Invocation holds an exact spelling and ordinary inputs after global options
// have been separated. Callers supply native aliases as well as primary roots.
type Invocation struct {
	Words, Args, NativeRoots, Reserved []string
	ReadFile                           func(string) (string, error)
	Stdin                              func() (string, error)
}

// Prepared records a pair of matching discovery observations. It grants no
// authority, execution guarantee or protection against subsequent changes.
type Prepared struct {
	Command   Command
	Arguments map[string]any
}

// Prepare resolves twice around input conversion. It neither selects a Call
// transport nor establishes trust in a system operation.
func Prepare(ctx context.Context, c *wire.Client, in Invocation) (*Prepared, error) {
	words := append([]string(nil), in.Words...)
	roots := append([]string(nil), in.NativeRoots...)
	if len(words) == 0 {
		return nil, fmt.Errorf("missing command")
	}
	for _, root := range roots {
		if words[0] == root {
			return nil, fmt.Errorf("reserved command")
		}
	}
	resolve := func() (Command, error) {
		bindings, err := ReadBindings(ctx, c)
		if err != nil {
			return Command{}, err
		}
		// Unlike best-effort help, don't ignore a potential competing spelling
		// when placement is incomplete (including unsupported mode hosts).
		for _, b := range bindings {
			if _, err := b.Placement(); err != nil {
				return Command{}, fmt.Errorf("incomplete command placement: %w", err)
			}
		}
		cmd, ok := NewCommandTree(bindings, roots...).Lookup(words...)
		if !ok {
			return Command{}, fmt.Errorf("unknown or ambiguous command")
		}
		if cmd.Binding.callVersion == "" {
			return Command{}, fmt.Errorf("missing or invalid Call offer")
		}
		return cmd, nil
	}
	first, err := resolve()
	if err != nil {
		return nil, err
	}
	args, err := first.DecodeSources(in.Args, in.ReadFile, in.Stdin, in.Reserved...)
	if err != nil {
		return nil, err
	}
	current, err := resolve()
	if err != nil {
		return nil, err
	}
	if first.Target != current.Target || !sameBinding(first.Binding, current.Binding) {
		return nil, fmt.Errorf("command binding changed during preparation")
	}
	return &Prepared{Command: current, Arguments: args}, nil
}

func sameBinding(a, b Binding) bool {
	if a.callVersion != b.callVersion || a.localScope != b.localScope || a.versioned != b.versioned {
		return false
	}
	if len(a.reply) != len(b.reply) {
		return false
	}
	for name, decl := range a.reply {
		if !sameJSON(decl, b.reply[name]) {
			return false
		}
	}
	equal := func(x, y json.RawMessage) bool {
		if x == nil || y == nil {
			return x == nil && y == nil
		}
		left, err := memberValue(x, a.versioned)
		if err != nil {
			return false
		}
		right, err := memberValue(y, b.versioned)
		return err == nil && sameJSON(left, right)
	}
	return equal(a.Operation, b.Operation) && equal(a.Package, b.Package)
}
