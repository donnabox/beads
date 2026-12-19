package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// Core's singleton Calls run against the issue roles directly. The complete
// post-state is the role's transaction snapshot, never a second GET. A read
// used for guards, dispatch or edit planning is fenced by ExpectedVersion.
type bdpCoreMutation struct {
	id, actor string
	current   *types.Issue
	state     *bdpWriteBody
	dryRun    bool
}

type bdpCoreHandler func(*Server, *http.Request, bdpCoreMutation) (any, error)

// Registrations are local to this provider. The issue hierarchy is static,
// so installation and handler selection cannot race with replacement. A
// missing implementation on an overriding type must not fall through.
type bdpCoreOwners map[string]map[string]bdpCoreHandler

var bdpIssueOwners = bdpCoreOwners{
	bdpIssueRootType: {
		"create": (*Server).bdpCoreCreate,
		"update": (*Server).bdpCoreUpdate,
		"delete": (*Server).bdpCoreDelete,
	},
}

func (owners bdpCoreOwners) selectHandler(typ, verb string) (bdpCoreHandler, error) {
	for _, candidate := range append([]string{typ}, bdpSupertypes(typ)...) {
		if h, registered := owners[candidate][verb]; registered {
			if h == nil {
				return nil, bdpFail("capability-not-supported", "%s on %s is unavailable", verb, candidate)
			}
			return h, nil
		}
	}
	return nil, bdpInvalid("type", "no local %s for %s", verb, typ)
}

func (s *Server) bdpCoreWrite(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActor(r)
	if err != nil {
		return nil, err
	}
	if s.cfg.GenericReads != nil {
		return s.bdpGenericWrite(r, c, actor)
	}
	m := bdpCoreMutation{actor: actor}
	verb := strings.TrimPrefix(c.op.Path, "core/")
	var typ string
	if verb == "create" {
		if c.has("requestedId") {
			var requested struct{ Kind, Value string }
			if err := c.decode("requestedId", &requested); err != nil {
				return nil, err
			}
			if requested.Kind != "exact" || !bdpCoreIssueID(requested.Value) {
				return nil, bdpInvalid("requestedId", "this scope accepts only an exact local issue ID")
			}
			m.id = requested.Value
		}
	} else {
		var target bdpRef
		if err := c.decode("target", &target); err != nil {
			return nil, err
		}
		if !target.local(c.base) || !bdpCoreIssueID(target.ID) || target.Rev != "" {
			return nil, bdpInvalid("target", "expected an unpinned local issue")
		}
		m.id = target.ID
		m.current, err = s.bdpReadIssue(r, m.id)
		if err != nil {
			return nil, err
		}
		var upsert bool
		if err := c.decode("upsert", &upsert); err != nil {
			return nil, err
		}
		if m.current == nil {
			if !upsert || verb != "update" || c.has("precondition") || c.has("ifRevision") {
				return nil, bdpFail("resource-not-found", "no live issue %s", m.id)
			}
			verb = "create"
		} else {
			typ = bdpIssueTypePath(string(m.current.IssueType))
			if c.has("ifRevision") {
				return nil, bdpInvalid("ifRevision", "this scope is unversioned")
			}
			if c.has("precondition") {
				guard, err := bdpParseFilter("precondition", c.raw("precondition"))
				if err != nil {
					return nil, err
				}
				if err := bdpCheckGuard(guard, m.current); err != nil {
					return nil, err
				}
			}
		}
	}
	if verb == "delete" {
		if err := c.decode("dryRun", &m.dryRun); err != nil {
			return nil, err
		}
	} else {
		m.state, err = bdpCoreState(c, m.current)
		if err != nil {
			return nil, err
		}
		typ = m.state.typ
	}
	handler, err := bdpIssueOwners.selectHandler(typ, verb)
	if err != nil {
		return nil, err
	}
	return handler(s, r, m)
}

func bdpCoreIssueID(id string) bool {
	return id != "" && id != "-" && id != "sys" && id != "." && id != ".." && strings.TrimSpace(id) == id && !strings.Contains(id, "/")
}

// Materialize only the writable state. A whole-value replace does not
// erase protected fields, and an explicit assignment to one is rejected.
func bdpCoreState(c *bdpPkgCall, current *types.Issue) (*bdpWriteBody, error) {
	var typ string
	body := map[string]any{}
	var metadata map[string]any
	if current != nil {
		rep, err := bdpRepValue(current)
		if err != nil {
			return nil, err
		}
		typ, _ = rep["type"].(string)
		metadata, _ = rep["metadata"].(map[string]any)
		existing, _ := rep["body"].(map[string]any)
		for name, val := range existing {
			if member := bdpMemberFor(typ, name); member != nil && member.access == bdpWritable {
				body[name] = val
			}
		}
	}
	if c.has("type") {
		typ = ""
		if err := c.decode("type", &typ); err != nil {
			return nil, err
		}
	}
	if typ == "" {
		return nil, bdpInvalid("type", "a live issue requires a type")
	}
	if c.has("authority") && string(c.raw("authority")) != "null" {
		return nil, bdpInvalid("authority", "this issue store cannot persist an authority")
	}
	var err error
	if c.op.Path == "core/create" {
		if c.has("body") && bdpDecodeNumbers(c.raw("body"), &body) != nil {
			return nil, bdpInvalid("body", "expected an issue object")
		}
		if c.has("metadata") && bdpDecodeNumbers(c.raw("metadata"), &metadata) != nil {
			return nil, bdpInvalid("metadata", "expected a record")
		}
	} else {
		if c.has("body") {
			body, err = bdpCoreEdit("body", body, c.raw("body"), current != nil, typ)
			if err != nil {
				return nil, err
			}
		}
		if c.has("metadata") {
			metadata, err = bdpCoreEdit("metadata", metadata, c.raw("metadata"), current != nil, typ)
			if err != nil {
				return nil, err
			}
		}
	}
	if body == nil {
		return nil, bdpInvalid("body", "expected an object")
	}
	if current == nil {
		if _, ok := body["priority"]; !ok {
			body["priority"] = 2
		}
		if _, ok := body["status"]; !ok {
			body["status"] = "open"
		}
	}
	envelope := map[string]any{"type": typ, "body": body}
	if metadata != nil {
		envelope["metadata"] = metadata
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return nil, err
	}
	// The create decoder rejects managed members instead of ignoring them.
	wb, err := bdpReadWriteBody(raw, "create")
	if err != nil {
		return nil, err
	}
	if err := bdpValidateBody(wb.typ, wb.body); err != nil {
		return nil, err
	}
	return wb, nil
}

func bdpCoreEdit(name string, existing map[string]any, raw json.RawMessage, live bool, typ string) (map[string]any, error) {
	return bdpRecordEdit(name, existing, raw, live, func(field string) bool {
		m := bdpMemberFor(typ, field)
		return m != nil && m.access == bdpWritable
	})
}

// bdpRecordEdit operates on a detached document. Issue edits check their
// native member map. The generic adapter validates the completed record with
// the pinned package schema before it can replace the stored row.
func bdpRecordEdit(name string, existing map[string]any, raw json.RawMessage, live bool, writable func(string) bool) (map[string]any, error) {
	var edit struct {
		Kind              string
		Value, Operations json.RawMessage
	}
	if err := json.Unmarshal(raw, &edit); err != nil {
		return nil, bdpInvalid(name, "%v", err)
	}
	switch edit.Kind {
	case "replace", "merge":
		if edit.Operations != nil {
			return nil, bdpInvalid(name, "operations require jsonpatch")
		}
		if edit.Kind == "replace" || existing == nil {
			existing = map[string]any{}
		}
		if err := bdpDecodeNumbers(edit.Value, &existing); err != nil || existing == nil {
			return nil, bdpInvalid(name, "expected a record value")
		}
		return existing, nil
	case "jsonpatch":
		if !live || existing == nil || edit.Value != nil {
			return nil, bdpInvalid(name, "jsonpatch requires an existing value and operations")
		}
		ops, err := bdpParsePatch(edit.Operations)
		if err != nil {
			return nil, err
		}
		if name == "body" && writable != nil {
			for _, op := range ops {
				tokens, err := bdpPointer(*op.Path)
				if err != nil {
					return nil, bdpInvalid(name, "%v", err)
				}
				if len(tokens) > 0 {
					if !writable(tokens[0]) {
						return nil, bdpInvalid(name, "cannot edit %s", tokens[0])
					}
				}
			}
		}
		out, err := bdpApplyPatch(existing, ops)
		var failed *bdpTestFailed
		if errors.As(err, &failed) {
			return nil, bdpFail("precondition-failed", "%s: %v", name, failed)
		}
		return out, err
	default:
		return nil, bdpInvalid(name, "unknown edit kind %q", edit.Kind)
	}
}

func (s *Server) bdpCoreCreate(r *http.Request, m bdpCoreMutation) (any, error) {
	is, err := bdpNewIssue(m.id, m.state)
	if err != nil {
		return nil, err
	}
	lc, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	// The legacy role echoes the supplied timestamps while the store
	// persists seconds. Stamp once at the shared precision so the receipt
	// agrees with GET without re-reading after the transaction.
	now := time.Now().UTC().Truncate(time.Second)
	if is.CreatedAt.IsZero() {
		is.CreatedAt = now
	}
	is.UpdatedAt = now
	res, err := lc.Create(r.Context(), issueops.CreateRequest{Actor: m.actor, Issue: is})
	if err != nil {
		return nil, err
	}
	if res.Issue == nil {
		return nil, bdpFail("temporarily-unavailable", "missing create snapshot")
	}
	return bdpRepOf(res.Issue), nil
}

func (s *Server) bdpCoreUpdate(r *http.Request, m bdpCoreMutation) (any, error) {
	wb := m.state
	patch, changed, err := bdpPlanUpdate(m.current, wb.typ, wb.issueType, wb.body, wb.hasMetadata, wb.metadata)
	if err != nil {
		return nil, err
	}
	if !changed {
		return bdpRepOf(m.current), nil
	}
	lc, err := s.lifecycle(r)
	if err != nil {
		return nil, err
	}
	version := m.current.RowVersion
	res, err := lc.Update(r.Context(), issueops.UpdateRequest{Actor: m.actor, IssueID: m.id, Patch: patch, ExpectedVersion: &version})
	if err != nil {
		return nil, err
	}
	if res.Issue == nil {
		return nil, bdpFail("temporarily-unavailable", "missing update snapshot")
	}
	return bdpRepOf(res.Issue), nil
}

func (s *Server) bdpCoreDelete(r *http.Request, m bdpCoreMutation) (any, error) {
	del, err := s.deleter(r)
	if err != nil {
		return nil, err
	}
	// This scope hosts only issues as resources. No relationship resource
	// has a cascade policy here. The role's Cascade instead follows children
	// to opposite *issues*, which Core explicitly forbids. Retain the
	// store's refusal for outside dependents, regardless of consent.
	version := m.current.RowVersion
	_, err = del.Delete(r.Context(), issueops.DeleteRequest{Actor: m.actor, IDs: []string{m.id}, ExpectedVersion: &version, DryRun: m.dryRun})
	if err != nil {
		return nil, err
	}
	return map[string]any{"affected": []bdpRef{{ID: m.id}}, "dryRun": m.dryRun, "cascadeRequired": false}, nil
}
