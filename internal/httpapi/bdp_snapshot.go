package httpapi

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/steveyegge/beads/internal/bdpbead"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
)

type genericDocument struct {
	Package   string
	Authority string
	Version   string
	Imports   map[string]struct{ Authority, Version string }
	Types     map[string]struct {
		Abstract   bool
		Refines    string
		Title      string `yaml:"titleProperty"`
		Body       string `yaml:"bodyProperty"`
		Properties map[string]struct {
			Type, Access       string
			Optional, Nullable bool
		}
	} `yaml:"beadTypes"`
}

// LoadGenericRegistry installs one offline RC7 compiler snapshot. The manifest
// digest must come from the operator, independently of the supplied filesystem.
// This validates body schemas and imports, without replacing the Call catalog.
func LoadGenericRegistry(root fs.FS, pin string, prior *bdpbead.Registry) (*bdpbead.Registry, error) {
	read := func(name, digest string) ([]byte, error) {
		raw, err := fs.ReadFile(root, name)
		if err != nil {
			return nil, err
		}
		if fmt.Sprintf("%x", sha256.Sum256(raw)) != digest {
			return nil, fmt.Errorf("digest mismatch for %s", name)
		}
		return raw, nil
	}
	raw, err := read("manifest.json", pin)
	if err != nil {
		return nil, err
	}
	var manifest struct {
		Profile     string
		Authorities map[string]string
		SHA256      map[string]string
	}
	if json.Unmarshal(raw, &manifest) != nil || manifest.Profile != "rc7-model-experiment" || len(manifest.Authorities) == 0 {
		return nil, fmt.Errorf("invalid generic manifest")
	}
	schema, err := read("set1.schema.json", manifest.SHA256["set1.schema.json"])
	if err != nil {
		return nil, err
	}
	validators, err := bdpcatalog.BodyValidators(schema)
	if err != nil {
		return nil, err
	}
	docs := map[string]genericDocument{}
	for name, uri := range manifest.Authorities {
		if !fs.ValidPath(name) || strings.ContainsAny(name, "/.") || uri == "" {
			return nil, fmt.Errorf("invalid package %q", name)
		}
		file := name + ".yaml"
		payload, err := read(file, manifest.SHA256[file])
		if err != nil {
			return nil, err
		}
		var doc genericDocument
		if err := yaml.Unmarshal(payload, &doc); err != nil {
			return nil, err
		}
		if doc.Package != name || doc.Authority != uri || doc.Version == "" {
			return nil, fmt.Errorf("package mismatch for %s", name)
		}
		docs[name] = doc
	}
	var defs []bdpbead.Definition
	addresses := map[string]bdpbead.TypeRef{}
	prefixes := map[string]string{}
	for pkg, doc := range docs {
		for name, imp := range doc.Imports {
			target, ok := docs[name]
			if !ok || target.Authority != imp.Authority || target.Version != imp.Version {
				return nil, fmt.Errorf("unresolved import %s in %s", name, pkg)
			}
		}
		for name, decl := range doc.Types {
			d := bdpbead.Definition{TypeRef: bdpbead.TypeRef{Authority: doc.Authority, Type: name}, Closure: pin, Abstract: decl.Abstract, TitleProperty: decl.Title, BodyProperty: decl.Body}
			if decl.Refines != "" {
				d.Parent = bdpbead.TypeRef{Authority: doc.Authority, Type: decl.Refines}
				if alias, relative, ok := strings.Cut(decl.Refines, "."); ok {
					d.Parent = bdpbead.TypeRef{Authority: doc.Imports[alias].Authority, Type: relative}
					if d.Parent.Authority == "" {
						return nil, fmt.Errorf("missing import %s", alias)
					}
				}
			}
			for field, p := range decl.Properties {
				d.Fields = append(d.Fields, bdpbead.Field{Name: field, Text: p.Type == "string" || p.Type == "Markdown" || p.Type == "model.Markdown", Stored: p.Access != "computed", Required: !p.Optional, Nullable: p.Nullable})
			}
			validate := validators[pkg+"."+name]
			if validate == nil {
				return nil, fmt.Errorf("missing body schema for %s.%s", pkg, name)
			}
			d.Validate = func(body bdpbead.Object) error {
				raw, err := json.Marshal(body)
				if err != nil {
					return err
				}
				return validate(raw)
			}
			// The local installer chooses these addresses. Resolution consults
			// this table and never attempts to parse a caller's descriptor ID.
			prefixes[pkg] = doc.Authority
			key := "sys/packages/" + pkg + "/" + name
			addresses[key] = d.TypeRef
			addresses["/"+key] = d.TypeRef
			defs = append(defs, d)
		}
	}
	if len(defs) == 0 {
		return nil, fmt.Errorf("empty generic package inventory")
	}
	var registry *bdpbead.Registry
	if prior != nil {
		registry, err = prior.Next(defs)
	} else {
		registry, err = bdpbead.Compile(defs)
	}
	if err != nil {
		return nil, err
	}
	return registry.Bind(addresses, prefixes)
}
