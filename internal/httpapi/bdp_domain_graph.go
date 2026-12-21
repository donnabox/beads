package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/steveyegge/beads/internal/bdpbead"
)

// The RC7 graph describes occurrences in the public body. Storage keys,
// metadata, computed inverses and dependency serialization tags are not paths.
type domainEdge struct {
	Source  bdpRepID `json:"source"`
	Target  bdpRepID `json:"target"`
	Pointer string   `json:"pointer"`
	Type    string   `json:"type"`
}

type domainGraphQuery struct {
	Roots          []bdpRef
	Direction      string
	Depth          int
	EdgeTypes      []string
	root, neighbor *bdpCoreSelector
}

type domainGraphField struct {
	owner          bdpbead.TypeRef
	name, path     string
	many, expanded bool
}

// Compile the paths from installed types, including inherited fields. In
// this pinned distribution a noncompact link stores its ref under target.
func (s *Server) graphFields() ([]domainGraphField, error) {
	type shape struct {
		Kind    string
		Compact bool
		Element *shape
	}
	var fields []domainGraphField
	for _, entry := range s.cfg.domainTypes {
		var d struct {
			Body struct {
				PackageAuthority, MemberName string
				BodySchema                   struct {
					Properties []struct {
						Name, Access string
						Type         shape
					}
				}
			}
		}
		if err := json.Unmarshal(entry.member, &d); err != nil {
			return nil, err
		}
		for _, prop := range d.Body.BodySchema.Properties {
			if prop.Access == "computed" {
				continue
			}
			typ := prop.Type
			many := typ.Kind == "array" || typ.Kind == "set"
			if many {
				if typ.Element == nil {
					return nil, fmt.Errorf("missing graph field element")
				}
				typ = *typ.Element
			}
			if typ.Kind != "ref" && typ.Kind != "link" {
				continue
			}
			f := domainGraphField{owner: bdpbead.TypeRef{Authority: d.Body.PackageAuthority, Type: d.Body.MemberName}, name: prop.Name, path: prop.Name, many: many, expanded: typ.Kind == "link" && !typ.Compact}
			if f.expanded {
				f.path += "/target"
			}
			fields = append(fields, f)
		}
	}
	return fields, nil
}

func (s *Server) domainGraph(w http.ResponseWriter, r *http.Request, req bdpCallRequest, op domainOp, raw []byte) {
	q := domainGraphQuery{Depth: 1, Direction: "out"}
	if json.Unmarshal(raw, &q) != nil || q.Depth < 0 || len(q.Roots) == 0 {
		s.failBDP(w, r, "invalid-parameter", "expected local roots and nonnegative depth")
		return
	}
	for key, slot := range map[string]**bdpCoreSelector{"rootSelect": &q.root, "neighborSelect": &q.neighbor} {
		sel := req.Arguments[key]
		if sel == nil {
			sel = req.Arguments["select"]
		}
		if sel != nil {
			*slot = new(bdpCoreSelector)
			if err := (*slot).parse(sel); err != nil {
				s.failBDP(w, r, "invalid-parameter", err.Error())
				return
			}
		}
	}
	for _, root := range q.Roots {
		if root.ID == "" || root.Rev != "" || !root.local(bdpBase(r)) {
			s.failBDP(w, r, "invalid-parameter", "expected local unpinned roots")
			return
		}
	}
	fields, err := s.graphFields()
	if err != nil {
		s.failBDP(w, r, "temporarily-unavailable", "invalid graph installation")
		return
	}
	if q.EdgeTypes != nil {
		for _, path := range q.EdgeTypes {
			if !slices.ContainsFunc(fields, func(f domainGraphField) bool { return f.path == path }) {
				s.failBDP(w, r, "invalid-parameter", "unknown reference path")
				return
			}
		}
		fields = slices.DeleteFunc(fields, func(f domainGraphField) bool { return !slices.Contains(q.EdgeTypes, f.path) })
	}
	value, err := s.domainNeighborhood(r, q, fields)
	if err == nil {
		if data, e := json.Marshal(value); e != nil || op.success(data) != nil {
			err = bdpFail("temporarily-unavailable", "invalid graph result")
		}
	}
	s.bdpAnswer(w, r, req, value, err)
}

func (s *Server) domainNeighborhood(r *http.Request, q domainGraphQuery, fields []domainGraphField) (any, error) {
	// Use the same visible snapshot as Core list. Never re-read a neighbor
	// after deriving its occurrence pointer from the ordered body.
	known := map[string]map[string]any{}
	var edges []domainEdge
	base := bdpBase(r)
	err := s.bdpVisitResources(r, func(id string, value any) error {
		rep, ok := value.(map[string]any)
		if !ok && (q.root != nil || q.neighbor != nil) {
			var err error
			rep, err = bdpGeneric(value)
			if err != nil {
				return err
			}
		}
		known[id] = rep
		if !ok || q.Depth == 0 {
			return nil
		}
		authority, _ := rep["authority"].(string)
		name, _ := rep["type"].(string)
		body, _ := rep["body"].(map[string]any)
		for _, f := range fields {
			if body[f.name] == nil || !s.cfg.GenericReads.MatchesType(bdpbead.TypeRef{Authority: authority, Type: name}, f.owner, false) {
				continue
			}
			values := []any{body[f.name]}
			if f.many {
				values, ok = body[f.name].([]any)
				if !ok {
					return fmt.Errorf("invalid graph collection")
				}
			}
			for i, item := range values {
				ptr := "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(f.name)
				if f.many {
					ptr += fmt.Sprintf("/%d", i)
				}
				if f.expanded {
					link, _ := item.(map[string]any)
					item = link["target"]
					ptr += "/target"
				}
				var ref bdpRef
				data, e := json.Marshal(item)
				if e != nil || json.Unmarshal(data, &ref) != nil || ref.ID == "" {
					return fmt.Errorf("invalid graph reference")
				}
				if ref.Rev == "" && ref.local(base) {
					edges = append(edges, domainEdge{Source: bdpRepID{ID: id}, Target: bdpRepID{ID: ref.ID}, Pointer: ptr, Type: f.path})
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	type node struct {
		Representation map[string]any `json:"representation,omitempty"`
		Resource       bdpRepID       `json:"resource"`
		Depth          int            `json:"depth"`
	}
	nodes := []node{}
	result := []domainEdge{}
	seen := map[string]bool{}
	add := func(id string, d int) {
		if !seen[id] {
			seen[id] = true
			n := node{Resource: bdpRepID{ID: id}, Depth: d}
			sel := q.neighbor
			if d == 0 {
				sel = q.root
			}
			if sel != nil {
				n.Representation = sel.project(known[id])
			}
			nodes = append(nodes, n)
		}
	}
	for _, root := range q.Roots {
		if _, ok := known[root.ID]; !ok {
			return nil, bdpFail("resource-not-found", "graph root not found")
		}
		add(root.ID, 0)
	}
	adj := map[string][]int{}
	for i, e := range edges {
		if _, ok := known[e.Target.ID]; !ok {
			continue
		}
		if q.Direction != "in" {
			adj[e.Source.ID] = append(adj[e.Source.ID], i)
		}
		if q.Direction != "out" {
			adj[e.Target.ID] = append(adj[e.Target.ID], i)
		}
	}
	// Each index identifies exactly one source and pointer. Visiting an
	// occurrence from both ends must not collapse parallel occurrences.
	used := make([]bool, len(edges))
	for i := 0; i < len(nodes); i++ {
		here := nodes[i]
		if here.Depth >= q.Depth {
			continue
		}
		for _, index := range adj[here.Resource.ID] {
			if used[index] {
				continue
			}
			used[index] = true
			e := edges[index]
			result = append(result, e)
			add(e.Source.ID, here.Depth+1)
			add(e.Target.ID, here.Depth+1)
		}
	}
	return map[string]any{"nodes": nodes, "edges": result}, nil
}
