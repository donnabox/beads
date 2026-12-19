package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/steveyegge/beads/internal/bdpbead"
)

// Bind type arguments once per request, even for empty inventories.
// Both guards and list filters use the same snapshot as the data plane.
func (s *Server) bindGenericTypes(filter bdpFilter) error {
	ws := s.cfg.GenericReads
	if ws == nil {
		return nil
	}
	for _, c := range filter {
		for c.kind == "not" {
			c = c.negated
		}
		if c.kind != "is-type" {
			continue
		}
		auth, ok := c.typAuth.(string)
		if c.typAuth != nil && !ok {
			return bdpInvalid("type", "expected an authority URI")
		}
		id, err := ws.ResolveType(bdpbead.TypeRef{Authority: auth, Type: c.typ})
		if err != nil {
			return bdpInvalid("type", "unresolved type")
		}
		c.typ, c.typAuth = id.Type, id.Authority
	}
	return nil
}

func genericWriteType(ws *bdpbead.Workspace, c *bdpPkgCall, prior bdpbead.TypeRef) (bdpbead.TypeRef, error) {
	typ := prior
	if c.has("type") {
		var name string
		if err := c.decode("type", &name); err != nil {
			return typ, err
		}
		if name == "" {
			return typ, bdpInvalid("type", "a live bead requires a name")
		}
		if name != prior.Type {
			typ = bdpbead.TypeRef{Type: name}
		}
	}
	if c.has("authority") {
		var authority string
		if err := c.decode("authority", &authority); err != nil {
			return typ, err
		}
		if authority == "" {
			return typ, bdpInvalid("authority", "this store requires a declared type")
		}
		typ.Authority = authority
	}
	if typ == prior && prior.Authority != "" {
		return typ, nil
	}
	id, err := ws.ResolveType(typ)
	if err != nil {
		return id, bdpInvalid("type", "unresolved type")
	}
	return id, nil
}

// Generic resources have declared parents, including across package boundaries.
// Do not infer an Issue parent from a spelling such as issue/task.
func (s *Server) bdpWorkspaceMatch(filter bdpFilter, rep map[string]any) bool {
	ws := s.cfg.GenericReads
	authority, ok := rep["authority"].(string)
	if ws == nil || !ok {
		return filter.match(rep, bdpSupertypes)
	}
	typ, _ := rep["type"].(string)
	for _, c := range filter {
		negate := false
		for c.kind == "not" {
			negate = !negate
			c = c.negated
		}
		var matched bool
		if c.kind == "is-type" {
			auth, isURI := c.typAuth.(string)
			matched = (c.typAuth == nil || isURI) && ws.MatchesType(bdpbead.TypeRef{Authority: authority, Type: typ}, bdpbead.TypeRef{Authority: auth, Type: c.typ}, c.exact)
		} else {
			matched = c.match(rep, bdpSupertypes)
		}
		if matched == negate {
			return false
		}
	}
	return true
}

func genericWriteError(err error) error {
	switch {
	case errors.Is(err, bdpbead.ErrNameTaken):
		return bdpFail("identity-taken", "public name already exists")
	case errors.Is(err, bdpbead.ErrLinked):
		return bdpFail("capability-not-supported", "cannot delete linked generic resources")
	case errors.Is(err, bdpbead.ErrMissing):
		return bdpFail("resource-not-found", "unknown generic target")
	case errors.Is(err, bdpbead.ErrInvalidValue):
		return bdpFail("invalid-parameter", "invalid identity, body or metadata")
	case errors.Is(err, bdpbead.ErrPrecondition):
		return bdpFail("precondition-failed", "generic target changed")
	default:
		return errors.New("generic transaction unavailable")
	}
}

// No native writer fallback, even when a public name resembles an issue key.
func (s *Server) bdpGenericWrite(r *http.Request, c *bdpPkgCall, actor string) (any, error) {
	ws := s.cfg.GenericReads
	if !s.cfg.GenericWrites {
		return nil, bdpFail("capability-not-supported", "read-only workspace")
	}
	if c.op.Path == "core/create" {
		var requested struct{ Kind, Value string }
		if err := c.decode("requestedId", &requested); err != nil {
			return nil, err
		}
		if requested.Kind != "exact" {
			return nil, bdpInvalid("requestedId", "expected exact name")
		}
		typ, err := genericWriteType(ws, c, bdpbead.TypeRef{})
		if err != nil {
			return nil, err
		}
		b := bdpbead.Bead{ID: requested.Value, TypeRef: typ, Body: bdpbead.Object{}}
		for name, slot := range map[string]any{"body": &b.Body, "metadata": &b.Metadata} {
			if err := c.decode(name, slot); err != nil {
				return nil, err
			}
		}
		created, err := ws.Insert(r.Context(), actor, b)
		if err != nil {
			return nil, genericWriteError(err)
		}
		return bdpGenericResource(created)
	}
	deleting := c.op.Path == "core/delete"
	if (!deleting && c.op.Path != "core/update") || c.has("ifRevision") || c.has("upsert") {
		return nil, bdpFail("capability-not-supported", "unsupported generic mutation or revision guard")
	}
	var target bdpRef
	if err := c.decode("target", &target); err != nil {
		return nil, err
	}
	if target.Rev != "" || !target.local(c.base) {
		return nil, bdpInvalid("target", "expected local unpinned ID")
	}
	before, err := ws.Read(r.Context(), target.ID, "")
	if err != nil {
		return nil, genericWriteError(err)
	}
	rep, err := bdpGenericResource(before)
	if err != nil {
		return nil, err
	}
	if c.has("precondition") {
		guard, err := bdpParseFilter("precondition", c.raw("precondition"))
		if err != nil {
			return nil, err
		}
		if err := s.bindGenericTypes(guard); err != nil {
			return nil, err
		}
		if !s.bdpWorkspaceMatch(guard, rep) {
			return nil, bdpFail("precondition-failed", "state guard did not match")
		}
	}
	if deleting {
		var preview bool
		if err := c.decode("dryRun", &preview); err != nil {
			return nil, err
		}
		if err := ws.Delete(r.Context(), before, preview); err != nil {
			return nil, genericWriteError(err)
		}
		return map[string]any{"affected": []bdpRef{{ID: before.ID}}, "dryRun": preview, "cascadeRequired": false}, nil
	}
	after := before
	after.TypeRef, err = genericWriteType(ws, c, before.TypeRef)
	if err != nil {
		return nil, err
	}
	for name, slot := range map[string]*bdpbead.Object{"body": &after.Body, "metadata": &after.Metadata} {
		if !c.has(name) {
			continue
		}
		current, _ := rep[name].(map[string]any)
		edited, err := bdpRecordEdit(name, current, c.raw(name), true, nil)
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(edited)
		if err != nil {
			return nil, err
		}
		// Unmarshal into a new map so removals cannot reappear or change
		// the original state used for the transactional compare.
		var replacement bdpbead.Object
		if err := json.Unmarshal(raw, &replacement); err != nil {
			return nil, err
		}
		*slot = replacement
	}
	// Fence against the complete snapshot used for guard evaluation and return
	// precisely the state verified inside the write transaction.
	if err := ws.ReplaceAs(r.Context(), actor, before, before.TypeRef, after.TypeRef, after.Body, after.Metadata); err != nil {
		return nil, genericWriteError(err)
	}
	return bdpGenericResource(after)
}
