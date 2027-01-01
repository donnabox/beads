package rc8read

import (
	"bytes"
	_ "embed"
	"fmt"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// RC8.1.3, from gastownhall/bdp at 55ee8243499dbd1008488333eda929a7bad5044d.
// Copy specs/generated/combined/set1.schema.json unchanged into contract.json.
// No service-provided URL or schema participates in compilation.
//
//go:embed contract.json
var stamped []byte

var compiledContracts = sync.OnceValues(func() (map[string]*jsonschema.Schema, error) {
	c := jsonschema.NewCompiler()
	const uri = "urn:bdp:local:rc813"
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(stamped))
	if err != nil {
		return nil, err
	}
	if err = c.AddResource(uri, doc); err != nil {
		return nil, err
	}
	result := map[string]*jsonschema.Schema{}
	keys := []string{"UpdateLimits", "DeleteLimits", "ListLimits", "ServiceDescriptor", "Capabilities", "Request", "Reply", "ImportReport", "Problem", "ExportRecord", "Resource", "ChangeEvent", "rep__model.Operation", "rep__model.GraphType"}
	for _, op := range []string{"show", "create", "update", "delete", "list"} {
		keys = append(keys, op+".arguments", op+".success")
	}
	for _, key := range keys {
		sch, e := c.Compile(uri + "#/$defs/core." + key)
		if e != nil {
			return nil, fmt.Errorf("compile %s: %w", key, e)
		}
		result[key] = sch
	}
	for _, key := range []string{"Package", "PackageDefinition", "Operation", "BeadType", "RelationshipType"} {
		sch, e := c.Compile(uri + "#/$defs/model." + key)
		if e != nil {
			return nil, e
		}
		result[key] = sch
	}
	return result, nil
})

func conforms(key string, value any) bool {
	set, err := compiledContracts()
	return err == nil && set[key] != nil && set[key].Validate(value) == nil
}
