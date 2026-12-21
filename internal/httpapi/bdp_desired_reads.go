package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/steveyegge/beads/internal/storage/depid"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
	"github.com/steveyegge/beads/memoryops"
)

// The local catalog narrows each operation to the read-only parameters
// implemented here. In particular, ready never accepts claim.
func init() {
	bdpServedOps["issue/claimNext"] = (*Server).bdpDesiredClaimNext
	for _, path := range []string{"issue/mol/active", "issue/mol/show", "issue/mol/current", "stdlib/export", "issue/orphansRead", "issue/show", "stdlib/list", "stdlib/children", "stdlib/search", "stdlib/query", "issue/blocked", "issue/readyRead", "issue/dep/list", "issue/dep/tree", "issue/dep/cycles"} {
		bdpServedOps[path] = (*Server).bdpDesiredRead
	}
}

func (c *bdpPkgCall) desiredReadID(name string) (string, error) {
	var ref bdpRef
	if err := c.decode(name, &ref); err != nil {
		return "", err
	}
	if !ref.local(c.base) || ref.ID == "" || ref.Rev != "" {
		return "", bdpInvalid(name, "expected a local, unversioned issue")
	}
	return ref.ID, nil
}

func (s *Server) bdpDesiredRead(r *http.Request, c *bdpPkgCall) (any, error) {
	ctx := r.Context()
	var limit *int
	if err := c.decode("limit", &limit); err != nil {
		return nil, err
	}
	if limit != nil && *limit < 0 {
		return nil, bdpInvalid("limit", "must be nonnegative")
	}
	var id string
	if c.has("ref") {
		var err error
		id, err = c.localID()
		if err != nil {
			return nil, err
		}
	}
	switch c.op.Path {
	case "issue/mol/active":
		var agent string
		if err := c.decode("agent", &agent); err != nil {
			return nil, err
		}
		reader, err := s.reader(r)
		if err != nil {
			return nil, err
		}
		mol, err := s.desiredGraphReader(r)
		if err != nil {
			return nil, err
		}
		ids, err := issueops.ActiveMoleculeIDs(ctx, reader, *mol, agent)
		if err != nil {
			return nil, err
		}
		graphs := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			graph, err := issueops.LoadMolecule(ctx, *mol, id)
			if err != nil {
				return nil, err
			}
			graphs = append(graphs, map[string]any{"root": graph.Root, "issues": graph.Issues, "dependencies": graph.Dependencies})
		}
		return graphs, nil
	case "issue/mol/show", "issue/mol/current":
		graph, err := s.bdpDesiredGraph(r, id)
		if err != nil {
			return nil, err
		}
		return map[string]any{"root": graph.Root, "issues": graph.Issues, "dependencies": graph.Dependencies}, nil
	case "issue/ready":
		return s.proposedReady(r, c, limit)
	case "issue/orphans":
		if c.has("fix") || c.has("where") {
			return nil, bdpInvalid("orphans", "unsupported write or filter")
		}
		return s.bdpDesiredOrphanCandidates(r, c)
	case "issue/orphansRead":
		return s.bdpDesiredOrphanCandidates(r, c)
	case "stdlib/export":
		return s.bdpDesiredExport(r, c, limit)
	case "issue/show":
		req := issueops.GetRequest{ID: id}
		if err := c.decode("briefDeps", &req.BriefDeps); err != nil {
			return nil, err
		}
		var thread, refs bool
		if err := c.decode("thread", &thread); err != nil {
			return nil, err
		}
		if err := c.decode("relations", &refs); err != nil {
			return nil, err
		}
		if refs || thread {
			rel, err := s.relations(r)
			if err != nil {
				return nil, err
			}
			if thread {
				return s.desiredThread(r, rel, id)
			}
			rows, err := rel.Related(ctx, issueops.RelatedRequest{ID: id, Direction: issueops.RelationIn})
			if rows == nil {
				rows = []*issueops.RelatedIssue{}
			}
			return rows, err
		}
		if err := c.decode("includeComments", &req.IncludeComments); err != nil {
			return nil, err
		}
		if err := c.decode("includeDependents", &req.IncludeDependents); err != nil {
			return nil, err
		}
		reader, err := s.reader(r)
		if err != nil {
			return nil, err
		}
		return reader.Get(ctx, req)
	case "stdlib/list", "stdlib/children", "stdlib/search":
		if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
			return s.proposedList(r, c, limit)
		}
		req := issueops.ListRequest{}
		if err := c.decode("options", &req); err != nil {
			return nil, err
		}
		if c.has("parent") {
			parent, err := c.desiredReadID("parent")
			if err != nil {
				return nil, err
			}
			req.ParentID, req.Status = parent, "all"
		}
		if c.has("text") {
			var text string
			if err := c.decode("text", &text); err != nil {
				return nil, err
			}
			if !c.has("options") {
				req = issueops.SearchListRequest(text)
			} else {
				req.Query = text
			}
		}
		req.Limit = limit
		reader, err := s.reader(r)
		if err != nil {
			return nil, err
		}
		page, err := desiredFilteredList(r, c, reader, req)
		if err != nil {
			return nil, err
		}
		return s.desiredPage(r, c, page)
	case "stdlib/query":
		if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
			return s.proposedList(r, c, limit)
		}
		req := issueops.QueryRequest{}
		if err := c.decode("options", &req); err != nil {
			return nil, err
		}
		req.Limit = limit
		if err := c.decode("q", &req.Expression); err != nil {
			return nil, err
		}
		q, err := s.querier(r)
		if err != nil {
			return nil, err
		}
		page, err := q.Query(ctx, req)
		if err != nil {
			return nil, err
		}
		return s.desiredPage(r, c, page)
	case "issue/blocked":
		if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" && len(c.args) > 0 {
			return nil, bdpInvalid("blocked", "unsupported filter or flag check")
		}
		if c.has("ids") {
			var ids []string
			if err := c.decode("ids", &ids); err != nil {
				return nil, err
			}
			var raw bool
			if err := c.decode("raw", &raw); err != nil {
				return nil, err
			}
			ann, err := s.blockingAnnotator(r)
			if err != nil {
				return nil, err
			}
			if raw {
				ann = desiredRawFlags{ann}
			}
			return issueops.BlockedFlags(ctx, ann, ids)
		}
		if c.has("raw") {
			return nil, bdpInvalid("raw", "requires ids")
		}
		var req issueops.BlockedRequest
		if err := c.decode("options", &req); err != nil {
			return nil, err
		}
		lister, err := s.blockedLister(r)
		if err != nil {
			return nil, err
		}
		result, err := lister.ListBlocked(ctx, req)
		if err != nil {
			return nil, err
		}
		if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
			return proposedBlockedRows(result.Items), nil
		}
		return result.Items, nil
	case "issue/readyRead":
		if c.has("mol") {
			if limit != nil {
				return nil, bdpInvalid("limit", "molecule steps cannot be paged")
			}
			mol, err := c.desiredReadID("mol")
			if err != nil {
				return nil, err
			}
			return s.bdpDesiredMoleculeReady(r, mol)
		}
		reader, err := s.reader(r)
		if err != nil {
			return nil, err
		}
		req := issueops.ReadyRequest{Sort: "priority"}
		if err := c.decode("options", &req); err != nil {
			return nil, err
		}
		req.Limit = limit
		var gated, explain bool
		if err := c.decode("gated", &gated); err != nil {
			return nil, err
		}
		if err := c.decode("explain", &explain); err != nil {
			return nil, err
		}
		if gated || explain {
			unlimited := 0
			req = issueops.ReadyRequest{Sort: "priority", Limit: &unlimited}
		}
		page, err := reader.Ready(ctx, req)
		if err != nil {
			return nil, err
		}
		if explain {
			return s.desiredExplanation(r, page)
		}
		if gated {
			return s.desiredGated(r, reader, page)
		}
		out, err := s.desiredPage(r, c, page)
		if err != nil {
			return nil, err
		}
		if result, ok := out.(map[string]any); ok && len(page.Items) == 0 && c.has("decorate") {
			reporter, err := s.statsReporter(r)
			if err != nil {
				return nil, err
			}
			stats, err := reporter.Stats(ctx, issueops.StatsRequest{})
			if err != nil {
				return nil, err
			}
			lister, err := s.blockedLister(r)
			if err != nil {
				return nil, err
			}
			blocked, err := lister.ListBlocked(ctx, issueops.BlockedRequest{ParentID: req.ParentID, Labels: req.Labels, LabelsAny: req.LabelsAny, ExcludeLabels: req.ExcludeLabels})
			if err != nil {
				return nil, err
			}
			result["summary"], result["blocked"] = stats.Summary, blocked.Items
		}
		if result, ok := out.(map[string]any); ok && page.HasMore {
			counter, err := s.readyCounter(r)
			if err != nil {
				return nil, err
			}
			req.Limit, req.Offset = nil, 0
			count, err := counter.CountReady(ctx, req)
			if err != nil {
				return nil, err
			}
			result["total"] = count.Total
		}
		return out, nil
	case "issue/dep/list":
		var refs []bdpRef
		if err := c.decode("refs", &refs); err != nil {
			return nil, err
		}
		if len(refs) == 0 {
			return nil, bdpInvalid("refs", "supply local issue IDs")
		}
		ids := make([]string, len(refs))
		for i, ref := range refs {
			if ref.ID == "" || ref.Rev != "" || !ref.local(c.base) {
				return nil, bdpInvalid("refs", "supply local unversioned issues")
			}
			ids[i] = ref.ID
		}
		direction := "down"
		if err := c.decode("direction", &direction); err != nil {
			return nil, err
		}
		req := issueops.RelatedRequest{ID: refs[0].ID, Direction: issueops.RelationOut}
		proposed := bdpCatalog().Pack == "proposed"
		if proposed && len(ids) != 1 {
			return nil, bdpFail("capability-not-supported", "issue/dep/list requires one anchor")
		}
		var kind string
		if err := c.decode("type", &kind); err != nil {
			return nil, err
		}
		if kind != "" {
			req.Types = []types.DependencyType{types.DependencyType(kind)}
		}
		switch direction {
		case "down":
			if len(ids) > 1 {
				edges, err := s.edgeReader(r)
				if err != nil {
					return nil, err
				}
				result, err := edges.ReadEdges(ctx, issueops.EdgeReadRequest{IDs: ids, Types: req.Types})
				if err != nil {
					return nil, err
				}
				return result.Anchors, nil
			}
		case "up":
			req.Direction = issueops.RelationIn
		default:
			return nil, bdpInvalid("direction", "expected up or down")
		}
		relations, err := s.relations(r)
		if err != nil {
			return nil, err
		}
		if proposed {
			part, err := relations.Related(ctx, req)
			if err != nil {
				return nil, err
			}
			return proposedDependencyRows(c, req, part)
		}
		rows := []*issueops.RelatedIssue{}
		for _, anchor := range ids {
			req.ID = anchor
			part, err := relations.Related(ctx, req)
			if err != nil {
				return nil, err
			}
			rows = append(rows, part...)
		}
		return rows, nil
	case "issue/dep/tree":
		walker, err := s.treeWalker(r)
		if err != nil {
			return nil, err
		}
		req := issueops.WalkTreeRequest{RootID: id, Direction: issueops.TreeDown, MaxDepth: 50}
		for name, dst := range map[string]any{"direction": &req.Direction, "maxDepth": &req.MaxDepth, "status": &req.Status, "maxRows": &req.MaxRows, "maxRowsSource": &req.MaxRowsSource} {
			if err := c.decode(name, dst); err != nil {
				return nil, err
			}
		}
		var reverse bool
		if err := c.decode("reverse", &reverse); err != nil {
			return nil, err
		}
		if reverse {
			if c.has("direction") && req.Direction != issueops.TreeUp {
				return nil, bdpInvalid("reverse", "conflicts with direction")
			}
			req.Direction = issueops.TreeUp
		}
		tree, err := walker.WalkTree(ctx, req)
		if err == nil && bdpCatalog().Pack == "proposed" {
			rows := make([]proposedDependencyNode, 0, len(tree.Nodes))
			for _, n := range tree.Nodes {
				row := proposedDependencyNode{
					Issue: proposedIssueRep(&n.Issue), Depth: n.Depth, Edge: n.EdgeFromParent,
					Truncated: n.Truncated, Repeated: n.Deduped,
				}
				if n.ParentID != "" {
					row.Parent = &bdpRepID{ID: n.ParentID}
				}
				rows = append(rows, row)
			}
			return rows, nil
		}
		return tree.Nodes, err
	case "issue/dep/cycles":
		detector, err := s.cycleDetector(r)
		if err != nil {
			return nil, err
		}
		var req issueops.DetectCyclesRequest
		if err := c.decode("includeTracks", &req.IncludeTracks); err != nil {
			return nil, err
		}
		report, err := detector.DetectCycles(ctx, req)
		if err == nil && bdpCatalog().Pack == "proposed" {
			// The CLI requests the complete walk so its rendering cap never
			// changes the number of cycles reported.
			count := 50
			if limit != nil {
				count = *limit
			}
			if count == 0 || count > len(report.Cycles) {
				count = len(report.Cycles)
			}
			cycles := make([][]bdpRepID, count)
			for i, cycle := range report.Cycles[:count] {
				for _, member := range cycle.Members {
					cycles[i] = append(cycles[i], bdpRepID{ID: member.ID})
				}
			}
			return cycles, nil
		}
		return report.Cycles, err
	}
	return nil, bdpInvalid("operation", "unknown read")
}

type proposedDependencyNode struct {
	Issue     bdpIssueRep          `json:"issue"`
	Depth     int                  `json:"depth"`
	Parent    *bdpRepID            `json:"parent,omitempty"`
	Edge      types.DependencyType `json:"edge,omitempty"`
	Truncated bool                 `json:"truncated,omitempty"`
	Repeated  bool                 `json:"repeated,omitempty"`
}

// Dependency bodies are open. Expand the opposite endpoint as related
// alongside the two canonical references so bd can render the same snapshot.
func proposedDependencyRows(c *bdpPkgCall, req issueops.RelatedRequest, rows []*issueops.RelatedIssue) ([]bdpIssueRep, error) {
	var predicate bdpResourcePredicate
	if c.has("where") {
		var err error
		predicate, err = parseResourcePredicate(c.raw("where"))
		if err != nil {
			return nil, err
		}
	}
	result := make([]bdpIssueRep, 0, len(rows))
	for _, row := range rows {
		if !row.DependencyType.IsWellKnown() {
			return nil, bdpFail("capability-not-supported", "custom dependency type %q", row.DependencyType)
		}
		source, target := req.ID, row.ID
		if req.Direction == issueops.RelationIn {
			source, target = target, source
		}
		edge := bdpIssueRep{
			ID: bdpRepID{ID: depid.New(source, target)}, Type: "issue/" + string(row.DependencyType),
			Body: map[string]any{
				"source": bdpRepID{ID: source}, "target": bdpRepID{ID: target},
				"related": proposedIssueRep(&row.Issue),
			},
		}
		if predicate != nil {
			fields, err := bdpGeneric(edge)
			if err != nil {
				return nil, err
			}
			if !predicate(fields) {
				continue
			}
		}
		result = append(result, edge)
	}
	return result, nil
}

func (s *Server) bdpDesiredGraph(r *http.Request, id string) (*issueops.MoleculeGraph, error) {
	mol, err := s.desiredGraphReader(r)
	if err != nil {
		return nil, err
	}
	return issueops.LoadMolecule(r.Context(), *mol, id)
}
func (s *Server) desiredGraphReader(r *http.Request) (*issueops.MoleculeReader, error) {
	getter, err := s.batchGetter(r)
	if err != nil {
		return nil, err
	}
	relations, err := s.relations(r)
	if err != nil {
		return nil, err
	}
	edges, err := s.edgeReader(r)
	if err != nil {
		return nil, err
	}
	return &issueops.MoleculeReader{BatchGetter: getter, Relations: relations, EdgeReader: edges}, nil
}
func (s *Server) bdpDesiredMoleculeReady(r *http.Request, id string) (any, error) {
	graph, err := s.bdpDesiredGraph(r, id)
	if err != nil {
		return nil, err
	}
	view := issueops.MoleculeViewOf(graph)
	type step struct {
		Issue *issueops.Issue            `json:"issue"`
		Info  *issueops.MoleculeStepInfo `json:"parallel_info"`
		Group string                     `json:"parallel_group,omitempty"`
	}
	var steps []step
	for _, row := range view.Ready {
		info := view.Analysis.Steps[row.ID]
		steps = append(steps, step{Issue: row, Info: info, Group: info.ParallelGroup})
	}
	return map[string]any{"molecule_id": id, "molecule_title": view.Graph.Root.Title, "total_steps": view.Analysis.TotalSteps, "ready_steps": len(steps), "steps": steps, "parallel_groups": view.Analysis.ParallelGroups}, nil
}

// proposedExport frames the hydrated rows as Core ExportRecord values.
// This unversioned scope cannot resume a truncated backup.
func (s *Server) proposedExport(r *http.Request, c *bdpPkgCall, limit *int, reader issueops.Reader, edges issueops.EdgeReader) (any, error) {
	if limit != nil && *limit > 0 {
		return nil, bdpInvalid("limit", "partial exports are unavailable")
	}
	var include, noMemories, revisions, scrub bool
	for name, dest := range map[string]*bool{"includeMemories": &include, "noMemories": &noMemories, "revisions": &revisions, "scrub": &scrub} {
		if err := c.decode(name, dest); err != nil {
			return nil, err
		}
	}
	if revisions || scrub {
		return nil, bdpInvalid("export", "revision export and server-side scrubbing are unavailable")
	}
	var predicate bdpResourcePredicate
	if c.has("where") {
		var err error
		predicate, err = parseResourcePredicate(c.raw("where"))
		if err != nil {
			return nil, err
		}
	}
	var excluded []string
	if err := c.decode("excludeOwner", &excluded); err != nil {
		return nil, err
	}
	settings, err := s.workspaceConfig(r)
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"export.exclude_owners", "export.exclude_owner"} {
		entry, err := settings.GetSetting(r.Context(), issueops.GetSettingRequest{Key: key})
		if err != nil {
			return nil, err
		}
		owners := []string{entry.Value}
		if key == "export.exclude_owners" {
			owners = strings.Split(entry.Value, ",")
		}
		for _, o := range owners {
			if o = strings.TrimSpace(o); o != "" {
				excluded = append(excluded, o)
			}
		}
	}
	begin := map[string]any{"kind": "export-begin", "scope": bdpBase(r), "cursor": "0"}
	if predicate != nil || len(excluded) > 0 {
		begin["filtered"] = true
	}
	if s.cfg.EventsJournalEnabled {
		journal, err := s.eventsJournalCursor(r)
		if err != nil {
			return nil, err
		}
		head, err := journal.ReadEventsJournalPage(r.Context(), math.MaxInt64, 1)
		if err != nil {
			return nil, err
		}
		begin["cursor"] = fmt.Sprint(head.Head)
		begin["changeOrdinal"] = head.Head
	}
	rows, err := issueops.ReadExport(r.Context(), reader, edges, issueops.ExportRequest{All: true})
	if err != nil {
		return nil, err
	}
	records := []any{begin}
	for _, row := range rows {
		if contains(excluded, row.Issue.CreatedBy) {
			continue
		}
		rep := proposedIssueRep(row.Issue)
		rep.Body["dependencyCount"] = row.DependencyCount
		rep.Body["dependentCount"] = row.DependentCount
		rep.Body["commentCount"] = row.CommentCount
		if predicate != nil {
			g, err := bdpGeneric(rep)
			if err != nil {
				return nil, err
			}
			if !predicate(g) {
				continue
			}
		}
		records = append(records, rep)
	}
	if include && !noMemories {
		mem, err := s.memories(r)
		if err != nil {
			return nil, err
		}
		result, err := mem.List(r.Context(), memoryops.ListRequest{})
		if err != nil {
			return nil, err
		}
		keys := make([]string, 0, len(result.Memories))
		for key := range result.Memories {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			records = append(records, bdpIssueRep{ID: bdpRepID{ID: key}, Type: "memory/memory", Body: map[string]any{"body": result.Memories[key]}})
		}
	}
	return append(records, bdpExportEnd{Kind: "export-end", Count: len(records) - 1}), nil
}

func (s *Server) bdpDesiredExport(r *http.Request, c *bdpPkgCall, limit *int) (any, error) {
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	edges, err := s.edgeReader(r)
	if err != nil {
		return nil, err
	}
	if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
		return s.proposedExport(r, c, limit, reader, edges)
	}
	var req issueops.ExportRequest
	var includeMemories bool
	if err := c.decode("all", &req.All); err != nil {
		return nil, err
	}
	if err := c.decode("includeInfra", &req.IncludeInfra); err != nil {
		return nil, err
	}
	if err := c.decode("includeMemories", &includeMemories); err != nil {
		return nil, err
	}
	rows, err := issueops.ReadExport(r.Context(), reader, edges, req)
	if err != nil {
		return nil, err
	}
	settings, err := s.workspaceConfig(r)
	if err != nil {
		return nil, err
	}
	owners := map[string]string{}
	for _, key := range []string{"export.exclude_owners", "export.exclude_owner"} {
		entry, err := settings.GetSetting(r.Context(), issueops.GetSettingRequest{Key: key})
		if err != nil {
			return nil, err
		}
		owners[key] = entry.Value
	}
	if c.has("where") {
		filter, err := bdpParseFilter("where", c.raw("where"))
		if err != nil {
			return nil, err
		}
		selected := rows[:0]
		for _, row := range rows {
			rep, err := bdpGeneric(bdpRepOf(row.Issue))
			if err != nil {
				return nil, err
			}
			if filter.match(rep, bdpSupertypes) {
				selected = append(selected, row)
			}
		}
		rows = selected
	}
	if limit != nil && *limit > 0 && len(rows) > *limit {
		rows = rows[:*limit]
	}
	out := map[string]any{"rows": rows, "settings": owners}
	if includeMemories {
		mem, err := s.memories(r)
		if err != nil {
			return nil, err
		}
		result, err := mem.List(r.Context(), memoryops.ListRequest{})
		if err != nil {
			return nil, err
		}
		out["memories"] = result.Memories
	}
	return out, nil
}

func (s *Server) bdpDesiredOrphanCandidates(r *http.Request, c *bdpPkgCall) (any, error) {
	settings, err := s.workspaceConfig(r)
	if err != nil {
		return nil, err
	}
	prefix, err := settings.GetSetting(r.Context(), issueops.GetSettingRequest{Key: "issue_prefix"})
	if err != nil {
		return nil, err
	}
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	unlimited := 0
	var labels, anyLabels []string
	if err := c.decode("labels", &labels); err != nil {
		return nil, err
	}
	if err := c.decode("labelsAny", &anyLabels); err != nil {
		return nil, err
	}
	candidates := []*issueops.Issue{}
	for _, status := range []string{"open", "in_progress"} {
		req := issueops.ListRequest{Status: status, Limit: &unlimited, IncludeAllTypes: true, SkipCounts: true, Labels: labels, LabelsAny: anyLabels}
		page, err := reader.List(r.Context(), req)
		if err != nil {
			return nil, err
		}
		if page.HasMore {
			return nil, bdpFail("limit-exceeded", "incomplete orphan candidate set")
		}
		for _, row := range page.Items {
			candidates = append(candidates, row.Issue)
		}
	}
	if c.op.Path == "issue/orphans" {
		out := make([]bdpIssueRep, 0, len(candidates))
		for _, is := range candidates {
			rep := proposedIssueRep(is)
			rep.Body["issuePrefix"] = prefix.Value
			out = append(out, rep)
		}
		return out, nil
	}
	return map[string]any{"prefix": prefix.Value, "candidates": candidates}, nil
}

func init() {
	for _, path := range []string{"issue/mol/burn", "issue/mol/squash", "issue/mol/distillGraph"} {
		bdpServedOps[path] = (*Server).bdpDesiredMolecule
	}
}

func (s *Server) bdpDesiredMolecule(r *http.Request, c *bdpPkgCall) (any, error) {
	proposedBurn := c.op.Path == "issue/mol/burn" && os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1"
	var id string
	var target bdpRef
	if proposedBurn {
		var refs []bdpRef
		if err := c.decode("refs", &refs); err != nil {
			return nil, err
		}
		if len(refs) != 1 || !refs[0].local(c.base) || refs[0].ID == "" || refs[0].Rev != "" {
			return nil, bdpInvalid("refs", "supply one local molecule without a revision")
		}
		target = refs[0]
		id = target.ID
	} else {
		var err error
		id, err = c.localID()
		if err != nil {
			return nil, err
		}
	}
	if c.op.Path == "issue/mol/distillGraph" {
		var name string
		if err := c.decode("name", &name); err != nil {
			return nil, err
		}
		if name == "" {
			return nil, bdpInvalid("name", "expected formula name")
		}
		graph, err := s.bdpDesiredGraph(r, id)
		if err != nil {
			return nil, err
		}
		return map[string]any{"name": name, "graph": map[string]any{"root": graph.Root, "issues": graph.Issues, "dependencies": graph.Dependencies}}, nil
	}
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	graph, err := s.bdpDesiredGraph(r, id)
	if err != nil {
		return nil, err
	}
	switch c.op.Path {
	case "issue/mol/squash":
		var keep bool
		var summary string
		if err := c.decode("keepChildren", &keep); err != nil {
			return nil, err
		}
		if err := c.decode("summary", &summary); err != nil {
			return nil, err
		}
		var ids []string
		for _, row := range graph.Issues {
			if row.ID != id && row.Ephemeral {
				ids = append(ids, row.ID)
			}
		}
		if len(ids) == 0 {
			if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
				return proposedIssueRep(graph.Root), nil
			}
			return map[string]any{"molecule_id": id, "digest_id": "", "squashed_ids": nil, "squashed_count": 0, "deleted_count": 0, "kept_children": false}, nil
		}
		// BatchApplier can atomically create, parent and close the digest. It
		// cannot delete children or promote the root in that same transaction.
		if !keep || graph.Root.Ephemeral {
			return nil, bdpFail("capability-not-supported", "connected squash requires a persistent root and --keep-children")
		}
		if summary == "" {
			return nil, bdpInvalid("summary", "missing generated or supplied digest")
		}
		digest := &types.Issue{Title: "Digest: " + graph.Root.Title, Description: summary, Priority: graph.Root.Priority, IssueType: types.TypeTask}
		key := issueops.Ref{Key: "digest"}
		plan := issueops.ApplyBatchRequest{Actor: actor, Items: []issueops.ApplyItem{
			{Kind: issueops.ItemCreate, Create: &issueops.CreateItem{Key: key.Key, Issue: digest}},
			{Kind: issueops.ItemDepAdd, DepAdd: &issueops.DepAddItem{Source: key, Target: issueops.Ref{ID: id}, Type: types.DepParentChild}},
			{Kind: issueops.ItemClose, Close: &issueops.CloseItem{Target: key, Force: true, Reason: fmt.Sprintf("Squashed from %d wisps", len(ids))}},
		}}
		applier, err := s.batchApplier(r)
		if err != nil {
			return nil, err
		}
		var reader issueops.Reader
		if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
			reader, err = s.reader(r)
			if err != nil {
				return nil, err
			}
		}
		result, err := applier.ApplyBatch(r.Context(), plan)
		if err != nil {
			return nil, err
		}
		if reader != nil {
			row, err := reader.Get(r.Context(), issueops.GetRequest{ID: result.Keys[key.Key]})
			if err != nil {
				return nil, err
			}
			rep := proposedIssueRep(&row.Issue)
			refs := make([]bdpRef, 0, len(ids))
			for _, child := range ids {
				refs = append(refs, bdpRef{ID: child})
			}
			rep.Body["squashed"] = refs
			return rep, nil
		}
		return map[string]any{"molecule_id": id, "digest_id": result.Keys[key.Key], "squashed_ids": ids, "squashed_count": len(ids), "deleted_count": 0, "kept_children": true}, nil
	case "issue/mol/burn":
		var force bool
		if err := c.decode("force", &force); err != nil {
			return nil, err
		}
		var yes bool
		if proposedBurn {
			if graph.Root.IssueType != types.TypeMolecule {
				return nil, bdpInvalid("refs", "expected a molecule")
			}
			if err := c.decode("yes", &yes); err != nil {
				return nil, err
			}
		}
		if !force && !yes {
			return nil, bdpInvalid("force", "explicit confirmation required")
		}
		ids := make([]string, 0, len(graph.Issues))
		for _, row := range graph.Issues {
			if !graph.Root.Ephemeral || row.Ephemeral {
				ids = append(ids, row.ID)
			}
		}
		deleter, err := s.deleter(r)
		if err != nil {
			return nil, err
		}
		result, err := deleter.Delete(r.Context(), issueops.DeleteRequest{IDs: ids, Actor: actor, Force: true})
		if err != nil {
			return nil, err
		}
		report := map[string]any{"deleted": ids, "deleted_count": result.Deleted, "dependencies_removed": result.Dependencies, "labels_removed": result.Labels, "events_removed": result.Events, "references_updated": result.ReferencesUpdated, "orphaned_issues": result.Orphaned, "deleted_ids": result.DeletedIDs}
		if graph.Root.Ephemeral {
			report = map[string]any{"molecule_id": id, "deleted_ids": ids, "deleted_count": result.Deleted}
		}
		if proposedBurn {
			retired := make([]bdpRef, 0, len(result.DeletedIDs))
			for _, deleted := range result.DeletedIDs {
				retired = append(retired, bdpRef{ID: deleted})
			}
			if graph.Root.Ephemeral {
				report["deleted_ids"] = result.DeletedIDs
			}
			outcomes := []map[string]any{{"ref": target, "status": "deleted", "retired": retired}}
			return bdpAnnotatedResult{Value: outcomes, Metadata: map[string]any{"beads.burn": report}}, nil
		}
		return report, nil
	}
	return nil, bdpInvalid("operation", "unknown molecule operation")
}

func (s *Server) proposedReady(r *http.Request, c *bdpPkgCall, limit *int) (any, error) {
	for name := range c.args {
		switch name {
		case "limit", "mol", "sort", "includeDeferred", "plain":
		default:
			return nil, bdpInvalid(name, "unsupported ready argument")
		}
	}
	if c.has("mol") {
		// The default display options have no effect on the full molecule graph.
		var order string
		if err := c.decode("sort", &order); err != nil {
			return nil, err
		}
		if (limit != nil && *limit != 100) || (c.has("sort") && order != "priority") || c.has("plain") || c.has("includeDeferred") {
			return nil, bdpInvalid("mol", "molecule steps cannot be paged or filtered")
		}
		id, err := c.desiredReadID("mol")
		if err != nil {
			return nil, err
		}
		graph, err := s.bdpDesiredGraph(r, id)
		if err != nil {
			return nil, err
		}
		view := issueops.MoleculeViewOf(graph)
		out := make([]bdpIssueRep, 0, len(view.Ready))
		for _, step := range view.Ready {
			rep := proposedIssueRep(step)
			rep.Body["parallelInfo"] = view.Analysis.Steps[step.ID]
			out = append(out, rep)
		}
		// A ready set can be empty. Keep the shared summary independent of
		// the individual steps so it is always available, exactly once.
		summary := map[string]any{
			"moleculeId": id, "moleculeTitle": view.Graph.Root.Title,
			"totalSteps": view.Analysis.TotalSteps, "parallelGroups": view.Analysis.ParallelGroups,
		}
		return bdpAnnotatedResult{Value: out, Metadata: map[string]any{"beads.readyMolecule": summary}}, nil
	}
	req := issueops.ReadyRequest{Sort: "priority", Limit: limit}
	if err := c.decode("sort", &req.Sort); err != nil {
		return nil, err
	}
	if err := c.decode("includeDeferred", &req.IncludeDeferred); err != nil {
		return nil, err
	}
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	page, err := reader.Ready(r.Context(), req)
	if err != nil {
		return nil, err
	}
	return proposedRows(page, nil, nil)
}

func proposedBlockedRows(rows []*types.BlockedIssue) []map[string]any {
	result := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		refs := make([]bdpRef, 0, len(row.BlockedBy))
		for _, id := range row.BlockedBy {
			refs = append(refs, bdpRef{ID: id})
		}
		rep := proposedIssueRep(&row.Issue)
		rep.Body["blockedByCount"] = row.BlockedByCount
		result = append(result, map[string]any{"issue": rep, "blockedBy": refs})
	}
	return result
}

// proposedIssueRep adds the read-only Beads properties this scope
// can compute from the issue row alongside the normal Core properties.
func proposedIssueRep(is *types.Issue) bdpIssueRep {
	rep := bdpRepOf(is)
	if len(is.Dependencies) > 0 {
		rep.Body["dependencies"] = is.Dependencies
	}
	if len(is.Comments) > 0 {
		rep.Body["comments"] = is.Comments
	}
	if len(is.BondedFrom) > 0 {
		rep.Body["bondedFrom"] = is.BondedFrom
	}
	if is.SourceFormula != "" {
		rep.Body["sourceFormula"] = is.SourceFormula
	}
	if is.SourceLocation != "" {
		rep.Body["sourceLocation"] = is.SourceLocation
	}
	if is.CompactedAtCommit != nil {
		rep.Body["compactedAtCommit"] = is.CompactedAtCommit
	}
	if is.OriginalSize != 0 {
		rep.Body["originalSize"] = is.OriginalSize
	}
	if is.IsTemplate {
		rep.Body["isTemplate"] = true
	}
	if is.IsBlocked {
		rep.Body["isBlocked"] = true
	}
	if len(is.Labels) > 0 {
		rep.Body["labels"] = is.Labels
	}
	if is.MolType != "" {
		rep.Body["molType"] = is.MolType
	}
	if is.WispType != "" {
		rep.Body["wispType"] = is.WispType
	}
	if is.WorkType != "" {
		rep.Body["workType"] = is.WorkType
	}
	if is.StorageClass != "" {
		rep.Body["storageClass"] = is.StorageClass
	}
	if is.NoHistory {
		rep.Body["noHistory"] = true
	}
	if len(is.Metadata) > 0 {
		rep.Metadata = is.Metadata
	}
	return rep
}

// proposedList answers the caller's QueryExpr over unfiltered issue resources.
// Apply limit after matching. Core sort keys other than id require a more
// general comparator and must never be silently ignored.
func (s *Server) proposedList(r *http.Request, c *bdpPkgCall, limit *int) (any, error) {
	if c.has("select") {
		return nil, bdpInvalid("select", "projection is unavailable on this scope")
	}
	var order []struct {
		Field     []string
		Direction string
	}
	if err := c.decode("sort", &order); err != nil {
		return nil, err
	}
	unlimited := 0
	req := issueops.ListRequest{Limit: &unlimited, IncludeAllTypes: true, AllFlag: true}
	if len(order) > 0 {
		if len(order) != 1 || len(order[0].Field) != 2 || order[0].Field[0] != "id" || order[0].Field[1] != "id" {
			return nil, bdpInvalid("sort", "only the resource id is supported")
		}
		req.SortBy = "id"
		req.Reverse = order[0].Direction == "desc"
	}
	var predicate bdpResourcePredicate
	if c.has("where") {
		var err error
		predicate, err = parseResourcePredicate(c.raw("where"))
		if err != nil {
			return nil, err
		}
	}
	var rows issueops.IssuePage
	var err error
	if c.op.Path == "stdlib/query" {
		q := issueops.QueryRequest{IncludeClosed: true, Limit: &unlimited, SortBy: req.SortBy, Reverse: req.Reverse}
		if err := c.decode("q", &q.Expression); err != nil {
			return nil, err
		}
		querier, e := s.querier(r)
		if e != nil {
			return nil, e
		}
		rows, err = querier.Query(r.Context(), q)
	} else {
		switch c.op.Path {
		case "stdlib/search":
			if err := c.decode("text", &req.Query); err != nil {
				return nil, err
			}
			if err := c.decode("reverse", &req.Reverse); err != nil {
				return nil, err
			}
		case "stdlib/children":
			req.ParentID, err = c.desiredReadID("parent")
			if err != nil {
				return nil, err
			}
		}
		reader, e := s.reader(r)
		if e != nil {
			return nil, e
		}
		rows, err = reader.List(r.Context(), req)
	}
	if err != nil {
		return nil, err
	}
	if rows.HasMore {
		return nil, bdpFail("limit-exceeded", "incomplete listing")
	}
	result, err := proposedRows(rows, predicate, limit)
	if err != nil {
		return nil, err
	}
	if c.op.Path == "stdlib/list" && (limit == nil || *limit == 0) {
		if pattern := proposedPrunePattern(c.raw("where")); pattern != "" {
			role, err := s.sweeper(r)
			if err != nil {
				return nil, err
			}
			if role != nil {
				preview, err := role.Sweep(r.Context(), issueops.SweepRequest{
					Tier: issueops.SweepDurable, IDPattern: pattern, DryRun: true,
					ProtectLiveDependents: true, ProtectReferenced: true,
				})
				if err != nil {
					return nil, err
				}
				return bdpAnnotatedResult{Value: result, Metadata: map[string]any{"beads.prunePreview": preview}}, nil
			}
		}
	}
	return result, nil
}

// proposedPrunePattern recognizes only complete durable sweep scopes. A
// legacy typed wisp may have durable storage but belongs to purge, not prune.
func proposedPrunePattern(raw json.RawMessage) string {
	var expr struct {
		Kind string
		Of   []struct {
			Kind      string
			Condition json.RawMessage
		}
	}
	if json.Unmarshal(raw, &expr) != nil || expr.Kind != "all" || len(expr.Of) != 4 {
		return ""
	}
	var durable, closed, untyped bool
	var pattern string
	for _, term := range expr.Of {
		c, err := bdpParseCondition(term.Condition)
		if term.Kind != "cond" || err != nil {
			return ""
		}
		switch {
		case len(c.field) == 1 && c.field[0] == "storageClass":
			durable = c.kind == "compare" && c.op == "eq" && c.value == "durable"
		case len(c.field) == 2 && c.field[0] == "body" && c.field[1] == "status":
			closed = c.kind == "compare" && c.op == "eq" && c.value == "closed"
		case len(c.field) == 2 && c.field[0] == "body" && c.field[1] == "wispType":
			untyped = c.kind == "missing"
		case len(c.field) == 2 && c.field[0] == "id" && c.field[1] == "id" && c.kind == "matches" && c.using == "glob":
			pattern = c.pattern
		}
	}
	if !durable || !closed || !untyped {
		return ""
	}
	return pattern
}

func proposedRows(rows issueops.IssuePage, predicate bdpResourcePredicate, limit *int) ([]bdpIssueRep, error) {
	result := make([]bdpIssueRep, 0, len(rows.Items))
	for _, row := range rows.Items {
		rep := proposedIssueRep(row.Issue)
		// This scope serves authority-free, duck-typed issue resources. Add
		// list-specific computed properties alongside Core's issue properties.
		rep.Body["dependencyCount"] = row.DependencyCount
		rep.Body["dependentCount"] = row.DependentCount
		rep.Body["commentCount"] = row.CommentCount
		if row.CommentsOmitted != nil {
			rep.Body["commentsOmitted"] = *row.CommentsOmitted
		}
		if row.Parent != nil {
			rep.Body["parent"] = *row.Parent
		}
		if predicate != nil {
			g, err := bdpGeneric(rep)
			if err != nil {
				return nil, err
			}
			if !predicate(g) {
				continue
			}
		}
		result = append(result, rep)
		if limit != nil && *limit > 0 && len(result) == *limit {
			break
		}
	}
	return result, nil
}

type bdpResourcePredicate func(map[string]any) bool

func parseResourcePredicate(raw json.RawMessage) (bdpResourcePredicate, error) {
	return parseBoundPredicate(raw, 0, nil)
}

func parseBoundPredicate(raw json.RawMessage, depth int, s *Server) (bdpResourcePredicate, error) {
	if depth > 64 {
		return nil, bdpInvalid("where", "query expression is too deep")
	}
	var node struct {
		Kind      string
		Of        []json.RawMessage
		Expr      json.RawMessage
		Condition json.RawMessage
	}
	if err := json.Unmarshal(raw, &node); err != nil {
		return nil, bdpInvalid("where", "invalid query expression")
	}
	switch node.Kind {
	case "cond":
		condition, err := bdpParseCondition(node.Condition)
		if err != nil {
			return nil, bdpInvalid("where", "%v", err)
		}
		if s != nil {
			c := condition
			for c.kind == "not" {
				c = c.negated
			}
			if c.kind == "matches" && c.using == "regex" {
				return nil, stdlibRestriction("match-mode-unsupported")
			}
			filter := bdpFilter{condition}
			if err := s.bindGenericTypes(filter); err != nil {
				return nil, err
			}
			return func(rep map[string]any) bool { return s.bdpWorkspaceMatch(filter, rep) }, nil
		}
		return func(rep map[string]any) bool { return condition.match(rep, bdpSupertypes) }, nil
	case "not":
		child, err := parseBoundPredicate(node.Expr, depth+1, s)
		if err != nil {
			return nil, err
		}
		return func(rep map[string]any) bool { return !child(rep) }, nil
	case "all", "any":
		children := make([]bdpResourcePredicate, 0, len(node.Of))
		for _, v := range node.Of {
			p, err := parseBoundPredicate(v, depth+1, s)
			if err != nil {
				return nil, err
			}
			children = append(children, p)
		}
		all := node.Kind == "all"
		return func(rep map[string]any) bool {
			for _, p := range children {
				if p(rep) != all {
					return !all
				}
			}
			return all
		}, nil
	case "via":
		if s != nil {
			return nil, stdlibRestriction("query-capability-unsupported")
		}
		fallthrough
	default:
		return nil, bdpInvalid("where", "unsupported query expression %q", node.Kind)
	}
}

// Evaluate Core predicates before the offset and limit. The reader owns all
// native filters and ordering, including the ready predicate.
func desiredFilteredList(r *http.Request, c *bdpPkgCall, reader issueops.Reader, req issueops.ListRequest) (issueops.IssuePage, error) {
	var page issueops.IssuePage
	var hierarchy bool
	if err := c.decode("hierarchy", &hierarchy); err != nil {
		return page, err
	}
	if !hierarchy && !c.has("where") {
		return reader.List(r.Context(), req)
	}
	var where bdpFilter
	if c.has("where") {
		var err error
		where, err = bdpParseFilter("where", c.raw("where"))
		if err != nil {
			return page, err
		}
	}
	offset, limit := req.Offset, req.Limit
	if offset < 0 {
		return page, bdpInvalid("offset", "must be nonnegative")
	}
	unlimited := 0
	req.Limit = &unlimited
	req.Offset = 0
	page.Items = []*issueops.IssueWithCounts{}
	rootID := req.ParentID
	pending := []string{rootID}
	seen := map[string]bool{req.ParentID: true}
	if hierarchy && req.ParentID == "" {
		return page, bdpInvalid("hierarchy", "expected parent")
	}
	for len(pending) > 0 {
		req.ParentID, pending = pending[0], pending[1:]
		rows, err := reader.List(r.Context(), req)
		if err != nil {
			return page, err
		}
		if rows.HasMore {
			return page, bdpFail("limit-exceeded", "incomplete listing")
		}
		for _, row := range rows.Items {
			if row == nil || row.Issue == nil || seen[row.ID] {
				continue
			}
			seen[row.ID] = true
			if hierarchy {
				pending = append(pending, row.ID)
			}
			if where != nil {
				g, err := bdpGeneric(bdpRepOf(row.Issue))
				if err != nil {
					return page, err
				}
				if !where.match(g, bdpSupertypes) {
					continue
				}
			}
			if !hierarchy && offset > 0 {
				offset--
				continue
			}
			if !hierarchy && limit != nil && *limit > 0 && len(page.Items) == *limit {
				page.HasMore = true
				return page, nil
			}
			page.Items = append(page.Items, row)
		}
	}
	if hierarchy {
		parent, err := reader.Get(r.Context(), issueops.GetRequest{ID: rootID})
		if err != nil {
			return page, err
		}
		if len(page.Items) > 0 {
			parent.Issue.Labels = parent.Labels
			page.Items = append(page.Items, &issueops.IssueWithCounts{Issue: &parent.Issue})
		}
	}
	return page, nil
}

// For text output, hydrate the exact page's relationship annotations in
// the same call. JSON consumers do not pay for the extra role reads.
func (s *Server) desiredPage(r *http.Request, c *bdpPkgCall, page issueops.IssuePage) (any, error) {
	if !c.has("options") {
		return page.Items, nil
	}
	result := map[string]any{"items": page.Items, "hasMore": page.HasMore}
	var decorate bool
	if err := c.decode("decorate", &decorate); err != nil {
		return nil, err
	}
	if !decorate || len(page.Items) == 0 {
		return result, nil
	}
	ids := make([]string, 0, len(page.Items))
	for _, row := range page.Items {
		ids = append(ids, row.ID)
	}
	annotator, err := s.blockingAnnotator(r)
	if err != nil {
		return nil, err
	}
	blocking, err := annotator.AnnotateBlocking(r.Context(), issueops.BlockingRequest{IDs: ids})
	if err != nil {
		return nil, err
	}
	result["blocking"] = blocking
	edges, err := s.edgeReader(r)
	if err != nil {
		return nil, err
	}
	records, err := edges.ReadEdges(r.Context(), issueops.EdgeReadRequest{IDs: ids})
	if err != nil {
		return nil, err
	}
	byIssue := map[string][]*types.Dependency{}
	var targets []string
	seen := map[string]bool{}
	for _, a := range records.Anchors {
		byIssue[a.ID] = a.Edges
		for _, edge := range a.Edges {
			if edge != nil && (types.IsGateEdge(edge.Type) || edge.Type == types.DepParentChild) && !seen[edge.DependsOnID] {
				targets = append(targets, edge.DependsOnID)
				seen[edge.DependsOnID] = true
			}
		}
	}
	result["edges"] = byIssue
	if len(targets) > 0 {
		getter, err := s.batchGetter(r)
		if err != nil {
			return nil, err
		}
		rows, err := getter.GetMany(r.Context(), issueops.GetManyRequest{IDs: targets})
		if err != nil {
			return nil, err
		}
		if len(rows.Issues) > 0 {
			result["targets"] = rows.Issues
		}
	}
	return result, nil
}

type desiredRawFlags struct{ issueops.BlockingAnnotator }

func (a desiredRawFlags) AnnotateBlocking(ctx context.Context, req issueops.BlockingRequest) (issueops.BlockingResult, error) {
	req.IsBlockedColumn = true
	return a.BlockingAnnotator.AnnotateBlocking(ctx, req)
}

func (s *Server) bdpDesiredClaimNext(r *http.Request, c *bdpPkgCall) (any, error) {
	actor, err := bdpActorOr(r, "")
	if err != nil {
		return nil, err
	}
	var req issueops.ReadyRequest
	if err := c.decode("options", &req); err != nil {
		return nil, err
	}
	claimer, err := s.readyClaimer(r)
	if err != nil {
		return nil, err
	}
	result, err := claimer.ClaimNext(r.Context(), issueops.ClaimNextRequest{Actor: actor, Filter: req})
	if err != nil {
		return nil, err
	}
	if result.Claimed == nil {
		return []*types.IssueWithCounts{}, nil
	}
	return []*types.IssueWithCounts{result.Claimed}, nil
}

func (s *Server) desiredExplanation(r *http.Request, page issueops.IssuePage) (any, error) {
	ctx := r.Context()
	lister, err := s.blockedLister(r)
	if err != nil {
		return nil, err
	}
	blocked, err := lister.ListBlocked(ctx, issueops.BlockedRequest{})
	if err != nil {
		return nil, err
	}
	detector, err := s.cycleDetector(r)
	if err != nil {
		return nil, err
	}
	report, err := detector.DetectCycles(ctx, issueops.DetectCyclesRequest{})
	if err != nil {
		return nil, err
	}
	var cycles [][]*types.Issue
	for _, cycle := range report.Cycles {
		var members []*types.Issue
		for _, m := range cycle.Members {
			if m.Issue == nil {
				m.Issue = &types.Issue{ID: m.ID}
			}
			members = append(members, m.Issue)
		}
		cycles = append(cycles, members)
	}
	counts := map[string]*types.DependencyCounts{}
	var ids []string
	var issues []*types.Issue
	for _, row := range page.Items {
		ids = append(ids, row.ID)
		issues = append(issues, row.Issue)
		counts[row.ID] = &types.DependencyCounts{DependencyCount: row.DependencyCount, DependentCount: row.DependentCount}
	}
	deps := map[string][]*types.Dependency{}
	var targets []string
	for _, b := range blocked.Items {
		targets = append(targets, b.BlockedBy...)
	}
	if len(ids) > 0 {
		edges, err := s.edgeReader(r)
		if err != nil {
			return nil, err
		}
		records, err := edges.ReadEdges(ctx, issueops.EdgeReadRequest{IDs: ids})
		if err != nil {
			return nil, err
		}
		for _, a := range records.Anchors {
			deps[a.ID] = a.Edges
			for _, edge := range a.Edges {
				if edge != nil {
					targets = append(targets, edge.DependsOnID)
				}
			}
		}
	}
	blockers := map[string]*types.Issue{}
	if len(targets) > 0 {
		getter, err := s.batchGetter(r)
		if err != nil {
			return nil, err
		}
		rows, err := getter.GetMany(ctx, issueops.GetManyRequest{IDs: targets})
		if err != nil {
			return nil, err
		}
		for _, row := range rows.Issues {
			blockers[row.ID] = row
		}
	}
	return types.BuildReadyExplanation(issues, blocked.Items, counts, deps, blockers, cycles), nil
}

func (s *Server) desiredGated(r *http.Request, reader issueops.Reader, page issueops.IssuePage) (any, error) {
	ctx := r.Context()
	unlimited := 0
	gates, err := reader.List(ctx, issueops.ListRequest{Status: "closed", IssueType: "gate", IncludeGates: true, Limit: &unlimited})
	if err != nil {
		return nil, err
	}
	hooked, err := reader.List(ctx, issueops.ListRequest{Status: "hooked", IncludeAllTypes: true, Limit: &unlimited})
	if err != nil {
		return nil, err
	}
	getter, err := s.batchGetter(r)
	if err != nil {
		return nil, err
	}
	relations, err := s.relations(r)
	if err != nil {
		return nil, err
	}
	edges, err := s.edgeReader(r)
	if err != nil {
		return nil, err
	}
	mol := issueops.MoleculeReader{BatchGetter: getter, Relations: relations, EdgeReader: edges}
	ids := []string{}
	ready := map[string]*types.Issue{}
	for _, row := range page.Items {
		ready[row.ID] = row.Issue
		ids = append(ids, row.ID)
	}
	for _, row := range hooked.Items {
		ids = append(ids, row.ID)
	}
	roots, err := issueops.MoleculeRoots(ctx, mol, ids)
	if err != nil {
		return nil, err
	}
	taken := map[string]bool{"": true}
	for _, row := range hooked.Items {
		taken[row.ID] = true
		taken[roots[row.ID]] = true
	}
	out := []map[string]any{}
	for _, gate := range gates.Items {
		steps, err := relations.Related(ctx, issueops.RelatedRequest{ID: gate.ID, Direction: issueops.RelationIn})
		if err != nil {
			return nil, err
		}
		for _, step := range steps {
			root := roots[step.ID]
			if ready[step.ID] == nil || taken[root] {
				continue
			}
			detail, err := reader.Get(ctx, issueops.GetRequest{ID: root})
			if err != nil {
				return nil, err
			}
			taken[root] = true
			out = append(out, map[string]any{"molecule_id": root, "molecule_title": detail.Title, "closed_gate": gate.Issue, "ready_step": ready[step.ID]})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["molecule_id"].(string) < out[j]["molecule_id"].(string) })
	return out, nil
}

func (s *Server) desiredThread(r *http.Request, rel issueops.Relations, id string) (any, error) {
	ctx := r.Context()
	seen := map[string]bool{id: true}
	for {
		up, err := rel.Related(ctx, issueops.RelatedRequest{ID: id, Direction: issueops.RelationOut, Types: []types.DependencyType{types.DepRepliesTo}})
		if err != nil {
			return nil, err
		}
		if len(up) == 0 || seen[up[0].ID] {
			break
		}
		id = up[0].ID
		seen[id] = true
	}
	getter, err := s.batchGetter(r)
	if err != nil {
		return nil, err
	}
	roots, err := getter.GetMany(ctx, issueops.GetManyRequest{IDs: []string{id}})
	if err != nil {
		return nil, err
	}
	if len(roots.Issues) != 1 {
		return nil, issueops.ErrNotFound
	}
	messages := roots.Issues
	replies := map[string]string{}
	seen = map[string]bool{id: true}
	for i := 0; i < len(messages); i++ {
		rows, err := rel.Related(ctx, issueops.RelatedRequest{ID: messages[i].ID, Direction: issueops.RelationIn, Types: []types.DependencyType{types.DepRepliesTo}})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if seen[row.ID] {
				continue
			}
			seen[row.ID] = true
			replies[row.ID] = messages[i].ID
			messages = append(messages, &row.Issue)
		}
	}
	return map[string]any{"root": messages[0], "messages": messages, "repliesTo": replies}, nil
}
