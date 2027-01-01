// Package bdpreflect stages discovery for BDP command projection.
package bdpreflect

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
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
