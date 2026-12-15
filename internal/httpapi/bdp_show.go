package httpapi

import (
	"errors"
	"net/http"
	"os"

	"github.com/steveyegge/beads/issueops"
)

type bdpShowHit struct {
	Ref      bdpRef      `json:"ref"`
	Resource bdpIssueRep `json:"resource"`
}

type bdpMissingRef struct {
	Ref bdpRef `json:"ref"`
}

type bdpShowResult struct {
	Found   []bdpShowHit    `json:"found"`
	Missing []bdpMissingRef `json:"missing"`
}

// The Go package service computes a subgraph property for molecules and
// epics. Both the unprojected package read and its projection use the same
// value. The independent Core resource GET has no selector support.
func (s *Server) proposedSubgraph(r *http.Request, id string) (map[string]any, error) {
	graph, err := s.bdpDesiredGraph(r, id)
	if err != nil {
		return nil, err
	}
	nodes := make([]bdpIssueRep, 0, len(graph.Issues))
	for _, issue := range graph.Issues {
		nodes = append(nodes, proposedIssueRep(issue))
	}
	return map[string]any{"nodes": nodes, "edges": graph.Dependencies}, nil
}

// bdpShowMany resolves stdlib/show in a single batch. Read each id once,
// then replay the original refs to retain order, scope and duplicates.
func (s *Server) bdpShowMany(r *http.Request, c *bdpPkgCall) (any, error) {
	if c.has("select") {
		var selector struct{ Include, Omit, Expand []string }
		if err := c.decode("select", &selector); err != nil {
			return nil, err
		}
		if os.Getenv("BD_EXPERIMENTAL_PROPOSED") != "1" || len(selector.Include) != 1 || selector.Include[0] != "/body/subgraph" || len(selector.Omit) != 0 || len(selector.Expand) != 0 {
			return nil, bdpInvalid("select", "unsupported show projection")
		}
	}
	if c.has("asOf") {
		return nil, bdpInvalid("asOf", "this scope is unversioned")
	}
	var refs []bdpRef
	if err := c.decode("refs", &refs); err != nil {
		return nil, err
	}
	var current bool
	if err := c.decode("current", &current); err != nil {
		return nil, err
	}
	result := bdpShowResult{Found: []bdpShowHit{}, Missing: []bdpMissingRef{}}
	if current {
		if len(refs) > 0 {
			return nil, bdpInvalid("current", "supply current or refs, not both")
		}
		actor, err := bdpActor(r)
		if err != nil {
			return nil, err
		}
		q, err := s.querier(r)
		if err != nil {
			return nil, err
		}
		id, err := issueops.FindCurrentIssue(r.Context(), q, actor)
		if err != nil {
			return nil, err
		}
		if id == "" {
			return result, nil
		}
		refs = []bdpRef{{ID: id}}
	}
	if len(refs) == 0 {
		return nil, bdpInvalid("refs", "supply at least one ref or current")
	}
	ids := make([]string, 0, len(refs))
	seen := make(map[string]bool)
	for i, ref := range refs {
		if !ref.local(c.base) || ref.ID == "" || ref.Rev != "" {
			return nil, bdpInvalid("refs", "item %d must name a local id without a revision", i)
		}
		if !seen[ref.ID] {
			ids = append(ids, ref.ID)
			seen[ref.ID] = true
		}
	}
	byID := make(map[string]bdpIssueRep, len(ids))
	if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
		// A native detail view also needs annotations and both edge directions.
		// Collect them here, preserving ShowResult's per-ref missing semantics.
		reader, err := s.reader(r)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			row, err := reader.Get(r.Context(), issueops.GetRequest{ID: id, IncludeComments: true, IncludeDependents: true})
			if errors.Is(err, issueops.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			rep := proposedIssueRep(&row.Issue)
			body := rep.Body
			body["revision"] = row.Revision
			body["labels"] = row.Labels
			body["dependencies"] = row.Dependencies
			body["dependents"] = row.Dependents
			body["comments"] = row.Comments
			body["dependencyCount"] = row.DependencyCount
			body["dependentCount"] = row.DependentCount
			body["commentCount"] = row.CommentCount
			body["parent"] = row.Parent
			body["gatedBy"] = row.GatedBy
			body["unresolvableDependencies"] = row.UnresolvableDependencies
			body["unresolvableDependents"] = row.UnresolvableDependents
			body["epicTotalChildren"] = row.EpicTotalChildren
			body["epicClosedChildren"] = row.EpicClosedChildren
			body["epicCloseable"] = row.EpicCloseable
			if rep.Type == "issue/molecule" || rep.Type == "issue/epic" {
				graph, err := s.proposedSubgraph(r, id)
				if err != nil {
					return nil, err
				}
				body["subgraph"] = graph
			}
			if c.has("select") {
				projected := map[string]any{}
				if graph, ok := body["subgraph"]; ok {
					projected["subgraph"] = graph
				}
				rep = bdpIssueRep{ID: rep.ID, Type: rep.Type, Body: projected}
			}
			byID[id] = rep
		}
	} else {
		getter, err := s.batchGetter(r)
		if err != nil {
			return nil, err
		}
		batch, err := getter.GetMany(r.Context(), issueops.GetManyRequest{IDs: ids})
		if err != nil {
			return nil, err
		}

		for _, is := range batch.Issues {
			if is != nil {
				byID[is.ID] = bdpRepOf(is)
			}
		}

	}
	for _, ref := range refs {
		if rep, ok := byID[ref.ID]; ok {
			result.Found = append(result.Found, bdpShowHit{Ref: ref, Resource: rep})
		} else {
			result.Missing = append(result.Missing, bdpMissingRef{Ref: ref})
		}
	}
	return result, nil
}
