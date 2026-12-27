package rc8read

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/bdpbead"
)

func allowed(q url.Values, keys string) bool {
	for k := range q {
		if len(q[k]) != 1 || k == "" || strings.Contains(k, " ") || !strings.Contains(" "+keys+" ", " "+k+" ") {
			return false
		}
	}
	return true
}

func validCut(m object, changes bool) bool {
	ep, hasEp := m["changeEpoch"]
	n, hasN := m["changeOrdinal"]
	if !changes {
		return !hasEp && !hasN
	}
	token, ok := n.(json.Number)
	if !ok || !validEpoch.MatchString(str(ep)) {
		return false
	}
	_, e := strconv.ParseUint(string(token), 10, 64)
	return e == nil
}

func duplicate(first, last int) error {
	return refusal{400, "invalid-parameter", fmt.Sprintf("duplicate resource positions %d and %d", first, last)}
}

func (b *batch) restore(q url.Values, data []byte) (any, error) {
	if !allowed(q, "dryRun conflict segmented") {
		return nil, badInput
	}
	for _, key := range []string{"dryRun", "segmented"} {
		if q.Has(key) && q.Get(key) != "false" && q.Get(key) != "true" {
			return nil, badInput
		}
	}
	policy := q.Get("conflict")
	if !q.Has("conflict") {
		policy = "fail"
	}
	if policy != "fail" && policy != "skip" && policy != "replace" {
		return nil, badInput
	}
	if q.Get("segmented") == "true" {
		return nil, unsupported
	}
	// Check the entire file framing before validating resource identities or
	// staging writes. Repeated logical IDs are argument errors, not framing.
	malformed := refusal{400, "malformed-request", ""}
	if !bytes.HasSuffix(data, []byte("\n")) {
		return nil, malformed
	}
	lines := bytes.Split(data[:len(data)-1], []byte("\n"))
	if len(lines) < 2 {
		return nil, malformed
	}
	history := false
	for i, line := range lines {
		record := unpack(line)
		if record == nil || !bdpbead.UniqueJSON(line) {
			return nil, malformed
		}
		switch i {
		case 0:
			_, epoch := record["changeEpoch"]
			if record["kind"] != "export-begin" || str(record["scope"]) == "" || str(record["cursor"]) == "" || !conforms("ExportRecord", record) || !validCut(record, epoch) {
				return nil, malformed
			}
			history = record["history"] == true
		case len(lines) - 1:
			if record["kind"] != "export-end" || !conforms("ExportRecord", record) || record["count"] != json.Number(strconv.Itoa(len(lines)-2)) {
				return nil, malformed
			}
		default:
			if record["kind"] == "export-begin" || record["kind"] == "export-end" {
				return nil, malformed
			}
		}
	}
	if history {
		return nil, unsupported
	}
	// Protected records must match the preinstalled journal before any
	// user row can be staged, regardless of order or conflict policy.
	source := str(unpack(lines[0])["scope"])
	installed := view{installed: b.binding.installed}
	seen := map[string]int{}
	for i, line := range lines[1 : len(lines)-1] {
		id := rowID(unpack(line))
		if !writableID(id) && !strings.HasPrefix(id, "sys/") {
			return nil, badInput
		}
		if first := seen[id]; first != 0 {
			return nil, duplicate(first, i+1)
		}
		seen[id] = i + 1
	}
	count := 0
	for id, i := range seen {
		if !strings.HasPrefix(id, "sys/") {
			continue
		}
		local := installed.member(id)
		if !protected(local) || !reflect.DeepEqual(local, unpack(b.cut.Heads[id].State)) || !sameInstallation(local, unpack(lines[i]), source) {
			return nil, refusal{403, "forbidden", ""}
		}
		count++
	}
	// This fixed profile accepts standalone user rows or the complete
	// installed closure. Fragments cannot attest the resolved imports.
	if count != 0 && count != 6 {
		return nil, badInput
	}
	leaf := b.binding
	if g := leaf.graph; g != nil {
		// The incoming inverse is computed. Check the stored, service-issued
		// value independently of the ordinary write validator.
		leaf.accepts = func(body object) bool {
			fields := maps.Clone(body)
			delete(fields, g.readonly)
			if _, e := g.targets(body); e != nil {
				return false
			}
			return g.writable(fields)
		}
	}
	conflicts := []object{}
	created, updated, same := 0, 0, 0
	for i, line := range lines[1 : len(lines)-1] {
		row := unpack(line)
		id := rowID(row)
		if !writableID(id) {
			same++
			continue
		}
		if !leaf.bound() || row["authority"] != b.binding.authority || row["type"] != b.binding.name || !hasOnly(row, "id type authority body metadata provenance createdAt storageClass current transaction retired") || !hasOnly(obj(row["id"]), "id rev") {
			return nil, badInput
		}
		if x, ok := row["storageClass"]; ok && x != "durable" {
			return nil, unsupported
		}
		if !conforms("Resource", row) || row["retired"] == true {
			return nil, badInput
		}
		if g := leaf.graph; g != nil {
			body := obj(row["body"])
			if body[g.readonly] != "seed-"+id {
				return nil, badInput
			}
			// This row is local to the parser. Do not copy computed input
			// into comparison, source evidence, or durable state.
			delete(body, g.inverse)
		}
		r, e := leaf.resource(row)
		if errors.Is(e, invalidState) {
			// Transfer input validation precedes dispatch of the batch.
			return nil, badInput
		}
		if e != nil {
			return nil, e
		}
		old := b.last(id)
		kind := "created"
		if old != nil {
			if old["authority"] != b.binding.authority || old["type"] != b.binding.name {
				return nil, unsupported
			}
			if old["retired"] == true && policy == "replace" {
				return nil, refusal{410, "resource-erased", ""}
			}
			if old["retired"] != true && reflect.DeepEqual(old["body"], r["body"]) && reflect.DeepEqual(old["metadata"], r["metadata"]) {
				same++
				continue
			}
			conflicts = append(conflicts, object{"ordinal": i + 1, "id": object{"id": id}, "reason": "different stored state"})
			if policy == "fail" {
				break
			}
			if policy != "replace" {
				continue
			}
			kind = "updated"
		}
		if old == nil {
			created++
		} else {
			updated++
		}
		b.source = row
		b.stage(id, old, r, kind)
	}
	skipped := 0
	if policy == "skip" {
		skipped = len(conflicts)
	}
	if len(conflicts) > 0 && policy == "fail" {
		same = 0
		created = 0
		updated = 0
		b.changes = nil
	}
	// Only after all conflict decisions can we check forward references,
	// including links to retained heads. Preview uses the identical cut.
	if leaf.graph != nil && len(b.changes) > 0 {
		if _, e := b.graphImages(); e != nil {
			return nil, e
		}
	}
	if q.Get("dryRun") == "true" {
		b.changes = nil
	}
	return object{"imported": created + updated + same, "created": created, "updated": updated, "unchanged": same, "skipped": skipped, "conflicts": conflicts}, nil
}

// Compare a whole protected row to a local, preverified template. A transfer
// can describe a different source scope and revision, never different pins
// inside a declaration or binding. No uploaded value becomes installed.
func sameInstallation(template, actual object, source string) bool {
	if !protected(template) || str(obj(template["id"])["rev"]) == "" || !conforms("Resource", actual) {
		return false
	}
	at := str(actual["createdAt"])
	if _, err := time.Parse(time.RFC3339Nano, at); err != nil {
		return false
	}
	expected := maps.Clone(template)
	expected["createdAt"] = at
	expected["provenance"] = object{"inception": "create", "committedAt": at, "principals": []any{}, "creation": object{"committedAt": at, "principals": []any{}}}
	if actual["storageClass"] == "durable" {
		expected["storageClass"] = "durable"
	}
	if source != "" {
		ref := obj(actual["id"])
		if rowID(actual) != rowID(template) || !hasOnly(ref, "id scope rev") || ref["scope"] != nil && ref["scope"] != source {
			return false
		}
		if rev, ok := ref["rev"]; ok && str(rev) == "" {
			return false
		}
		expected["id"] = ref
		if actual["current"] == true {
			expected["current"] = true
		}
		if str(actual["transaction"]) != "" {
			expected["transaction"] = actual["transaction"]
		}
	}
	return reflect.DeepEqual(actual, expected)
}
