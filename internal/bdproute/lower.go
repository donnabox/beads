package bdproute

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/timeparsing"
)

// Input is one command line with its values, ready to lower.
type Input struct {
	Command string
	// IDs are the resource ids the command line names, as typed.
	IDs []string
	// Flags maps each flag the command line sets (long name, aliases
	// resolved, client-only flags left out) to its values in order. A
	// boolean flag's value is "true". Text read from a file or stdin is
	// already the flag's value.
	Flags map[string][]string
	// Title is create's positional argument.
	Title string
	// Now is the time the command ran, for relative times and closedAt.
	Now time.Time
}

// Condition is one list condition in wire form (core.lumen#listCondition).
type Condition map[string]any

// PatchOp is one JSON Patch operation.
type PatchOp map[string]any

// Request is the one primitive request a command line lowers to.
type Request struct {
	// Primitive is get, list, create, patch or delete.
	Primitive string `json:"primitive"`
	// ID is the resource the request names (get, patch, delete), which
	// may pin a revision for get (ID@REV).
	ID string `json:"id,omitempty"`

	// Create.
	Type        string         `json:"type,omitempty"`
	RequestedID string         `json:"requestedId,omitempty"`
	Body        map[string]any `json:"body,omitempty"`
	Metadata    map[string]any `json:"metadata,omitempty"`

	// Patch, and the guards a write carries.
	Patch        []PatchOp   `json:"patch,omitempty"`
	Precondition []Condition `json:"precondition,omitempty"`
	// Guards says, in words, what each precondition requires, for the
	// message when the service answers that one did not hold.
	Guards     []string `json:"-"`
	IfRevision string   `json:"ifRevision,omitempty"`

	// List.
	Where []Condition `json:"where,omitempty"`
	Limit int         `json:"limit,omitempty"`
	// Expand names the references a read asks the service to inline.
	Expand []string `json:"expand,omitempty"`
	// Outbound and Inbound ask a get to also return the relationships
	// that start or end at the resource.
	Outbound *EdgeSelect `json:"outbound,omitempty"`
	Inbound  *EdgeSelect `json:"inbound,omitempty"`
	// NotShown says, in words, why bd show left relationships out when
	// nobody asked it to. It is not sent.
	NotShown string `json:"notShown,omitempty"`

	// Delete.
	Cascade bool `json:"cascade,omitempty"`
	DryRun  bool `json:"dryRun,omitempty"`
}

// EdgeSelect is one relationships clause of a get's selector: which edges on
// one side of the resource to return, and how much of the resource at the
// far end of each. It is the sketch on gastownhall/bdp#770, not Core.
type EdgeSelect struct {
	// Limit is the most edges the service returns. It answers with the
	// true total beside them.
	Limit int `json:"limit,omitempty"`
	// Far shapes the resource at the far end. Nil asks for a reference
	// to it and nothing more.
	Far *FarSelect `json:"far,omitempty"`
}

// FarSelect is the selector applied to the far end of each edge.
type FarSelect struct {
	Include []string `json:"include"`
}

// The capability names the #770 sketch uses, under `core.get`. A service
// that advertises the first takes the outbound and inbound clauses; one
// that also advertises the second takes `far` in them. Neither name is
// Core's: Core has no such capability yet.
const (
	CapRelationships    = "get.relationships"
	CapRelationshipsFar = "get.relationshipsFar"
)

// RelationshipLimit is the most relationships bd show asks for in each
// direction. An issue can have thousands of inbound edges; the answer
// carries the true total, so a cut list is never passed off as whole.
const RelationshipLimit = 50

// farSummary is what bd show prints of the resource at the far end of an
// edge: with its id and type, the line native bd show prints.
var farSummary = []string{"/body/title", "/body/status", "/body/priority"}

// IssueType is the issue package's root type path. A subtype is one
// segment under it (issue/bug): a type path is the single-is chain.
const IssueType = "issue"

// DoneStatus is the built-in status in the done category. A service that
// hosts no issue package has no other: custom statuses are scope
// configuration, which only the package carries.
const DoneStatus = "closed"

// DefaultListLimit is bd list's page size when --limit is not given.
const DefaultListLimit = 50

// property is where a flag's value lives in an Issue, and how the text the
// user typed becomes its JSON value.
type property struct {
	name string
	as   string
}

// issueProperties maps the flags that write one Issue property, on create
// and on update, to that property (issue.lumen#Issue).
var issueProperties = map[string]property{
	"title":        {"title", "text"},
	"description":  {"description", "text"},
	"design":       {"design", "text"},
	"acceptance":   {"acceptanceCriteria", "text"},
	"notes":        {"notes", "text"},
	"assignee":     {"assignee", "text"},
	"priority":     {"priority", "priority"},
	"estimate":     {"estimatedMinutes", "int"},
	"external-ref": {"externalRef", "text"},
	"spec-id":      {"specId", "text"},
	"due":          {"dueAt", "time"},
	"defer":        {"deferUntil", "time"},
	"status":       {"status", "text"},
}

// NotLoweredError says a flag has a rule but bd cannot build its part of
// the request yet. It is a gap in bd, not a refusal by the design.
type NotLoweredError struct {
	Flag string
	Why  string
}

func (e *NotLoweredError) Error() string {
	return fmt.Sprintf("bd cannot send --%s over BDP yet: %s", e.Flag, e.Why)
}

// NeedsError says the request needs a capability the service does not
// advertise. bd refuses it as capability-not-supported.
type NeedsError struct {
	What string
	Need string
}

func (e *NeedsError) Error() string {
	return fmt.Sprintf("%s needs %s, which this service does not advertise", e.What, e.Need)
}

// Lower builds the one primitive request for a command line whose route is
// the command's own primitive (Choose's carrier). pr decides the spellings
// a service takes and whether bd or the issue package keeps an issue's
// close fields in step.
func Lower(in Input, pr Profile) (Request, error) {
	c, ok := Commands[in.Command]
	if !ok {
		return Request{}, fmt.Errorf("no routing for %q", in.Command)
	}
	req := Request{Primitive: c.Primitive}
	if c.TakesIDs {
		if len(in.IDs) != 1 {
			return Request{}, fmt.Errorf("bd %s over BDP takes one id, not %d", in.Command, len(in.IDs))
		}
		req.ID = in.IDs[0]
	}
	var err error
	switch in.Command {
	case "show":
		err = lowerShow(in, pr, &req)
	case "list":
		err = lowerList(in, pr, &req)
	case "create":
		err = lowerCreate(in, &req)
	case "update":
		err = lowerUpdate(in, pr, &req)
	case "delete":
		err = lowerDelete(in, pr, &req)
	}
	if err != nil {
		return Request{}, err
	}
	return req, nil
}

// flagNames is the flags of in, sorted, so a request is built the same
// way whatever order the flags were typed in.
func flagNames(in Input) []string {
	names := make([]string, 0, len(in.Flags))
	for f := range in.Flags {
		names = append(names, f)
	}
	sort.Strings(names)
	return names
}

func last(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[len(values)-1]
}

// convert makes the text of a flag into its property's JSON value.
func convert(flag, text, as string, now time.Time) (any, error) {
	switch as {
	case "text":
		return text, nil
	case "int":
		n, err := strconv.Atoi(strings.TrimSpace(text))
		if err != nil || n < 0 {
			return nil, fmt.Errorf("--%s %q: want a whole number of 0 or more", flag, text)
		}
		return n, nil
	case "priority":
		n, err := strconv.Atoi(strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(text)), "P"))
		if err != nil || n < 0 || n > 4 {
			return nil, fmt.Errorf("--%s %q: want a priority from 0 to 4 (or P0 to P4)", flag, text)
		}
		return n, nil
	case "time":
		t, err := timeparsing.ParseRelativeTime(strings.TrimSpace(text), now)
		if err != nil {
			return nil, fmt.Errorf("--%s %q: %v", flag, text, err)
		}
		return t.UTC().Format(time.RFC3339), nil
	}
	return nil, fmt.Errorf("--%s: no conversion %q", flag, as)
}

// subtype is the type path of one of bd's issue types (bug, task, epic).
func subtype(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || strings.ContainsAny(name, "/ \t") {
		return "", fmt.Errorf("--type %q: want one issue type, such as task or bug", name)
	}
	if name == IssueType {
		return IssueType, nil
	}
	return IssueType + "/" + name, nil
}

// lowerShow builds bd show's one get. By default it asks for every
// relationship of the resource, in both directions, with a short summary of
// the resource at the far end of each. Flags leave a direction out. Where
// the service cannot return relationships with the resource, bd show still
// sends the get and says what it left out (req.NotShown).
func lowerShow(in Input, pr Profile, req *Request) error {
	outbound, inbound := true, true
	for _, f := range flagNames(in) {
		switch f {
		case "include-comments":
			req.Expand = append(req.Expand, "comments")
		case "no-relationships":
			outbound, inbound = false, false
		case "no-outbound":
			outbound = false
		case "no-inbound":
			inbound = false
		case "include-dependents":
			// The default already asks for them. Typed, it is a demand:
			// the plan refuses it where the service cannot answer.
		default:
			return &NotLoweredError{f, "show sends only the get, its comments expansion and its relationships so far"}
		}
	}
	if !outbound && !inbound {
		return nil
	}
	if !pr.Advertises(CapRelationships) {
		req.NotShown = "this service has no way to return a resource's relationships with it in one request"
		return nil
	}
	// An edge is its own resource and never touches its ends' revisions,
	// so an old revision of the resource has no edges of its own to show.
	if _, rev, pinned := strings.Cut(req.ID, "@"); pinned && rev != "current" {
		req.NotShown = "relationships are read at the current revision only, and this names an older one"
		return nil
	}
	clause := func() *EdgeSelect {
		c := &EdgeSelect{Limit: RelationshipLimit}
		if pr.Advertises(CapRelationshipsFar) {
			c.Far = &FarSelect{Include: farSummary}
		}
		return c
	}
	if outbound {
		req.Outbound = clause()
	}
	if inbound {
		req.Inbound = clause()
	}
	return nil
}

// typeCondition is "the resource is an issue of this type", in the
// spelling the service advertises. Core spells the kind is-type and the
// type a TypeRef. Some services advertise and take isType with a bare type
// path instead (gastownhall/bdp#747); bd sends each what it says it takes.
func typeCondition(pr Profile, typ string) (Condition, error) {
	switch {
	case pr.Advertises("list.conditions.is-type"):
		return Condition{"kind": "is-type", "type": map[string]any{"type": typ}, "match": "is-a"}, nil
	case pr.Advertises("list.conditions.isType"):
		return Condition{"kind": "isType", "type": typ, "exact": false}, nil
	}
	return nil, &NeedsError{"listing issues", "list.conditions.is-type"}
}

func body(name string) []string { return []string{"body", name} }

func lowerList(in Input, pr Profile, req *Request) error {
	typ := IssueType
	showClosed := false
	req.Limit = DefaultListLimit
	var where []Condition
	compare := func(field []string, op string, value any) {
		where = append(where, Condition{"kind": "compare", "field": field, "op": op, "value": value})
	}
	for _, f := range flagNames(in) {
		values := in.Flags[f]
		v := last(values)
		switch f {
		case "all":
			showClosed = true
		case "limit":
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				return fmt.Errorf("--limit %q: want a count of 0 or more", v)
			}
			// 0 asks for everything: the service's own page size then applies.
			req.Limit = n
		case "status":
			showClosed = true
			statuses := splitList(values)
			if len(statuses) == 1 {
				compare(body("status"), "eq", statuses[0])
			} else {
				compare(body("status"), "in", statuses)
			}
		case "assignee":
			compare(body("assignee"), "eq", v)
		case "no-assignee":
			where = append(where, Condition{"kind": "missing", "field": body("assignee")})
		case "type":
			t, err := subtype(v)
			if err != nil {
				return err
			}
			typ = t
		case "priority", "priority-min", "priority-max":
			n, err := convert(f, v, "priority", in.Now)
			if err != nil {
				return err
			}
			compare(body("priority"), map[string]string{"priority": "eq", "priority-min": "ge", "priority-max": "le"}[f], n)
		case "external-ref":
			compare(body("externalRef"), "eq", v)
		case "id":
			compare([]string{"id"}, "in", splitList(values))
		case "title", "title-contains", "desc-contains", "notes-contains", "external-contains":
			field := map[string]string{"title": "title", "title-contains": "title", "desc-contains": "description",
				"notes-contains": "notes", "external-contains": "externalRef"}[f]
			where = append(where, Condition{"kind": "matches", "field": body(field), "pattern": v, "using": "substring"})
		case "created-after", "created-before", "updated-after", "updated-before", "closed-after", "closed-before",
			"due-after", "due-before", "defer-after", "defer-before":
			t, err := convert(f, v, "time", in.Now)
			if err != nil {
				return err
			}
			what, when, _ := strings.Cut(f, "-")
			field := map[string][]string{"created": {"createdAt"}, "updated": {"provenance", "committedAt"},
				"closed": body("closedAt"), "due": body("dueAt"), "defer": body("deferUntil")}[what]
			if what == "closed" {
				showClosed = true
			}
			compare(field, map[string]string{"after": "gt", "before": "lt"}[when], t)
		case "deferred":
			where = append(where, Condition{"kind": "has", "field": body("deferUntil")})
		case "has-metadata-key":
			where = append(where, Condition{"kind": "has", "field": []string{"metadata", v}})
		case "metadata-field":
			for _, kv := range values {
				k, val, ok := strings.Cut(kv, "=")
				if !ok || k == "" {
					return fmt.Errorf("--metadata-field %q: want key=value", kv)
				}
				compare([]string{"metadata", k}, "eq", val)
			}
		default:
			return &NotLoweredError{f, "list sends only the conditions bd has mapped so far"}
		}
	}
	// An open issue is one with no closedAt: that is the issue package's
	// own test, and the one signal bd keeps true on every service.
	if !showClosed {
		where = append(where, Condition{"kind": "missing", "field": body("closedAt")})
	}
	tc, err := typeCondition(pr, typ)
	if err != nil {
		return err
	}
	req.Where = append([]Condition{tc}, where...)
	for _, c := range req.Where {
		kind, _ := c["kind"].(string)
		if kind != "is-type" && kind != "isType" && !pr.Advertises("list.conditions."+kind) {
			return &NeedsError{"this bd list", "list.conditions." + kind}
		}
	}
	return nil
}

// splitList flattens repeated and comma-separated values.
func splitList(values []string) []string {
	var out []string
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func lowerCreate(in Input, req *Request) error {
	req.Type = IssueType + "/task"
	// Issue requires status and priority; these are bd's defaults.
	req.Body = map[string]any{"status": "open", "priority": 2}
	if in.Title != "" {
		req.Body["title"] = in.Title
	}
	for _, f := range flagNames(in) {
		v := last(in.Flags[f])
		if p, ok := issueProperties[f]; ok {
			val, err := convert(f, v, p.as, in.Now)
			if err != nil {
				return err
			}
			req.Body[p.name] = val
			continue
		}
		switch f {
		case "append-notes":
			req.Body["notes"] = v
		case "type":
			t, err := subtype(v)
			if err != nil {
				return err
			}
			req.Type = t
		case "id":
			req.RequestedID = v
		case "metadata":
			if err := json.Unmarshal([]byte(v), &req.Metadata); err != nil || req.Metadata == nil {
				return fmt.Errorf("--metadata: want a JSON object")
			}
		default:
			return &NotLoweredError{f, "create sends only the Issue properties bd has mapped so far"}
		}
	}
	if title, _ := req.Body["title"].(string); strings.TrimSpace(title) == "" {
		return fmt.Errorf("bd create needs a title")
	}
	// An issue created in the done status is created closed, whole.
	if req.Body["status"] == DoneStatus {
		req.Body["closedAt"] = in.Now.UTC().Format(time.RFC3339)
	}
	return nil
}

func lowerUpdate(in Input, pr Profile, req *Request) error {
	add := func(path string, value any) {
		req.Patch = append(req.Patch, PatchOp{"op": "add", "path": path, "value": value})
	}
	// A guard on a property's current value rides the write as a
	// precondition, which a service answers 412 when it does not hold.
	// Without that capability it is a JSON Patch test step, whose failure
	// is a 400 (gastownhall/bdp#730).
	guard := func(property string, value any) {
		if pr.Advertises("patch.precondition") {
			req.Precondition = append(req.Precondition, Condition{"kind": "compare", "field": body(property), "op": "eq", "value": value})
			req.Guards = append(req.Guards, fmt.Sprintf("its %s is %v (--if-%s)", property, value, property))
			return
		}
		req.Patch = append(req.Patch, PatchOp{"op": "test", "path": "/body/" + property, "value": value})
	}
	var writes []func()
	for _, f := range flagNames(in) {
		v := last(in.Flags[f])
		switch f {
		case "if-status":
			guard("status", v)
			continue
		case "if-assignee":
			if v == "" {
				req.Precondition = append(req.Precondition, Condition{"kind": "missing", "field": body("assignee")})
				req.Guards = append(req.Guards, "it has no assignee (--if-assignee \"\")")
			} else {
				guard("assignee", v)
			}
			continue
		case "if-revision":
			req.IfRevision = v
			continue
		}
		if p, ok := issueProperties[f]; ok {
			if (f == "due" || f == "defer") && strings.TrimSpace(v) == "" {
				return &NotLoweredError{f, "clearing a time is a remove, which fails when there is nothing to remove"}
			}
			val, err := convert(f, v, p.as, in.Now)
			if err != nil {
				return err
			}
			path := "/body/" + p.name
			writes = append(writes, func() { add(path, val) })
			continue
		}
		switch f {
		case "clear-notes":
			writes = append(writes, func() { add("/body/notes", "") })
		case "type":
			t, err := subtype(v)
			if err != nil {
				return err
			}
			writes = append(writes, func() { add("/type", t) })
		case "set-metadata":
			for _, kv := range in.Flags[f] {
				k, val, ok := strings.Cut(kv, "=")
				if !ok || k == "" {
					return fmt.Errorf("--set-metadata %q: want key=value", kv)
				}
				path := "/metadata/" + pointerEscape(k)
				writes = append(writes, func() { add(path, val) })
			}
		default:
			return &NotLoweredError{f, "update sends only the Issue properties bd has mapped so far"}
		}
	}
	// Tests go first, so a failed guard stops the patch before any write.
	for _, w := range writes {
		w()
	}
	if len(writes) == 0 {
		return fmt.Errorf("bd update needs something to change")
	}

	// Where no issue package is hosted, nothing but bd keeps an issue's
	// close fields in step with its status. bd does it in the one patch:
	// a move to the done status also writes closedAt, and any status
	// change is refused on an issue that is already closed, where it
	// would be a reopen. The guard rides the request as a precondition.
	if status, ok := in.Flags["status"]; ok && pr.Model != ModelIssue {
		if !pr.Advertises("patch.precondition") {
			return &NeedsError{"--status", "patch.precondition"}
		}
		req.Precondition = append(req.Precondition, Condition{"kind": "missing", "field": body("closedAt")})
		req.Guards = append(req.Guards, "it is not closed (bd adds this to every status change here)")
		if last(status) == DoneStatus {
			add("/body/closedAt", in.Now.UTC().Format(time.RFC3339))
		}
	}
	return nil
}

// pointerEscape escapes one JSON Pointer reference token (RFC 6901).
func pointerEscape(token string) string {
	return strings.NewReplacer("~", "~0", "/", "~1").Replace(token)
}

func lowerDelete(in Input, pr Profile, req *Request) error {
	force := false
	for _, f := range flagNames(in) {
		switch f {
		case "force":
			force = true
		case "dry-run":
			req.DryRun = true
		case "if-revision":
			req.IfRevision = last(in.Flags[f])
		default:
			return &NotLoweredError{f, "delete sends only the delete and its guards so far"}
		}
	}
	switch {
	case req.DryRun:
	case force:
		// Reap the edges that would otherwise block the delete, as bd's
		// own --force does. A service that does not advertise cascade
		// tracks no such edges, and refuses the parameter.
		req.Cascade = pr.Advertises("delete.cascade")
	default:
		// Without --force bd previews, and a preview is the service's dry run.
		if !pr.Advertises("delete.dryRun") {
			return &NeedsError{"bd delete without --force (a preview)", "delete.dryRun"}
		}
		req.DryRun = true
	}
	return nil
}
