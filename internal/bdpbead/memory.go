package bdpbead

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/steveyegge/beads/internal/storage"
	"maps"
	"slices"
	"strings"
)

// LinkMemory edits exactly one authoritative owner. The callback checks
// the installed result schema while failure can still abort the transaction.
func (w *Workspace) LinkMemory(ctx context.Context, base TypeRef, actor, name string, refs map[string]string, check func(Bead) error) error {
	var changed graphOwner
	return w.runOwned(ctx, "link Memory", &changed, func(tx storage.Transaction) error {
		inv, err := w.registry.inventory(ctx, tx)
		if err != nil {
			return err
		}
		v := readView{ctx: ctx, tx: tx, registry: w.registry, scan: &inv}
		ends := map[string]Bead{}
		for k, id := range refs {
			b, err := v.read(id)
			if err != nil {
				return err
			}
			ends[k] = b
		}
		constraint := TypeRef{Authority: base.Authority, Type: "Constraint"}
		is := func(b Bead, t TypeRef) bool { return w.registry.Is(b.TypeRef, t) }
		var owner, target Bead
		var field string
		switch name {
		case "createReference":
			owner, target, field = ends["source"], ends["referent"], "references"
			if !is(owner, base) {
				owner, target, field = target, owner, "externalSources"
			}
			if !is(owner, base) {
				return errors.New("ineligible-endpoints")
			}
		case "createSubjectTo":
			owner, target, field = ends["subject"], ends["constraint"], "subjectTo"
			if !is(target, constraint) {
				return errors.New("ineligible-target")
			}
			if !is(owner, base) {
				return errors.New("ownership-unsupported")
			}
		case "createRequires", "createSubrequirement":
			owner, target, field = ends["dependent"], ends["dependency"], "requirements"
			if name == "createSubrequirement" {
				owner, target, field = ends["child"], ends["parent"], "subrequirementOf"
			}
			if !is(owner, constraint) || !is(target, constraint) {
				return errors.New("ineligible-endpoints")
			}
		default:
			return ErrInvalidValue
		}
		// The receipt, including computed fields, belongs to this writer's
		// snapshot. Never use a cached view or the input body as the reply.
		receipt := func() error {
			b, err := w.memoryReceipt(ctx, tx, owner)
			if err != nil {
				return err
			}
			return check(b)
		}
		if field == "subrequirementOf" {
			if owner.Body[field] != nil {
				return errors.New("existing-parent")
			}
			if owner.ID == target.ID {
				return ErrCycle
			}
			owner.Body[field], _ = json.Marshal(IssueRef{target.ID})
		} else {
			if owner.ID == target.ID {
				return errors.New("self-link")
			}
			var values []json.RawMessage
			if raw := owner.Body[field]; raw != nil {
				if err = json.Unmarshal(raw, &values); err != nil {
					return err
				}
				for _, raw := range values {
					var ref struct{ ID, Scope, Rev string }
					if err = json.Unmarshal(raw, &ref); err != nil {
						return err
					}
					if ref.ID == target.ID && ref.Scope == "" && ref.Rev == "" {
						return receipt()
					}
				}
			}
			data, _ := json.Marshal(IssueRef{target.ID})
			owner.Body[field], err = json.Marshal(append(values, data))
			if err != nil {
				return err
			}
		}
		if err = w.registry.prepareReferences(ctx, tx, owner); err != nil {
			return err
		}
		changed.public = owner.ID
		if err = w.registry.updateAs(ctx, tx, owner.ID, actor, base, owner.TypeRef, owner.Body, nil); err != nil {
			return err
		}
		return receipt()
	})
}

// Traversal uses only declared properties indexed by the current snapshot.
// A foreign or pinned identity never resolves to a same-named local row.
func (w *Workspace) MemoryLinks(ctx context.Context, base TypeRef, name, root string, depth int) ([]Bead, error) {
	var result []Bead
	err := w.withView(ctx, func(v *readView) error {
		start, err := v.read(root)
		if err != nil {
			return err
		}
		constraint := TypeRef{Authority: base.Authority, Type: "Constraint"}
		switch name {
		case "listRequirements", "listRequiredBy", "getParent", "getSubrequirements", "listSubjects":
			if !w.registry.Is(start.TypeRef, constraint) {
				return ErrInvalidValue
			}
		case "listConstraints":
			if !w.registry.Is(start.TypeRef, base) {
				return ErrInvalidValue
			}
		}
		links := map[string][]string{}
		unavailable := map[string]bool{}
		collect := func(ids map[string]string, edges []occurrence) error {

			owners := map[string]string{}
			for id, key := range ids {
				owners[key] = id
			}
			for _, edge := range edges {
				owner := owners[edge.owner]
				field, _, _ := strings.Cut(strings.TrimPrefix(edge.path, "/"), "/")
				reverse := false
				switch name {
				case "listReferences", "listReferencedBy":
					if field != "references" && field != "externalSources" {
						continue
					}
					reverse = (field == "externalSources") != (name == "listReferencedBy")
				case "listSubjects":
					if field != "subjectTo" {
						continue
					}
					reverse = true
				case "listConstraints", "listRequirements", "listRequiredBy":
					if name == "listConstraints" && owner == root && field == "subjectTo" {
						// Only the initial step follows governance.
					} else {
						if field != "requirements" && field != "subrequirementOf" {
							continue
						}
						if name == "listConstraints" && (owner == root && field == "requirements" || edge.target == root && field == "subrequirementOf") {
							continue
						}
						reverse = (field == "subrequirementOf") != (name == "listRequiredBy")
					}
				case "getParent", "getSubrequirements":
					if field != "subrequirementOf" {
						continue
					}
					reverse = name == "getSubrequirements"
				default:
					return ErrInvalidValue
				}
				if edge.scope != "" || edge.rev != "" {
					if !reverse {
						unavailable[owner] = true
					}
					continue
				}
				from, to := owner, edge.target
				if reverse {
					from, to = to, from
				}
				links[from] = append(links[from], to)
			}

			return nil
		}
		if v.scan != nil {
			if err := collect(v.scan.ids, v.scan.edges); err != nil {
				return err
			}
		}
		seen := map[string]bool{root: true}
		q := []string{root}
		for len(q) > 0 && depth > 0 {
			level := q
			q = nil
			for _, id := range level {
				if v.sql != nil {
					// Only the incident rows of this frontier vertex are needed.
					clear(links)
					clear(unavailable)
					ids, edges, err := v.incident(id)
					if err != nil {
						return err
					}
					if err := collect(ids, edges); err != nil {
						return err
					}
				}
				if unavailable[id] {
					return ErrHistoryUnavailable
				}
				slices.Sort(links[id])
				for _, target := range links[id] {
					if seen[target] {
						continue
					}
					seen[target] = true
					// Whole-resource results use the same projection as GET, inside
					// this traversal snapshot. Summary paths need only stored fields.
					var b Bead
					switch name {
					case "listReferences", "listReferencedBy", "listSubjects":
						b, err = v.readCurrent(base, target, 256)
					default:
						b, err = v.read(target)
					}
					if errors.Is(err, ErrMissing) && (name == "listReferences" || name == "listReferencedBy") {
						continue
					}
					if err != nil {
						return err
					}
					result = append(result, b)
					q = append(q, target)
				}
			}
			depth--
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (w *Workspace) Remember(ctx context.Context, base TypeRef, actor, key string, title, body json.RawMessage) (Bead, error) {
	var out Bead
	var changed graphOwner
	err := w.runOwned(ctx, "remember", &changed, func(tx storage.Transaction) error {
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return err
		}
		generated := key == ""
		if generated {
			key = fmt.Sprintf("memory/%x", nonce)
		}
		changed.public = key
		prior, err := w.registry.Read(ctx, tx, key)
		if errors.Is(err, ErrMissing) {
			if body == nil {
				body = json.RawMessage(`""`)
			}
			out = Bead{ID: key, TypeRef: base, Body: Object{"title": title, "body": body}}
			prefix, err := tx.GetConfig(ctx, "issue_prefix")
			if err != nil {
				return err
			}
			if prefix == "" {
				return ErrInvalidValue
			}
			if _, err = rand.Read(nonce[:]); err != nil {
				return err
			}
			changed.key = fmt.Sprintf("%s-%x", prefix, nonce)
			return w.registry.Create(ctx, tx, changed.key, actor, out)
		}
		if err != nil {
			return err
		}
		if generated || !w.registry.Is(prior.TypeRef, base) {
			return ErrInvalidValue
		}
		out = prior
		out.Body = maps.Clone(prior.Body)
		out.Body["title"] = title
		if body != nil {
			out.Body["body"] = body
		}
		return w.registry.updateAs(ctx, tx, key, actor, base, prior.TypeRef, out.Body, nil)
	})
	return out, err
}
