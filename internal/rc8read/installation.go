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

// exactSource recognizes the 55ee8243 manifest files in declaration order,
// including each front matter and one LF between files. This identifies
// syntax only. Authority and addresses never come from a document digest.
func exactSource(name, document string) bool {
	switch name {
	case "model": // model, values, expressions, distribution
		return shaHex([]byte(document)) == "21faf44bbfd8fb8d8497b2178f54985969fb86ff61f60513c6798f6600fa337c"
	case "core": // core, wire
		return shaHex([]byte(document)) == "33bded85137317709405699c7363f898809b10b674665c2d8dede3bf43c0e8bd"
	}
	return false
}

// An alternative assembly retains each stamped source in full. Reproduce
// these digests from the checked manifest, never from a provider response.
// Both packages must use the same recipe.
func stampedAssembly(name, doc string) bool {
	switch name {
	case "core":
		return shaHex([]byte(doc)) == "455e3c0a56a1aa32f98796c98cd0c17c5e9fcbd739051e622da8154783c0dc6b"
	case "model":
		return shaHex([]byte(doc)) == "3c5cd503e947514345be943210e6992bd936d43f5b67db1409e5c7cc80260669"
	}
	return false
}

// Match durable members against the stamped declarations with only the
// documented installation choices. Retain the original row for point reads.
func durableMember(want, got object) bool {
	if want["type"] != "Operation" {
		return reflect.DeepEqual(want, got)
	}
	body, local := obj(got["body"]), obj(want["body"])
	if body == nil {
		return false
	}
	if body["idempotency"] == false {
		local["idempotency"] = false
	}
	if _, ok := body["safe"]; !ok && local["safe"] == false {
		delete(local, "safe")
	}
	name := str(local["memberName"])
	if _, ok := body["atomic"]; !ok && name != "create" && name != "update" && name != "delete" {
		delete(local, "atomic")
	}
	if kind := map[string]string{"list": "ListLimits", "update": "UpdateLimits", "delete": "DeleteLimits"}[name]; kind != "" {
		if body["limitsFor"] != "0.2.3" || !conforms(kind, body["limits"]) {
			return false
		}
		local["limits"] = body["limits"]
	}
	for _, key := range []string{"bdp.cli.paths", "bdp.path"} {
		if _, ok := obj(got["metadata"])[key]; !ok {
			delete(obj(want["metadata"]), key)
		}
	}
	params, _ := obj(body["signature"])["parameters"].([]any)
	for _, raw := range params {
		p := obj(raw)
		md := obj(p["metadata"])
		if desc, ok := md["description"]; ok && str(desc) != "" && desc == p["about"] {
			delete(md, "description")
			if len(md) == 0 {
				delete(p, "metadata")
			}
		}
	}
	return reflect.DeepEqual(want, got)
}

// Resolve the two package roots and walk their local definition pins and
// complete member maps. Each fetched identity must recur exactly at both
// its current and revision URLs in verifyPoints. An explicitly unversioned scope instead requires exact current reads and no pins.
func durablePoints(base, name, revisionModel string, rows, packages []object, read func(string) (object, error)) (map[string]object, error) {
	catalog := map[string]object{}
	for _, r := range descriptors() {
		catalog[rowID(r)] = r
	}
	inventory := map[string]object{}
	for _, r := range rows {
		id := rowID(r)
		if id == "" || inventory[id] != nil {
			return nil, invalidReply
		}
		inventory[id] = r
	}
	points := map[string]object{}
	var installedAt string
	bind := func(want, actual object) bool {
		id := rowID(actual)
		if id == "" || points[id] != nil || !durableDefinition(actual) || !definitionRef(base, revisionModel, obj(actual["id"])) {
			return false
		}
		if revisionModel == "unversioned" {
			if _, ok := actual["provenance"]; ok {
				return false
			}
			if _, ok := actual["createdAt"]; ok {
				return false
			}
		} else {
			if _, ok := actual["provenance"]; !ok {
				return false
			}
			at, ok := installationTime(actual, actual)
			if !ok || installedAt != "" && installedAt != at {
				return false
			}
			installedAt = at
		}
		copyRow := unpack(encode(actual))
		delete(copyRow, "createdAt")
		delete(copyRow, "provenance")
		delete(copyRow, "storageClass")
		delete(want, "storageClass")
		want["id"] = actual["id"]
		if !durableMember(want, copyRow) {
			return false
		}
		points[id] = actual
		return true
	}
	roots := map[string]object{}
	for _, pkg := range packages {
		name := str(obj(pkg["body"])["name"])
		if name == "model" || name == "core" {
			if roots[name] != nil {
				return nil, invalidReply
			}
			roots[name] = pkg
		}
	}
	recipe := ""
	for _, n := range []string{"model", "core"} {
		root := "sys/packages/" + n
		pkg := roots[n]
		want := catalog[root]
		body, local := obj(pkg["body"]), obj(want["body"])
		if rowID(pkg) == "" || body["packageAuthority"] != local["packageAuthority"] {
			return nil, invalidReply
		}
		ref := body["definition"]
		if !definitionRef(base, revisionModel, obj(ref)) {
			return nil, invalidReply
		}
		def, err := read(rowIDRef(ref))
		if err != nil {
			return nil, err
		}
		expected := catalog[rowIDRef(local["definition"])]
		doc := str(obj(def["body"])["document"])
		mode := "canonical"
		if doc != obj(expected["body"])["document"] {
			switch {
			case stampedAssembly(n, doc):
				mode = "complete"
			case jsonAssembly(n, doc):
				mode = "json"
			default:
				return nil, invalidReply
			}
			obj(expected["body"])["document"] = doc
		}
		if recipe != "" && recipe != mode || !reflect.DeepEqual(def["id"], ref) || !bind(expected, def) {
			return nil, invalidReply
		}
		recipe = mode
		local["definition"] = ref
		if n == "core" {
			obj(local["imports"])["model"] = roots["model"]["id"]
		}
		for key, canonical := range obj(local["members"]) {
			member := catalog[rowIDRef(canonical)]
			id := rowIDRef(obj(body["members"])[key])
			row := inventory[id]
			if member == nil || row == nil {
				return nil, invalidReply
			}
			// A named Core root proves the installation, but another
			// Package may claim the same implicit command on a later page.
			if _, explicit := obj(row["metadata"])["bdp.cli.paths"]; n == "core" && key == name && !explicit {
				if rowID(visiblePackage(base, revisionModel, packages, row)) != rowID(pkg) {
					return nil, invalidReply
				}
			}
			obj(member["body"])["definition"] = ref
			if !bind(member, row) {
				return nil, invalidReply
			}
			obj(local["members"])[key] = object{"id": id}
		}
		if !bind(want, pkg) {
			return nil, invalidReply
		}
	}
	for id, r := range inventory {
		a := obj(r["body"])["packageAuthority"]
		if a == obj(roots["core"]["body"])["packageAuthority"] || a == obj(roots["model"]["body"])["packageAuthority"] || points[id] != nil {
			if !reflect.DeepEqual(points[id], r) {
				return nil, invalidReply
			}
		} else if r["type"] == "Operation" && !disjointCommand(base, name, revisionModel, packages, r, roots["core"]["authority"]) {
			return nil, invalidReply
		}
	}
	return points, nil
}

// A sibling only contributes possible spellings. It never supplies a
// destination or authorizes a Call. Explicit paths need no visible Package.
func disjointCommand(base, name, revisionModel string, packages []object, r object, model any) bool {
	if r["authority"] != model || r["retired"] == true {
		return false
	}
	md := obj(r["metadata"])
	hints := obj(md["extern.cli"])
	if _, present := md["extern.cli"]; present && hints == nil {
		return false
	}
	if _, mode := hints["modeOf"]; mode {
		return false
	}
	if v, present := hints["hidden"]; present {
		if _, ok := v.(bool); !ok {
			return false
		}
	}
	raw, explicit := md["bdp.cli.paths"]
	paths := placements(raw)
	if !explicit {
		// A pinned definition does not pin the package that selects its mount.
		pkg := visiblePackage(base, revisionModel, packages, r)
		if !definitionRef(base, revisionModel, obj(pkg["id"])) {
			return false
		}
		paths = inferredPaths(base, revisionModel, packages, r, hints)
	}
	if len(paths) == 0 {
		return false
	}
	for _, words := range paths {
		if len(words) == 2 && words[0] == "core" && words[1] == name {
			return false
		}
	}
	return true
}

// Exact JSON-front-matter assemblies verified against abb4eb54 combined
// declarations and unchanged source prose. No peer-selected normalization.
func jsonAssembly(name, doc string) bool {
	digest := shaHex([]byte(doc))
	return name == "core" && digest == "9af9af25f43c9b627b94ce98859dcc8b6546457db46dec42b7812c4d633e4b35" || name == "model" && digest == "a370230d2a7a99e64595b39d979f10d0742c3bb7fc46794b7f47f1aa22cb9339"
}
