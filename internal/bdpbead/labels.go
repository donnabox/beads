package bdpbead

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/steveyegge/beads/internal/storage"
)

// A Label is a resource. Its name and target are a live uniqueness key,
// never a public ID. All selections are made inside the writer transaction.
type LabelRequest struct {
	Operation, Actor                  string
	Targets, Labels                   []string
	Prefix                            *string
	Parent, Label, OldLabel, NewLabel string
	DryRun                            bool
}
type LabelPreview struct {
	Issue IssueRef `json:"issue"`
	Title string   `json:"title"`
}
type RenameResult struct {
	Renamed int             `json:"renamed"`
	Merged  int             `json:"merged"`
	Issues  *[]LabelPreview `json:"issues,omitempty"`
}
type LabelResult struct {
	Applications []Bead
	Removed      []IssueRef
	Rename       RenameResult
}
type labelKey struct{ target, name string }
type labelState struct {
	byID   map[string]Bead
	live   map[labelKey]Bead
	issues []string
}

func (w *Workspace) labelState(ctx context.Context, tx storage.Transaction, typ TypeRef) (labelState, error) {
	s := labelState{byID: map[string]Bead{}, live: map[labelKey]Bead{}}
	beads, err := w.snapshot(ctx, tx)
	if err != nil {
		return s, err
	}
	for _, b := range beads {
		s.byID[b.ID] = b
		if w.NativeIssue(b.TypeRef) {
			s.issues = append(s.issues, b.ID)
		}
		if !w.registry.Is(b.TypeRef, typ) {
			continue
		}
		var target struct{ ID, Scope, Rev string }
		var name string
		if json.Unmarshal(b.Body["target"], &target) != nil || target.Scope != "" || target.Rev != "" || json.Unmarshal(b.Body["name"], &name) != nil || name == "" {
			return s, ErrInvalidValue
		}
		key := labelKey{target.ID, name}
		if s.live[key].ID != "" {
			return s, ErrNameTaken
		}
		s.live[key] = b
	}
	for k := range s.live {
		if s.byID[k.target].ID == "" {
			return s, ErrMissing
		}
	}
	sort.Strings(s.issues)
	return s, nil
}

func (w *Workspace) ApplyLabels(ctx context.Context, q LabelRequest, check func(LabelResult) error) error {
	typ := TypeRef{Authority: w.registry.prefixes["annotation"], Type: "Label"}
	if typ.Authority == "" || q.Actor == "" || check == nil {
		return ErrInvalidValue
	}
	return w.run(ctx, "apply Annotation labels", func(tx storage.Transaction) error {
		s, err := w.labelState(ctx, tx, typ)
		if err != nil {
			return err
		}
		for _, id := range q.Targets {
			if s.byID[id].ID == "" {
				return ErrMissing
			}
		}
		result := LabelResult{Applications: []Bead{}, Removed: []IssueRef{}}
		switch q.Operation {
		case "propagateLabel":
			name := strings.TrimSpace(q.Label)
			if name == "" || strings.HasPrefix(name, "provides:") {
				return ErrInvalidValue
			}
			if !w.NativeIssue(s.byID[q.Parent].TypeRef) {
				return ErrMissing
			}
			q.Targets = nil
			for _, id := range s.issues {
				if raw := s.byID[id].Body["parent"]; raw != nil {
					var parent IssueRef
					if json.Unmarshal(raw, &parent) != nil {
						return ErrInvalidValue
					}
					if parent.ID == q.Parent {
						q.Targets = append(q.Targets, id)
					}
				}
			}
			q.Labels = []string{name}
			fallthrough
		case "addLabels":
			for _, id := range q.Targets {
				for _, name := range q.Labels {
					if name == "" {
						return ErrInvalidValue
					}
					k := labelKey{id, name}
					b, found := s.live[k]
					if !found {
						b, err = w.createLabel(ctx, tx, typ, q.Actor, k)
						if err != nil {
							return err
						}
						s.live[k] = b
					}
					result.Applications = append(result.Applications, b)
				}
			}
		case "removeLabels", "removeLabelsByPrefix":
			if q.Prefix != nil && (*q.Prefix == "" || len(q.Labels) != 0 || len(q.Targets) == 0) || q.Operation == "removeLabelsByPrefix" && q.Prefix == nil {
				return ErrInvalidValue
			}
			var ids []string
			for k, b := range s.live {
				if !slices.Contains(q.Targets, k.target) {
					continue
				}
				if q.Prefix != nil && strings.HasPrefix(k.name, *q.Prefix) || slices.Contains(q.Labels, k.name) {
					ids = append(ids, b.ID)
				}
			}
			sort.Strings(ids)
			for _, id := range ids {
				result.Removed = append(result.Removed, IssueRef{ID: id})
			}
			if _, err = w.retire(ctx, tx, ids, retirement{}); err != nil {
				return err
			}
		case "renameLabel":
			old, next := strings.TrimSpace(q.OldLabel), strings.TrimSpace(q.NewLabel)
			if old == "" || next == "" || old == next || strings.HasPrefix(old, "provides:") || strings.HasPrefix(next, "provides:") {
				return ErrInvalidValue
			}
			preview := []LabelPreview{}
			var merged []string
			for _, id := range s.issues {
				src, ok := s.live[labelKey{id, old}]
				if !ok {
					continue
				}
				result.Rename.Renamed++
				if q.DryRun {
					var title string
					if json.Unmarshal(s.byID[id].Body["title"], &title) != nil {
						return ErrInvalidValue
					}
					preview = append(preview, LabelPreview{Issue: IssueRef{ID: id}, Title: title})
				}
				if _, exists := s.live[labelKey{id, next}]; exists {
					result.Rename.Merged++
					merged = append(merged, src.ID)
				} else if !q.DryRun {
					encoded, e := json.Marshal(next)
					if e != nil {
						return e
					}
					body := Object{"target": src.Body["target"], "name": encoded}
					if err = w.registry.Update(ctx, tx, src.ID, q.Actor, typ, body, nil); err != nil {
						return err
					}
				}
			}
			if q.DryRun {
				result.Rename.Issues = &preview
			}
			if _, err = w.retire(ctx, tx, merged, retirement{preview: q.DryRun}); err != nil {
				return err
			}
		default:
			return ErrInvalidValue
		}
		return check(result)
	})
}

func (w *Workspace) createLabel(ctx context.Context, tx storage.Transaction, typ TypeRef, actor string, k labelKey) (Bead, error) {
	prefix, err := tx.GetConfig(ctx, "issue_prefix")
	if err != nil {
		return Bead{}, err
	}
	if prefix == "" {
		return Bead{}, ErrInvalidValue
	}
	var nonce [28]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return Bead{}, err
	}
	target, err := json.Marshal(IssueRef{ID: k.target})
	if err != nil {
		return Bead{}, err
	}
	name, err := json.Marshal(k.name)
	if err != nil {
		return Bead{}, err
	}
	b := Bead{ID: fmt.Sprintf("%s-%x", prefix, nonce[:12]), TypeRef: typ, Body: Object{"target": target, "name": name}}
	return b, w.registry.Create(ctx, tx, fmt.Sprintf("%s-%x", prefix, nonce[12:]), actor, b)
}

type retirement struct {
	issue            string // only a validated native root may own outgoing dependency rows
	preview, cascade bool
}

// Collect the full attachment closure before checking surviving links.
// Return the root IDs first and delete the attachments before their owners.
func (w *Workspace) retire(ctx context.Context, tx storage.Transaction, ids []string, plan retirement) ([]IssueRef, error) {
	if len(ids) == 0 {
		return []IssueRef{}, nil
	}
	rows, err := identityRows(ctx, tx)
	if err != nil {
		return nil, err
	}
	inv, err := w.registry.indexRows(rows)
	if err != nil {
		return nil, err
	}
	children := map[string][]string{}
	authority := w.registry.prefixes["annotation"]
	for _, row := range rows {
		if row.IssueType != Marker || authority == "" {
			continue
		}
		_, e, err := privateData(row.Metadata)
		if err != nil {
			return nil, err
		}
		if !w.registry.Is(e.TypeRef, TypeRef{authority, "Annotation"}) {
			continue
		}
		var target IssueRef
		if json.Unmarshal(e.Properties["target"], &target) != nil || target.ID == "" {
			return nil, ErrInvalidValue
		}
		children[target.ID] = append(children[target.ID], e.ID)
	}
	deleting := map[string]bool{}
	var affected []IssueRef
	roots := 0
	queue := slices.Clone(ids)
	for i := 0; i < len(queue); i++ {
		id := queue[i]
		key := inv.ids[id]
		if key == "" || (w.NativeIssue(inv.types[id]) && key != plan.issue) {
			return nil, ErrMissing
		}
		if deleting[key] {
			continue
		}
		if i < len(ids) {
			roots++
		}
		deleting[key] = true
		affected = append(affected, IssueRef{ID: id})
		sort.Strings(children[id])
		queue = append(queue, children[id]...)
	}
	for _, e := range inv.edges {
		if e.relationship.Type != "" && !deleting[e.owner] && e.scope == "" && e.rev == "" && deleting[inv.ids[e.target]] {
			return nil, ErrRestricted
		}
	}
	for _, row := range rows {
		links, err := tx.GetDependencyRecords(ctx, row.ID)
		if err != nil {
			return nil, err
		}
		for _, link := range links {
			// The native delete removes links in both directions. No surviving
			// owner may lose even a nonblocking edge as a side effect.
			if deleting[link.DependsOnID] && !deleting[row.ID] {
				return nil, ErrRestricted
			}
			if deleting[row.ID] && row.ID != plan.issue {
				return nil, ErrLinked
			}
		}
	}
	if !plan.preview {
		if !plan.cascade && len(affected) > roots {
			return nil, ErrCascadeRequired
		}
		for i := len(affected) - 1; i >= 0; i-- {
			key := inv.ids[affected[i].ID]
			if err = tx.DeleteIssue(storage.WithGenericWrite(ctx, key), key); err != nil {
				return nil, err
			}
		}
		after, err := identityRows(ctx, tx)
		if err != nil {
			return nil, err
		}
		for _, row := range after {
			if deleting[row.ID] {
				return nil, ErrInvalidValue
			}
		}
	}
	return affected, nil
}
