package httpapi

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"reflect"
	"slices"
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
		if err = verifyRelationships(raw, manifest.Authorities, isNominal(pin)); err != nil {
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

// Separate opt-in engineering profile. The built-in snapshot stays pinned.
const annotationProfilePin = "af1de59d8905369f118c559f741e6db8196ded9f66a30d2fe5e16344e8ddc93b"
const annotationProfileAuthority = "urn:bdp:rc7:68b5188b862cb84494f003bf899e057e12690bb99ae580a1bd47f89a1b248739:annotation"

func isNominal(pin string) bool  { return pin == nominalPin || pin == annotationProfilePin }
func isLinked(pin string) bool   { return pin == linkedPin || isNominal(pin) }
func isCombined(pin string) bool { return pin == combinedPin || isLinked(pin) }

const combinedPin = "bdeadd12a3c8b5d38caab345122f57219264568e07e073a998f7d489723246e8"
const memoryPin = "b6d4645c377851429aadc8a3ada26105e86f304165af2dc92900df475e2b79b3"

type domainResource struct {
	id     string
	member json.RawMessage
}

type domainOp struct {
	write                  bool
	name, id               string
	base                   bdpbead.TypeRef
	member                 json.RawMessage
	args, success, failure func([]byte) error
}

func (c *Config) InstallRC7Operations(root fs.FS, pin string, writable bool) error {
	if pin != memoryPin && !isCombined(pin) {
		// A registry-only snapshot is allowed, but an unknown Call catalog
		// must not silently start a provider with no domain operations.
		if _, err := fs.Stat(root, "operations.json"); err == nil || !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("unsupported RC7 installation digest")
		}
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
	if pin == annotationProfilePin {
		// Check the full closure before admitting either the service or client
		// tree, including payloads not directly consumed by this process.
		if manifest.Authorities["annotation"] != annotationProfileAuthority || len(manifest.SHA256) != 14 {
			return fmt.Errorf("unexpected annotation profile")
		}
		for name, hash := range manifest.SHA256 {
			if _, err := read(name, hash); err != nil {
				return err
			}
		}
		if _, err := LoadGenericRegistry(root, pin, nil); err != nil {
			return err
		}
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
	var installedTypes, installedPackages, transferPackages []domainResource
	seenTypes := make(map[string]bool)
	packages := []string{"memory"}
	if isCombined(pin) {
		packages = append(packages, "issue", "annotation")
	}
	if pin == annotationProfilePin {
		packages = append(packages, "model")
	}
	for _, pkgName := range packages {
		if pkgName == "model" {
			// This installation belongs to the local adapter. Its generator
			// requires the same manifest digest as this profile.
			raw = rc7Model
			if fmt.Sprintf("%x", sha256.Sum256(raw)) != "36e13da36862635c1c5476e20c9ccac236c6fcd75036be1a3e44afb1d2c95124" {
				return fmt.Errorf("invalid RC7 Model installation")
			}
		} else {
			raw, err = read(pkgName+".members.json", manifest.SHA256[pkgName+".members.json"])
			if err != nil {
				return err
			}
		}
		var members []json.RawMessage
		if err = json.Unmarshal(raw, &members); err != nil {
			return err
		}
		var pkg struct {
			ID              struct{ ID string }
			Type, Authority string
			Body            struct {
				Name, PackageAuthority, Version string
				Members                         map[string]struct{ ID string }
			}
		}
		if len(members) == 0 || json.Unmarshal(members[0], &pkg) != nil {
			return fmt.Errorf("missing installed package")
		}
		// A descriptor can be visible when its enclosing Package is not.
		// Track actual installed bindings after write access and handler checks.
		visible := make(map[string]string)
		// Publish only whole descriptors from the pinned member files. The
		// registry includes schema definitions that are not mounted resources.
		for _, entry := range members[1:] {
			var desc struct {
				ID   struct{ ID string }
				Type string
				Body struct{ MemberName, PackageAuthority string }
			}
			if err := json.Unmarshal(entry, &desc); err != nil {
				return err
			}
			if desc.Type != "BeadType" {
				continue
			}
			id := desc.ID.ID
			if id == "" || seenTypes[id] || pkg.Body.Members[desc.Body.MemberName].ID != id ||
				desc.Body.PackageAuthority != manifest.Authorities[pkgName] {
				return fmt.Errorf("invalid installed type %s", id)
			}
			seenTypes[id] = true
			visible[desc.Body.MemberName] = id
			installedTypes = append(installedTypes, domainResource{id: id, member: entry})
		}

		base := bdpbead.TypeRef{Authority: manifest.Authorities[pkgName], Type: "Memory"}
		names := []string{"getSuccessorChain", "listSupersedes", "supersedeMemory"}
		if pkgName == "model" {
			if len(visible) != 5 || len(pkg.Body.Members) != len(visible) {
				return fmt.Errorf("incomplete Model installation")
			}
			names = nil
		}
		if isCombined(pin) && pkgName == "memory" {
			names = append(names, "createReference", "createSubjectTo", "createRequires", "createSubrequirement", "listReferences", "listReferencedBy", "listRequirements", "listRequiredBy", "getSubrequirements", "getParent", "listConstraints", "listSubjects", "remember", "recall", "memories")
		}
		if pkgName == "memory" && pin == annotationProfilePin {
			names = append(names, "forget")
		}
		if pkgName == "annotation" {
			if pin != annotationProfilePin {
				continue
			}
			base.Type = "Annotation"
			names = []string{"addComment", "listComments", "addLabels", "removeLabels", "renameLabel", "propagateLabel", "removeLabelsByPrefix"}
		}
		if pkgName == "issue" {
			base.Type = "Issue"
			blockers := "listBlockingAnnotations"
			if pin == annotationProfilePin {
				blockers = "listBlockingDependencies"
			}
			names = []string{"addDependency", "removeDependency", "listDependencies", "countDependencyEdges", "listRelatedIssues", "getDependencyTree", "listDependencyCycles", "listReadyWork", "countReadyWork", "listBlockedIssues", blockers}
			if pin == annotationProfilePin {
				names = append(names, "compareAndSetMetadata", "closeIssue", "reopenIssue", "claimIssue", "claimNextIssue", "releaseIssue", "heartbeatIssue", "deferIssue", "reclaimIssues", "getContext", "getStats")
			}
		}
		for _, name := range names {
			write := pkgName == "annotation" && name != "listComments" || issueClaimOperation(name) || name == "closeIssue" || name == "reopenIssue" || name == "compareAndSetMetadata" || name == "supersedeMemory" || name == "remember" || name == "forget" || strings.HasPrefix(name, "create") || name == "addDependency" || name == "removeDependency"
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
			if name == "forget" {
				var rep map[string]any
				if err := json.Unmarshal(m.member, &rep); err != nil {
					return err
				}
				body, _ := rep["body"].(map[string]any)
				if body["limitsFor"] != pkg.Body.Version || pkg.Body.Version == "" {
					return fmt.Errorf("unverified forget limits")
				}
				body["limits"] = map[string]bool{"ifRevision": false, "precondition": true}
				m.member, err = json.Marshal(rep)
				if err != nil {
					return err
				}
			}
			installed = append(installed, m)
			visible[name] = id
		}
		// Model package-visibility forbids returning a filtered map. Use the
		// pinned Package verbatim only if every member can be read here.
		if pin == annotationProfilePin && len(visible) == len(pkg.Body.Members) {
			if pkg.Type != "Package" || pkg.ID.ID == "" || pkg.Authority != manifest.Authorities["model"] || pkg.Body.Name != pkgName || pkg.Body.PackageAuthority != base.Authority {
				return fmt.Errorf("invalid package identity for %s", pkgName)
			}
			for name, binding := range pkg.Body.Members {
				if binding.ID == "" || visible[name] != binding.ID {
					return fmt.Errorf("invalid package binding %s/%s", pkgName, name)
				}
			}
			installedPackages = append(installedPackages, domainResource{id: pkg.ID.ID, member: members[0]})
		}
	}
	if pin == annotationProfilePin {
		if manifest.Authorities["model"] != bdpcatalog.SnapshotModelURI || manifest.Authorities["core"] != bdpcatalog.SnapshotCoreURI {
			return fmt.Errorf("unexpected Core authorities")
		}
		transfer := ops["core/export"]
		restore := ops["core/import"]
		if restore.Transport != "POST" || restore.MemberName != "import" || restore.PackageAuthority != manifest.Authorities["core"] ||
			transfer.Transport != "GET" || transfer.MemberName != "export" || transfer.PackageAuthority != manifest.Authorities["core"] ||
			fmt.Sprintf("%x", sha256.Sum256(rc7Import)) != "2dbe829f89edf8083b13013dc6e3110741aa6b1ee91cc70d74383544ab1858bb" ||
			fmt.Sprintf("%x", sha256.Sum256(rc7Export)) != "066f41948c23fa321c61342f15d8d2f630085d83313390a656fd324f44ca1d1f" {
			return fmt.Errorf("invalid Core transfer binding")
		}
		// The two Core types are readable independently of the Package
		// map. Do not publish a partial Core map while transfers are missing.
		var types []json.RawMessage
		if fmt.Sprintf("%x", sha256.Sum256(rc7CoreTypes)) != "080470887fd51134e68610a5bd4d5074d7f22b75b360c372d96f93ce473191fb" || json.Unmarshal(rc7CoreTypes, &types) != nil || len(types) != 2 {
			return fmt.Errorf("invalid RC7 Core type inventory")
		}
		for _, raw := range types {
			var typ struct {
				ID              struct{ ID string }
				Type, Authority string
				Body            struct{ MemberName, PackageAuthority string }
			}
			if err := json.Unmarshal(raw, &typ); err != nil {
				return err
			}
			name, id := typ.Body.MemberName, typ.ID.ID
			if (name != "Alias" && name != "Capabilities") || id != "sys/packages/core/"+name || seenTypes[id] || typ.Type != "BeadType" || typ.Authority != manifest.Authorities["model"] || typ.Body.PackageAuthority != manifest.Authorities["core"] || validators["core."+name] == nil {
				return fmt.Errorf("invalid Core type binding %s", name)
			}
			seenTypes[id] = true
			installedTypes = append(installedTypes, domainResource{id: id, member: raw})
		}
		cat, err := bdpcatalog.SnapshotCore()
		if err != nil {
			return err
		}
		for _, member := range cat.Ops() {
			op := ops[member.Path]
			transport := "Call"
			if member.Path == "core/show" {
				transport = "GET"
			}
			if op.MemberName != member.Name || op.Transport != transport || op.PackageAuthority != member.Authority {
				return fmt.Errorf("unexpected Core binding %s", member.Path)
			}
		}
		// Reuse the reviewed graph contract without the versioned peer's
		// installation revision and offer inline selection. Keep validators bound to this distribution.
		g := ops["stdlib/graph"]
		if fmt.Sprintf("%x", sha256.Sum256(rc7Graph)) != "3884df5dd37968d0f764e2d6b4092f3292768d18c19d9d864b69b09d35bdb230" || g.PackageAuthority != manifest.Authorities["stdlib"] || g.MemberName != "graph" || g.Transport != "Call" {
			return fmt.Errorf("invalid Stdlib graph binding")
		}
		graph := domainOp{id: "sys/packages/stdlib/graph", name: g.MemberName, member: rc7Graph, args: validators[strings.TrimPrefix(g.Arguments, "#/$defs/")], success: validators[strings.TrimPrefix(g.Success, "#/$defs/")]}
		if graph.args == nil || graph.success == nil {
			return fmt.Errorf("incomplete Stdlib graph contract")
		}
		installed = append(installed, graph)
		var reads map[string]json.RawMessage
		if fmt.Sprintf("%x", sha256.Sum256(rc7Reads)) != "88615c6fe920aeb427bc7545928ef1420370bafa9d7be7e9dde6d87da91ac006" || json.Unmarshal(rc7Reads, &reads) != nil || len(reads) != 4 {
			return fmt.Errorf("invalid Stdlib read inventory")
		}
		for _, name := range []string{"query", "count", "search", "groupCount"} {
			d := ops["stdlib/"+name]
			var member struct {
				ID   struct{ ID string }
				Body struct{ MemberName, PackageAuthority string }
			}
			if json.Unmarshal(reads[name], &member) != nil || member.ID.ID != "sys/packages/stdlib/"+name || member.Body.MemberName != name || member.Body.PackageAuthority != manifest.Authorities["stdlib"] || d.PackageAuthority != member.Body.PackageAuthority || d.MemberName != name || d.Transport != "Call" {
				return fmt.Errorf("invalid Stdlib binding %s", name)
			}
			if name == "query" {
				var rep map[string]any
				if err := json.Unmarshal(reads[name], &rep); err != nil {
					return err
				}
				body, _ := rep["body"].(map[string]any)
				if err := bdpcatalog.ReflectProjectedSequence(body, "stdlib.query.success"); err != nil {
					return err
				}
				reads[name], err = json.Marshal(rep)
				if err != nil {
					return err
				}
			}
			read := domainOp{id: member.ID.ID, name: name, member: reads[name], args: validators[strings.TrimPrefix(d.Arguments, "#/$defs/")], success: validators[strings.TrimPrefix(d.Success, "#/$defs/")]}
			if read.args == nil || read.success == nil {
				return fmt.Errorf("incomplete Stdlib contract %s", name)
			}
			installed = append(installed, read)
		}
		if writable {
			// Resolve actual local IDs from the installation, including transfer
			// descriptors. Never publish a filtered Package on the read profile.
			core := []json.RawMessage{rc7Export, rc7Import}
			core = append(core, types...)
			for _, op := range cat.Ops() {
				core = append(core, op.Member)
			}
			stdlib := []json.RawMessage{graph.member, reads["query"], reads["search"], reads["count"], reads["groupCount"]}
			for _, pkg := range []struct {
				name        string
				descriptors []json.RawMessage
			}{{"core", core}, {"stdlib", stdlib}} {
				file := pkg.name + ".yaml"
				declaration, err := read(file, manifest.SHA256[file])
				if err != nil {
					return err
				}
				resource, err := rc7InstalledPackage(pkg.name, declaration, manifest.Authorities, pkg.descriptors)
				if err != nil {
					return err
				}
				transferPackages = append(transferPackages, resource)
			}
		}
		c.genericCore = cat
	}
	c.domainOps = installed
	c.domainTypes = installedTypes
	c.domainPackages = installedPackages
	c.transferPackages = transferPackages
	return nil
}

// rc7InstalledPackage binds the frozen Set 1 distribution to this server's
// installed descriptors. The two local Package IDs are owned by this adapter.
// Only the declarations name the required bindings, including import aliases.
func rc7InstalledPackage(name string, declaration []byte, authorities map[string]string, descriptors []json.RawMessage) (domainResource, error) {
	var doc struct {
		Package, Version, Authority string
		Imports                     map[string]struct{ Authority, Version string }
		Types                       map[string]any `yaml:"beadTypes"`
		Operations                  map[string]any
	}
	if err := yaml.Unmarshal(declaration, &doc); err != nil {
		return domainResource{}, err
	}
	if doc.Package != name || doc.Version != "0.2.3" || doc.Authority == "" || doc.Authority != authorities[name] {
		return domainResource{}, fmt.Errorf("invalid RC7 package identity for %s", name)
	}
	type binding struct {
		ID string `json:"id"`
	}
	imports := map[string]binding{}
	for alias, imp := range doc.Imports {
		if (alias != "model" && !(alias == "core" && name == "stdlib")) || imp.Authority != authorities[alias] || imp.Version != "0.2.3" {
			return domainResource{}, fmt.Errorf("unresolved RC7 import %s/%s", name, alias)
		}
		imports[alias] = binding{"sys/packages/" + alias}
	}
	members := map[string]binding{}
	used := map[string]bool{}
	for _, raw := range descriptors {
		var m struct {
			ID              binding
			Type, Authority string
			Body            struct{ MemberName, PackageAuthority string }
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			return domainResource{}, err
		}
		key := m.Body.MemberName
		_, typ := doc.Types[key]
		_, op := doc.Operations[key]
		if key == "" || m.ID.ID == "" || used[m.ID.ID] || members[key].ID != "" || m.Authority != authorities["model"] || m.Body.PackageAuthority != doc.Authority ||
			!(typ && m.Type == "BeadType" || op && m.Type == "Operation") {
			return domainResource{}, fmt.Errorf("invalid RC7 member binding %s/%s", name, key)
		}
		members[key] = m.ID
		used[m.ID.ID] = true
	}
	if len(members) != len(doc.Types)+len(doc.Operations) {
		return domainResource{}, fmt.Errorf("incomplete RC7 package %s", name)
	}
	id := "sys/packages/" + name
	raw, err := json.Marshal(map[string]any{
		"id": binding{id}, "type": "Package", "authority": authorities["model"], "storageClass": "intrinsic",
		"body": map[string]any{"name": name, "version": doc.Version, "packageAuthority": doc.Authority, "imports": imports, "members": members},
	})
	return domainResource{id: id, member: raw}, err
}

const exportMemberID = "sys/packages/core/export"

//go:embed rc7_export.json
var rc7Export []byte

const importMemberID = "sys/packages/core/import"

//go:embed rc7_import.json
var rc7Import []byte

// Transfer members follow the availability of the underlying primitive.
func (s *Server) installedResources() []domainResource {
	rows := slices.Concat(s.cfg.domainTypes, s.cfg.domainPackages)
	if s.offersWorkspaceExport() {
		rows = append(rows, domainResource{id: exportMemberID, member: rc7Export})
	}
	if s.offersWorkspaceImport() {
		rows = append(rows, domainResource{id: importMemberID, member: rc7Import})
		rows = append(rows, s.cfg.transferPackages...)
	}
	return rows
}

//go:embed rc7_core_types.json
var rc7CoreTypes []byte

//go:embed rc7_model.json
var rc7Model []byte

//go:embed rc7_graph.json
var rc7Graph []byte

// Reviewed unversioned Stdlib members. Provider-specific limits are part of
// the pin. Only the storage revision differs from the versioned installation.
//
//go:embed rc7_reads.json
var rc7Reads []byte

//go:embed rc7/*.json rc7/*.yaml
var rc7Files embed.FS

// RC7Snapshot returns the offline bundle packaged with this build.
func RC7Snapshot() (fs.FS, string, error) {
	files, err := fs.Sub(rc7Files, "rc7")
	return files, annotationProfilePin, err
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
	if cfg.genericCore != nil {
		for _, op := range cfg.genericCore.Ops() {
			var value any
			if err := json.Unmarshal(op.Member, &value); err != nil {
				return nil, err
			}
			expected[op.InstalledID] = value
		}
	}
	for _, op := range cfg.domainOps {
		var value any
		if err := json.Unmarshal(op.member, &value); err != nil {
			return nil, err
		}
		expected[op.id] = value
	}
	if pin == annotationProfilePin {
		var export any
		if err := json.Unmarshal(rc7Export, &export); err != nil {
			return nil, err
		}
		expected[exportMemberID] = export
		var restore any
		if err := json.Unmarshal(rc7Import, &restore); err != nil {
			return nil, err
		}
		expected[importMemberID] = restore
	}
	return func(id string, raw json.RawMessage) bool {
		var value any
		local := expected[id]
		// A previous peer may still install the Issue comment writer or
		// blocking read. Both are client-only, with exact descriptor pins.
		if (local == nil && versionedPins[id] == "" && priorPeerHashes[id] == "") || json.Unmarshal(raw, &value) != nil {
			return false
		}
		if local != nil && reflect.DeepEqual(local, value) {
			return true
		}
		if pin != annotationProfilePin {
			return false
		}

		return versionedMember(id, value, local)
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

// versionedMember accepts the reviewed versioned installation only on the
// combined profile. A provider-local rev is opaque. Never normalize the ID,
// authority, signature, CLI aliases/defaults, output shape or effective limits.
func versionedMember(id string, got, expected any) bool {
	v, ok := got.(map[string]any)
	if !ok || v["storageClass"] != "intrinsic" {
		return false
	}
	key, _ := v["id"].(map[string]any)
	rev, _ := key["rev"].(string)
	if len(key) != 2 || key["id"] != id || strings.TrimSpace(rev) == "" {
		return false
	}
	delete(key, "rev")
	if hash := priorPeerHashes[id]; hash != "" {
		if raw, err := json.Marshal(v); err == nil && fmt.Sprintf("%x", sha256.Sum256(raw)) == hash {
			return true
		}
	}
	if pin, pinned := versionedPins[id]; pinned {
		if !normalizeMemberSchemas(v) {
			return false
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return false
		}
		hash := fmt.Sprintf("%x", sha256.Sum256(raw))
		// The same versioned core/list contract also ships with the
		// ProjectedResource array lifted to a Model sequence. Pin the
		// whole alternate descriptor, including effective limits.
		const sequenceList = "19c059c2a74cb93bf5d0bfc39b1fefffd233a503ac71da88b9f605b88232ab69"
		return hash == pin || id == "sys/packages/core/list" && hash == sequenceList
	}
	switch id {
	case "sys/packages/stdlib/query":
		// The pinned PG profile still exposes a materialized array signature.
		// Accept only its exact previous contract or the new sequence contract.
		if reflect.DeepEqual(expected, v) {
			return true
		}
		var reads map[string]any
		return json.Unmarshal(rc7Reads, &reads) == nil && reflect.DeepEqual(reads["query"], v)
	case "sys/packages/stdlib/count", "sys/packages/stdlib/search", "sys/packages/stdlib/groupCount":
		return reflect.DeepEqual(expected, v)
	}
	var mount string
	switch {
	case strings.HasPrefix(id, "sys/packages/memory/"):
		mount = "/memory"
	case strings.HasPrefix(id, "sys/packages/issue/"), strings.HasPrefix(id, "sys/packages/annotation/"):
		mount = "/"
	default:
		return false
	}
	meta, _ := v["metadata"].(map[string]any)
	cli, _ := meta["extern.cli"].(map[string]any)
	if cli["mount"] != mount {
		return false
	}
	delete(cli, "mount")
	delete(v, "storageClass")
	return reflect.DeepEqual(expected, v)
}

// The schema text is itself a JSON document. Compare the complete linked
// definition graph regardless of object key order inside that string.
func normalizeMemberSchemas(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if key == "jsonSchema" {
				schema, _ := child.(map[string]any)
				text, ok := schema["text"].(string)
				var body map[string]any
				if !ok || json.Unmarshal([]byte(text), &body) != nil || body == nil {
					return false
				}
				schema["text"] = body
			} else if !normalizeMemberSchemas(child) {
				return false
			}
		}
	case []any:
		for _, child := range v {
			if !normalizeMemberSchemas(child) {
				return false
			}
		}
	}
	return true
}

// Exact versioned peer wrappers from ffd5072a, excluding only the storage
// revision. These pins never install or advertise a legacy operation locally.
var priorPeerHashes = map[string]string{
	"sys/packages/annotation/comments":             "a4063143a9157a152597f2ff3b32f4103ae5f05f73d9e748ca258c5ecbde57f3",
	"sys/packages/annotation/label/add":            "4f84ccb189c7b784118c1b83c1fa32674108b63012921952e4a499e76bdd46c0",
	"sys/packages/annotation/label/propagate":      "075cd6f1e3b3ec88fe122f2a4be355c269f7687b1f8dc1aea51470db94e0118a",
	"sys/packages/annotation/label/remove":         "45e5e57d3463ea9cab760f9e589bcd18b1287ba51ae1a4bb09f6d9736d119687",
	"sys/packages/annotation/label/removeByPrefix": "0085f10ce47bf654296c84c9f34a2c9e6a604d45667636033ad1d2ab91c82099",
	"sys/packages/annotation/label/rename":         "c3e90327b7d199a5604b359a6e8a9f8e510b8728ec0e5c12167f72431e237cfc",
	"sys/packages/issue/blocked":                   "6b7b6788578f31c1b0d3205edda6e0ab9b31dad9771bddcbfe15eee77da9f6d5",
	"sys/packages/issue/blocking-annotations":      "da4889044b13bb042fded27eaf6586392559d70280153f1838770567a132447a",
	"sys/packages/issue/claim":                     "30829b23e09195f0c024ae0602074ec655006aaa700cac67b7a2d45f51f7ecd0",
	"sys/packages/issue/claim-next":                "26c95326f27432e53fb634268b6e238deebd0d294d2beac9cc3e83ecbe0eb505",
	"sys/packages/issue/close":                     "8585fe601abc7097bad40c1c68a00a246c000e8e77a866d7a8be8909385d9633",
	"sys/packages/issue/comment":                   "7a4a9e26b6af9fbdcae2f9f592310917cf25b2181d53dba6e2cb90b21f738cd8",
	"sys/packages/issue/context":                   "b791c0e36ca43259ca771aad9fbb40467ba1d4f69beb00a0ec274f77c8186d50",
	"sys/packages/issue/defer":                     "fb5f93785a058b854c18ed04e206e62e6d3b085688bb70bad96c5805cded6094",
	"sys/packages/issue/dep/add":                   "d80e97c5fde6b2620c13e5dc772ae3c3cea81fa878774e964468b08873d40e6d",
	"sys/packages/issue/dep/count":                 "810f0f6e814d9b1f03fb5b8554e434ec1c543505140ca904b2741901e4b48f8d",
	"sys/packages/issue/dep/cycles":                "d6cf75f6cf25101c821b0a476e90ad0b523dc11009a770eb0dd82cc3a220e4e8",
	"sys/packages/issue/dep/edges":                 "6f8949297c988f6f3e64ab556df4556d72598370cbffd61536bcbf597a502336",
	"sys/packages/issue/dep/list":                  "8cf420ee17804c5837e0de226cfff372b11298a64ca5a7d7080694dceaf53bca",
	"sys/packages/issue/dep/remove":                "5b659489e597b8a9f78e6beaa3ead3e039912e1dbe3230c7bfbc2dcc5be0356d",
	"sys/packages/issue/dep/tree":                  "249d69d1099c81f3eeb54aad21f21e0b1c012a0087a20efd4dd3c5eeb2ee8d25",
	"sys/packages/issue/heartbeat":                 "3e342988401b9a26e2dceb36352769abb40876b3c9c2f616fcc93848b9e19776",
	"sys/packages/issue/metadata/compare-and-set":  "a3aaee5b1e6b63d2a0578d5eb7bbcb7ecf84a512e05da9a4df525e6214d25076",
	"sys/packages/issue/ready":                     "b055f04338ffc3e4b4acb64df1e63411ff084999f49ed749095d63349b25149d",
	"sys/packages/issue/ready-count":               "20262e2182195c508bd6db5e4d22aba83a94bd053a856ec731e4199113e49af0",
	"sys/packages/issue/reclaim":                   "26c58f87acf97afe4d26e61a6169ac21a3d81dcbfc335e0ab0953c7966a79cd9",
	"sys/packages/issue/reopen":                    "57d15cc74e81a187c9db57b8fa14d7f8e9ed97cd3059218b9aa4d6c538b5fcb5",
	"sys/packages/issue/stats":                     "c8498f4dac2445acab4ab041e4d8b4791570f79b1ea722f13d5dddf7ec92431d",
	"sys/packages/issue/unclaim":                   "71a5b1d7204c4f2173320e52f503860b0fc41a8d61348e33a32d7f728fd923ab",
	"sys/packages/memory/constraints":              "7af35bf48be21f412d1da61039fecd16b3fbb32eace63eb0bf78331154d7ce28",
	"sys/packages/memory/forget":                   "559e3f382c7894432bd26ce401b975ba8213bfed0ede0e04419c58973fb84c70",
	"sys/packages/memory/memories":                 "e90206b6392c93109f71279c895fdef5159ab7172e5e6c1212391d72067d44ef",
	"sys/packages/memory/parent":                   "eeb102c0410acfb36322fbe3f7498041a95da58173ce2f1dbd3d2e16238cd63f",
	"sys/packages/memory/recall":                   "6827d36545a16f4dc58f11dade6307f5c1faa118b632790382d89816e852dcaf",
	"sys/packages/memory/reference":                "a4a43545725aea30355b126a4dca9837612a6ac80be0c1bb115f2df36a8c4521",
	"sys/packages/memory/referenced-by":            "a17831a0ff8c6f839b06a61760fcfab35b9aabad5e5bbe9fe0a06f36fa39700d",
	"sys/packages/memory/references":               "169598b02458c4e1629f99b5a48d41278327e1d7f6e4e96d9fa7cb71ae110f55",
	"sys/packages/memory/remember":                 "9395477a4280655fd2e0fa6cb4d454b5704c1b42c6229018d503c8f57b4ce364",
	"sys/packages/memory/required-by":              "ea002e5d6df2b5e1c89fd658a69faddffb860d8e1a9812da826ae3f29130a435",
	"sys/packages/memory/requirements":             "b7bd94d4eeae596b45a2c9c7d1a1baf671dfdbddb52d8b8b2cbe6c74935cf4e9",
	"sys/packages/memory/requires":                 "7a53ef532b90d70aa5063f264c31f411d1040b3622d820def5110d7c12f3f472",
	"sys/packages/memory/subject-to":               "c7c492d31a764d4048f993541e2a2ce866a9fa42de5143e965f6d164738c6723",
	"sys/packages/memory/subjects":                 "33cd721bf2a44a07d6be641a91d855a438e9088722b9b5001d45d26871dee1a9",
	"sys/packages/memory/subrequirement":           "515cf1c694aed8d923487b0f713f0597f3805e46dc12eb293650c77ddc201841",
	"sys/packages/memory/subrequirements":          "db6a07c6286b8b93018cfda247618471341a6e9071ed94142fe8c02de9251444",
	"sys/packages/memory/successor":                "381f8aaaf7c6589c51a26c18ad7f42ee8d52c0bc59f59cc63ddd9058959a66e6",
	"sys/packages/memory/supersede":                "0d9954b610fca1a56beaf3985a8b33efd57414f5e4eaff6d03f3e69c6e4d8883",
	"sys/packages/memory/supersedes":               "904dcbebd1ec03a30465b5a047fea4f330b8aec6f9db6e213351ee7f17c6bb7a",
	"sys/packages/stdlib/count":                    "93945633478c8c762c84d937922e3011530c71a73e677c360a6e37b00df742cb",
	"sys/packages/stdlib/query":                    "0ea9638bd1310873830d8724359719e34a0287b19e8a964c812a27bd96ad1821",
	"sys/packages/stdlib/search":                   "ff8787dbf3562bec006c38caf2fafe32555e684c93931456eb22ec5220978e60",
}

// Generated from the pinned set1 schemas and versioned CLI profile.
// A different limits profile needs independent review.
var versionedPins = map[string]string{
	"sys/packages/stdlib/graph": "f4f973de3a17f573859028822d57bf908cf73426fe510537da77a6c9a2f1e5fb",
	"sys/packages/core/create":  "696f9d39b4fdb2e0408552cc4b0229b6d761983fba48671c5b5760b3386ce22d",
	"sys/packages/core/update":  "71ec60340a3f51926399b9a0674251ea5fd72a860bfc9a6a4dd4f28e55c0e055",
	"sys/packages/core/delete":  "d0b6c29d6321d9d7fda3390c7a1f530ab26418cd608e957b6e15b6205ded3695",
	"sys/packages/core/show":    "77315ee4424ed3a5ee93a3187450ce095e1af007851179e3d2b330be7479f315",
	"sys/packages/core/list":    "820ad8cb3fccf5baa8cb68e7d21afcc654a10c332dc04fc0c0d2affd6517403f",
}

// Only the combined, validated RC7 workspace owns all durable rows. An
// earlier catalog may share the same paths but not the same authority.
func (s *Server) offersWorkspaceExport() bool {
	return !s.cfg.EventsJournalEnabled && s.usesSnapshotCore()
}

func (s *Server) usesSnapshotCore() bool {
	if s.cfg.GenericReads == nil || s.cfg.genericCore == nil || len(s.cfg.domainOps) == 0 {
		return false
	}
	show := s.cfg.genericCore.Op("core/show")
	return show != nil && show.Authority == bdpcatalog.SnapshotCoreURI
}

// RC7Backup retains the original source records, including exact numbers,
// in file order. Position i in Records has import ordinal i+1.
type RC7Backup struct {
	History bool
	Records []json.RawMessage
}

var backupSchemas = sync.OnceValues(func() (map[string]func([]byte) error, error) {
	raw, err := rc7Files.ReadFile("rc7/set1.schema.json")
	if err != nil {
		return nil, err
	}
	return bdpcatalog.BodyValidators(raw)
})

// ParseRC7Backup checks a complete upload before forwarding or staging it.
// This verifies the envelope only. The destination still owns authorization,
// type-specific validation, references and conflict resolution.
func ParseRC7Backup(raw []byte) (RC7Backup, error) {
	var backup RC7Backup
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		return backup, errors.New("expected an LF-terminated backup")
	}
	schemas, err := backupSchemas()
	if err != nil {
		return backup, err
	}
	// Avoid allocating one slice per newline up front for malformed input.
	var lines []json.RawMessage
	for line := range bytes.SplitSeq(raw[:len(raw)-1], []byte{'\n'}) {
		if len(line) == 0 || !bdpbead.UniqueJSON(line) {
			return RC7Backup{}, fmt.Errorf("invalid or ambiguous JSON at backup line %d", len(lines)+1)
		}
		lines = append(lines, line)
	}
	if len(lines) < 2 {
		return backup, errors.New("missing backup boundaries")
	}
	for i, line := range lines {
		key := "core.Resource"
		switch i {
		case 0:
			key = "core.ExportBegin"
		case len(lines) - 1:
			key = "core.ExportEnd"
		}
		validate := schemas[key]
		if validate == nil || validate(line) != nil {
			return RC7Backup{}, fmt.Errorf("invalid %s at backup line %d", key, i+1)
		}
		if i > 0 && i < len(lines)-1 {
			var row struct{ ID struct{ ID string } }
			if json.Unmarshal(line, &row) != nil || row.ID.ID == "" {
				return RC7Backup{}, fmt.Errorf("missing resource ID at backup line %d", i+1)
			}
		}
	}
	var begin struct {
		History       bool
		Scope         string
		ChangeOrdinal *int64
	}
	var end struct{ Count int }
	if json.Unmarshal(lines[0], &begin) != nil || (begin.ChangeOrdinal != nil && *begin.ChangeOrdinal < 0) {
		return RC7Backup{}, errors.New("invalid export-begin")
	}
	scope, err := url.Parse(begin.Scope)
	if err != nil || scope.Hostname() == "" || (scope.Scheme != "http" && scope.Scheme != "https") {
		return RC7Backup{}, errors.New("invalid export scope")
	}
	if json.Unmarshal(lines[len(lines)-1], &end) != nil || end.Count != len(lines)-2 {
		return RC7Backup{}, errors.New("export-end count differs from resource count")
	}
	backup.History = begin.History
	backup.Records = lines[1 : len(lines)-1]
	return backup, nil
}

// ValidateImportReport checks the direct Protocol report, never a legacy
// acknowledgement. Completion also depends on the uploaded file and controls.
func ValidateImportReport(raw []byte) error {
	schemas, err := backupSchemas()
	if err != nil {
		return err
	}
	validate := schemas["core.ImportReport"]
	if validate == nil || !bdpbead.UniqueJSON(raw) {
		return errors.New("invalid import report")
	}
	return validate(raw)
}
