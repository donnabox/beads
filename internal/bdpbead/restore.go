package bdpbead

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sort"

	"github.com/steveyegge/beads/internal/storage"
)

// RestoreReport counts resource records, excluding both framing lines.
type RestoreReport struct {
	Imported  int               `json:"imported"`
	Skipped   int               `json:"skipped"`
	Conflicts []RestoreConflict `json:"conflicts"`
	Created   int               `json:"created"`
	Updated   int               `json:"updated"`
	Unchanged int               `json:"unchanged"`
}
type RestoreConflict struct {
	Ordinal int      `json:"ordinal"`
	ID      IssueRef `json:"id"`
	Reason  string   `json:"reason"`
}

type restoreRow struct {
	before Bead
	want   Bead
	links  []Change
}

// RestoreCurrent is atomic. A preview follows the real writer path including
// native validation and endpoint checks, then aborts the transaction.
func (w *Workspace) RestoreCurrent(ctx context.Context, actor, policy string, preview bool, input []Bead) (RestoreReport, error) {
	if actor == "" || (policy != "fail" && policy != "replace" && policy != "skip") {
		return RestoreReport{}, ErrInvalidValue
	}
	report := RestoreReport{Conflicts: []RestoreConflict{}}
	rollback := errors.New("restore preview complete")
	err := w.run(ctx, "import current BDP backup", func(tx storage.Transaction) error {
		// This is a multi-owner change. No single-owner delta may advance the index.
		if w.index != nil {
			w.index.discard()
		}
		seen := map[string]bool{}
		var changes []restoreRow
		for i, b := range input {
			if seen[b.ID] {
				return fmt.Errorf("duplicate current resource at %d: %w", i+1, ErrInvalidValue)
			}
			seen[b.ID] = true
			row, err := w.registry.restoreRow(b)
			if err != nil {
				return fmt.Errorf("resource %d: %w", i+1, err)
			}
			prior, err := w.registry.Read(ctx, tx, b.ID)
			switch {
			case errors.Is(err, ErrMissing):
				report.Created++
			case err != nil:
				return err
			default:
				stored, e := w.registry.restoreRow(prior)
				if e != nil {
					return e
				}
				if storedIssueEqual(stored.want, row.want) {
					report.Unchanged++
					continue
				}
				if policy != "replace" || prior.TypeRef != row.want.TypeRef || prior.Authority == w.registry.prefixes["annotation"] {
					report.Conflicts = append(report.Conflicts, RestoreConflict{i + 1, IssueRef{b.ID}, "different stored state"})
					if policy == "skip" {
						report.Skipped++
						continue
					}
					report.Created, report.Updated, report.Unchanged = 0, 0, 0
					return rollback
				}
				row.before = prior
				report.Updated++
			}
			changes = append(changes, row)
		}
		if len(changes) > 0 {
			if err := w.applyRestore(ctx, tx, actor, changes); err != nil {
				return err
			}
		}
		report.Imported = report.Created + report.Updated
		if preview {
			return rollback
		}
		return nil
	})
	if err != nil && !errors.Is(err, rollback) {
		return RestoreReport{}, err
	}
	return report, nil
}

// Only declared stored fields participate in replay. The new destination
// creates its own commit facts for dependency rows.
func (r *Registry) restoreRow(b Bead) (restoreRow, error) {
	def, ok := r.types[b.TypeRef]
	if !ok || def.abstract || b.Body == nil || !publicPath(b.ID) || b.Metadata[privateKey] != nil {
		return restoreRow{}, ErrInvalidValue
	}
	b.Body = maps.Clone(b.Body)
	for k := range b.Body {
		if r.computedField(b, k) {
			delete(b.Body, k)
		}
	}
	if def.validate(b.Body) != nil {
		return restoreRow{}, ErrInvalidValue
	}
	row := restoreRow{want: b}
	if !r.native(b.TypeRef) {
		return row, nil
	}
	var links []Link
	if raw := b.Body["dependencies"]; raw != nil && (json.Unmarshal(raw, &links) != nil || links == nil) {
		return restoreRow{}, ErrInvalidValue
	}
	if links == nil {
		links = []Link{}
	}
	sort.Slice(links, func(i, j int) bool { return links[i].Target.ID < links[j].Target.ID })
	seen := map[string]bool{b.ID: true}
	if raw := b.Body["parent"]; raw != nil {
		var ref IssueRef
		if json.Unmarshal(raw, &ref) != nil || !publicPath(ref.ID) || seen[ref.ID] {
			return restoreRow{}, ErrInvalidValue
		}
		seen[ref.ID] = true
		row.links = append(row.links, Change{Source: b.ID, Target: ref.ID, Kind: "parent-child"})
	}
	for i := range links {
		l := &links[i]
		if l.Class.tag == "" || l.Class.tag == "parent-child" || !publicPath(l.Target.ID) || seen[l.Target.ID] {
			return restoreRow{}, ErrInvalidValue
		}
		seen[l.Target.ID] = true
		l.CreatedAt, l.CreatedBy = "", ""
		c := Change{Source: b.ID, Target: l.Target.ID, Kind: l.Class.tag, Metadata: l.Metadata}
		if l.ThreadID != "" {
			c.Thread = &l.ThreadID
		}
		row.links = append(row.links, c)
	}
	raw, err := json.Marshal(links)
	if err != nil {
		return restoreRow{}, err
	}
	b.Body["dependencies"] = raw
	return row, nil
}

func restoreBase(b Bead, native bool) Bead {
	b.Body = maps.Clone(b.Body)
	if native {
		delete(b.Body, "parent")
		delete(b.Body, "dependencies")
	} else {
		for _, k := range []string{"supersededBy", "subrequirementOf", "requirements", "subjectTo", "references", "externalSources"} {
			delete(b.Body, k)
		}
	}
	return b
}

// Annotation IDs have no ordering semantics. Put a restored parent before
// its replies even when the source exported them in the opposite order.
// Each reply is checked against the actual parent inside the transaction.
func orderRestoreAnnotations(rows []restoreRow, comment, label TypeRef) ([]restoreRow, error) {
	pending := map[string]restoreRow{}
	ordered := make([]restoreRow, 0, len(rows))
	for _, row := range rows {
		if row.want.TypeRef == comment || row.want.TypeRef == label {
			pending[row.want.ID] = row
		} else {
			ordered = append(ordered, row)
		}
	}
	// Each node has at most one parent. Walk iteratively so the longest
	// legal backup cannot exhaust the stack.
	var chain []restoreRow
	active := map[string]bool{}
	for _, root := range rows {
		id := root.want.ID
		for {
			row, ok := pending[id]
			if !ok {
				break
			}
			if active[id] {
				return nil, ErrCycle
			}
			active[id] = true
			chain = append(chain, row)
			// Follow the reply parent first. Since all replies must share
			// its target, that path also orders the shared target before them.
			raw := row.want.Body["inReplyTo"]
			if row.want.TypeRef == label || raw == nil {
				raw = row.want.Body["target"]
			}
			if raw == nil {
				break
			}
			parent, err := restoreLocalID(raw)
			if err != nil {
				return nil, err
			}
			id = parent
		}
		for i := len(chain) - 1; i >= 0; i-- {
			ordered = append(ordered, chain[i])
			delete(pending, chain[i].want.ID)
		}
		chain = chain[:0]
	}
	return ordered, nil
}

func restoreLocalID(raw json.RawMessage) (string, error) {
	var ref Object
	var id string
	if json.Unmarshal(raw, &ref) != nil || json.Unmarshal(ref["id"], &id) != nil || !publicPath(id) {
		return "", ErrInvalidValue
	}
	for k, v := range ref {
		if k != "id" && !((k == "scope" || k == "rev") && string(v) == "null") {
			return "", ErrInvalidValue
		}
	}
	return id, nil
}

func (w *Workspace) applyRestore(ctx context.Context, tx storage.Transaction, actor string, rows []restoreRow) error {
	r := w.registry
	memory := TypeRef{Authority: r.prefixes["memory"], Type: "Memory"}
	comment := TypeRef{Authority: r.prefixes["annotation"], Type: "Comment"}
	label := TypeRef{Authority: r.prefixes["annotation"], Type: "Label"}
	prefix, err := tx.GetConfig(ctx, "issue_prefix")
	if err != nil {
		return err
	}
	if prefix == "" {
		return ErrInvalidValue
	}
	// Insert identities first. A backup is sorted by public ID, not by
	// dependency order. A mixed scheduling cycle must fail even across rows.
	for _, row := range rows {
		b := row.want
		if row.before.ID != "" || b.TypeRef == comment || b.TypeRef == label {
			continue
		}
		if r.native(b.TypeRef) {
			if _, err := r.insertIssue(ctx, tx, actor, restoreBase(b, true)); err != nil {
				return err
			}
		} else if r.Is(b.TypeRef, memory) {
			if err := r.Create(ctx, tx, prefix+"-"+rand.Text(), actor, restoreBase(b, false)); err != nil {
				return err
			}
		} else {
			return ErrInvalidValue
		}
	}
	// Remove changed outgoing edges before adding any new ones.
	// Keep unchanged native rows, including their creation provenance. The transaction
	// hides intermediate states, including a reversal of a scheduling edge.
	for i := range rows {
		row := &rows[i]
		if row.before.ID == "" || !r.native(row.before.TypeRef) {
			continue
		}
		old, err := r.restoreRow(row.before)
		if err != nil {
			return err
		}
		pending := make(map[string]Change, len(row.links))
		for _, next := range row.links {
			pending[next.Target] = next
		}
		for _, link := range old.links {
			if next, ok := pending[link.Target]; ok && sameRestoreLink(link, next) {
				delete(pending, link.Target)
				continue
			}
			if err := r.changeLink(ctx, tx, actor, Change{Source: link.Source, Target: link.Target, Remove: true}); err != nil {
				return err
			}
		}
		adds := row.links[:0]
		for _, link := range row.links {
			if _, ok := pending[link.Target]; ok {
				adds = append(adds, link)
			}
		}
		row.links = adds
		before, err := r.Read(ctx, tx, row.want.ID)
		if err != nil {
			return err
		}
		after := restoreBase(row.want, true)
		after.Body["dependencies"] = before.Body["dependencies"]
		if parent := before.Body["parent"]; parent != nil {
			after.Body["parent"] = parent
		}
		if err := r.editIssue(ctx, tx, actor, before, after); err != nil {
			return err
		}
	}
	for _, row := range rows {
		for _, link := range row.links {
			if err := r.changeLink(ctx, tx, actor, link); err != nil {
				return err
			}
		}
	}
	ordered, err := orderRestoreAnnotations(rows, comment, label)
	if err != nil {
		return err
	}
	var ordinal uint64
	for _, row := range ordered {
		b := row.want
		switch {
		case r.Is(b.TypeRef, memory):
			if err := r.prepareReferences(ctx, tx, b); err != nil {
				return err
			}
			next := b.Body["supersededBy"]
			if prior := row.before.Body["supersededBy"]; prior != nil && !equal(Bead{Body: Object{"next": prior}}, Bead{Body: Object{"next": next}}) {
				return ErrExistingSuccessor
			}
			if next != nil {
				inv, err := r.inventory(ctx, tx)
				if err != nil {
					return err
				}
				v := readView{ctx: ctx, registry: r, tx: tx, scan: &inv}
				target, err := v.successor(b, memory)
				if err != nil {
					return err
				}
				if _, err = v.walk(memory, target, b.ID, 256); err != nil {
					return err
				}
			}
			if row.before.ID == "" && equal(restoreBase(b, false), b) {
				continue
			}
			if b.Metadata == nil {
				b.Metadata = Object{}
			}
			if err := r.Update(ctx, tx, b.ID, actor, b.TypeRef, b.Body, b.Metadata); err != nil {
				return err
			}
		case b.TypeRef == label || b.TypeRef == comment:
			id, err := restoreLocalID(b.Body["target"])
			if err != nil {
				return err
			}
			_, err = r.Read(ctx, tx, id)
			if err != nil {
				return err
			}
			key := prefix + "-" + rand.Text()
			if b.TypeRef == label {
				// As with addLabels, validate target presence and uniqueness
				// using labelState over the complete resulting snapshot.
				if err := r.Create(ctx, tx, key, actor, b); err != nil {
					return err
				}
				continue
			}
			if reply := b.Body["inReplyTo"]; reply != nil {
				parentID, err := restoreLocalID(reply)
				if err != nil {
					return err
				}
				parent, err := r.Read(ctx, tx, parentID)
				if errors.Is(err, ErrMissing) {
					return ErrEndpoint
				}
				if err != nil {
					return err
				}
				if parent.TypeRef != comment {
					return ErrEndpoint
				}
				target, err := restoreLocalID(parent.Body["target"])
				if err != nil || target != id {
					return ErrEndpoint
				}
			}
			var author string
			if json.Unmarshal(b.Body["author"], &author) != nil || author != actor {
				return ErrInvalidValue
			}
			if ordinal == 0 {
				live, err := identityRows(ctx, tx)
				if err != nil {
					return err
				}
				entries, err := r.discussionRows(live)
				if err != nil {
					return err
				}
				if len(entries) > 0 {
					ordinal = entries[len(entries)-1].ordinal
				}
			}
			ordinal++
			if ordinal == 0 {
				return ErrInvalidValue
			}
			if err := r.createOrdered(ctx, tx, key, actor, b, ordinal); err != nil {
				return err
			}
		}
	}
	if _, err := w.labelState(ctx, tx, label); err != nil {
		return err
	}
	// Read back inside this transaction, before making a lossy restore visible.
	for _, row := range rows {
		got, err := r.Read(ctx, tx, row.want.ID)
		if err != nil {
			return err
		}
		normalized, err := r.restoreRow(got)
		if err != nil {
			return err
		}
		if !storedIssueEqual(normalized.want, row.want) {
			return fmt.Errorf("restore projection mismatch for %s: %w", row.want.ID, ErrInvalidValue)
		}
	}
	return nil
}

func sameRestoreLink(a, b Change) bool {
	if a.Kind != b.Kind || (a.Thread == nil) != (b.Thread == nil) || a.Thread != nil && *a.Thread != *b.Thread {
		return false
	}
	if len(a.Metadata) == 0 || len(b.Metadata) == 0 {
		return len(a.Metadata) == len(b.Metadata)
	}
	return equal(Bead{Metadata: Object{"value": a.Metadata}}, Bead{Metadata: Object{"value": b.Metadata}})
}
