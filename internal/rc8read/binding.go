package rc8read

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/bdpbead"
)

// Pinned manifest for the scope-specific, independently approved installation.
const manifest81 = "7bc488d0c084f4b3658027e5c4de85beb14881f9ba12f62b915a809e38359909"

// A non-local binding is an independent operator input. Discovery is never
// allowed to populate the trust document, even on a first connection.
func loadBindings(path, base, digest string) (*coreBinding, error) {
	if path == "" && digest != "" {
		return nil, invalidReply
	}
	if path == "" {
		return nil, nil
	}
	data, e := operatorFile(path)
	if e != nil || !bdpbead.UniqueJSON(data) {
		return nil, invalidReply
	}
	doc := unpack(data)
	if digest != "" {
		if shaHex(data) != digest || doc["scope"] != base || doc["manifest"] != manifest81 || !hasOnly(doc, "scope manifest installation") {
			return nil, invalidReply
		}
		return installation(base, doc)
	}
	rows, ok := doc["operations"].([]any)
	if !ok || len(rows) == 0 || !hasOnly(doc, "scope manifest operations") || doc["scope"] != base || doc["manifest"] != manifest81 {
		return nil, invalidReply
	}
	result := map[string]object{}
	ids := map[string]bool{}
	for _, x := range rows {
		r := obj(x)
		b := obj(r["body"])
		name := str(b["memberName"])
		local := member("sys/packages/core/" + name)
		if local == nil || local["type"] != "Operation" || r["type"] != "Operation" || r["authority"] != local["authority"] || b["packageAuthority"] != obj(local["body"])["packageAuthority"] || ids[rowID(r)] || result[name] != nil {
			return nil, invalidReply
		}
		if _, _, e := target(base, []string{"show", rowID(r)}); e != nil {
			return nil, e
		}
		// Without a separate digest, permit relocation only. Keep all
		// attested fields, including limits and parameter defaults.
		moved := maps.Clone(local)
		moved["id"] = r["id"]
		if !hasOnly(obj(r["id"]), "id rev") || !validInstalledRevision(r) || !reflect.DeepEqual(r, moved) {
			return nil, errors.New("untrusted Core closure")
		}
		ids[rowID(r)] = true
		result[name] = r
	}
	return &coreBinding{operations: result}, nil
}

func resolveCore(ctx context.Context, c *http.Client, base, name string, bindings *coreBinding) (string, int, error) {
	raw, exit, e := getWire(ctx, wire813, c, base+"-/operations", false)
	if exit != 0 {
		return "", exit, e
	}
	var rows []object
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&rows) != nil || rows == nil || !bdpbead.UniqueJSON(raw) {
		return "", 5, invalidReply
	}
	want := member("sys/packages/core/" + name)
	if bindings != nil {
		want = bindings.operations[name]
		if want == nil {
			return "", 5, invalidReply
		}
	}
	if want == nil || want["type"] != "Operation" {
		return "", 5, invalidReply
	}
	expected := obj(want["body"])
	// Core write-atomic applies to the addressed member, including Invoke.
	// Unknown safety permits no GET. Exact equality below still distinguishes
	// omission from an explicitly attested false.
	switch name {
	case "create", "update", "delete":
		if safe, present := expected["safe"]; expected["atomic"] != true || present && safe != false {
			return "", 5, invalidReply
		}
	}
	var ids []string
	seen := map[string]bool{}
	for _, r := range rows {
		if seen[rowID(r)] || rowID(r) == "" {
			return "", 5, invalidReply
		}
		seen[rowID(r)] = true
		b := obj(r["body"])
		if bindings != nil && bindings.points != nil && (bindings.points[rowID(r)] != nil || b["packageAuthority"] == expected["packageAuthority"]) && !reflect.DeepEqual(bindings.operations[str(b["memberName"])], r) {
			return "", 5, invalidReply
		}
		if b["packageAuthority"] == expected["packageAuthority"] && b["memberName"] == name {
			if r["type"] != "Operation" || !reflect.DeepEqual(r, want) {
				return "", 5, errors.New("unverified Core member")
			}
			ids = append(ids, rowID(r))
		}
	}
	if bindings != nil && bindings.points != nil {
		for _, r := range bindings.operations {
			if !seen[rowID(r)] {
				return "", 5, invalidReply
			}
		}
	}
	if bindings != nil && bindings.points != nil && !verifyInstallation(ctx, c, base, bindings.points) {
		return "", 5, errors.New("unverified installed Core closure")
	}
	if len(ids) == 0 {
		return "", 3, errors.New("Core member absent")
	}
	if len(ids) != 1 {
		return "", 5, fmt.Errorf("ambiguous Core member %q", ids)
	}
	p, _, e := target(base, []string{"show", ids[0]})
	if e != nil {
		return "", 5, e
	}
	return p + "/-/call", 0, nil
}

// resolveCore already compares every Operation against the full inventory.
// A computed type has no pinned point read, so require its exact discovery
// record too, including the definition pin and the declared member identity.
func installedTypesMatch(ctx context.Context, c *http.Client, base string, points map[string]object) bool {
	expected := map[string]object{}
	authorities := map[string]bool{}
	for id, r := range points {
		if r["type"] == "Package" {
			authorities[str(obj(r["body"])["packageAuthority"])] = true
		}
		if r["type"] == "BeadType" {
			expected[id] = r
		}
	}
	if len(expected) == 0 {
		return true
	}
	raw, code, e := getWire(ctx, wire813, c, base+"-/types", false)
	if e != nil || code != 0 || !bdpbead.UniqueJSON(raw) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var rows []object
	if d.Decode(&rows) != nil {
		return false
	}
	seen := map[string]bool{}
	for _, r := range rows {
		id := rowID(r)
		if id == "" || seen[id] {
			return false
		}
		seen[id] = true
		if want, ok := expected[id]; ok {
			if !reflect.DeepEqual(want, r) {
				return false
			}
			delete(expected, id)
		} else if points[id] != nil || authorities[str(obj(r["body"])["packageAuthority"])] {
			// Both package maps are complete. An extra member under either
			// authority or a type using another trusted point is a collision.
			return false
		}
	}
	return len(expected) == 0
}

// Only GET Call decodes a plus sign as a space (Protocol §3).
func intrinsicScalar(value string) string {
	return strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
}

func verifyInstallation(ctx context.Context, c *http.Client, base string, points map[string]object) bool {
	if !installedTypesMatch(ctx, c, base, points) {
		return false
	}
	return verifyPoints(base, points, func(address string) ([]byte, error) {
		raw, code, err := getWire(ctx, wire813, c, address, false)
		if code != 0 {
			return nil, invalidReply
		}
		return raw, err
	})
}

func verifyPoints(base string, points map[string]object, readPoint func(string) ([]byte, error)) bool {
	return verifyPointsForScope(base, points, false, readPoint)
}
func verifyPointsForScope(base string, points map[string]object, currentOnly bool, readPoint func(string) ([]byte, error)) bool {
	var installedAt string
	for _, r := range points {
		p, _, err := target(base, []string{"show", rowID(r)})
		if err != nil {
			return false
		}
		suffixes := []string{""}
		if rev := str(obj(r["id"])["rev"]); rev != "" {
			suffixes = append(suffixes, "?revision="+intrinsicScalar(rev))
		}
		var current object
		for _, suffix := range suffixes {
			raw, e := readPoint(base + p + suffix)
			if e != nil || !bdpbead.UniqueJSON(raw) {
				return false
			}
			actual := unpack(raw)
			if suffix != "" && !reflect.DeepEqual(current, actual) {
				return false
			}
			current = actual
			if currentOnly || !protected(r) {
				if !reflect.DeepEqual(r, actual) {
					return false
				}
				continue
			}
			// Operator templates omit service-generated evidence. Every protected
			// point must attest the same installation, including at the pinned URL.
			at, verified := installationTime(r, actual)
			if !verified {
				return false
			}
			if installedAt != "" && installedAt != at {
				return false
			}
			installedAt = at
		}
	}
	return true
}

// For a complete external attestation the optional createdAt field must
// match in presence as well as value. Never infer it for a local template.
func installationTime(expected, actual object) (string, bool) {
	if _, attested := expected["provenance"]; attested {
		if !reflect.DeepEqual(expected, actual) || !durableDefinition(actual) {
			return "", false
		}
		at := str(obj(actual["provenance"])["committedAt"])
		if _, err := time.Parse(time.RFC3339Nano, at); err != nil {
			return "", false
		}
		if created, present := actual["createdAt"]; present && created != at {
			return "", false
		}
		evidence := object{"inception": "create", "committedAt": at, "principals": []any{}, "creation": object{"committedAt": at, "principals": []any{}}}
		return at, reflect.DeepEqual(actual["provenance"], evidence)
	}
	if created, present := expected["createdAt"]; present && created != actual["createdAt"] {
		return "", false
	}
	return str(actual["createdAt"]), sameInstallation(expected, actual, "")
}
