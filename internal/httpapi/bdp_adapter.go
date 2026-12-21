package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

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
	// Attaching an Annotation requires live-target and uniqueness checks.
	// Do not expose a generic create or retype path around those policies.
	if id.Authority == annotationProfileAuthority {
		return id, bdpFail("capability-not-supported", "Annotation writes are not installed")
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
	case errors.Is(err, bdpbead.ErrHistoryUnavailable):
		return bdpFail("capability-not-supported", "cannot verify a foreign or historical target")
	case errors.Is(err, bdpbead.ErrCascadeRequired):
		return bdpFail("referential-integrity", "retiring attachments requires cascade consent")
	case errors.Is(err, bdpbead.ErrRestricted):
		return bdpFail("referential-integrity", "target has incoming relationships")
	case errors.Is(err, bdpbead.ErrUnmappedAnnotation):
		return bdpFail("capability-not-supported", "native annotation has no public identity")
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
		if c.has("requestedId") && (requested.Value == "" || (requested.Kind != "exact" && requested.Kind != "prefix")) {
			return nil, bdpInvalid("requestedId", "expected a nonempty exact name or prefix")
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
		var created bdpbead.Bead
		if requested.Kind == "exact" {
			created, err = ws.Insert(r.Context(), actor, b)
		} else {
			b.ID = ""
			created, err = ws.Mint(r.Context(), actor, b, requested.Value)
		}
		if err != nil {
			return nil, genericWriteError(err)
		}
		return bdpGenericResource(created)
	}
	if c.op.Path != "core/delete" && c.op.Path != "core/update" || (c.has("upsert") && c.op.Param("ifAbsent") == nil) {
		return nil, bdpFail("capability-not-supported", "unsupported generic mutation")
	}
	return s.mutateGenericTarget(r, c, actor, c.op.Path == "core/delete", nil)
}

// A typed retirement is subject to the same transaction and attachment
// checks as Core delete. Bind the owner's type to the installed authority.
// Never resolve a Memory through its computed current pointer.
func (s *Server) mutateGenericTarget(r *http.Request, c *bdpPkgCall, actor string, deleting bool, required *bdpbead.TypeRef) (any, error) {
	ws := s.cfg.GenericReads
	if c.has("ifRevision") {
		return nil, bdpFail("capability-not-supported", "unsupported revision guard")
	}
	var target bdpRef
	if err := c.decode("target", &target); err != nil {
		return nil, err
	}
	if target.Rev != "" || !target.local(c.base) {
		return nil, bdpInvalid("target", "expected local unpinned ID")
	}
	var upsert, absent bool
	if err := c.decode("upsert", &upsert); err != nil {
		return nil, err
	}
	if err := c.decode("ifAbsent", &absent); err != nil {
		return nil, err
	}
	before, err := ws.ReadForWrite(r.Context(), target.ID)
	if errors.Is(err, bdpbead.ErrMissing) && upsert && !c.has("precondition") && !deleting {
		return s.bdpFreshUpdate(r, c, actor, target.ID)
	}
	if err != nil {
		return nil, genericWriteError(err)
	}
	// DeleteWithAttachments rechecks the complete stored value including
	// TypeRef in its write transaction before applying the guard.
	if required != nil && (required.Authority == "" || !ws.MatchesType(before.TypeRef, *required, false)) {
		return nil, bdpInvalid("target", "target must be a Memory")
	}
	if absent {
		return nil, bdpFail("precondition-failed", "target is already live")
	}
	rep, err := bdpGenericResource(before)
	if err != nil {
		return nil, err
	}
	var check bdpbead.StateGuard
	if c.has("precondition") {
		guard, err := bdpParseFilter("precondition", c.raw("precondition"))
		if err != nil {
			return nil, err
		}
		if err := s.bindGenericTypes(guard); err != nil {
			return nil, err
		}
		// Edit the stored fields only. Evaluate the guard against the full
		// public projection while holding the write transaction.
		check = func(current bdpbead.Bead) (bool, error) {
			view, err := bdpGenericResource(current)
			if err != nil {
				return false, err
			}
			return s.bdpWorkspaceMatch(guard, view), nil
		}
	}
	if before.Authority == annotationProfileAuthority {
		return nil, bdpFail("capability-not-supported", "direct Annotation edits unavailable")
	}
	if deleting {
		var preview, cascade bool
		if err := c.decode("cascade", &cascade); err != nil {
			return nil, err
		}
		if err := c.decode("dryRun", &preview); err != nil {
			return nil, err
		}
		affected, err := ws.DeleteWithAttachments(r.Context(), before, preview, cascade, check)
		if err != nil {
			return nil, genericWriteError(err)
		}
		return map[string]any{"affected": affected, "dryRun": preview, "cascadeRequired": len(affected) > 1}, nil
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
	if after, err = ws.ReplaceAndRead(r.Context(), actor, before, before.TypeRef, after.TypeRef, after.Body, after.Metadata, check); err != nil {
		return nil, genericWriteError(err)
	}
	return bdpGenericResource(after)
}

// bdpFreshUpdate materializes creation state only for an absent public ID.
// Never replay a merge as a live edit if another writer wins allocation.
func (s *Server) bdpFreshUpdate(r *http.Request, c *bdpPkgCall, actor, id string) (any, error) {
	ws := s.cfg.GenericReads
	if !c.has("type") {
		return nil, bdpInvalid("type", "upsert of a missing ID requires a type")
	}
	typ, err := genericWriteType(ws, c, bdpbead.TypeRef{})
	if err != nil {
		return nil, err
	}
	b := bdpbead.Bead{ID: id, TypeRef: typ, Body: bdpbead.Object{}}
	for name, slot := range map[string]*bdpbead.Object{"body": &b.Body, "metadata": &b.Metadata} {
		if !c.has(name) {
			continue
		}
		value, err := bdpRecordEdit(name, nil, c.raw(name), false, nil)
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, slot); err != nil {
			return nil, err
		}
	}
	if len(s.cfg.domainOps) > 0 && ws.MatchesType(typ, s.cfg.domainOps[0].base, false) && b.Body["supersededBy"] != nil {
		return nil, bdpInvalid("body", "use supersedeMemory")
	}
	created, err := ws.InsertAbsent(r.Context(), actor, b)
	if err != nil {
		return nil, genericWriteError(err)
	}
	return bdpGenericResource(created)
}

func (s *Server) domainCall(op domainOp) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.validCallMedia(w, r) {
			return
		}
		req, ok := s.bdpReadCallRequest(w, r, maxBDPCallBodyBytes)
		if !ok {
			return
		}
		raw, err := json.Marshal(req.Arguments)
		if err != nil || op.args(raw) != nil {
			if (op.name == "query" || op.name == "count" || op.name == "groupCount" || op.name == "search") && req.Arguments["where"] != nil {
				// Attribute a schema rejection to the predicate only when
				// substituting a valid predicate resolves the rejection.
				req.Arguments["where"] = json.RawMessage(`{"kind":"all","of":[]}`)
				if control, e := json.Marshal(req.Arguments); e == nil && op.args(control) == nil {
					failStdlib(w, r, "malformed-query", "invalid predicate")
					return
				}
			}
			s.failBDP(w, r, "invalid-parameter", "invalid package arguments")
			return
		}
		if req.IdempotencyKey != "" {
			s.failBDPUnsupported(w, r, "keyed requests unavailable")
			return
		}
		format := bdpCollectionFormat(r.Header.Values("Accept"), "application/json")
		if s.usesSnapshotCore() && (op.name == "query" || op.name == "count" || op.name == "groupCount") {
			w.Header().Add("Vary", "Accept")
			format = rc7ReadFormat(r, op.name == "query")
		}
		if format == "" {
			s.failBDP(w, r, "not-acceptable", "no acceptable response format for "+op.name)
			return
		}
		refs := map[string]string{}
		for _, name := range []string{"old", "new", "root", "source", "target", "key", "referent", "subject", "constraint", "issue", "dependent", "dependency", "parent", "child", "ref"} {
			if name == "key" && op.name == "compareAndSetMetadata" {
				continue
			}
			if data, ok := req.Arguments[name]; ok {
				var ref bdpRef
				if json.Unmarshal(data, &ref) != nil || ref.ID == "" || ref.Rev != "" || !ref.local(bdpBase(r)) {
					s.failBDP(w, r, "invalid-parameter", "expected a local floating reference")
					return
				}
				refs[name] = ref.ID
			}
		}
		if op.name == "query" || op.name == "search" || op.name == "count" || op.name == "groupCount" {
			s.domainRead(w, r, req, op, format)
			return
		}
		if op.name == "graph" {
			s.domainGraph(w, r, req, op, raw)
			return
		}
		if op.base.Type == "Annotation" && op.name != "listComments" && op.name != "addComment" {
			s.labelCall(w, r, req, op, refs["parent"])
			return
		}
		if op.name == "addComment" || op.name == "listComments" {
			s.commentCall(w, r, req, op, refs)
			return
		}
		if op.base.Type == "Issue" {
			s.issueCall(w, r, req, op, refs)
			return
		}
		if op.name == "forget" {
			if !op.write || op.base.Type != "Memory" || !s.cfg.GenericWrites || req.Arguments["target"] == nil {
				s.failBDPUnsupported(w, r, "Memory retirement unavailable")
				return
			}
			actor, err := bdpActorOr(req.attach(r), "bdp")
			if err != nil {
				s.bdpAnswer(w, r, req, nil, err)
				return
			}
			c := &bdpPkgCall{args: req.Arguments, base: bdpBase(r)}
			value, err := s.mutateGenericTarget(r, c, actor, true, &op.base)
			s.bdpAnswer(w, r, req, value, err)
			return
		}
		depth := 1000
		if data, ok := req.Arguments["depth"]; ok {
			if json.Unmarshal(data, &depth) != nil || depth < 0 || depth > 1000 {
				s.failBDP(w, r, "invalid-parameter", "unsupported depth")
				return
			}
		}
		value, err := s.memoryResult(r, req, op, refs, depth)
		if err != nil {
			if op.failure != nil {
				code, _ := json.Marshal(err.Error())
				if op.failure(code) == nil {
					id := bdpNewCallID()
					cause := req.CausedBy
					if cause == "" {
						cause = id
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(bdpReply{CallID: id, Cause: cause, Outcome: bdpFailure{Kind: "failure", Error: code}})
					return
				}
			}
			err = genericWriteError(err)
		} else if data, e := json.Marshal(value); e != nil || op.success(data) != nil {
			err = bdpFail("temporarily-unavailable", "invalid Memory result")
		}
		s.bdpAnswer(w, r, req, value, err)
	}
}

// Work filters apply to the final view, never to the graph used to decide readiness.
func workRows(ws *bdpbead.Workspace, args map[string]json.RawMessage, rows []bdpbead.Bead) ([]bdpbead.Bead, error) {
	var include, exclude bdpbead.TypeRef
	for name, dst := range map[string]*bdpbead.TypeRef{"type": &include, "excludeType": &exclude} {
		if raw := args[name]; raw != nil {
			var path string
			if json.Unmarshal(raw, &path) != nil || path == "" {
				return nil, bdpbead.ErrInvalidValue
			}
			t, err := ws.ResolveType(bdpbead.TypeRef{Type: path})
			if err != nil || !ws.NativeIssue(t) {
				return nil, bdpbead.ErrInvalidValue
			}
			*dst = t
		}
	}
	var assignee string
	if raw := args["assignee"]; raw != nil && json.Unmarshal(raw, &assignee) != nil {
		return nil, bdpbead.ErrInvalidValue
	}
	var limit int
	if raw := args["limit"]; raw != nil && (json.Unmarshal(raw, &limit) != nil || limit < 0) {
		return nil, bdpbead.ErrInvalidValue
	}
	result := make([]bdpbead.Bead, 0)
	for _, b := range rows {
		if include.Type != "" && !ws.MatchesType(b.TypeRef, include, false) || exclude.Type != "" && ws.MatchesType(b.TypeRef, exclude, false) {
			continue
		}
		if args["assignee"] != nil {
			var current string
			if raw := b.Body["assignee"]; raw != nil && json.Unmarshal(raw, &current) != nil {
				return nil, bdpbead.ErrInvalidValue
			}
			if current != assignee {
				continue
			}
		}
		result = append(result, b)
		if limit > 0 && len(result) == limit {
			break
		}
	}
	return result, nil
}

func issueClaimOperation(name string) bool {
	switch name {
	case "claimIssue", "claimNextIssue", "releaseIssue", "heartbeatIssue", "deferIssue", "reclaimIssues":
		return true
	}
	return false
}

func (s *Server) issueCall(w http.ResponseWriter, r *http.Request, req bdpCallRequest, op domainOp, refs map[string]string) {
	ws := s.cfg.GenericReads
	var value any
	var kind string
	if raw := req.Arguments["type"]; raw != nil {
		if json.Unmarshal(raw, &kind) != nil || kind == "" {
			s.failBDP(w, r, "invalid-parameter", "invalid dependency type")
			return
		}
	}
	if op.name == "closeIssue" {
		var force bool
		if raw := req.Arguments["force"]; raw != nil && (json.Unmarshal(raw, &force) != nil || force) {
			s.bdpAnswer(w, r, req, nil, bdpFail("capability-not-supported", "force requires explicit workflow authorization"))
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
		if op.write {
			if !s.cfg.GenericWrites {
				return bdpbead.ErrInvalidValue
			}
			actor, err := bdpActorOr(req.attach(r), "bdp")
			if err != nil {
				return err
			}
			check := func(b bdpbead.Bead) error {
				rep, err := bdpGenericResource(b)
				if err != nil {
					return err
				}
				return validate(rep)
			}
			if issueClaimOperation(op.name) {
				principal, e := bdpActorOr(req.attach(r), "")
				if e != nil {
					return bdpbead.ErrInvalidValue
				}
				if op.name == "reclaimIssues" {
					var where bdpFilter
					if raw := req.Arguments["where"]; raw != nil {
						where, e = bdpParseFilter("where", raw)
						if e != nil || s.bindGenericTypes(where) != nil {
							return bdpbead.ErrInvalidValue
						}
					}
					return ws.ReclaimIssues(r.Context(), principal, func(b bdpbead.Bead) (bool, error) {
						rep, err := bdpGenericResource(b)
						if err != nil {
							return false, err
						}
						return s.bdpWorkspaceMatch(where, rep), nil
					}, func(rows []bdpbead.Bead) error {
						result := make([]map[string]any, 0, len(rows))
						for _, b := range rows {
							rep, err := bdpGenericResource(b)
							if err != nil {
								return err
							}
							result = append(result, rep)
						}
						return validate(result)
					})
				}
				action := bdpbead.ClaimAction{Name: op.name, Actor: principal, ID: refs["issue"]}
				if kind != "" {
					action.Type, e = ws.ResolveType(bdpbead.TypeRef{Type: kind})
					if e != nil || !ws.NativeIssue(action.Type) {
						return bdpbead.ErrInvalidValue
					}
				}
				if raw := req.Arguments["ifAssignee"]; raw != nil && json.Unmarshal(raw, &action.IfAssignee) != nil {
					return bdpbead.ErrInvalidValue
				}
				if raw := req.Arguments["until"]; raw != nil && json.Unmarshal(raw, &action.Until) != nil {
					return bdpbead.ErrInvalidValue
				}
				return ws.ApplyClaim(r.Context(), action, check)
			}
			if op.name == "closeIssue" || op.name == "reopenIssue" {
				closeIssue := op.name == "closeIssue"
				key := "reason"
				if closeIssue {
					key = "closeReason"
				}
				var reason string
				if raw := req.Arguments[key]; raw != nil && json.Unmarshal(raw, &reason) != nil {
					return bdpbead.ErrInvalidValue
				}
				return ws.TransitionIssue(r.Context(), actor, refs["issue"], closeIssue, reason, check)
			}
			if op.name == "compareAndSetMetadata" {
				var key string
				if json.Unmarshal(req.Arguments["key"], &key) != nil {
					return bdpbead.ErrInvalidValue
				}
				return ws.CompareIssueMetadata(r.Context(), actor, refs["issue"], key, req.Arguments["expected"], req.Arguments["value"], check)
			}
			c := bdpbead.Change{Source: refs["source"], Target: refs["target"], Kind: kind, Remove: op.name == "removeDependency", Metadata: req.Arguments["metadata"]}
			if raw := req.Arguments["threadId"]; raw != nil {
				if json.Unmarshal(raw, &c.Thread) != nil {
					return bdpbead.ErrInvalidValue
				}
			}
			return ws.ChangeDependency(r.Context(), actor, c, check)
		}
		summary := op.name == "getStats" || op.name == "getContext"
		directBlockers := op.name == "listBlockingDependencies" || op.name == "listBlockingAnnotations"
		work := summary || op.name == "listReadyWork" || op.name == "countReadyWork" || op.name == "listBlockedIssues" || directBlockers
		if work {
			// This type argument selects Issue types, not dependency kinds.
			kind = ""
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
		if work {
			queue, err := g.ProjectWork(time.Now())
			if err != nil {
				return err
			}
			if directBlockers {
				id := refs["issue"]
				if id != "" && g.Issues[id].ID == "" {
					return bdpbead.ErrMissing
				}
				direct := []bdpbead.Edge{}
				for _, e := range queue.Direct {
					if id == "" || e.Source.ID == id {
						direct = append(direct, e)
					}
				}
				return validate(direct)
			}
			if summary {
				all, e := g.SummaryRows()
				if e != nil {
					return e
				}
				visible, e := workRows(ws, req.Arguments, all)
				if e != nil {
					return e
				}
				var ready, blocked int
				for _, b := range visible {
					if string(b.Body["ready"]) == "true" {
						ready++
					}
					if string(b.Body["isBlocked"]) == "true" {
						blocked++
					}
				}
				body := map[string]any{"total": len(visible), "ready": ready, "blocked": blocked}
				if op.name == "getContext" {
					items, e := reps(visible)
					if e != nil {
						return e
					}
					body["issues"] = items
				}
				return validate(map[string]any{"id": map[string]string{"id": "sys/issue/" + op.name}, "type": "issue/summary", "storageClass": "ephemeral", "body": body})
			}
			rows := queue.Ready
			if op.name == "listBlockedIssues" {
				rows = queue.Blocked
			}
			filtered, err := workRows(ws, req.Arguments, rows)
			if err != nil {
				return err
			}
			if op.name == "countReadyWork" {
				return validate(len(filtered))
			}
			result, err := reps(filtered)
			if err != nil {
				return err
			}
			return validate(result)
		}
		if op.name == "listRelatedIssues" || op.name == "getDependencyTree" || op.name == "listDependencyCycles" {
			if _, err := g.ProjectWork(time.Now()); err != nil {
				return err
			}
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

// Keep generic resource results separate from Memory summaries and views.
func memoryRows(name string, rows []bdpbead.Bead) (any, error) {
	result := make([]map[string]any, 0, len(rows))
	for _, b := range rows {
		switch name {
		case "listReferences", "listReferencedBy", "listSubjects":
			rep, err := bdpGenericResource(b)
			if err != nil {
				return nil, err
			}
			result = append(result, rep)
		default:
			row := map[string]any{"ref": bdpRef{ID: b.ID}}
			for _, k := range []string{"title", "status"} {
				if data, ok := b.Body[k]; ok {
					row[k] = data
				}
			}
			result = append(result, row)
		}
	}
	return result, nil
}

func (s *Server) memoryResult(r *http.Request, req bdpCallRequest, op domainOp, refs map[string]string, depth int) (any, error) {
	ws := s.cfg.GenericReads
	ctx := r.Context()
	actor := ""
	if op.write {
		if !s.cfg.GenericWrites {
			return nil, bdpbead.ErrInvalidValue
		}
		var err error
		actor, err = bdpActorOr(req.attach(r), "bdp")
		if err != nil {
			return nil, err
		}
	}
	var rows []bdpbead.Bead
	var err error
	switch op.name {
	case "supersedeMemory":
		b, err := ws.SupersedeMemory(ctx, op.base, actor, refs["old"], refs["new"], 1001)
		if err != nil {
			return nil, err
		}
		return bdpGenericResource(b)
	case "createSubjectTo", "createReference", "createRequires", "createSubrequirement":
		var value map[string]any
		err = ws.LinkMemory(ctx, op.base, actor, op.name, refs, func(b bdpbead.Bead) error {
			rep, err := bdpGenericResource(b)
			if err != nil {
				return err
			}
			raw, err := json.Marshal(rep)
			if err != nil {
				return err
			}
			if err = op.success(raw); err != nil {
				return err
			}
			value = rep
			return nil
		})
		return value, err
	case "remember", "recall":
		var b bdpbead.Bead
		if op.name == "remember" {
			b, err = ws.Remember(ctx, op.base, actor, refs["key"], req.Arguments["title"], req.Arguments["body"])
		} else {
			b, err = ws.Read(ctx, refs["key"], "")
		}
		if err != nil {
			return nil, err
		}
		if !ws.MatchesType(b.TypeRef, op.base, false) {
			return nil, bdpbead.ErrInvalidValue
		}
		view := bdpbead.Object{}
		for _, k := range []string{"title", "body", "status"} {
			if data, ok := b.Body[k]; ok {
				view[k] = data
			}
		}
		return view, nil
	case "memories":
		var search string
		if raw := req.Arguments["searchText"]; raw != nil {
			if json.Unmarshal(raw, &search) != nil {
				return nil, bdpbead.ErrInvalidValue
			}
		}
		all, err := ws.Snapshot(ctx)
		if err != nil {
			return nil, err
		}
		for _, b := range all {
			if !ws.MatchesType(b.TypeRef, op.base, false) {
				continue
			}
			var title, body string
			_ = json.Unmarshal(b.Body["title"], &title)
			_ = json.Unmarshal(b.Body["body"], &body)
			if strings.Contains(strings.ToLower(title+"\n"+body), strings.ToLower(search)) {
				rows = append(rows, b)
			}
		}
	case "listSupersedes":
		rows, err = ws.Supersedes(ctx, op.base, refs["root"])
	case "getSuccessorChain":
		rows, err = ws.SuccessorChain(ctx, op.base, refs["root"], 1001)
		if len(rows) > depth {
			rows = rows[:depth]
		}
	default:
		root := refs["root"]
		switch op.name {
		case "listSubjects":
			root = refs["constraint"]
			depth = 1
		case "listConstraints":
			root = refs["subject"]
		case "getParent", "listReferencedBy", "listRequiredBy":
			depth = 1
		}
		rows, err = ws.MemoryLinks(ctx, op.base, op.name, root, depth)
	}
	if err != nil {
		return nil, err
	}
	return memoryRows(op.name, rows)
}

func (s *Server) commentCall(w http.ResponseWriter, r *http.Request, req bdpCallRequest, op domainOp, refs map[string]string) {
	ws := s.cfg.GenericReads
	var value any
	validate := func(v any) error {
		raw, err := json.Marshal(v)
		if err != nil || op.success(raw) != nil {
			return errors.New("invalid Annotation result")
		}
		value = v
		return nil
	}
	var err error
	if op.name == "addComment" {
		if !op.write || !s.cfg.GenericWrites {
			s.failBDPUnsupported(w, r, "Annotation writes unavailable")
			return
		}
		actor, e := bdpActorOr(req.attach(r), "bdp")
		if e != nil {
			s.failBDP(w, r, "invalid-parameter", "invalid comment actor")
			return
		}
		var body, author string
		if json.Unmarshal(req.Arguments["body"], &body) != nil {
			s.failBDP(w, r, "invalid-parameter", "expected comment body")
			return
		}
		if raw := req.Arguments["author"]; raw != nil && (json.Unmarshal(raw, &author) != nil || author != actor) {
			s.bdpAnswer(w, r, req, nil, bdpFail("forbidden", "cannot attribute to another author"))
			return
		}
		err = ws.AppendComment(r.Context(), actor, refs["target"], body, author, func(b bdpbead.Bead) error {
			rep, e := bdpGenericResource(b)
			if e != nil {
				return e
			}
			return validate(rep)
		})
	} else {
		var comments []bdpbead.Bead
		comments, err = ws.Comments(r.Context(), refs["ref"])
		if err == nil {
			rows := make([]map[string]any, 0, len(comments))
			for _, b := range comments {
				var rep map[string]any
				rep, err = bdpGenericResource(b)
				if err != nil {
					break
				}
				rows = append(rows, rep)
			}
			if err == nil {
				err = validate(rows)
			}
		}
	}
	if err != nil {
		err = genericWriteError(err)
	}
	s.bdpAnswer(w, r, req, value, err)
}

func (s *Server) labelCall(w http.ResponseWriter, r *http.Request, req bdpCallRequest, op domainOp, parent string) {
	if !op.write || !s.cfg.GenericWrites {
		s.failBDPUnsupported(w, r, "Annotation writes unavailable")
		return
	}
	actor, err := bdpActorOr(req.attach(r), "bdp")
	if err != nil {
		s.failBDP(w, r, "invalid-parameter", "invalid label actor")
		return
	}
	q := bdpbead.LabelRequest{Operation: op.name, Actor: actor, Parent: parent}
	var targets []bdpRef
	for name, dest := range map[string]any{"refs": &targets, "labels": &q.Labels, "label": &q.Label, "oldLabel": &q.OldLabel, "newLabel": &q.NewLabel, "prefix": &q.Prefix, "dryRun": &q.DryRun} {
		if raw, ok := req.Arguments[name]; ok && json.Unmarshal(raw, dest) != nil {
			s.failBDP(w, r, "invalid-parameter", "invalid label input")
			return
		}
	}
	for _, ref := range targets {
		if ref.ID == "" || ref.Rev != "" || !ref.local(bdpBase(r)) {
			s.failBDP(w, r, "invalid-parameter", "expected local floating label targets")
			return
		}
		q.Targets = append(q.Targets, ref.ID)
	}
	var value any
	err = s.cfg.GenericReads.ApplyLabels(r.Context(), q, func(result bdpbead.LabelResult) error {
		switch op.name {
		case "renameLabel":
			value = result.Rename
		case "removeLabels", "removeLabelsByPrefix":
			value = result.Removed
		default:
			rows := make([]map[string]any, 0, len(result.Applications))
			for _, b := range result.Applications {
				rep, e := bdpGenericResource(b)
				if e != nil {
					return e
				}
				rows = append(rows, rep)
			}
			value = rows
		}
		raw, e := json.Marshal(value)
		if e != nil || op.success(raw) != nil {
			return errors.New("invalid label outcome")
		}
		return nil
	})
	if err != nil {
		err = genericWriteError(err)
		value = nil
	}
	s.bdpAnswer(w, r, req, value, err)
}
