package httpapi

import (
	"crypto/sha256"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"reflect"
	"strings"
	"sync"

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
		NewTitle   string `yaml:"title"`
		NewBody    string `yaml:"body"`
		Body       string `yaml:"bodyProperty"`
		Properties map[string]struct {
			Type, Access       string
			Optional, Nullable bool
			Metadata           struct {
				Relationship string `yaml:"extern.bdp.relationship"`
			} `yaml:"$metadata"`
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
	if isLinked(pin) {
		raw, err := read("relationships.json", manifest.SHA256["relationships.json"])
		if err != nil {
			return nil, err
		}
		if err = verifyRelationships(raw, manifest.Authorities, pin == nominalPin); err != nil {
			return nil, err
		}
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
			if pin == memoryPin || isCombined(pin) {
				decl.Title = decl.NewTitle
				decl.Body = decl.NewBody
			}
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
				var relationship bdpbead.TypeRef
				if isLinked(pin) && p.Metadata.Relationship != "" {
					relationship = bdpbead.TypeRef{Authority: doc.Authority, Type: p.Metadata.Relationship}
				}
				d.Fields = append(d.Fields, bdpbead.Field{Relationship: relationship, Name: field, Declaration: p.Type, Text: p.Type == "string" || p.Type == "Markdown" || p.Type == "model.Markdown", Stored: p.Access != "computed", Required: !p.Optional, Nullable: p.Nullable})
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
	registry, err = registry.Bind(addresses, prefixes)
	if err == nil && isCombined(pin) {
		registry = registry.WithNativeIssues()
	}
	return registry, err
}

// Only the reviewed offline fixture enables the staged Memory operations.
// The linked profile is explicitly supplied by the operator. Its authority
// changes must never change the interpretation of an existing workspace.
const linkedPin = "f13a2f6927674f12f361170bb4e0834e35582eb2fb38c087ba2782cad389e151"

// External engineering profile for #1025 at f6fbcab9 with draft Annotation.
const nominalPin = "f27d1acf5151c07f20b980aaf010effaefd7ed94bd05bd03fd3f6c6f879d4d48"

func isLinked(pin string) bool   { return pin == linkedPin || pin == nominalPin }
func isCombined(pin string) bool { return pin == combinedPin || isLinked(pin) }

const combinedPin = "bdeadd12a3c8b5d38caab345122f57219264568e07e073a998f7d489723246e8"
const memoryPin = "b6d4645c377851429aadc8a3ada26105e86f304165af2dc92900df475e2b79b3"

type domainOp struct {
	write                  bool
	name, id               string
	base                   bdpbead.TypeRef
	member                 json.RawMessage
	args, success, failure func([]byte) error
}

func (c *Config) InstallRC7Operations(root fs.FS, pin string, writable bool) error {
	if pin != memoryPin && !isCombined(pin) {
		return nil
	}
	read := func(name, hash string) ([]byte, error) {
		raw, err := fs.ReadFile(root, name)
		if err != nil {
			return nil, err
		}
		if fmt.Sprintf("%x", sha256.Sum256(raw)) != hash {
			return nil, fmt.Errorf("invalid digest for %s", name)
		}
		return raw, nil
	}
	raw, err := read("manifest.json", pin)
	if err != nil {
		return err
	}
	var manifest struct{ SHA256, Authorities map[string]string }
	if err = json.Unmarshal(raw, &manifest); err != nil {
		return err
	}
	raw, err = read("operations.json", manifest.SHA256["operations.json"])
	if err != nil {
		return err
	}
	var ops map[string]struct{ MemberName, InstalledID, PackageAuthority, Arguments, Success, Failure, Transport string }
	if err = json.Unmarshal(raw, &ops); err != nil {
		return err
	}
	raw, err = read("set1.schema.json", manifest.SHA256["set1.schema.json"])
	if err != nil {
		return err
	}
	validators, err := bdpcatalog.BodyValidators(raw)
	if err != nil {
		return err
	}
	var installed []domainOp
	packages := []string{"memory"}
	if isCombined(pin) {
		packages = append(packages, "issue")
	}
	for _, pkgName := range packages {
		raw, err = read(pkgName+".members.json", manifest.SHA256[pkgName+".members.json"])
		if err != nil {
			return err
		}
		var members []json.RawMessage
		if err = json.Unmarshal(raw, &members); err != nil {
			return err
		}
		var pkg struct {
			Body struct {
				Members map[string]struct{ ID string }
			}
		}
		if len(members) == 0 || json.Unmarshal(members[0], &pkg) != nil {
			return fmt.Errorf("missing installed package")
		}
		base := bdpbead.TypeRef{Authority: manifest.Authorities[pkgName], Type: "Memory"}
		names := []string{"getSuccessorChain", "listSupersedes", "supersedeMemory"}
		if isCombined(pin) && pkgName == "memory" {
			names = append(names, "createReference", "createSubjectTo", "createRequires", "createSubrequirement", "listReferences", "listReferencedBy", "listRequirements", "listRequiredBy", "getSubrequirements", "getParent", "listConstraints", "listSubjects", "remember", "recall", "memories")
		}
		if pkgName == "issue" {
			base.Type = "Issue"
			names = []string{"addDependency", "removeDependency", "listDependencies", "countDependencyEdges", "listRelatedIssues", "getDependencyTree", "listDependencyCycles"}
		}
		for _, name := range names {
			write := name == "supersedeMemory" || name == "remember" || strings.HasPrefix(name, "create") || name == "addDependency" || name == "removeDependency"
			if !writable && write {
				continue
			}
			op := ops[pkgName+"/"+name]
			id := pkg.Body.Members[name].ID
			if op.InstalledID != id || id == "" || op.MemberName != name || op.PackageAuthority != base.Authority || op.Transport != "Call" {
				return fmt.Errorf("invalid binding %s", name)
			}
			m := domainOp{write: write, name: name, id: id, base: base, args: validators[strings.TrimPrefix(op.Arguments, "#/$defs/")], success: validators[strings.TrimPrefix(op.Success, "#/$defs/")], failure: validators[strings.TrimPrefix(op.Failure, "#/$defs/")]}
			for _, entry := range members {
				var d struct {
					ID   struct{ ID string }
					Type string
					Body struct{ MemberName, PackageAuthority string }
				}
				if err = json.Unmarshal(entry, &d); err != nil {
					return err
				}
				if d.ID.ID == id && d.Type == "Operation" && d.Body.MemberName == name && d.Body.PackageAuthority == base.Authority {
					m.member = entry
				}
			}
			if m.member == nil || m.args == nil || m.success == nil || op.Failure != "" && m.failure == nil {
				return fmt.Errorf("incomplete installed operation %s", name)
			}
			installed = append(installed, m)
		}
	}
	c.domainOps = installed
	return nil
}

//go:embed rc7/*.json rc7/*.yaml
var rc7Files embed.FS

// RC7Snapshot returns the offline bundle packaged with this build.
func RC7Snapshot() (fs.FS, string, error) {
	files, err := fs.Sub(rc7Files, "rc7")
	return files, combinedPin, err
}

// The RC7 draft identity uses strings where RC6 used authority records.
// Trust only the exact descriptors installed by this pinned adapter.
type RC7Verifier func(string, json.RawMessage) bool

var rc7Projection = sync.OnceValues(func() (RC7Verifier, error) {
	files, pin, err := RC7Snapshot()
	if err != nil {
		return nil, err
	}
	return NewRC7Verifier(files, pin)
})

// NewRC7Verifier binds a single command tree to one trusted installation.
// Never extend the accepted descriptor set with server-supplied declarations.
func NewRC7Verifier(files fs.FS, pin string) (RC7Verifier, error) {
	if !isCombined(pin) {
		return nil, fmt.Errorf("unsupported RC7 projection digest")
	}
	var cfg Config
	if err := cfg.InstallRC7Operations(files, pin, true); err != nil {
		return nil, err
	}
	expected := map[string]any{}
	for _, op := range cfg.domainOps {
		var value any
		if err := json.Unmarshal(op.member, &value); err != nil {
			return nil, err
		}
		expected[op.id] = value
	}
	return func(id string, raw json.RawMessage) bool {
		var value any
		return expected[id] != nil && json.Unmarshal(raw, &value) == nil && reflect.DeepEqual(expected[id], value)
	}, nil
}

func VerifiedRC7Operation(id string, raw json.RawMessage) bool {
	verify, err := rc7Projection()
	return err == nil && verify(id, raw)
}

// The adapter implements these two specific families. Verify the complete
// nominal hierarchy against the hash-checked fixture before enabling it.
func verifyRelationships(raw []byte, authorities map[string]string, nominal bool) error {
	var defs map[string]map[string]struct {
		WireTag    string
		Refines    bdpbead.TypeRef
		Metadata   map[string]any
		Properties []struct {
			Name, Access string
			Type         struct {
				Kind string
				To   bdpbead.TypeRef
			}
		}
	}
	if err := json.Unmarshal(raw, &defs); err != nil {
		return err
	}
	if nominal {
		issue := defs["issue"]
		if len(issue) != 21 || issue["Dependency"].WireTag != "" || issue["SchedulingDependency"].WireTag != "" {
			return fmt.Errorf("invalid Issue relationship family")
		}
		for name, decl := range issue {
			if name == "Dependency" || name == "SchedulingDependency" {
				continue
			}
			if !bdpbead.ValidDependencyBinding(decl.WireTag, name, decl.Refines, authorities["issue"]) {
				return fmt.Errorf("invalid Issue relationship %s", name)
			}
		}
	}
	for _, d := range []struct{ pkg, name, parent, source, target, policy string }{
		{"memory", "Supersession", "Relationship", "Memory", "Memory", "acyclic"},
		{"memory", "Containment", "Relationship", "Constraint", "Constraint", "acyclic"},
		{"memory", "Requires", "Relationship", "Constraint", "Constraint", ""},
		{"memory", "Governance", "Relationship", "Memory", "Constraint", ""},
		{"issue", "Dependency", "Relationship", "Issue", "Issue", "unique"},
		{"issue", "SchedulingDependency", "Dependency", "", "", "acyclic"},
		{"issue", "Blocks", "SchedulingDependency", "", "", ""},
		{"issue", "ConditionalBlocks", "SchedulingDependency", "", "", ""},
		{"issue", "ParentChild", "SchedulingDependency", "", "", ""},
	} {
		rel := defs[d.pkg][d.name]
		parent := d.pkg
		if d.parent == "Relationship" {
			parent = "model"
		}
		if rel.Refines != (bdpbead.TypeRef{Authority: authorities[parent], Type: d.parent}) || d.policy != "" && rel.Metadata["extern.bdp."+d.policy] != true {
			return fmt.Errorf("unexpected relationship %s.%s", d.pkg, d.name)
		}
		if d.source == "" {
			continue
		}
		for name, typ := range map[string]string{"source": d.source, "target": d.target} {
			found := false
			for _, f := range rel.Properties {
				if f.Name == name && f.Type.Kind == "ref" && f.Type.To == (bdpbead.TypeRef{Authority: authorities[d.pkg], Type: typ}) && (f.Access == "computed") == (name == "source") {
					found = true
				}
			}
			if !found {
				return fmt.Errorf("invalid endpoint %s.%s", d.name, name)
			}
		}
	}
	return nil
}
