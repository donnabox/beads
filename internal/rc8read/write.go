package rc8read

import (
	"crypto/rand"
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/bdpbead"
)

// A verified installed type in a dedicated single-family scope. Only the
// service supplies this binding. The caller can never choose the validator.
type leafType struct {
	graph           *graphRoles
	name, authority string
	installed       []object
	accepts         func(object) bool
}

func (t leafType) bound() bool {
	return len(t.installed) != 0 && t.name != "" && t.authority != "" && t.accepts != nil
}

func writableID(id string) bool {
	if id == "sys" || len(id) > 1024 || strings.HasPrefix(id, "sys/") {
		return false
	}
	for s := range strings.SplitSeq(id, "/") {
		if !validSegment(s) {
			return false
		}
	}
	return true
}

// Plan exactly one invocation against the journal cut. A non-nil error
// discards the entire batch. Only Journal.Apply publishes the finished entries.
type batch struct {
	binding                      leafType
	cut                          bdpbead.Cut
	transaction, at, call, cause string
	provenance, source           object
	changes                      []bdpbead.Entry
}

func (b *batch) last(id string) object {
	for i := len(b.cut.History) - 1; i >= 0; i-- {
		if b.cut.History[i].ID == id {
			return unpack(b.cut.History[i].State)
		}
	}
	return nil
}

func (b *batch) stage(id string, old, next object, kind string) object {
	if b.transaction == "" {
		b.transaction = rand.Text()
		b.at = time.Now().UTC().Format(time.RFC3339Nano)
	}
	return b.stageRevision(id, old, next, kind, rand.Text())
}

func (b *batch) stageRevision(id string, old, next object, kind, rev string) object {
	ref := object{"id": id, "rev": rev}
	prov := object{"principals": []any{}, "inception": "create", "committedAt": b.at}
	maps.Copy(prov, b.provenance)
	if old != nil {
		prov["previousRevision"] = obj(old["id"])["rev"]
		if t, ok := old["createdAt"]; ok {
			next["createdAt"] = t
		}
	}
	switch {
	case b.source != nil:
		prov["inception"] = "import"
		if old == nil {
			if t, ok := b.source["createdAt"]; ok {
				next["createdAt"] = t
			}
		}
		if creation, ok := obj(b.source["provenance"])["creation"]; ok {
			prov["creation"] = creation
		}
	case old == nil || old["retired"] == true:
		if old == nil {
			next["createdAt"] = b.at
		} else {
			prov["inception"] = "revive"
		}
		creation := maps.Clone(prov)
		delete(creation, "inception")
		delete(creation, "previousRevision")
		prov["creation"] = creation
	default:
		prev := obj(old["provenance"])
		prov["inception"] = prev["inception"]
		if creation, ok := prev["creation"]; ok {
			prov["creation"] = creation
		}
	}
	next["id"] = ref
	next["provenance"] = prov
	ev := object{"epoch": b.cut.Epoch, "ordinal": b.cut.Ordinal + int64(len(b.changes)) + 1, "at": b.at, "kind": kind, "transaction": b.transaction, "subject": ref, "subjectType": next["type"], "lastInTransaction": false}
	if b.call != "" {
		ev["callId"] = b.call
		ev["cause"] = b.cause
	}
	switch kind {
	case "created":
		ev["representation"] = next
	case "updated":
		ev["content"] = object{"kind": "full", "representation": next}
	case "deleted":
		ev["provenance"] = prov
	}
	entry := bdpbead.Entry{ID: id, Rev: str(ref["rev"]), State: encode(next), Event: encode(ev)}
	if b.source != nil {
		entry.Source = encode(b.source)
	}
	b.changes = append(b.changes, entry)
	return next
}

func (b *batch) finish() []bdpbead.Entry {
	if n := len(b.changes); n > 0 {
		e := &b.changes[n-1]
		m := unpack(e.Event)
		m["lastInTransaction"] = true
		e.Event = encode(m)
	}
	return b.changes
}

var invalidState = refusal{400, "validation-failed", ""}

func bools(a object, keys ...string) bool {
	for _, k := range keys {
		if v, ok := a[k]; ok {
			if _, ok = v.(bool); !ok {
				return false
			}
		}
	}
	return true
}

// installed is the complete verified snapshot, before visibility filtering.
// Only the configured record type can be written, even when a different
// installed identity is an exact match for the supplied operand.
func (t leafType) resolves(a object) bool {
	name := str(a["type"])
	if name == "" || !t.bound() {
		return false
	}
	if authority, explicit := a["authority"]; explicit {
		return authority == t.authority && name == t.name
	}
	return resolveType(t.installed, name) == (typeIdentity{t.authority, t.name})
}

type typeIdentity struct{ authority, name string }

// Resolution is shared by creation and intrinsic filters. Never use a
// partially filtered inventory to decide whether shorthand is unique.
func resolveType(rows []object, name string) typeIdentity {
	if name == "" {
		return typeIdentity{}
	}
	prefix, key, qualified := strings.Cut(name, "/")
	var pkg string
	var candidates []typeIdentity
	distinct := map[typeIdentity]bool{}
	for _, row := range rows {
		body := obj(row["body"])
		if qualified && row["type"] == "Package" && body["name"] == prefix {
			pkg = str(body["packageAuthority"])
		}
		if row["type"] != "BeadType" {
			continue
		}
		id := typeIdentity{str(body["packageAuthority"]), str(body["memberName"])}
		if rowID(row) == name {
			return id
		}
		if id.name == name || strings.HasSuffix(id.name, "/"+name) {
			distinct[id] = true
		}
		candidates = append(candidates, id)
	}
	if pkg != "" {
		for _, id := range candidates {
			if id.authority == pkg && id.name == key {
				return id
			}
		}
	} else if len(distinct) == 1 {
		for id := range distinct {
			return id
		}
	}
	return typeIdentity{}
}

func (t leafType) resource(a object) (object, error) {
	if !t.resolves(a) {
		return nil, unsupported
	}
	body, present := a["body"]
	if !present {
		body = object{}
	}
	if obj(body) == nil || !t.accepts(obj(body)) {
		return nil, invalidState
	}
	r := object{"type": t.name, "authority": t.authority, "body": body}
	if m, ok := a["metadata"]; ok {
		if _, reserved := obj(m)["bdp.cli.paths"]; reserved || obj(m) == nil {
			return nil, badInput
		}
		r["metadata"] = m
	}
	return r, nil
}

func (b *batch) mutate(op string, a object) (any, error) {
	if b.binding.graph == nil {
		return b.planMutation(op, a)
	}
	// Keep transfer on its own admission path. Only this planner can assign
	// the read-only property for a direct write.
	b.binding.accepts = b.binding.graph.writable
	v, err := b.planMutation(op, a)
	if err != nil {
		return nil, err
	}
	s, err := b.graphImages()
	if err != nil {
		return nil, err
	}
	if op == "delete" {
		return v, nil
	}
	return s.image(obj(v)), nil
}

func (b *batch) planMutation(op string, a object) (any, error) {
	g := b.binding.graph
	if op != "create" && op != "update" && op != "delete" {
		return nil, unsupported
	}
	if op == "create" {
		if !hasOnly(a, "requestedId type authority body metadata") {
			return nil, badInput
		}
		id := rand.Text()
		if raw, ok := a["requestedId"]; ok {
			req := obj(raw)
			if !hasOnly(req, "kind value") || str(req["value"]) == "" {
				return nil, badInput
			}
			id = str(req["value"])
			switch req["kind"] {
			case "prefix":
				id += rand.Text()
			case "exact":
			default:
				return nil, badInput
			}
		}
		if !writableID(id) {
			return nil, badInput
		}
		if b.last(id) != nil {
			return nil, refusal{409, "identity-taken", ""}
		}
		r, e := b.binding.resource(a)
		if e != nil {
			return nil, e
		}
		if g != nil {
			body := maps.Clone(obj(r["body"]))
			body[g.readonly] = "seed-" + id
			r["body"] = body
		}
		return b.stage(id, nil, r, "created"), nil
	}
	target := obj(a["target"])
	id := str(target["id"])
	if !hasOnly(target, "id") || !writableID(id) || !bools(a, "dryRun", "cascade") {
		return nil, badInput
	}
	allowedUpdate := "target body metadata ifRevision ifAbsent upsert"
	if g != nil {
		allowedUpdate += " type authority"
	}
	if op == "update" && (!hasOnly(a, allowedUpdate) || a["upsert"] == true && g == nil || a["ifAbsent"] == true) {
		return nil, unsupported
	}
	if op == "delete" && !hasOnly(a, "target dryRun cascade ifRevision") {
		return nil, unsupported
	}
	old := b.last(id)
	fresh := g != nil && op == "update" && a["upsert"] == true && (old == nil || old["retired"] == true)
	if old == nil && !fresh {
		return nil, refusal{404, "resource-not-found", ""}
	}
	if !b.binding.bound() || old != nil && (old["type"] != b.binding.name || old["authority"] != b.binding.authority) {
		return nil, unsupported
	}
	if old["retired"] == true && !fresh {
		return nil, refusal{410, "resource-erased", ""}
	}
	if v, ok := a["ifRevision"]; ok {
		if str(v) == "" {
			return nil, badInput
		}
		if v != obj(old["id"])["rev"] {
			return nil, refusal{412, "revision-mismatch", ""}
		}
	}
	if op == "delete" {
		if g != nil {
			s, e := b.binding.snapshot(b.cut, nil)
			if e != nil {
				return nil, e
			}
			if len(s.incoming[id]) > 0 {
				return nil, refusal{409, "referential-integrity", ""}
			}
		}
		dry := a["dryRun"] == true
		ref := object{"id": id}
		if !dry {
			r := b.stage(id, old, object{"type": old["type"], "authority": old["authority"], "retired": true, "body": nil}, "deleted")
			ref = obj(r["id"])
		}
		return object{"dryRun": dry, "cascadeRequired": false, "affected": []object{ref}}, nil
	}
	next := maps.Clone(old)
	if g != nil {
		if fresh {
			if !b.binding.resolves(a) {
				return nil, invalidState
			}
			next = object{"type": b.binding.name, "authority": b.binding.authority}
		} else if _, ok := a["type"]; ok {
			if !b.binding.resolves(a) {
				return nil, unsupported
			}
		} else if _, ok := a["authority"]; ok {
			return nil, badInput
		}
	}
	for _, field := range []string{"body", "metadata"} {
		raw, ok := a[field]
		if !ok {
			continue
		}
		edit := obj(raw)
		if field == "body" && g != nil && edit["kind"] == "jsonpatch" {
			if fresh {
				return nil, invalidState
			}
			value, e := g.patch(obj(old["body"]), edit)
			if e != nil {
				return nil, e
			}
			next[field] = value
			continue
		}
		v := obj(edit["value"])
		if !hasOnly(edit, "kind value") || v == nil {
			return nil, badInput
		}
		switch edit["kind"] {
		case "merge":
			m := object{}
			maps.Copy(m, obj(next[field]))
			maps.Copy(m, v)
			next[field] = m
		case "replace":
			next[field] = v
		default:
			return nil, unsupported
		}
	}
	if g != nil {
		body := maps.Clone(obj(next["body"]))
		if _, present := obj(obj(a["body"])["value"])[g.readonly]; present {
			return nil, invalidState
		}
		delete(body, g.readonly)
		if !g.writable(body) {
			return nil, invalidState
		}
		if fresh {
			body[g.readonly] = "seed-" + id
		} else {
			body[g.readonly] = obj(old["body"])[g.readonly]
		}
		next["body"] = body
		if fresh {
			return b.stage(id, old, next, "created"), nil
		}
	} else if !b.binding.accepts(obj(next["body"])) {
		return nil, invalidState
	}
	if reflect.DeepEqual(old, next) {
		return old, nil
	}
	return b.stage(id, old, next, "updated"), nil
}

// Validate structural and cross-argument rules before capability admission.
// This installation cannot implement the full Filter guard. Never interpret
// the supported subset of List conditions as write permission.
func admitCore(op string, a object) error {
	if op == "list" {
		if n, ok := a["limit"]; ok {
			v, err := n.(json.Number).Int64()
			if err != nil || v < 0 || v > 1000 {
				return badInput
			}
		}
		if cond, ok := a["where"]; ok {
			if _, err := matches(nil, cond); err != nil {
				return err
			}
		}
		if sel, ok := a["select"]; ok {
			if _, err := selector(sel); err != nil {
				return badInput
			}
		}
		if sort, ok := a["sort"]; ok {
			return orderRows(nil, sort)
		}
		return nil
	}
	if op == "create" {
		if _, reserved := obj(a["metadata"])["bdp.cli.paths"]; reserved {
			return badInput
		}
	}
	if op != "update" && op != "delete" {
		return nil
	}
	_, guard := a["precondition"]
	rev, pinned := a["ifRevision"]
	if pinned && str(rev) == "" {
		return badInput
	}
	if a["ifAbsent"] == true && (a["upsert"] != true || guard || pinned) {
		return badInput
	}
	if _, reserved := obj(obj(a["metadata"])["value"])["bdp.cli.paths"]; reserved {
		return badInput
	}
	if guard {
		for _, term := range a["precondition"].([]any) {
			m := obj(term)
			for m["kind"] == "not" {
				m = obj(m["condition"])
			}
			if m["kind"] != "is-type" {
				if _, e := fieldPath(m["field"]); e != nil {
					return badInput
				}
			}
			if m["op"] == "in" {
				if _, ok := m["value"].([]any); !ok {
					return badInput
				}
			}
		}
	}
	if _, affected := a["ifAffected"]; affected || guard || a["ifAbsent"] == true {
		return unsupported
	}
	return nil
}
