package bdpbead

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	storeops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// Only the pinned combined profile can opt into native Issue storage.
func (r *Registry) WithNativeIssues() *Registry {
	next := *r
	next.issueBase = TypeRef{Authority: r.prefixes["issue"], Type: "Issue"}
	return &next
}
func (r *Registry) native(t TypeRef) bool {
	return r.issueBase.Authority != "" && r.Is(t, r.issueBase)
}

// Native enums are a closed storage vocabulary. A spelling match alone
// cannot authorize a type from a different package or an abstract Issue.
var issueTypes = map[types.IssueType]string{
	types.TypeTask: "Task", types.TypeBug: "Bug", types.TypeFeature: "Feature",
	types.TypeChore: "Chore", types.TypeEpic: "Epic", types.TypeDecision: "Decision",
	types.TypeSpike: "Spike", types.TypeStory: "Story", types.TypeMilestone: "Milestone",
	types.TypeMessage: "Message", types.TypeMolecule: "Molecule", types.TypeGate: "Gate", types.TypeEvent: "Event",
}

// NativeIssueName translates a CLI enum for an already verified Issue package.
func NativeIssueName(enum types.IssueType) (string, bool) {
	name, ok := issueTypes[enum]
	return name, ok
}

func (r *Registry) nativeType(row *types.Issue) (TypeRef, error) {
	name, ok := issueTypes[row.IssueType]
	t := TypeRef{Authority: r.issueBase.Authority, Type: name}
	if !ok || !r.native(t) {
		return TypeRef{}, ErrInvalidValue
	}
	return t, nil
}

func (r *Registry) issueEnum(t TypeRef) (types.IssueType, error) {
	if t.Authority == r.issueBase.Authority && r.native(t) {
		for enum, name := range issueTypes {
			if t.Type == name {
				return enum, nil
			}
		}
	}
	return "", ErrInvalidValue
}

type IssueRef struct {
	ID string `json:"id"`
}
type Link struct {
	Class     dependencyClass `json:"kind"`
	Target    IssueRef        `json:"target"`
	Metadata  json.RawMessage `json:"metadata,omitempty"`
	ThreadID  string          `json:"threadId,omitempty"`
	CreatedBy string          `json:"createdBy,omitempty"`
	CreatedAt string          `json:"createdAt,omitempty"`
}
type Edge struct {
	Source     IssueRef `json:"source"`
	Dependency Link     `json:"dependency"`
}

func outgoing(ctx context.Context, tx storage.Transaction, id string) ([]Link, error) {
	ds, err := tx.GetDependencyRecords(ctx, id)
	if err != nil {
		return nil, err
	}
	return nativeLinks(ds)
}

func nativeLinks(ds []*types.Dependency) ([]Link, error) {
	seen := make(map[string]bool, len(ds))
	links := make([]Link, 0, len(ds))
	for _, d := range ds {
		if d == nil || d.DependsOnID == "" || seen[d.DependsOnID] {
			return nil, ErrInvalidValue
		}
		seen[d.DependsOnID] = true
		class := dependency(string(d.Type))
		if class.name == "" {
			return nil, ErrInvalidValue
		}
		l := Link{Class: class, Target: IssueRef{d.DependsOnID}, ThreadID: d.ThreadID, CreatedBy: d.CreatedBy}
		if d.Metadata != "" && d.Metadata != "null" && d.Metadata != "{}" {
			l.Metadata = json.RawMessage(d.Metadata)
		}
		if !d.CreatedAt.IsZero() {
			l.CreatedAt = d.CreatedAt.UTC().Format("2006-01-02T15:04:05.999999999Z")
		}
		links = append(links, l)
	}
	sort.Slice(links, func(i, j int) bool { return links[i].Target.ID < links[j].Target.ID })
	return links, nil
}

// Keep the wire spelling separate from the native update allowlist. Optional
// zero estimates and false pin states are values, not an absence of input.
func issueStrings(row *types.Issue) map[string]*string {
	slots := map[string]*string{
		"description": &row.Description, "design": &row.Design, "acceptanceCriteria": &row.AcceptanceCriteria,
		"notes": &row.Notes, "owner": &row.Owner, "assignee": &row.Assignee, "specId": &row.SpecID,
		"sourceSystem": &row.SourceSystem, "closeReason": &row.CloseReason,
	}
	switch row.IssueType {
	case types.TypeMessage:
		slots["sender"] = &row.Sender
	case types.TypeGate:
		slots["awaitType"], slots["awaitId"] = &row.AwaitType, &row.AwaitID
	case types.TypeEvent:
		slots["eventKind"], slots["actor"], slots["target"], slots["payload"] = &row.EventKind, &row.Actor, &row.Target, &row.Payload
	}
	return slots
}

func issueTimes(row *types.Issue) map[string]**time.Time {
	return map[string]**time.Time{"startedAt": &row.StartedAt, "closedAt": &row.ClosedAt, "dueAt": &row.DueAt, "deferUntil": &row.DeferUntil}
}

// The 1.5 DATETIME columns are second precision. Keep their UTC seconds
// authoritative and store the exact fractional instants alongside Gate data.
// A stale remainder must never be applied to a different native timestamp.
func splitIssueTimes(md Object) (map[string]time.Time, error) {
	raw, ok := md[privateKey]
	if !ok {
		return nil, nil
	}
	var ext Object
	if json.Unmarshal(raw, &ext) != nil || len(ext) == 0 {
		return nil, ErrInvalidValue
	}
	data, ok := ext["issueTimesV1"]
	if !ok {
		return nil, nil
	}
	var times map[string]time.Time
	if json.Unmarshal(data, &times) != nil || len(times) == 0 {
		return nil, ErrInvalidValue
	}
	delete(ext, "issueTimesV1")
	delete(md, privateKey)
	if len(ext) > 0 {
		rest, err := json.Marshal(ext)
		if err != nil {
			return nil, err
		}
		md[privateKey] = rest
	}
	return times, nil
}

func addIssueTimes(md Object, times map[string]time.Time) (Object, error) {
	if len(times) == 0 {
		return md, nil
	}
	ext := Object{}
	if raw, ok := md[privateKey]; ok && (json.Unmarshal(raw, &ext) != nil || ext == nil) {
		return nil, ErrInvalidValue
	}
	data, err := json.Marshal(times)
	if err != nil {
		return nil, err
	}
	ext["issueTimesV1"] = data
	result := make(Object, len(md)+1)
	maps.Copy(result, md)
	result[privateKey], err = json.Marshal(ext)
	return result, err
}

// Workflow mutations bypass editIssue. Keep their time and private
// metadata updates in the same transaction, including clearing a slot.
func workflowTime(row *types.Issue, changes map[string]any, key string, value *time.Time) error {
	md := Object{}
	if len(row.Metadata) > 0 && json.Unmarshal(row.Metadata, &md) != nil {
		return ErrInvalidValue
	}
	times, err := splitIssueTimes(md)
	if err != nil {
		return err
	}
	_, wasFractional := times[key]
	delete(times, key)
	if value != nil && value.Nanosecond() != 0 {
		if times == nil {
			times = map[string]time.Time{}
		}
		times[key] = value.UTC()
	} else if !wasFractional {
		return nil
	}
	md, err = addIssueTimes(md, times)
	if err != nil {
		return err
	}
	data, err := json.Marshal(md)
	if err != nil {
		return err
	}
	changes["metadata"] = json.RawMessage(data)
	return nil
}

func restoreIssueTimes(md Object, fields map[string]any) error {
	times, err := splitIssueTimes(md)
	if err != nil {
		return err
	}
	for name, instant := range times {
		native, ok := fields[name].(time.Time)
		if !ok || instant.Nanosecond() == 0 || !native.Equal(instant.Truncate(time.Second)) {
			return ErrInvalidValue
		}
		fields[name] = instant.UTC()
	}
	return nil
}

func (r *Registry) projectIssue(ctx context.Context, tx Tx, row *types.Issue) (Bead, error) {
	tr, ok := tx.(storage.Transaction)
	if !ok {
		return Bead{}, ErrInvalidValue
	}
	links, err := outgoing(ctx, tr, row.ID)
	if err != nil {
		return Bead{}, err
	}
	return r.issueBody(row, links)
}
func (r *Registry) issueBody(row *types.Issue, links []Link) (Bead, error) {
	t, err := r.nativeType(row)
	if err != nil {
		return Bead{}, err
	}
	body := Object{}
	fields := map[string]any{"title": row.Title, "priority": row.Priority, "status": row.Status}
	fields["pinned"] = row.Pinned
	switch row.IssueType {
	case types.TypeGate:
		if row.Waiters != nil {
			fields["waiters"] = row.Waiters
		}
	case types.TypeMolecule:
		if row.MolType != "" {
			fields["molType"] = row.MolType
		}
		if row.WorkType != "" {
			fields["workType"] = row.WorkType
		}
		fields["isTemplate"] = row.IsTemplate
	}
	for name, slot := range issueStrings(row) {
		if *slot != "" {
			fields[name] = *slot
		}
	}
	for name, slot := range issueTimes(row) {
		if *slot != nil {
			fields[name] = (*slot).UTC()
		}
	}
	if row.EstimatedMinutes != nil {
		fields["estimatedMinutes"] = *row.EstimatedMinutes
	}
	if row.ExternalRef != nil {
		fields["externalRef"] = *row.ExternalRef
	}
	var md Object
	if len(row.Metadata) > 0 {
		if !UniqueJSON(row.Metadata) || json.Unmarshal(row.Metadata, &md) != nil {
			return Bead{}, ErrInvalidValue
		}
	}
	if err := restoreIssueTimes(md, fields); err != nil {
		return Bead{}, err
	}
	if err := readGateExtension(row, md, fields); err != nil {
		return Bead{}, err
	}
	deps := make([]Link, 0, len(links))
	for _, l := range links {
		if l.Class.name == "ParentChild" {
			if fields["parent"] != nil {
				return Bead{}, ErrInvalidValue
			}
			fields["parent"] = l.Target
		} else {
			deps = append(deps, l)
		}
	}
	fields["dependencies"] = deps
	for k, v := range fields {
		body[k], err = json.Marshal(v)
		if err != nil {
			return Bead{}, err
		}
	}
	if err = r.types[t].validate(body); err != nil {
		return Bead{}, err
	}
	return Bead{ID: row.ID, TypeRef: t, Body: body, Metadata: md}, nil
}

// Keep computed fields out of the stored state used for write guards.
// Use separately identified Annotation rows. Never manufacture Label
// or Comment IDs from native names or numeric keys.
func (r *Registry) visibleIssue(ctx context.Context, tx storage.Transaction, row *types.Issue) (Bead, error) {
	b, err := r.projectIssue(ctx, tx, row)
	if err != nil {
		return Bead{}, err
	}
	labels, err := tx.GetLabels(ctx, row.ID)
	if err != nil {
		return Bead{}, err
	}
	comments, err := tx.GetIssueCommentsPage(ctx, row.ID, storage.CommentPageCursor{}, 1)
	if err != nil {
		return Bead{}, err
	}
	if len(labels) != 0 || len(comments) != 0 {
		return Bead{}, ErrUnmappedAnnotation
	}
	return issueComputed(b, row)
}
func issueComputed(b Bead, row *types.Issue) (Bead, error) {
	if row.LeaseExpiresAt != nil {
		for key, v := range map[string]any{"leaseExpiresAt": row.LeaseExpiresAt, "heartbeatAt": row.HeartbeatAt, "leaseGrantedNode": row.LeaseGrantedNode} {
			if (key == "heartbeatAt" && row.HeartbeatAt == nil) || (key == "leaseGrantedNode" && row.LeaseGrantedNode == "") {
				continue
			}
			raw, err := json.Marshal(v)
			if err != nil {
				return Bead{}, err
			}
			b.Body[key] = raw
		}
	}
	for k, v := range map[string]any{"createdBy": row.CreatedBy, "updatedAt": row.UpdatedAt.UTC(), "labels": []IssueRef{}, "comments": []IssueRef{}} {
		raw, err := json.Marshal(v)
		if err != nil {
			return Bead{}, err
		}
		b.Body[k] = raw
	}
	return b, nil
}

func (r *Registry) issueInput(b Bead) (*types.Issue, string, error) {
	enum, err := r.issueEnum(b.TypeRef)
	if err != nil {
		return nil, "", err
	}
	row := &types.Issue{ID: b.ID, IssueType: enum, Status: types.StatusOpen, Priority: 2}
	var parent string
	if b.Metadata[privateKey] != nil || !publicPath(b.ID) || !row.IssueType.IsBuiltIn() {
		return nil, "", ErrInvalidValue
	}
	var timeout string
	slots := map[string]any{"title": &row.Title, "status": &row.Status, "priority": &row.Priority, "pinned": &row.Pinned, "estimatedMinutes": &row.EstimatedMinutes, "externalRef": &row.ExternalRef}
	switch enum {
	case types.TypeGate:
		slots["waiters"] = &row.Waiters
		slots["timeout"] = &timeout
		slots["sourceFormula"], slots["sourceLocation"] = &row.SourceFormula, &row.SourceLocation
	case types.TypeMolecule:
		slots["molType"], slots["workType"], slots["isTemplate"] = &row.MolType, &row.WorkType, &row.IsTemplate
	}
	for name, slot := range issueStrings(row) {
		slots[name] = slot
	}
	for name, slot := range issueTimes(row) {
		slots[name] = slot
	}
	for k, data := range b.Body {
		if k == "parent" {
			var ref Object
			if json.Unmarshal(data, &ref) != nil || len(ref) != 1 || json.Unmarshal(ref["id"], &parent) != nil || !publicPath(parent) || parent == b.ID {
				return nil, "", ErrInvalidValue
			}
			continue
		}
		if slots[k] == nil || string(data) == "null" || json.Unmarshal(data, slots[k]) != nil {
			return nil, "", ErrInvalidValue
		}
	}
	md := b.Metadata
	if enum == types.TypeGate {
		if b.Body["timeout"] != nil {
			row.Timeout, err = gateTimeout(timeout)
			if err != nil {
				return nil, "", err
			}
		}
		if storeops.ValidateGateFields(row) != nil {
			return nil, "", ErrInvalidValue
		}
		extra, err := gateExtension(row, b.Body)
		if err != nil {
			return nil, "", err
		}
		if extra != nil {
			md = make(Object, len(b.Metadata)+1)
			maps.Copy(md, b.Metadata)
			md[privateKey] = extra
		}
	}
	precise := map[string]time.Time{}
	for key, slot := range issueTimes(row) {
		if *slot == nil {
			continue
		}
		utc := (*slot).UTC()
		*slot = &utc
		if utc.Nanosecond() != 0 {
			precise[key] = utc
		}
	}
	md, err = addIssueTimes(md, precise)
	if err != nil {
		return nil, "", err
	}
	if len(md) > 0 {
		raw, err := json.Marshal(md)
		if err != nil || !UniqueJSON(raw) {
			return nil, "", ErrInvalidValue
		}
		row.Metadata = raw
	}
	if row.Validate() != nil || types.CheckFieldLen("title", row.Title) != nil || types.CheckFieldLen("owner", row.Owner) != nil || types.CheckFieldLen("assignee", row.Assignee) != nil {
		return nil, "", ErrInvalidValue
	}
	return row, parent, nil
}

func (r *Registry) insertIssue(ctx context.Context, tx storage.Transaction, actor string, b Bead) (Bead, error) {
	row, parent, err := r.issueInput(b)
	if err != nil {
		return Bead{}, err
	}
	prefix, err := tx.GetConfig(ctx, "issue_prefix")
	if err != nil {
		return Bead{}, err
	}
	if prefix == "" || !strings.HasPrefix(b.ID, prefix+"-") || strings.Contains(b.ID, "/") {
		return Bead{}, ErrInvalidValue
	}
	prior, err := r.lookup(ctx, tx, b.ID)
	if err != nil {
		return Bead{}, err
	}
	if prior != nil {
		return Bead{}, ErrNameTaken
	}
	for _, slot := range issueTimes(row) {
		if *slot != nil {
			seconds := (*slot).Truncate(time.Second)
			*slot = &seconds
		}
	}
	row.CreatedBy = actor
	if err = tx.CreateIssue(storage.WithGenericWrite(ctx, b.ID), row, actor); err != nil {
		return Bead{}, err
	}
	if parent != "" {
		if err = r.changeLink(ctx, tx, actor, Change{Source: b.ID, Target: parent, Kind: "parent-child"}); err != nil {
			return Bead{}, err
		}
	}
	return r.issueReceipt(ctx, tx, b.ID)
}

type Change struct {
	Source, Target, Kind string
	Thread               *string
	Metadata             json.RawMessage
	Remove               bool
}
type DependencyFailure map[string]any

func (f DependencyFailure) Error() string { return "dependency conflict" }

// Reachability is checked inside the transaction, including ordinary parent
// edits. Only scheduling arcs participate, irrespective of display direction.
func reaches(ctx context.Context, tx storage.Transaction, from, to string, parents bool) (bool, error) {
	seen := map[string]bool{}
	q := []string{from}
	for len(q) > 0 {
		id := q[0]
		q = q[1:]
		if id == to {
			return true, nil
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		links, err := outgoing(ctx, tx, id)
		if err != nil {
			return false, err
		}
		for _, l := range links {
			if l.Class.scheduling() && (!parents || l.Class.name == "ParentChild") {
				q = append(q, l.Target.ID)
			}
		}
	}
	return false, nil
}

func (r *Registry) changeLink(ctx context.Context, tx storage.Transaction, actor string, c Change) error {
	if c.Source == c.Target {
		return DependencyFailure{"kind": "self-link"}
	}
	if c.Remove && c.Kind != "" {
		return ErrInvalidValue
	}
	if !c.Remove && c.Kind == "" {
		c.Kind = "blocks"
	}
	class := dependency(c.Kind)
	if !c.Remove && class.name == "" {
		return ErrInvalidValue
	}
	if class.name == "WaitsFor" {
		if _, err := parseWaitGate(c.Metadata); err != nil {
			return err
		}
	}
	for _, id := range []string{c.Source, c.Target} {
		row, err := r.lookup(ctx, tx, id)
		if err != nil {
			return err
		}
		if row == nil {
			return ErrMissing
		}
		if _, err = r.nativeType(row); err != nil {
			return ErrInvalidValue
		}
	}
	links, err := outgoing(ctx, tx, c.Source)
	if err != nil {
		return err
	}
	var old Link
	parent := false
	for _, l := range links {
		if l.Target.ID == c.Target {
			old = l
		}
		if l.Class.name == "ParentChild" && l.Target.ID != c.Target {
			parent = true
		}
	}
	if c.Remove {
		if old.Class.tag == "" {
			return ErrMissing
		}
		class = old.Class
	} else {
		if old.Class.tag != "" && old.Class != class {
			return DependencyFailure{"kind": "already-exists", "existingType": old.Class.tag, "requestedType": c.Kind}
		}
		if class.name == "ParentChild" {
			if c.Thread != nil || c.Metadata != nil {
				return ErrInvalidValue
			}
			if parent {
				return DependencyFailure{"kind": "existing-parent"}
			}
		}
		if class.name == "WaitsFor" && c.Metadata != nil {
			var m map[string]any
			if json.Unmarshal(c.Metadata, &m) != nil {
				return ErrInvalidValue
			}
			if gate, ok := m["gate"]; ok && gate != "all-children" && gate != "any-children" {
				return ErrInvalidValue
			}
			if flag, ok := m["also_blocks"]; ok {
				if _, ok := flag.(bool); !ok {
					return ErrInvalidValue
				}
			}
		}
		if class.scheduling() {
			cycle, err := reaches(ctx, tx, c.Target, c.Source, false)
			if err != nil {
				return err
			}
			if cycle {
				ancestor, err := reaches(ctx, tx, c.Source, c.Target, true)
				if err != nil {
					return err
				}
				return DependencyFailure{"kind": "would-cycle", "source": IssueRef{c.Source}, "blocker": IssueRef{c.Target}, "blockerIsAncestor": ancestor}
			}
		}
	}
	if class.name == "RelatesTo" {
		back, err := outgoing(ctx, tx, c.Target)
		if err != nil {
			return err
		}
		var reverse Link
		for _, l := range back {
			if l.Target.ID == c.Source {
				reverse = l
			}
		}
		if reverse.Class.tag != "" && reverse.Class != class {
			return DependencyFailure{"kind": "already-exists", "existingType": reverse.Class.tag, "requestedType": c.Kind}
		}
		if err = putLink(ctx, tx, actor, c, c.Target, c.Source, reverse); err != nil {
			return err
		}
	}
	return putLink(ctx, tx, actor, c, c.Source, c.Target, old)
}

func putLink(ctx context.Context, tx storage.Transaction, actor string, c Change, from, to string, old Link) error {
	if c.Remove {
		return tx.RemoveDependency(ctx, from, to, actor)
	}
	d := types.Dependency{IssueID: from, DependsOnID: to, Type: types.DependencyType(c.Kind), ThreadID: old.ThreadID, Metadata: string(old.Metadata)}
	if c.Thread != nil {
		d.ThreadID = *c.Thread
	}
	if c.Metadata != nil {
		d.Metadata = string(c.Metadata)
	}
	if old.Class.tag != "" && d.ThreadID == old.ThreadID && d.Metadata == string(old.Metadata) {
		return nil
	}
	return tx.AddDependency(ctx, &d, actor)
}

// Validate the projected response before commit. A malformed owner must not
// turn a failed Call into a successful mutation.
func (w *Workspace) ChangeDependency(ctx context.Context, actor string, c Change, check func(Bead) error) error {
	owner := graphOwner{public: c.Source, key: c.Source}
	// A removal discovers the actual kind inside the transaction. A
	// relates-to mutation can affect both owners.
	if c.Remove || dependency(c.Kind).name == "RelatesTo" {
		owner.other = c.Target
	}
	return w.runOwned(ctx, "change Issue dependency", &owner, func(tx storage.Transaction) error {
		if err := w.registry.changeLink(ctx, tx, actor, c); err != nil {
			return err
		}
		owner, err := w.registry.issueReceipt(ctx, tx, c.Source)
		if err != nil {
			return err
		}
		return check(owner)
	})
}

// DependencyView uses a single read transaction for the graph and its
// projected owners. The traversal order is stable across store row orders.
type DependencyView struct {
	Edges  []Edge
	Issues map[string]Bead
	order  []string
	links  map[string][]Link
}

func (w *Workspace) Dependencies(ctx context.Context, source, kind string) (DependencyView, error) {
	filter := dependency(kind)
	if kind != "" && filter.name == "" {
		return DependencyView{}, ErrInvalidValue
	}
	g := DependencyView{Edges: []Edge{}, Issues: map[string]Bead{}, links: map[string][]Link{}}
	var err error
	if w.index != nil {
		err = w.withView(ctx, func(v *readView) error { return v.issueGraph(&g) })
	} else {
		err = w.run(ctx, "read Issue dependencies", func(tx storage.Transaction) error {
			rows, err := identityRows(ctx, tx)
			if err != nil {
				return err
			}
			for _, row := range rows {
				if row.IssueType == Marker {
					continue
				}
				if _, err = w.registry.nativeType(row); err != nil {
					return err
				}
				g.order = append(g.order, row.ID)
			}
			sort.Strings(g.order)
			for _, id := range g.order {
				row, err := tx.GetIssue(ctx, id)
				if err != nil {
					return err
				}
				if row == nil || row.ID != id {
					return ErrMissing
				}
				b, err := w.registry.visibleIssue(ctx, tx, row)
				if err != nil {
					return err
				}
				g.Issues[id] = b
				links, err := outgoing(ctx, tx, id)
				if err != nil {
					return err
				}
				g.links[id] = links
			}
			return w.registry.projectAnnotations(rows, g.Issues)
		})
	}
	if err != nil {
		return DependencyView{}, err
	}
	if source != "" && g.Issues[source].ID == "" {
		return DependencyView{}, ErrMissing
	}
	for _, id := range g.order {
		if source != "" && source != id {
			continue
		}
		for _, l := range g.links[id] {
			if g.Issues[l.Target.ID].ID == "" {
				return DependencyView{}, ErrMissing
			}
			if kind == "" || l.Class == filter {
				g.Edges = append(g.Edges, Edge{IssueRef{id}, l})
			}
		}
	}

	return g, nil
}

type waitGate struct {
	Gate       string `json:"gate"`
	AlsoBlocks bool   `json:"also_blocks"`
}

func parseWaitGate(raw json.RawMessage) (waitGate, error) {
	gate := waitGate{Gate: "all-children"}
	if len(raw) > 0 && json.Unmarshal(raw, &gate) != nil {
		return gate, ErrInvalidValue
	}
	if gate.Gate != "all-children" && gate.Gate != "any-children" {
		return gate, ErrInvalidValue
	}
	return gate, nil
}

// WorkQueue separates direct blocking evidence from inherited blocking.
type WorkQueue struct {
	Ready, Blocked []Bead
	Direct         []Edge
}

// SummaryRows orders all visible Issues by priority, then public ID.
// Apply assignee filtering only after projection so other owners' work
// still participates in blocking and readiness.
func (g DependencyView) SummaryRows() ([]Bead, error) {
	rows := make([]Bead, 0, len(g.order))
	priorities := make(map[string]int, len(g.order))
	for _, id := range g.order {
		b := g.Issues[id]
		var priority int
		if err := json.Unmarshal(b.Body["priority"], &priority); err != nil {
			return nil, err
		}
		priorities[id] = priority
		rows = append(rows, b)
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i].ID, rows[j].ID
		if priorities[a] != priorities[b] {
			return priorities[a] < priorities[b]
		}
		return a < b
	})
	return rows, nil
}

// Work evaluates the complete dependency snapshot before any caller filters
// or limits it. Only parent edges transmit blocking to descendants.
func (g DependencyView) Work(now time.Time) (WorkQueue, error) {
	var out WorkQueue
	type state struct {
		Status   string     `json:"status"`
		Closed   *time.Time `json:"closedAt"`
		Deferred *time.Time `json:"deferUntil"`
	}
	states := make(map[string]state, len(g.Issues))
	parent := map[string]string{}
	children := map[string][]string{}
	closedChildren := map[string]int{}
	for _, id := range g.order {
		b := g.Issues[id]
		var v state
		if b.ID == "" || json.Unmarshal(b.Body["status"], &v.Status) != nil {
			return out, ErrInvalidValue
		}
		if raw := b.Body["closedAt"]; raw != nil && json.Unmarshal(raw, &v.Closed) != nil {
			return out, ErrInvalidValue
		}
		if raw := b.Body["deferUntil"]; raw != nil && json.Unmarshal(raw, &v.Deferred) != nil {
			return out, ErrInvalidValue
		}
		states[id] = v
		for _, l := range g.links[id] {
			target := l.Target.ID
			if g.Issues[target].ID == "" {
				return out, ErrMissing
			}
			if l.Class.name != "ParentChild" {
				continue
			}
			if parent[id] != "" {
				return out, ErrInvalidValue
			}
			parent[id] = target
			children[target] = append(children[target], id)
			if v.Closed != nil {
				closedChildren[target]++
			}
		}
	}
	blocked := map[string]bool{}
	queue := []string{}
	mark := func(id string) {
		if !blocked[id] && states[id].Closed == nil {
			blocked[id] = true
			queue = append(queue, id)
		}
	}
	for _, id := range g.order {
		for _, l := range g.links[id] {
			target := l.Target.ID
			open := states[target].Closed == nil
			var blocks bool
			switch l.Class.name {
			case "Blocks", "ConditionalBlocks":
				blocks = open
			case "WaitsFor":
				gate, err := parseWaitGate(l.Metadata)
				if err != nil {
					return WorkQueue{}, err
				}
				n := len(children[target])
				if gate.Gate == "any-children" {
					blocks = n > 0 && closedChildren[target] == 0
				} else {
					blocks = closedChildren[target] < n
				}
				blocks = blocks || (gate.AlsoBlocks && open)
			}
			if blocks {
				out.Direct = append(out.Direct, Edge{IssueRef{id}, l})
				mark(id)
			}
		}
	}
	for i := 0; i < len(queue); i++ {
		for _, child := range children[queue[i]] {
			mark(child)
		}
	}
	deferred := func(id string) bool {
		d := states[id].Deferred
		return states[id].Status == "deferred" || d != nil && d.After(now)
	}
	for _, id := range g.order {
		v := states[id]
		if blocked[id] {
			out.Blocked = append(out.Blocked, g.Issues[id])
		} else if v.Status == "open" && v.Closed == nil && !deferred(id) && !deferred(parent[id]) {
			out.Ready = append(out.Ready, g.Issues[id])
		}
	}
	return out, nil
}

func (g DependencyView) Tree(root string, depth int) ([]Bead, error) {
	seen := map[string]bool{root: true}
	var result []Bead
	q := []string{root}
	for len(q) > 0 && depth >= 0 {
		level := q
		q = nil
		for _, id := range level {
			if g.Issues[id].ID == "" {
				return nil, ErrMissing
			}
			result = append(result, g.Issues[id])
			for _, l := range g.links[id] {
				if !seen[l.Target.ID] {
					q = append(q, l.Target.ID)
					seen[l.Target.ID] = true
				}
			}
		}
		depth--
	}
	return result, nil
}

// Return the scheduling cycles witnessed by back edges, ignoring soft links.
func (g DependencyView) Cycles() [][]Bead {
	var cycles [][]Bead
	seen := map[string]bool{}
	active := map[string]int{}
	var stack []Bead
	var walk func(string)
	walk = func(id string) {
		if i, ok := active[id]; ok {
			cycles = append(cycles, append([]Bead{}, stack[i:]...))
			return
		}
		if seen[id] {
			return
		}
		seen[id] = true
		active[id] = len(stack)
		stack = append(stack, g.Issues[id])
		for _, l := range g.links[id] {
			if l.Class.scheduling() {
				walk(l.Target.ID)
			}
		}
		stack = stack[:len(stack)-1]
		delete(active, id)
	}
	for _, id := range g.order {
		walk(id)
	}
	return cycles
}

func (w *Workspace) NativeIssue(t TypeRef) bool { return w.registry.native(t) }

func (r *Registry) editIssue(ctx context.Context, tx storage.Transaction, actor string, before, after Bead) error {
	if before.TypeRef != after.TypeRef || !equal(Bead{Body: Object{"dependencies": before.Body["dependencies"]}}, Bead{Body: Object{"dependencies": after.Body["dependencies"]}}) {
		return ErrInvalidValue
	}
	parse := func(b Bead) (*types.Issue, string, error) {
		b.Body = maps.Clone(b.Body)
		delete(b.Body, "dependencies")

		return r.issueInput(b)
	}
	old, prior, err := parse(before)
	if err != nil {
		return err
	}
	// Apply workflow defaults only on transitions, before validating the
	// complete record. An explicit null is not an omitted timestamp.
	if old.Status != types.StatusClosed && string(after.Body["status"]) == `"closed"` && after.Body["closedAt"] == nil {
		after.Body = maps.Clone(after.Body)
		// The native closed_at column stores whole seconds.
		after.Body["closedAt"], err = json.Marshal(time.Now().UTC().Truncate(time.Second))
		if err != nil {
			return err
		}
	}
	if old.Status == types.StatusClosed && string(after.Body["status"]) == `"open"` {
		after.Body = maps.Clone(after.Body)
		for _, k := range []string{"closedAt", "closeReason", "assignee"} {
			if v := after.Body[k]; v != nil && string(v) != string(before.Body[k]) {
				return ErrInvalidValue
			}
			delete(after.Body, k)
		}
	}
	row, parent, err := parse(after)
	if err != nil {
		return err
	}
	if (row.Status == "deferred" && old.Status != row.Status) || (row.DeferUntil != nil && !sameOptional(old.DeferUntil, row.DeferUntil)) {
		live, e := tx.GetIssue(ctx, before.ID)
		if e != nil {
			return e
		}
		if live == nil {
			return ErrMissing
		}
		if live.LeaseExpiresAt != nil {
			if live.Assignee != actor || (row.Assignee != "" && row.Assignee != actor) || row.Status == types.StatusClosed {
				return ErrPrecondition
			}
			after.Body = maps.Clone(after.Body)
			row.Assignee = ""
			delete(after.Body, "assignee")
			if row.Status == types.StatusInProgress {
				row.Status = types.StatusOpen
				after.Body["status"] = json.RawMessage(`"open"`)
			}
		}
	}
	if prior != parent {
		if prior != "" {
			if err = tx.RemoveDependency(ctx, before.ID, prior, actor); err != nil {
				return err
			}
		}
		if parent != "" {
			if err = r.changeLink(ctx, tx, actor, Change{Source: before.ID, Target: parent, Kind: "parent-child"}); err != nil {
				return err
			}
		}
	}
	updates := map[string]any{}
	if row.Title != old.Title {
		updates["title"] = row.Title
	}
	if row.SourceSystem != old.SourceSystem {
		updates["source_system"] = row.SourceSystem
	}
	if row.AwaitType != old.AwaitType {
		updates["await_type"] = row.AwaitType
	}
	if row.Timeout != old.Timeout {
		updates["timeout_ns"] = row.Timeout.Nanoseconds()
	}
	if row.AwaitID != old.AwaitID {
		updates["await_id"] = row.AwaitID
	}
	if !slices.Equal(row.Waiters, old.Waiters) || (row.Waiters == nil) != (old.Waiters == nil) {
		updates["waiters"] = row.Waiters
	}
	if row.Sender != old.Sender {
		updates["sender"] = row.Sender
	}
	if row.Status != old.Status {
		updates["status"] = string(row.Status)
	}
	for field, pair := range map[string][2]any{
		"description": {old.Description, row.Description}, "design": {old.Design, row.Design},
		"acceptance_criteria": {old.AcceptanceCriteria, row.AcceptanceCriteria},
		"notes":               {old.Notes, row.Notes}, "owner": {old.Owner, row.Owner}, "assignee": {old.Assignee, row.Assignee},
		"spec_id": {old.SpecID, row.SpecID}, "priority": {old.Priority, row.Priority},
		"pinned": {old.Pinned, row.Pinned}, "close_reason": {old.CloseReason, row.CloseReason},
	} {
		if pair[0] != pair[1] {
			updates[field] = pair[1]
		}
	}
	// Gate fields and fractional times are private, so a public metadata
	// comparison alone cannot detect changes to these values.
	if !equal(Bead{Metadata: before.Metadata}, Bead{Metadata: after.Metadata}) ||
		string(old.Metadata) != string(row.Metadata) {
		updates["metadata"] = row.Metadata
		if len(row.Metadata) == 0 {
			updates["metadata"] = "{}"
		}
	}
	if !sameOptional(old.ExternalRef, row.ExternalRef) {
		updates["external_ref"] = nativeOptional(row.ExternalRef)
	}
	if !sameOptional(old.EstimatedMinutes, row.EstimatedMinutes) {
		updates["estimated_minutes"] = nativeOptional(row.EstimatedMinutes)
	}
	after.Body = maps.Clone(after.Body)
	oldTimes, newTimes := issueTimes(old), issueTimes(row)
	for key, column := range map[string]string{"startedAt": "started_at", "closedAt": "closed_at", "dueAt": "due_at", "deferUntil": "defer_until"} {
		v := *newTimes[key]
		if v != nil {
			after.Body[key], err = json.Marshal(v)
			if err != nil {
				return ErrInvalidValue
			}
		}
		if !sameOptional(*oldTimes[key], v) {
			updates[column] = nil
			if v != nil {
				updates[column] = v.Truncate(time.Second)
			}
		}
	}
	if len(updates) > 0 {
		if err = tx.UpdateIssue(storage.WithGenericWrite(ctx, row.ID), row.ID, updates, actor); err != nil {
			if errors.Is(err, storage.ErrAlreadyClaimed) || errors.Is(err, storage.ErrCloseBlocked) || errors.Is(err, storage.ErrCloseOpenChildren) {
				return ErrPrecondition
			}
			return err
		}
	}
	got, err := r.Read(ctx, tx, before.ID)
	if err != nil {
		return err
	}
	// Native status transitions may stamp started_at in the same transaction.
	if old.Status != row.Status && row.Status == types.StatusInProgress && old.StartedAt == nil && row.StartedAt == nil && got.Body["startedAt"] != nil {
		after.Body["startedAt"] = got.Body["startedAt"]
	}
	if !storedIssueEqual(got, after) {
		return ErrInvalidValue
	}
	return nil
}

// addProjected reconstructs only the stored edges of a native Issue. In
// particular, a projected inverse must never become an additional edge.
func (g *DependencyView) addProjected(b Bead) error {
	var links []Link
	if err := json.Unmarshal(b.Body["dependencies"], &links); err != nil {
		return err
	}
	if raw := b.Body["parent"]; raw != nil {
		l := Link{Class: dependency("parent-child")}
		if err := json.Unmarshal(raw, &l.Target); err != nil {
			return err
		}
		links = append(links, l)
	}
	g.Issues[b.ID] = b
	g.links[b.ID] = links
	g.order = append(g.order, b.ID)
	return nil
}

// projectWork uses the same clock and graph for direct blockers, inherited
// blocking, and readiness. All sets are ordered by public ID.
func (g DependencyView) projectWork(now time.Time) error {
	if len(g.order) == 0 {
		return nil
	}
	_, err := g.ProjectWork(now)
	return err
}

// ProjectWork populates the complete graph before row filtering. Queue entries
// share the snapshot's body maps so membership and fields use the same clock.
func (g DependencyView) ProjectWork(now time.Time) (WorkQueue, error) {
	work, err := g.Work(now)
	if err != nil {
		return WorkQueue{}, err
	}
	if err := g.applyWork(work); err != nil {
		return WorkQueue{}, err
	}
	return work, nil
}

func (g DependencyView) applyWork(work WorkQueue) error {
	ready, blocked := map[string]bool{}, map[string]bool{}
	for _, b := range work.Ready {
		ready[b.ID] = true
	}
	for _, b := range work.Blocked {
		blocked[b.ID] = true
	}
	children, dependents := map[string][]string{}, map[string][]string{}
	blockers, blocks := map[string][]string{}, map[string][]string{}
	for owner, links := range g.links {
		for _, l := range links {
			id := l.Target.ID
			dependents[id] = append(dependents[id], owner)
			if l.Class.name == "ParentChild" {
				children[id] = append(children[id], owner)
			}
		}
	}
	for _, e := range work.Direct {
		a, b := e.Source.ID, e.Dependency.Target.ID
		blockers[a] = append(blockers[a], b)
		blocks[b] = append(blocks[b], a)
	}
	refs := func(ids []string) []IssueRef {
		sort.Strings(ids)
		out := make([]IssueRef, 0, len(ids))
		for _, id := range ids {
			if len(out) == 0 || out[len(out)-1].ID != id {
				out = append(out, IssueRef{id})
			}
		}
		return out
	}
	for id, b := range g.Issues {
		direct := refs(blockers[id])
		if b.Type == "Milestone" {
			// All incoming stored relationships count, including non-scheduling ones.
			b.Body["closeable"] = json.RawMessage("true")
			for _, owner := range dependents[id] {
				if g.Issues[owner].Body["closedAt"] == nil {
					b.Body["closeable"] = json.RawMessage("false")
					break
				}
			}
		}
		if b.Type == "Epic" {
			closed := 0
			for _, child := range children[id] {
				if g.Issues[child].Body["closedAt"] != nil {
					closed++
				}
			}
			for field, v := range map[string]any{"totalChildren": len(children[id]), "closedChildren": closed, "closeable": closed == len(children[id])} {
				raw, err := json.Marshal(v)
				if err != nil {
					return err
				}
				b.Body[field] = raw
			}
		}
		for name, v := range map[string]any{
			"children": refs(children[id]), "dependents": refs(dependents[id]),
			"blocks": refs(blocks[id]), "blockedBy": direct, "blockedByCount": len(direct),
			"isBlocked": blocked[id], "ready": ready[id],
		} {
			raw, err := json.Marshal(v)
			if err != nil {
				return err
			}
			b.Body[name] = raw
		}
	}
	return nil
}

// A page shares one projection. The view cannot outlive its read transaction.
func (v *readView) readProjectedIssue(id string) (Bead, error) {
	if v.projectedIssues == nil {
		g := DependencyView{Issues: map[string]Bead{}, links: map[string][]Link{}}
		if v.sql != nil {
			if err := v.issueGraph(&g); err != nil {
				return Bead{}, err
			}
		} else {
			for key, t := range v.scan.types {
				if !v.registry.native(t) {
					continue
				}
				b, err := v.read(key)
				if err != nil {
					return Bead{}, err
				}
				if err := g.addProjected(b); err != nil {
					return Bead{}, err
				}
			}
		}
		if v.sql == nil {
			rows, e := identityRows(v.ctx, v.tx)
			if e != nil {
				return Bead{}, e
			}
			if e = v.registry.projectAnnotations(rows, g.Issues); e != nil {
				return Bead{}, e
			}
		}
		if err := g.projectWork(time.Now()); err != nil {
			return Bead{}, err
		}
		v.projectedIssues = g.Issues
	}
	b, ok := v.projectedIssues[id]
	if !ok {
		return Bead{}, ErrMissing
	}
	return b, nil
}

func sameOptional[T comparable](a, b *T) bool { return a == b || a != nil && b != nil && *a == *b }
func nativeOptional[T any](v *T) any {
	if v == nil {
		return nil
	}
	return *v
}

// CompareIssueMetadata keeps lookup, comparison, mutation, and response
// validation in the same transaction. nil expected means absent, distinct
// from the JSON literal null. Native dependencies never enter the metadata.
func (w *Workspace) CompareIssueMetadata(ctx context.Context, actor, id, key string, expected, value json.RawMessage, check func(Bead) error) error {
	if key == privateKey || !json.Valid(value) {
		return ErrInvalidValue
	}
	return w.runOwned(ctx, "compare Issue metadata", &graphOwner{public: id, key: id}, func(tx storage.Transaction) error {
		before, err := w.registry.Read(ctx, tx, id)
		if err != nil {
			return err
		}
		if !w.registry.native(before.TypeRef) {
			return ErrInvalidValue
		}
		current, exists := before.Metadata[key]
		if exists != (expected != nil) || (exists && !equal(Bead{Metadata: Object{key: current}}, Bead{Metadata: Object{key: expected}})) {
			return DependencyFailure{"kind": "expectation-mismatch"}
		}
		after := before
		after.Metadata = make(Object, len(before.Metadata)+1)
		maps.Copy(after.Metadata, before.Metadata)
		after.Metadata[key] = value
		if err := w.registry.editIssue(ctx, tx, actor, before, after); err != nil {
			return err
		}
		receipt, err := w.registry.issueReceipt(ctx, tx, id)
		if err != nil {
			return err
		}
		return check(receipt)
	})
}

// TransitionIssue executes the installed Issue workflow. The owner, native
// policy checks, event and complete validated receipt share one transaction.
func (w *Workspace) TransitionIssue(ctx context.Context, actor, id string, closeIssue bool, reason string, check func(Bead) error) error {
	return w.runOwned(ctx, "transition Issue", &graphOwner{public: id, key: id}, func(tx storage.Transaction) error {
		before, err := w.registry.Read(ctx, tx, id)
		if err != nil {
			return err
		}
		if !w.NativeIssue(before.TypeRef) {
			return ErrInvalidValue
		}
		ctx := storage.WithGenericWrite(ctx, id)
		if closeIssue {
			if before.Body["closedAt"] != nil {
				return DependencyFailure{"kind": "already-closed"}
			}
			updates := map[string]any{"status": string(types.StatusClosed), "close_reason": reason}
			if err := tx.UpdateIssue(ctx, id, updates, actor); err != nil {
				var children *storage.CloseOpenChildrenError
				var blocked *issueops.BlockedError
				switch {
				case errors.As(err, &children):
					return DependencyFailure{"kind": "not-closable", "openChildren": children.OpenChildren}
				case errors.As(err, &blocked):
					refs := make([]map[string]string, 0, len(blocked.Blockers))
					for _, blocker := range blocked.Blockers {
						if blocker.External() || !publicPath(blocker.ID) {
							return ErrInvalidValue
						}
						refs = append(refs, map[string]string{"id": blocker.ID})
					}
					return DependencyFailure{"kind": "direct-blockers", "blockers": refs}
				case errors.Is(err, storage.ErrAlreadyClaimed):
					return DependencyFailure{"kind": "not-assignee"}
				}
				return err
			}
		} else {
			if before.Body["closedAt"] == nil {
				return DependencyFailure{"kind": "not-closed"}
			}
			lifecycle, ok := tx.(storage.IssueLifecycleTransaction)
			if !ok {
				return ErrInvalidValue
			}
			changed, err := lifecycle.ReopenIssueWithResult(ctx, id, reason, actor)
			if err != nil {
				return err
			}
			if !changed {
				return ErrPrecondition
			}
			updates := map[string]any{}
			if before.Body["assignee"] != nil {
				updates["assignee"] = ""
			}
			row, err := tx.GetIssue(ctx, id)
			if err != nil {
				return err
			}
			if row == nil {
				return ErrMissing
			}
			if err := workflowTime(row, updates, "closedAt", nil); err != nil {
				return err
			}
			if len(updates) > 0 {
				if err := tx.UpdateIssue(ctx, id, updates, actor); err != nil {
					return err
				}
			}
		}
		receipt, err := w.registry.issueReceipt(ctx, tx, id)
		if err != nil {
			return err
		}
		return check(receipt)
	})
}

// The connection-local index may describe the pre-write graph. Use the
// transaction's own rows for the receipt, never a second post-commit GET.
func (r *Registry) transactionGraph(ctx context.Context, tx storage.Transaction) (DependencyView, error) {
	rows, err := identityRows(ctx, tx)
	if err != nil {
		return DependencyView{}, err
	}
	g := DependencyView{Issues: map[string]Bead{}, links: map[string][]Link{}}
	ids, err := nativeIDs(rows)
	if err != nil {
		return DependencyView{}, err
	}
	issues, err := r.loadNativeIssues(ctx, tx, ids)
	if err != nil {
		return DependencyView{}, err
	}
	if err = r.projectAnnotations(rows, issues); err != nil {
		return DependencyView{}, err
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err = g.addProjected(issues[id]); err != nil {
			return DependencyView{}, err
		}
	}
	return g, nil
}

func (r *Registry) issueReceipt(ctx context.Context, tx storage.Transaction, id string) (Bead, error) {
	g, err := r.transactionGraph(ctx, tx)
	if err != nil {
		return Bead{}, err
	}
	if err = g.projectWork(time.Now()); err != nil {
		return Bead{}, err
	}
	b, ok := g.Issues[id]
	if !ok {
		return Bead{}, ErrMissing
	}
	return b, nil
}

func nativeIDs(rows []*types.Issue) ([]string, error) {
	var ids []string
	for _, row := range rows {
		if row == nil {
			return nil, ErrInvalidValue
		}
		if row.IssueType != Marker {
			ids = append(ids, row.ID)
		}
	}
	return ids, nil
}

// Hydrate exactly the identities selected by the snapshot. Embedded Dolt
// retains the point-by-point oracle. Reject omissions and collisions before
// publishing anything. A temporary reference is never a second stored edge.
func (r *Registry) loadNativeIssues(ctx context.Context, tx storage.Transaction, ids []string) (map[string]Bead, error) {
	out := make(map[string]Bead, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	fast, ok := tx.(interface {
		GenericIssueRows(context.Context, []string) ([]*types.Issue, map[string]int, error)
		GenericDependencies(context.Context, []string) (map[string][]*types.Dependency, error)
	})
	if ok {
		scan := storage.WithGenericScan(ctx)
		rows, counts, err := fast.GenericIssueRows(scan, ids)
		if err != nil {
			return nil, err
		}
		links, err := fast.GenericDependencies(scan, ids)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row == nil || row.ID == "" || out[row.ID].ID != "" {
				return nil, ErrInvalidValue
			}
			if len(row.Labels) != 0 || counts[row.ID] != 0 {
				return nil, ErrUnmappedAnnotation
			}
			edges, err := nativeLinks(links[row.ID])
			if err != nil {
				return nil, err
			}
			b, err := r.issueBody(row, edges)
			if err != nil {
				return nil, err
			}
			out[row.ID], err = issueComputed(b, row)
			if err != nil {
				return nil, err
			}
		}
	} else {
		for _, id := range ids {
			row, err := tx.GetIssue(ctx, id)
			if err != nil {
				return nil, err
			}
			if row == nil || row.ID != id {
				return nil, ErrMissing
			}
			out[id], err = r.visibleIssue(ctx, tx, row)
			if err != nil {
				return nil, err
			}
		}
	}
	if len(out) != len(ids) {
		return nil, ErrInvalidValue
	}
	for _, id := range ids {
		if id == "" || out[id].ID != id {
			return nil, ErrMissing
		}
	}
	return out, nil
}

type issueClaimTx interface {
	GenericClaim(context.Context, string, string) error
	GenericRelease(context.Context, string, string) error
	GenericHeartbeat(context.Context, string, string) error
}

// ClaimAction is a command on the native Issue workflow, never on an
// arbitrary resource that happens to contain an assignee property.
type ClaimAction struct {
	Name, ID, Actor string
	IfAssignee      *string
	Type            TypeRef
	Until           *time.Time
}

func (w *Workspace) ApplyClaim(ctx context.Context, a ClaimAction, check func(Bead) error) error {
	if a.Actor == "" || types.CheckFieldLen("actor", a.Actor) != nil {
		return ErrInvalidValue
	}
	owner := graphOwner{}
	return w.runOwned(ctx, "Issue workflow "+a.Name, &owner, func(tx storage.Transaction) error {
		native, ok := tx.(issueClaimTx)
		if !ok {
			return ErrInvalidValue
		}
		id := a.ID
		if a.Name == "claimNextIssue" {
			graph, err := w.registry.transactionGraph(ctx, tx)
			if err != nil {
				return err
			}
			work, err := graph.Work(time.Now())
			if err != nil {
				return err
			}
			for _, b := range work.Ready {
				if b.Body["assignee"] == nil && (a.Type.Type == "" || w.MatchesType(b.TypeRef, a.Type, false)) {
					id = b.ID
					break
				}
			}
			if id == "" {
				return DependencyFailure{"kind": "none-ready"}
			}
		}
		before, err := w.registry.Read(ctx, tx, id)
		if err != nil {
			return err
		}
		if !w.NativeIssue(before.TypeRef) {
			return ErrInvalidValue
		}
		row, err := tx.GetIssue(ctx, id)
		if err != nil {
			return err
		}
		if row == nil || row.ID != id || row.IssueType == Marker {
			return ErrMissing
		}
		owner.public, owner.key = id, id
		ctx := storage.WithGenericWrite(ctx, id)
		switch a.Name {
		case "claimIssue", "claimNextIssue":
			if row.ClosedAt != nil {
				return DependencyFailure{"kind": "closed"}
			}
			if row.Assignee != "" && row.Assignee != a.Actor {
				return DependencyFailure{"kind": "already-claimed"}
			}
			err = native.GenericClaim(ctx, id, a.Actor)
			if errors.Is(err, storage.ErrAlreadyClaimed) {
				return DependencyFailure{"kind": "already-claimed"}
			}
			if errors.Is(err, storage.ErrNotClaimable) {
				return ErrPrecondition
			}
		case "releaseIssue", "heartbeatIssue":
			if row.Assignee == "" || row.Status != types.StatusInProgress || row.LeaseExpiresAt == nil {
				return DependencyFailure{"kind": "not-claimed"}
			}
			if row.Assignee != a.Actor {
				return DependencyFailure{"kind": "not-owner"}
			}
			// The owner can still be looking at a stale assignment. Evaluate
			// the explicit guard on the same locked row as the release.
			if a.IfAssignee != nil && *a.IfAssignee != row.Assignee {
				return ErrPrecondition
			}
			if a.Name == "heartbeatIssue" {
				if !row.LeaseExpiresAt.After(time.Now()) {
					return DependencyFailure{"kind": "lease-expired"}
				}
				err = native.GenericHeartbeat(ctx, id, a.Actor)
			} else {
				err = native.GenericRelease(ctx, id, a.Actor)
			}
		case "deferIssue":
			if row.ClosedAt != nil {
				return ErrPrecondition
			}
			changes := map[string]any{"status": "deferred", "defer_until": nil}
			if a.Until != nil {
				changes["status"] = "open"
				changes["defer_until"] = a.Until.UTC().Truncate(time.Second)
			}
			if err := workflowTime(row, changes, "deferUntil", a.Until); err != nil {
				return err
			}
			if row.LeaseExpiresAt != nil {
				if row.Assignee != a.Actor {
					return ErrPrecondition
				}
				changes["assignee"] = ""
			}
			err = tx.UpdateIssue(ctx, id, changes, a.Actor)
			if errors.Is(err, storage.ErrAlreadyClaimed) {
				return ErrPrecondition
			}
		default:
			return ErrInvalidValue
		}
		if err != nil {
			return err
		}
		receipt, err := w.registry.issueReceipt(ctx, tx, id)
		if err != nil {
			return err
		}
		return check(receipt)
	})
}

// ReclaimIssues evaluates the complete selection before any lease changes.
// Use a single cutoff even if recovery takes long enough for another lease
// to expire. The native CAS rechecks expiry and granting replica.
func (w *Workspace) ReclaimIssues(ctx context.Context, actor string, match func(Bead) (bool, error), check func([]Bead) error) error {
	if actor == "" || types.CheckFieldLen("actor", actor) != nil {
		return ErrInvalidValue
	}
	return w.run(ctx, "reclaim expired Issue leases", func(tx storage.Transaction) error {
		native, ok := tx.(interface {
			GenericReclaim(context.Context, string, string, time.Time) (bool, error)
		})
		if !ok {
			return ErrInvalidValue
		}
		before, err := w.registry.transactionGraph(ctx, tx)
		if err != nil {
			return err
		}
		cutoff := time.Now().UTC()
		if err = before.projectWork(cutoff); err != nil {
			return err
		}
		var candidates []string
		for _, id := range before.order {
			issue := before.Issues[id]
			raw := issue.Body["leaseExpiresAt"]
			if raw == nil {
				continue
			}
			var expiry time.Time
			if err = json.Unmarshal(raw, &expiry); err != nil {
				return err
			}
			if !expiry.Before(cutoff) {
				continue
			}
			selected, e := match(issue)
			if e != nil {
				return e
			}
			if selected {
				candidates = append(candidates, id)
			}
		}
		var changed []string
		for _, id := range candidates {
			done, e := native.GenericReclaim(storage.WithGenericWrite(ctx, id), id, actor, cutoff)
			if e != nil {
				return e
			}
			if done {
				changed = append(changed, id)
			}
		}
		if len(changed) == 0 {
			return check([]Bead{})
		}
		after, err := w.registry.transactionGraph(ctx, tx)
		if err != nil {
			return err
		}
		if err = after.projectWork(cutoff); err != nil {
			return err
		}
		result := make([]Bead, 0, len(changed))
		for _, id := range changed {
			b, ok := after.Issues[id]
			if !ok || b.Body["leaseExpiresAt"] != nil || b.Body["assignee"] != nil || string(b.Body["status"]) != `"open"` {
				return ErrInvalidValue
			}
			result = append(result, b)
		}
		return check(result)
	})
}
