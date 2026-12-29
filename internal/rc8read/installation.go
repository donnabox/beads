package rc8read

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"net/url"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

// Derived only from the pinned Core and Model packages by render_catalog.py.
// Decode fresh objects to prevent projections from mutating subsequent reads.
//
//go:embed catalog.json
var catalog []byte

func descriptors() []object {
	var rows []object
	d := json.NewDecoder(bytes.NewReader(catalog))
	d.UseNumber()
	if err := d.Decode(&rows); err != nil {
		panic(err)
	}
	return rows
}

func member(name string) object {
	for _, r := range descriptors() {
		if rowID(r) == name {
			return r
		}
	}
	return nil
}

type coreBinding struct {
	operations map[string]object
	points     map[string]object
}

// The digest supplied out of band binds the exact scope, implementation,
// signatures and limits. Never infer trust from a peer's own inventory.
func installation(base string, doc object) (*coreBinding, error) {
	rows, _ := doc["installation"].([]any)
	byID := map[string]object{}
	packages := map[string]object{}
	for _, item := range rows {
		r := obj(item)
		id := rowID(r)
		if _, _, e := target(base, []string{"show", id}); e != nil || byID[id] != nil || !hasOnly(obj(r["id"]), "id rev") || !validInstalledRevision(r) || !conforms(str(r["type"]), r["body"]) || !conforms("Resource", r) {
			return nil, invalidReply
		}
		byID[id] = r
		if r["type"] == "Package" {
			n := str(obj(r["body"])["name"])
			if packages[n] != nil {
				return nil, invalidReply
			}
			packages[n] = r
		}
	}
	if len(packages) != 2 || packages["model"] == nil || packages["core"] == nil {
		return nil, invalidReply
	}
	model := str(obj(packages["model"]["body"])["packageAuthority"])
	core := str(obj(packages["core"]["body"])["packageAuthority"])
	if core == model || model == "" || core == "" {
		return nil, invalidReply
	}
	results := map[string]object{}
	for _, r := range byID {
		if r["authority"] != model {
			return nil, invalidReply
		}
	}
	// Decode the embedded catalog once for this validation. Keep the
	// first match as member does. No decoded row escapes this call.
	localByID := map[string]object{}
	for _, row := range descriptors() {
		id := rowID(row)
		if _, exists := localByID[id]; !exists {
			localByID[id] = row
		}
	}
	used := map[string]bool{}
	sourceCount := 0
	for n, p := range packages {
		body := obj(p["body"])
		a := str(body["packageAuthority"])
		def := byID[rowIDRef(body["definition"])]
		if def["type"] != "PackageDefinition" || !reflect.DeepEqual(def["id"], body["definition"]) || obj(def["body"])["packageAuthority"] != a {
			return nil, invalidReply
		}
		used[rowID(def)] = true
		used[rowID(p)] = true
		local := obj(localByID["sys/packages/"+n]["body"])
		if body["version"] != local["version"] {
			return nil, invalidReply
		}
		imports := object{}
		if n == "core" {
			imports["model"] = packages["model"]["id"]
		}
		if !reflect.DeepEqual(body["imports"], imports) {
			return nil, invalidReply
		}
		members := obj(body["members"])
		kinds := map[string]string{}
		for name, ref := range obj(local["members"]) {
			kinds[name] = str(localByID[rowIDRef(ref)]["type"])
		}
		if n == "model" && members["Relationship"] != nil {
			kinds["Relationship"] = "RelationshipType"
		}
		document := str(obj(def["body"])["document"])
		if exactSource(n, document) {
			// The independently digested scope map supplies the external
			// authority and the exact member index for this source pair.
			u, err := url.Parse(a)
			if err != nil || !u.IsAbs() || !durableDefinition(p) || !durableDefinition(def) || len(kinds) != len(obj(local["members"])) {
				return nil, invalidReply
			}
			sourceCount++
		} else if !boundDefinition(document, n, a, model, kinds) {
			return nil, invalidReply
		}
		if len(members) != len(kinds) {
			return nil, invalidReply
		}
		for name, kind := range kinds {
			id := rowIDRef(members[name])
			r := byID[id]
			b := obj(r["body"])
			if used[id] || r == nil || r["type"] != kind || b["packageAuthority"] != a || b["memberName"] != name || !reflect.DeepEqual(b["definition"], def["id"]) {
				return nil, invalidReply
			}
			used[id] = true
			if r["type"] == "Operation" {
				if !compatibleParams(b, obj(localByID["sys/packages/core/"+name]["body"])) {
					return nil, invalidReply
				}
				results[name] = r
			}
		}
	}
	if len(used) != len(rows) || sourceCount == 1 {
		return nil, invalidReply
	}
	return &coreBinding{operations: results, points: byID}, nil
}

func rowIDRef(v any) string { return str(obj(v)["id"]) }

// The independent map must explicitly identify an unversioned projection.
// An absent storage class means durable. Null and empty pins are never omission.
func validInstalledRevision(r object) bool {
	rev, present := obj(r["id"])["rev"]
	if present {
		return str(rev) != ""
	}
	switch r["type"] {
	case "Operation", "BeadType", "RelationshipType":
		return r["storageClass"] == "intrinsic" && r["provenance"] == nil && r["createdAt"] == nil
	}
	return false
}

// Only independently approved documents enter this parser. Check declared
// identities and import selection as well as the digest of the whole artifact.
func boundDefinition(doc, n, a, model string, kinds map[string]string) bool {
	text, ok := strings.CutPrefix(doc, "---\n")
	front, _, end := strings.Cut(text, "\n---\n")
	var decl map[string]any
	if !ok || !end || yaml.Unmarshal([]byte(front), &decl) != nil || decl["package"] != n || decl["version"] != "0.2.3" || decl["authority"] != a {
		return false
	}
	imports := obj(decl["imports"])
	if n == "core" {
		imp := imports["model"]
		if len(imports) != 1 || imp != "^0.2" && imp != "0.2.3" && !(obj(imp)["authority"] == model && obj(imp)["version"] == "0.2.3") {
			return false
		}
	} else if len(imports) != 0 {
		return false
	}
	types, ops := obj(decl["beadTypes"]), obj(decl["operations"])
	count := len(types) + len(ops)
	if kinds["Relationship"] == "RelationshipType" {
		count++
	}
	if count != len(kinds) {
		return false
	}
	for name, kind := range kinds {
		switch kind {
		case "RelationshipType":
			if obj(decl["beadSchemas"])[name] == nil {
				return false
			}
		case "Operation":
			if ops[name] == nil {
				return false
			}
		default:
			if types[name] == nil {
				return false
			}
		}
	}
	return true
}

// The independently pinned signature can use a different type encoding.
// The names and required parameters the CLI binds must still agree.
func compatibleParams(actual, local object) bool {
	expected := map[string]any{}
	for _, p := range obj(local["signature"])["parameters"].([]any) {
		expected[str(obj(p)["name"])] = obj(p)["required"]
	}
	params, _ := obj(actual["signature"])["parameters"].([]any)
	for _, p := range params {
		name := str(obj(p)["name"])
		if required, ok := expected[name]; !ok || required != obj(p)["required"] {
			return false
		}
		delete(expected, name)
	}
	return len(expected) == 0
}

func durableDefinition(r object) bool {
	class, explicit := r["storageClass"]
	return !explicit || class == "durable"
}

// exactSource recognizes the d69a6d4e manifest files in declaration order,
// including each front matter and one LF between files. This identifies
// syntax only. Authority and addresses never come from a document digest.
func exactSource(name, document string) bool {
	switch name {
	case "model": // model, values, expressions, distribution
		return shaHex([]byte(document)) == "231c71dc15feface7c847015710c0d7328f63d05f10608ec9afb1996fa231cb6"
	case "core": // core, wire
		return shaHex([]byte(document)) == "92ed3e5389e0dc578881b69e618c566b67a1cbe7569918460e7026c875c4c1b7"
	}
	return false
}
