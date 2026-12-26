package bdpbead

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

type inventory struct {
	ids   map[string]string
	types map[string]TypeRef
	edges []occurrence
}
type occurrence struct {
	owner, path, scope, target, rev string
	payload                         string
	relationship                    TypeRef
}

func (r *Registry) indexRows(rows []*types.Issue) (inventory, error) {
	v := inventory{ids: make(map[string]string, len(rows)), types: make(map[string]TypeRef, len(rows))}
	for _, row := range rows {
		if row == nil || row.IssueType != Marker {
			return inventory{}, errors.New("invalid reserved inventory")
		}
		_, e, err := r.privateData(row.Metadata)
		if err != nil {
			return inventory{}, err
		}
		if _, dup := v.ids[e.ID]; dup {
			return inventory{}, errors.New("ambiguous public ID")
		}
		v.ids[e.ID] = row.ID
		v.types[row.ID] = e.TypeRef
		c, ok := r.types[e.TypeRef]
		if !ok {
			return inventory{}, errors.New("unknown inventory type")
		}
		for name, f := range c.fields {
			if !f.Stored {
				continue
			}
			raw := e.Properties[name]
			if len(raw) == 0 || string(raw) == "null" {
				continue
			}
			d := f.Declaration
			set := strings.HasPrefix(d, "set<") && strings.HasSuffix(d, ">")
			if set {
				d = d[4 : len(d)-1]
			}
			if d != "ResourceRef" && d != "model.ResourceRef" && !strings.HasPrefix(d, "ref<") {
				continue
			}
			values := []json.RawMessage{raw}
			if set {
				if err := json.Unmarshal(raw, &values); err != nil {
					return inventory{}, err
				}
			}
			for j, x := range values {
				var a struct{ Scope, ID, Rev string }
				if json.Unmarshal(x, &a) != nil || a.ID == "" {
					return inventory{}, errors.New("invalid declared reference")
				}
				path := "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(name)
				if set {
					path += fmt.Sprintf("/%d", j)
				}
				v.edges = append(v.edges, occurrence{relationship: f.Relationship, owner: row.ID, path: path, scope: a.Scope, target: a.ID, rev: a.Rev})
			}
		}
	}
	return v, nil
}

type readView struct {
	ctx      context.Context
	registry *Registry
	tx       storage.GenericReader

	sql *sql.Tx
}

func (v *readView) read(id string) (Bead, error) {
	if !v.registry.publicPath(id) {
		return Bead{}, ErrMissing
	}
	var key string
	err := v.sql.QueryRowContext(v.ctx, "SELECT issue_id FROM bead_identity WHERE bdp_id=?", []byte(id)).Scan(&key)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Bead{}, err
	}
	if key == "" {
		return Bead{}, ErrMissing
	}
	row, err := v.tx.GetIssue(v.ctx, key)
	if err != nil {
		return Bead{}, err
	}
	if row == nil || row.ID != key || row.IssueType != Marker {
		return Bead{}, errors.New("invalid indexed row")
	}
	b, err := v.registry.Decode(row)
	if err != nil {
		return Bead{}, err
	}
	if b.ID != id {
		return Bead{}, errors.New("mismatched indexed identity")
	}
	return b, nil
}
