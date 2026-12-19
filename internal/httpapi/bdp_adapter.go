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
	var conflict bdpbead.DependencyFailure
	switch {
	case errors.As(err, &conflict):
		return bdpFail("precondition-failed", "dependency constraint")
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
		if len(s.cfg.domainOps) > 0 && ws.MatchesType(b.TypeRef, s.cfg.domainOps[0].base, false) && b.Body["supersededBy"] != nil {
			return nil, bdpInvalid("body", "use supersedeMemory")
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
	before, err := ws.ReadForWrite(r.Context(), target.ID)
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
		if ws.NativeIssue(before.TypeRef) {
			return nil, bdpFail("capability-not-supported", "Issue retirement not installed")
		}
		if len(s.cfg.domainOps) > 0 && ws.MatchesType(before.TypeRef, s.cfg.domainOps[0].base, false) {
			return nil, bdpFail("capability-not-supported", "Memory retirement not installed")
		}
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
		var writable func(string) bool
		if name == "body" && ws.NativeIssue(before.TypeRef) {
			var patch struct {
				Kind  string
				Value map[string]json.RawMessage
			}
			if json.Unmarshal(c.raw(name), &patch) != nil || patch.Value["dependencies"] != nil || patch.Kind == "replace" {
				return nil, bdpInvalid(name, "use dependency operations and partial Issue edits")
			}
			writable = func(k string) bool { return k != "dependencies" }
		}
		edited, err := bdpRecordEdit(name, current, c.raw(name), true, writable)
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
	if len(s.cfg.domainOps) > 0 && (ws.MatchesType(before.TypeRef, s.cfg.domainOps[0].base, false) || ws.MatchesType(after.TypeRef, s.cfg.domainOps[0].base, false)) && (string(before.Body["supersededBy"]) != string(after.Body["supersededBy"]) || before.TypeRef != after.TypeRef) {
		return nil, bdpInvalid("body", "cannot retype or edit managed succession")
	}
	if err := ws.ReplaceAs(r.Context(), actor, before, before.TypeRef, after.TypeRef, after.Body, after.Metadata); err != nil {
		return nil, genericWriteError(err)
	}
	return bdpGenericResource(after)
}

func (s *Server) domainCall(op domainOp) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		req, ok := s.bdpReadCallRequest(w, r, maxBDPCallBodyBytes)
		if !ok {
			return
		}
		raw, err := json.Marshal(req.Arguments)
		if err != nil || op.args(raw) != nil {
			s.failBDP(w, r, "invalid-parameter", "invalid package arguments")
			return
		}
		if req.IdempotencyKey != "" {
			s.failBDPUnsupported(w, r, "keyed requests unavailable")
			return
		}
		if bdpCollectionFormat(r.Header.Values("Accept"), "application/json") == "" {
			s.failBDP(w, r, "not-acceptable", "package Calls offer JSON")
			return
		}
		refs := map[string]string{}
		for _, name := range []string{"old", "new", "root", "source", "target"} {
			if data, ok := req.Arguments[name]; ok {
				var ref bdpRef
				if json.Unmarshal(data, &ref) != nil || ref.ID == "" || ref.Rev != "" || !ref.local(bdpBase(r)) {
					s.failBDP(w, r, "invalid-parameter", "expected a local floating reference")
					return
				}
				refs[name] = ref.ID
			}
		}
		if op.base.Type == "Issue" {
			s.dependencyCall(w, r, req, op, refs)
			return
		}
		depth := 256
		if data, ok := req.Arguments["depth"]; ok {
			if json.Unmarshal(data, &depth) != nil || depth < 0 || depth > 256 {
				s.failBDP(w, r, "invalid-parameter", "unsupported depth")
				return
			}
		}
		ws := s.cfg.GenericReads
		var value any
		if op.name == "supersedeMemory" {
			actor, actorErr := bdpActorOr(req.attach(r), "bdp")
			if actorErr != nil {
				s.bdpWriteProblem(w, r, actorErr)
				return
			}
			var b bdpbead.Bead
			b, err = ws.SupersedeMemory(r.Context(), op.base, actor, refs["old"], refs["new"], 256)
			if err == nil {
				value, err = bdpGenericResource(b)
			} else if errors.Is(err, bdpbead.ErrCycle) || errors.Is(err, bdpbead.ErrExistingSuccessor) || errors.Is(err, bdpbead.ErrEndpoint) {
				code, _ := json.Marshal(err.Error())
				if op.failure(code) == nil {
					callID := bdpNewCallID()
					cause := req.CausedBy
					if cause == "" {
						cause = callID
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(bdpReply{CallID: callID, Cause: cause, Outcome: bdpFailure{Kind: "failure", Error: code}})
					return
				}
			}
		} else {
			var rows []bdpbead.Bead
			if op.name == "listSupersedes" {
				rows, err = ws.Supersedes(r.Context(), op.base, refs["root"])
			} else {
				rows, err = ws.SuccessorChain(r.Context(), op.base, refs["root"], 256)
				if len(rows) > depth {
					rows = rows[:depth]
				}
			}
			result := make([]map[string]any, 0, len(rows))
			for _, b := range rows {
				row := map[string]any{"ref": bdpRef{ID: b.ID}}
				for _, k := range []string{"title", "status"} {
					if data, ok := b.Body[k]; ok {
						row[k] = data
					}
				}
				result = append(result, row)
			}
			value = result
		}
		if err == nil {
			raw, marshalErr := json.Marshal(value)
			if marshalErr != nil || op.success(raw) != nil {
				err = bdpFail("temporarily-unavailable", "invalid Memory result")
			}
		} else {
			err = bdpFail("temporarily-unavailable", "Memory traversal unavailable")
		}
		s.bdpAnswer(w, r, req, value, err)
	}
}

func (s *Server) dependencyCall(w http.ResponseWriter, r *http.Request, req bdpCallRequest, op domainOp, refs map[string]string) {
	ws := s.cfg.GenericReads
	var value any
	var kind string
	if raw := req.Arguments["type"]; raw != nil {
		if json.Unmarshal(raw, &kind) != nil || kind == "" {
			s.failBDP(w, r, "invalid-parameter", "invalid dependency type")
			return
		}
	}
	validate := func(v any) error {
		raw, err := json.Marshal(v)
		if err != nil || op.success(raw) != nil {
			return errors.New("invalid dependency result")
		}
		value = v
		return nil
	}
	run := func() error {
		if op.name == "addDependency" || op.name == "removeDependency" {
			if !s.cfg.GenericWrites {
				return bdpbead.ErrInvalidValue
			}
			actor, err := bdpActorOr(req.attach(r), "bdp")
			if err != nil {
				return err
			}
			c := bdpbead.Change{Source: refs["source"], Target: refs["target"], Kind: kind, Remove: op.name == "removeDependency", Metadata: req.Arguments["metadata"]}
			if raw := req.Arguments["threadId"]; raw != nil {
				if json.Unmarshal(raw, &c.Thread) != nil {
					return bdpbead.ErrInvalidValue
				}
			}
			return ws.ChangeDependency(r.Context(), actor, c, func(b bdpbead.Bead) error {
				rep, err := bdpGenericResource(b)
				if err != nil {
					return err
				}
				return validate(rep)
			})
		}
		g, err := ws.Dependencies(r.Context(), refs["source"], kind)
		if err != nil {
			return err
		}
		reps := func(rows []bdpbead.Bead) ([]map[string]any, error) {
			result := make([]map[string]any, 0, len(rows))
			for _, b := range rows {
				rep, err := bdpGenericResource(b)
				if err != nil {
					return nil, err
				}
				result = append(result, rep)
			}
			return result, nil
		}
		switch op.name {
		case "listDependencies":
			return validate(g.Edges)
		case "countDependencyEdges":
			return validate(len(g.Edges))
		case "listRelatedIssues", "getDependencyTree":
			var rows []bdpbead.Bead
			if op.name == "listRelatedIssues" {
				for _, edge := range g.Edges {
					rows = append(rows, g.Issues[edge.Dependency.Target.ID])
				}
			} else {
				depth := len(g.Issues)
				if raw := req.Arguments["maxDepth"]; raw != nil && (json.Unmarshal(raw, &depth) != nil || depth < 0) {
					return bdpbead.ErrInvalidValue
				}
				rows, err = g.Tree(refs["root"], depth)
				if err != nil {
					return err
				}
			}
			result, err := reps(rows)
			if err != nil {
				return err
			}
			return validate(result)
		case "listDependencyCycles":
			result := [][]map[string]any{}
			for _, cycle := range g.Cycles() {
				row, err := reps(cycle)
				if err != nil {
					return err
				}
				result = append(result, row)
			}
			return validate(result)
		}
		return bdpbead.ErrInvalidValue
	}
	err := run()
	var failure bdpbead.DependencyFailure
	if errors.As(err, &failure) && op.failure != nil {
		data, e := json.Marshal(failure)
		if e == nil && op.failure(data) == nil {
			id := bdpNewCallID()
			cause := req.CausedBy
			if cause == "" {
				cause = id
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(bdpReply{CallID: id, Cause: cause, Outcome: bdpFailure{Kind: "failure", Error: data}})
			return
		}
	}
	if err != nil {
		err = genericWriteError(err)
	}
	s.bdpAnswer(w, r, req, value, err)
}
