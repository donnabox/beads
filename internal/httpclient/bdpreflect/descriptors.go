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
	for _, key := range []string{"core.rep__model.Operation", "core.rep__model.GraphType", "model.Operation", "model.BeadType", "model.RelationshipType"} {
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
	rows, err := c.ProjectInventory(ctx)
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
		indexed[j], err = operationValue(raw, rows.Versioned())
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
		got, err := operationValue(raw, rows.Versioned())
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
func operationValue(raw json.RawMessage, versioned bool) (map[string]any, error) {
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
