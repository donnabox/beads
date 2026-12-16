package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/audit"
	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	storageops "github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/ui"
	"github.com/steveyegge/beads/internal/uimd"
	"github.com/steveyegge/beads/internal/workapi"
	"github.com/steveyegge/beads/issueops"
)

var desiredReadPaths = map[string]bool{
	"issue/mol/show": true, "issue/mol/current": true, "stdlib/export": true, "issue/orphansRead": true,
	"issue/show": true, "stdlib/list": true, "stdlib/children": true, "stdlib/search": true, "stdlib/query": true,
	"issue/blocked": true, "issue/readyRead": true, "issue/dep/list": true, "issue/dep/tree": true, "issue/dep/cycles": true,
}

func desiredLimit(path string) int {
	switch path {
	case "issue/readyRead":
		return workapi.DefaultReadyLimit
	case "stdlib/search":
		return 50
	case "stdlib/query":
		return unflaggedLimit(workapi.DefaultQueryLimit)
	default:
		return unflaggedLimit(workapi.DefaultListLimit)
	}
}

// Build the independent parser from the experimental signatures. The native
// commands below have their own positional arguments and flag defaults.
func addDesiredReads(top *cobra.Command, c *bdpcatalog.Catalog, run asbuiltRunner) error {
	for path := range desiredReadPaths {
		op := c.Op(path)
		if op == nil || !op.Safe || op.CLI == "" {
			return fmt.Errorf("missing read operation %s", path)
		}
		leaf := top
		for _, seg := range strings.Fields(op.CLI) {
			leaf = asbuiltChild(leaf, seg, path)
		}
		leaf.Short = op.About
		leaf.Args = cobra.NoArgs
		var positional *bdpcatalog.Parameter
		for _, p := range op.Params {
			switch p.Name {
			case "scope", "includeComments", "includeDependents", "options", "where", "decorate", "hierarchy", "gated", "explain", "ids", "raw", "briefDeps", "thread", "relations", "type", "maxDepth", "status", "maxRows", "maxRowsSource", "includeTracks", "all", "includeInfra", "includeMemories", "labels", "labelsAny":
			case "limit":
				if path == "stdlib/export" {
					continue
				}
				leaf.Flags().IntP("limit", "n", desiredLimit(path), p.About)
			case "direction":
				if path == "issue/dep/tree" {
					continue
				}
				leaf.Flags().String("direction", "down", p.About)
			case "refs":
				positional = p
				leaf.Args = cobra.ExactArgs(1)
			case "mol":
				leaf.Flags().String("mol", "", p.About)
			default:
				if !p.Required || positional != nil {
					return fmt.Errorf("unexpected %s parameter %s", path, p.Name)
				}
				positional = p
				leaf.Args = cobra.ExactArgs(1)
				if p.Type == "text" || p.Type == "string" {
					leaf.Args = cobra.MinimumNArgs(1)
				}
			}
		}
		if path == "issue/mol/current" {
			leaf.Args = cobra.MaximumNArgs(1)
		}
		if path == "issue/dep/list" {
			leaf.Args = cobra.MinimumNArgs(1)
		}
		if path == "issue/show" || path == "stdlib/search" {
			leaf.Args = cobra.ArbitraryArgs
		}
		leaf.RunE = func(cmd *cobra.Command, argv []string) error {
			if t, ok := asdesiredTarget(); ok {
				switch path {
				case "issue/mol/current", "issue/mol/show", "issue/dep/list", "issue/dep/tree", "issue/dep/cycles", "stdlib/export", "issue/orphansRead", "issue/show", "issue/readyRead", "issue/blocked", "stdlib/list", "stdlib/children", "stdlib/search", "stdlib/query":
					return nativeDesiredRead(t, cmd, path, argv)
				}
			}
			// The standalone binder only supports catalog arguments.
			if changed := bdpChangedFlags(cmd, "limit", "direction", "mol"); len(changed) > 0 {
				return fmt.Errorf("%s requires a connected workspace for %v", path, changed)
			}
			var args []wire.CallArgument
			if positional != nil && len(argv) > 0 {
				var value any = strings.Join(argv, " ")
				if strings.HasPrefix(positional.Type, "ref<") || positional.Name == "refs" {
					ref, err := wire.ParseRef(argv[0])
					if err != nil {
						return err
					}
					value = ref
					if positional.Name == "refs" {
						value = []wire.Ref{ref}
					}
				}
				args = append(args, wire.CallArgument{Name: positional.Name, Value: value})
			}
			if op.Param("direction") != nil && cmd.Flags().Changed("direction") {
				direction, _ := cmd.Flags().GetString("direction")
				args = append(args, arg("direction", direction))
			}
			if op.Param("mol") != nil && cmd.Flags().Changed("mol") {
				id, _ := cmd.Flags().GetString("mol")
				ref, err := wire.ParseRef(id)
				if err != nil {
					return err
				}
				args = append(args, wire.CallArgument{Name: "mol", Value: ref})
			}
			if op.Param("limit") != nil && (!cmd.Flags().Changed("mol") || cmd.Flags().Changed("limit")) {
				n, _ := cmd.Flags().GetInt("limit")
				args = append(args, wire.CallArgument{Name: "limit", Value: n})
			}
			return run(path, args)
		}
	}
	return addDesiredMolecules(top, c, run)
}

func nativeDesiredRead(t httpclient.Target, cmd *cobra.Command, path string, argv []string) error {
	switch path {
	case "issue/mol/current", "issue/mol/show":
		return desiredMolView(t, cmd, path, argv)
	case "stdlib/list", "stdlib/children", "stdlib/search", "stdlib/query":
		return desiredCollection(t, cmd, path, argv)
	case "issue/dep/list", "issue/dep/tree", "issue/dep/cycles":
		return desiredDepRead(t, cmd, path, argv)
	case "stdlib/export":
		return desiredExport(t, cmd)
	case "issue/orphansRead":
		return desiredOrphans(t, cmd)
	case "issue/readyRead":
		return desiredReady(t, cmd)
	case "issue/blocked":
		return desiredBlocked(t, cmd)
	case "issue/show":
		if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" || len(argv) != 1 || len(bdpChangedFlags(cmd)) != 0 {
			return desiredShow(t, cmd, argv)
		}
	}

	if len(argv) != 1 {
		return HandleErrorRespectJSON("%s requires one issue id", path)
	}
	for name := range bdpChangedFlags(cmd) {
		return HandleErrorRespectJSON("%s does not support --%s", path, name)
	}
	return runAsdesiredIssueRef(rootCtx, t, path, argv[0], false)
}
func printDesiredRead(path string, data json.RawMessage) error {
	switch path {
	case "issue/orphansRead":
		var in desiredOrphanCandidates
		if err := json.Unmarshal(data, &in); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		rows, err := findOrphanedIssuesWithProvider(".", &in)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return reportOrphans(rows, false, false)
	case "stdlib/export":
		var src desiredExportSource
		if err := json.Unmarshal(data, &src); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return runExportFromSource(rootCtx, &src)
	case "issue/mol/show", "issue/mol/current":
		var graph issueops.MoleculeGraph
		if err := json.Unmarshal(data, &graph); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		graph.IssueMap = make(map[string]*types.Issue, len(graph.Issues))
		for _, issue := range graph.Issues {
			graph.IssueMap[issue.ID] = issue
		}
		if path == "issue/mol/show" {
			return showMolecule(&MoleculeSubgraph{Root: graph.Root, Issues: graph.Issues, Dependencies: graph.Dependencies, IssueMap: graph.IssueMap})
		}
		return outputJSON([]*MoleculeProgress{moleculeProgressOf(issueops.MoleculeViewOf(&graph))})
	}
	if path != "issue/show" {
		return printDesiredJSONValue(data)
	}
	if jsonOutput {
		return outputJSON([]json.RawMessage{data})
	}
	var row types.IssueDetails
	if err := json.Unmarshal(data, &row); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return renderDesiredShow(&row, &showProxiedInput{})
}
func renderDesiredShow(row *types.IssueDetails, in *showProxiedInput) error {
	issue := &row.Issue
	gates := types.GatesHolding(issue, row.Dependencies)
	fmt.Println(formatIssueHeaderWithGates(issue, gates))
	fmt.Println(formatIssueMetadataWithGates(issue, gates))
	if in.head {
		printHeadNotes(issue.Notes)
	} else {
		for _, field := range []struct{ heading, value string }{
			{"DESCRIPTION", issue.Description}, {"DESIGN", issue.Design}, {"NOTES", issue.Notes}, {"ACCEPTANCE CRITERIA", issue.AcceptanceCriteria},
		} {
			if field.value != "" {
				fmt.Printf("\n%s\n%s\n", ui.RenderBold(field.heading), uimd.RenderMarkdown(field.value))
			} else if field.heading == "DESCRIPTION" {
				fmt.Printf("\n%s\n  %s\n", ui.RenderBold(field.heading), ui.RenderMuted("(none)"))
			}
		}
	}
	if len(row.Labels) > 0 {
		fmt.Printf("\n%s %s\n", ui.RenderBold("LABELS:"), strings.Join(row.Labels, ", "))
	}
	if meta := formatIssueCustomMetadata(issue); meta != "" {
		fmt.Printf("\n%s\n", meta)
	}
	seen := make(map[string]*types.IssueWithDependencyMetadata)
	for _, sec := range groupDepSections(row.Dependencies, true, seen) {
		printDepSection(sec)
	}
	for _, sec := range groupDepSections(row.Dependents, false, seen) {
		printDepSection(sec)
		if sec.Type == types.DepParentChild && issue.IssueType == types.TypeEpic {
			printEpicChildProgress(sec.Deps)
		}
	}
	printRelatedSection(seen)
	format := func(t time.Time) string {
		if in.localTime {
			t = t.Local()
		}
		return t.Format("2006-01-02 15:04")
	}
	printComments(row.Comments, in.commentsTail, format, issue.ID)
	if in.head {
		printHeadTrailer(issue, len(row.Comments), in.commentsTail, false)
	}
	if in.longMode {
		fmt.Print(formatIssueLongExtras(issue, format))
	}
	fmt.Println()
	return nil
}

// Orphan detection combines the workspace's open set with local commits.
type desiredOrphanCandidates struct {
	Prefix     string         `json:"prefix"`
	Candidates []*types.Issue `json:"candidates"`
}

func (in *desiredOrphanCandidates) GetOpenIssues(context.Context) ([]*types.Issue, error) {
	return in.Candidates, nil
}
func (in *desiredOrphanCandidates) GetIssuePrefix() string {
	if prefix := config.GetString("issue-prefix"); prefix != "" {
		return prefix
	}
	if in.Prefix == "" {
		return "bd"
	}
	return in.Prefix
}

// Hydrate the normal JSONL renderer entirely from the one package reply.
// Reuse the role source's in-memory relation and plane projections only.
type desiredExportSource struct {
	Memories map[string]string `json:"memories"`
	roleExportSource
	Rows     []issueops.ExportRow `json:"rows"`
	Settings map[string]string    `json:"settings"`
}

func (src *desiredExportSource) ExportIssues(_ context.Context, req issueops.ExportRequest) ([]*types.Issue, error) {
	src.rows = make(map[string]issueops.ExportRow, len(src.Rows))
	issues := make([]*types.Issue, 0, len(src.Rows))
	for _, row := range src.Rows {
		src.rows[row.Issue.ID] = row
		issues = append(issues, row.Issue)
	}
	return issues, nil
}
func (src *desiredExportSource) GetConfig(_ context.Context, key string) (string, error) {
	return src.Settings[key], nil
}
func (src *desiredExportSource) ExportMemories(context.Context) (map[string]string, error) {
	return src.Memories, nil
}
func (*desiredExportSource) GetInfraTypes(context.Context) map[string]bool { return nil }

func addDesiredMolecules(top *cobra.Command, c *bdpcatalog.Catalog, run asbuiltRunner) error {
	for _, path := range []string{"issue/mol/burn", "issue/mol/squash", "issue/mol/distillGraph"} {
		op := c.Op(path)
		if op == nil || op.Safe == asdesiredWrite(path) || op.Param("ref") == nil {
			return fmt.Errorf("unexpected molecule signature for %s", path)
		}
		leaf := top
		for _, seg := range strings.Fields(op.CLI) {
			leaf = asbuiltChild(leaf, seg, path)
		}
		leaf.Short = op.About
		leaf.Args = cobra.ExactArgs(1)
		if p := op.Param("force"); p != nil {
			leaf.Flags().Bool("force", false, p.About)
		}
		if op.Param("name") != nil {
			leaf.Args = cobra.RangeArgs(1, 2)
		}
		leaf.RunE = func(cmd *cobra.Command, argv []string) error {
			if t, ok := asdesiredTarget(); ok {
				return nativeDesiredMolecule(t, cmd, path, argv)
			}
			ref, err := wire.ParseRef(argv[0])
			if err != nil {
				return err
			}
			args := []wire.CallArgument{arg("ref", ref)}
			if op.Param("name") != nil {
				if len(argv) < 2 {
					return fmt.Errorf("distilling with a default name requires a connected workspace")
				}
				args = append(args, arg("name", argv[1]))
			}
			if op.Param("force") != nil {
				force, _ := cmd.Flags().GetBool("force")
				if !force {
					return fmt.Errorf("mol burn requires --force")
				}
				args = append(args, arg("force", force))
			}
			return run(path, args)
		}
	}
	return nil
}

// proposedSquash receives the unchanged root when there was nothing to
// squash, or the digest with its source children when a digest was created.
func proposedSquash(t httpclient.Target, cmd *cobra.Command, ref wire.Ref) error {
	CheckReadonly("mol squash")
	actor := currentActor()
	if actor == "" || t.ExpectProjectID == "" {
		return HandleErrorRespectJSON("squash requires a verified project and actor")
	}
	args := []wire.CallArgument{arg("ref", ref)}
	keep, _ := cmd.Flags().GetBool("keep-children")
	summary, _ := cmd.Flags().GetString("summary")
	if keep {
		args = append(args, arg("keepChildren", true))
	}
	if summary != "" {
		args = append(args, arg("summary", summary))
	}
	raw, err := desiredViewCall(rootCtx, t, "issue/mol/squash", args, actor)
	if err != nil {
		return err
	}
	var rep proposedIssueResource
	if err := json.Unmarshal(raw, &rep); err != nil || rep.ID.ID == "" || rep.Body == nil {
		return HandleErrorRespectJSON("invalid squash representation")
	}
	result := SquashResult{MoleculeID: ref.ID}
	if rep.ID.ID != ref.ID {
		var refs []wire.Ref
		if !keep || json.Unmarshal(rep.Body["squashed"], &refs) != nil || len(refs) == 0 {
			return HandleErrorRespectJSON("missing squash digest sources")
		}
		for _, source := range refs {
			if source.ID == "" || source.Pinned() {
				return HandleErrorRespectJSON("invalid squash source")
			}
			result.SquashedIDs = append(result.SquashedIDs, source.ID)
		}
		result.KeptChildren = true
		result.SquashedCount = len(refs)
		result.DigestID = rep.ID.ID
		commandDidWrite.Store(true)
	} else if !jsonOutput {
		fmt.Fprintf(cmd.OutOrStdout(), "No ephemeral children found for molecule %s\n", ref.ID)
		return nil
	}
	return renderSquashResult(&result)
}

// The standard outcome identifies retired resources. Native burn also
// reports related rows deleted, carried separately in Reply metadata.
func proposedBurn(t httpclient.Target, cmd *cobra.Command, ref wire.Ref) error {
	CheckReadonly("mol burn")
	force, _ := cmd.Flags().GetBool("force")
	yes, _ := cmd.Flags().GetBool("yes")
	if !force && !yes {
		return HandleErrorRespectJSON("mol burn requires --force or --yes")
	}
	if !jsonOutput {
		return HandleErrorRespectJSON("proposed mol burn requires --json")
	}
	actor := currentActor()
	if actor == "" || t.ExpectProjectID == "" {
		return HandleErrorRespectJSON("burn requires a verified project and actor")
	}
	args := []wire.CallArgument{arg("refs", []wire.Ref{ref}), arg("force", true)}
	var meta map[string]json.RawMessage
	raw, err := desiredViewCallWithMetadata(rootCtx, t, "issue/mol/burn", args, actor, &meta)
	if err != nil {
		return err
	}
	var outcomes []struct {
		Ref     wire.Ref
		Status  string
		Retired []wire.Ref
	}
	if json.Unmarshal(raw, &outcomes) != nil || len(outcomes) != 1 || outcomes[0].Ref != ref || outcomes[0].Status != "deleted" {
		return HandleErrorRespectJSON("missing or unsuccessful molecule deletion outcome")
	}
	report := meta["beads.burn"]
	var result BurnResult
	if json.Unmarshal(report, &result) != nil || result.DeletedCount == 0 || result.DeletedCount != len(outcomes[0].Retired) || len(result.DeletedIDs) != result.DeletedCount {
		return HandleErrorRespectJSON("molecule deleted but the server returned an incomplete deletion report")
	}
	for i, v := range outcomes[0].Retired {
		if v.ID == "" || v.Pinned() || v.ID != result.DeletedIDs[i] {
			return HandleErrorRespectJSON("molecule deleted but the report disagrees with retired resources")
		}
	}
	return printDesiredMolecule("issue/mol/burn", ref.ID, args, report)
}

func nativeDesiredMolecule(t httpclient.Target, cmd *cobra.Command, path string, argv []string) error {
	if len(argv) != 1 && !(path == "issue/mol/distillGraph" && len(argv) == 2) {
		return HandleErrorRespectJSON("expected one molecule id")
	}
	ref, err := wire.ParseRef(argv[0])
	if err != nil || ref.Pinned() || ref.ID == "" {
		return HandleErrorRespectJSON("expected an unversioned molecule id")
	}
	args := []wire.CallArgument{arg("ref", ref)}
	dry, _ := cmd.Flags().GetBool("dry-run")
	if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" && !dry {
		switch path {
		case "issue/mol/squash":
			return proposedSquash(t, cmd, ref)
		case "issue/mol/burn":
			return proposedBurn(t, cmd, ref)
		}
	}
	if dry || path == "issue/mol/distillGraph" {
		if os.Getenv("BD_EXPERIMENTAL_PROPOSED") != "1" && path == "issue/mol/distillGraph" && len(argv) == 2 && jsonOutput && len(bdpChangedFlags(cmd)) == 0 {
			return runAsdesired(rootCtx, t, path, append(args, arg("name", argv[1])), false)
		}
		graph, err := desiredMolGraph(t, "issue/mol/show", ref)
		if err != nil {
			return err
		}
		sub := desiredMolTemplate(graph)
		switch path {
		case "issue/mol/distillGraph":
			in := gatherMolDistillInput(cmd, argv)
			if strings.ContainsAny(in.formulaNameArg, "/\\") {
				return HandleErrorRespectJSON("invalid formula name")
			}
			return distillSubgraph(ref.ID, sub, in)
		case "issue/mol/burn":
			if graph.Root.Ephemeral {
				count := 0
				for _, row := range graph.Issues {
					if row.Ephemeral {
						count++
					}
				}
				return previewDesiredWispBurn(ref.ID, sub, count)
			}
			return previewDesiredPersistentBurn(ref.ID, sub, len(graph.Issues))
		case "issue/mol/squash":
			in := gatherMolSquashInput(cmd, argv)
			children := wispChildrenOf(sub)
			if len(children) == 0 {
				if jsonOutput {
					return outputJSON(SquashResult{MoleculeID: ref.ID})
				}
				fmt.Printf("No ephemeral children found for molecule %s\n", ref.ID)
				return nil
			}
			renderSquashDryRun(ref.ID, sub, children, in.keepChildren)
			return nil
		}
	}
	if path == "issue/mol/burn" {
		force, _ := cmd.Flags().GetBool("force")
		yes, _ := cmd.Flags().GetBool("yes")
		if !force && !yes {
			return HandleErrorRespectJSON("mol burn requires --force")
		}
		args = append(args, arg("force", true))
	}
	if path == "issue/mol/squash" {
		in := gatherMolSquashInput(cmd, argv)
		if in.keepChildren {
			args = append(args, arg("keepChildren", true))
			if in.summary == "" {
				graph, err := desiredMolGraph(t, "issue/mol/show", ref)
				if err != nil {
					return err
				}
				children := wispChildrenOf(desiredMolTemplate(graph))
				if len(children) > 0 {
					in.summary = generateDigest(graph.Root, children)
				}
			}
		}
		if in.summary != "" {
			args = append(args, arg("summary", in.summary))
		}
	}
	return runAsdesired(rootCtx, t, path, args, false)
}

func printDesiredMolecule(path, id string, args []wire.CallArgument, value json.RawMessage) error {
	switch path {
	case "issue/mol/burn":
		var result BurnResult
		if err := json.Unmarshal(value, &result); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if result.DeletedCount == 0 || len(result.DeletedIDs) != result.DeletedCount {
			return HandleErrorRespectJSON("invalid molecule deletion count")
		}
		found := false
		for _, deleted := range result.DeletedIDs {
			if deleted == id {
				found = true
			}
		}
		if !found {
			return HandleErrorRespectJSON("burn did not delete the requested root")
		}
		commandDidWrite.Store(true)
		commandDeletedIssueIDs.add(result.DeletedIDs...)
		return printDesiredJSONValue(value)
	case "issue/mol/squash":
		var result SquashResult
		if err := json.Unmarshal(value, &result); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if result.MoleculeID != id {
			return HandleErrorRespectJSON("unexpected squash root")
		}
		if result.SquashedCount != 0 {
			if result.DigestID == "" || !result.KeptChildren || result.DeletedCount != 0 || len(result.SquashedIDs) != result.SquashedCount {
				return HandleErrorRespectJSON("invalid squash result")
			}
			commandDidWrite.Store(true)
		}
		return renderSquashResult(&result)
	default:
		var result struct {
			Name  string
			Graph issueops.MoleculeGraph
		}
		if err := json.Unmarshal(value, &result); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		// Only the explicitly requested local name can select the destination.
		var name string
		for _, a := range args {
			if a.Name == "name" {
				name, _ = a.Value.(string)
			}
		}
		if name == "" || strings.ContainsAny(name, "/\\") || name != result.Name || result.Graph.Root == nil || result.Graph.Root.ID != id {
			return HandleErrorRespectJSON("invalid distillation result")
		}
		graph := result.Graph
		sub := &TemplateSubgraph{Root: graph.Root, Issues: graph.Issues, Dependencies: graph.Dependencies, IssueMap: make(map[string]*types.Issue)}
		for _, issue := range graph.Issues {
			sub.IssueMap[issue.ID] = issue
		}
		return distillSubgraph(id, sub, molDistillInput{epicID: id, formulaNameArg: name})
	}
}

// RawMessage is a byte slice, so outputJSON would mistake every object for
// an array and skip the native schema_version field.
func printDesiredJSONValue(raw json.RawMessage) error {
	if len(raw) > 0 && raw[0] == '{' {
		var object map[string]json.RawMessage
		if err := json.Unmarshal(raw, &object); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return outputJSON(object)
	}
	return outputJSON(raw)
}

type desiredCollectionPage struct {
	Total    int                            `json:"total"`
	Summary  *types.Statistics              `json:"summary"`
	Blocked  []*types.BlockedIssue          `json:"blocked"`
	Items    []*types.IssueWithCounts       `json:"items"`
	HasMore  bool                           `json:"hasMore"`
	Edges    map[string][]*types.Dependency `json:"edges"`
	Targets  []*types.Issue                 `json:"targets"`
	Blocking issueops.BlockingResult        `json:"blocking"`
}

// proposedPrunePreview asks for the entire durable closed cohort. Only the
// server can account for incoming references, retained types and live edges.
func proposedPrunePreview(t httpclient.Target, cmd *cobra.Command, words []string) error {
	dry, _ := cmd.Flags().GetBool("dry-run")
	pattern, _ := cmd.Flags().GetString("pattern")
	if len(words) != 0 || !dry || pattern == "" || len(bdpChangedFlags(cmd, "pattern", "dry-run", "json")) != 0 {
		return HandleErrorRespectJSON("proposed prune requires --dry-run --pattern <glob> without additional sweep options")
	}
	cond := func(c bdproute.Condition) any {
		return map[string]any{"kind": "cond", "condition": c}
	}
	where := map[string]any{"kind": "all", "of": []any{
		cond(bdproute.Condition{"kind": "compare", "field": []string{"storageClass"}, "op": "eq", "value": "durable"}),
		cond(bdproute.Condition{"kind": "compare", "field": []string{"body", "status"}, "op": "eq", "value": "closed"}),
		cond(bdproute.Condition{"kind": "missing", "field": []string{"body", "wispType"}}),
		cond(bdproute.Condition{"kind": "matches", "field": []string{"id", "id"}, "pattern": pattern, "using": "glob"}),
	}}
	var meta map[string]json.RawMessage
	raw, err := desiredViewCallWithMetadata(rootCtx, t, "stdlib/list", []wire.CallArgument{arg("scope", nil), arg("limit", 0), arg("where", where)}, "", &meta)
	if err != nil {
		return err
	}
	var rows []proposedIssueResource
	var preview issueops.SweepResult
	report := meta["beads.prunePreview"]
	if json.Unmarshal(raw, &rows) != nil || json.Unmarshal(report, &preview) != nil || !preview.DryRun || preview.RetainIDs || preview.Remaining != 0 {
		return HandleErrorRespectJSON("server did not return a complete protected prune preview")
	}
	ids := make(map[string]bool, len(rows))
	for _, row := range rows {
		var issue types.Issue
		if row.decode(&issue) != nil || issue.Status != types.StatusClosed || row.StorageClass != "durable" || issue.WispType != "" || ids[issue.ID] || !workapi.MatchesSweepPattern(pattern, issue.ID) {
			return HandleErrorRespectJSON("invalid durable closed issue in prune preview")
		}
		ids[issue.ID] = true
	}
	skip := preview.Skipped
	if preview.Swept+skip.Pinned+skip.Referenced+skip.LiveDependent+skip.RetentionRequired+skip.UnknownClosedAt != len(ids) {
		return HandleErrorRespectJSON("prune preview counts disagree with listed issues")
	}
	for _, id := range preview.ReferencedIDs {
		if !ids[id] {
			return HandleErrorRespectJSON("prune preview references an unlisted issue")
		}
	}
	return printLifecycle("issue/prunePreview", report, wire.Ref{}, nil, []wire.CallArgument{arg("dryRun", true), arg("pattern", pattern)})
}

// proposedListArgs spells the native list defaults as a QueryExpr. A caller
// omitting where at the service receives all resources, including closed ones.
func proposedListArgs(cmd *cobra.Command, path string, in listInput, args []wire.CallArgument) ([]wire.CallArgument, error) {
	if extra := bdpChangedFlags(cmd, "query", "long", "limit", "id", "sort", "reverse", "status", "state", "all", "type", "assignee", "no-assignee", "skip-labels", "include-all-types", "include-gates", "include-templates", "include-infra", "include-ephemeral", "output-mode", "format", "json", "where", "priority", "priority-min", "priority-max", "label", "label-any", "exclude-label", "watch", "pretty", "flat", "no-pager"); len(extra) > 0 {
		return nil, HandleErrorRespectJSON("unsupported proposed list flags: %v", extra)
	}
	var terms []any
	add := func(c bdproute.Condition, negative bool) {
		term := map[string]any{"kind": "cond", "condition": c}
		if negative {
			term = map[string]any{"kind": "not", "expr": term}
		}
		terms = append(terms, term)
	}
	compare := func(field, op string, value any, negative bool) {
		add(bdproute.Condition{"kind": "compare", "field": strings.Split(field, "."), "op": op, "value": value}, negative)
	}
	if len(args) > 0 && args[0].Name == "where" {
		conditions, _ := args[0].Value.([]bdproute.Condition)
		for _, cond := range conditions {
			add(cond, false)
		}
	}
	if in.Status != "" && in.Status != "all" {
		compare("body.status", "in", strings.Split(in.Status, ","), false)
	} else if !in.AllFlag && in.Status == "" {
		compare("body.status", "in", []string{"closed", "pinned"}, true)
	}
	if !in.AllFlag && in.Status != "pinned" && in.Status != "hooked" {
		compare("body.pinned", "eq", true, true)
	}
	cfg := workapi.ListConfig{}
	if !in.IncludeAllTypes {
		if !in.IncludeTemplates {
			compare("body.isTemplate", "eq", true, true)
		}
		if !in.IncludeGates && in.IssueType != "gate" {
			compare("type", "eq", "issue/gate", true)
		}
		if !in.IncludeInfra && !cfg.IsInfra(in.IssueType) {
			var excluded []string
			for _, t := range cfg.InfraTypes() {
				excluded = append(excluded, "issue/"+t)
			}
			compare("type", "in", excluded, true)
			if !in.IncludeEphemeral {
				compare("storageClass", "eq", "ephemeral", true)
			}
		}
	}
	if in.IDFilter != "" {
		compare("id.id", "in", strings.Split(in.IDFilter, ","), false)
	}
	if in.IssueType != "" {
		compare("type", "eq", "issue/"+in.IssueType, false)
	}
	if in.NoAssignee {
		add(bdproute.Condition{"kind": "missing", "field": []string{"body", "assignee"}}, false)
	} else if in.Assignee != "" {
		compare("body.assignee", "eq", in.Assignee, false)
	}
	if in.Priority != nil {
		compare("body.priority", "eq", *in.Priority, false)
	}
	if in.PriorityMin != nil {
		compare("body.priority", "ge", *in.PriorityMin, false)
	}
	if in.PriorityMax != nil {
		compare("body.priority", "le", *in.PriorityMax, false)
	}
	for _, label := range in.Labels {
		add(bdproute.Condition{"kind": "contains", "field": []string{"body", "labels"}, "value": label}, false)
	}
	for _, label := range in.ExcludeLabels {
		add(bdproute.Condition{"kind": "contains", "field": []string{"body", "labels"}, "value": label}, true)
	}
	if len(in.LabelsAny) > 0 {
		add(bdproute.Condition{"kind": "contains-any", "field": []string{"body", "labels"}, "values": in.LabelsAny}, false)
	}
	var param wire.CallArgument
	if len(args) > 0 {
		param = args[0]
	}
	args = []wire.CallArgument{arg("scope", nil)}
	if path == "stdlib/children" {
		args = append(args, param)
	}
	if len(terms) > 0 {
		args = append(args, arg("where", map[string]any{"kind": "all", "of": terms}))
	}
	if path == "stdlib/children" {
		return args, nil
	}
	if path == "stdlib/search" {
		args = append(args, param, arg("limit", in.effectiveLimit))
	}
	if in.SortBy != "" || in.Reverse {
		if in.SortBy != "id" {
			return nil, HandleErrorRespectJSON("proposed list only supports explicit sorting by id")
		}
		dir := "asc"
		if in.Reverse {
			dir = "desc"
		}
		args = append(args, arg("sort", []map[string]any{{"field": []string{"id", "id"}, "direction": dir}}))
	}
	if path == "stdlib/search" {
		return args, nil
	}
	return append(args, arg("limit", in.effectiveLimit)), nil
}

func proposedQueryArgs(req issueops.QueryRequest) ([]wire.CallArgument, error) {
	if req.Offset != 0 || req.SortBy != "" || req.Reverse {
		return nil, HandleErrorRespectJSON("proposed query does not support offset or custom order")
	}
	plan, err := workapi.BuildQueryPlan(req)
	if err != nil {
		return nil, HandleErrorRespectJSON("%v", err)
	}
	args := []wire.CallArgument{arg("scope", nil), arg("q", req.Expression)}
	for _, excluded := range plan.Filter.ExcludeStatus {
		if excluded == types.StatusClosed {
			condition := bdproute.Condition{"kind": "compare", "field": []string{"body", "status"}, "op": "eq", "value": "closed"}
			args = append(args, arg("where", map[string]any{"kind": "not", "expr": map[string]any{"kind": "cond", "condition": condition}}))
			break
		}
	}
	if req.Limit != nil {
		args = append(args, arg("limit", *req.Limit))
	}
	return args, nil
}

type proposedIssueResource struct {
	bdpStreamResource
	StorageClass string
}

// decode converts Core envelope properties and the scope's camel-case
// computed issue fields to the native renderer's snake-case names.
func (res proposedIssueResource) decode(out any) error {
	typ, ok := strings.CutPrefix(res.typeName(), "issue/")
	if !ok || typ == "" || res.ID.ID == "" || res.Body == nil {
		return fmt.Errorf("expected an unprojected issue resource")
	}
	fields := make(map[string]any, len(res.Body)+5)
	for member, v := range res.Body {
		var name strings.Builder
		for _, c := range member {
			if c >= 'A' && c <= 'Z' {
				name.WriteByte('_')
				c += 'a' - 'A'
			}
			name.WriteRune(c)
		}
		if member == "timeout" {
			var duration string
			if err := json.Unmarshal(v, &duration); err != nil {
				return err
			}
			timeout, err := time.ParseDuration(strings.ToLower(strings.TrimPrefix(duration, "PT")))
			if err != nil {
				return err
			}
			fields["timeout"] = timeout
			continue
		}
		fields[name.String()] = v
	}
	fields["id"] = res.ID.ID
	fields["issue_type"] = typ
	if res.CreatedAt != "" {
		fields["created_at"] = res.CreatedAt
	}
	if len(res.Metadata) > 0 {
		fields["metadata"] = res.Metadata
	}
	if res.StorageClass == "ephemeral" {
		fields["ephemeral"] = true
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

// proposedListRows converts Core representations to the native list renderer.
func proposedListRows(raw json.RawMessage) ([]*types.IssueWithCounts, error) {
	var resources []proposedIssueResource
	if err := json.Unmarshal(raw, &resources); err != nil {
		return nil, err
	}
	rows := make([]*types.IssueWithCounts, 0, len(resources))
	for _, res := range resources {
		row := &types.IssueWithCounts{Issue: &types.Issue{}}
		if err := res.decode(row); err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func desiredFetchPage(t httpclient.Target, path string, args []wire.CallArgument) (desiredCollectionPage, error) {
	var page desiredCollectionPage
	raw, err := desiredViewRead(rootCtx, t, path, args)
	if err != nil {
		return page, err
	}
	if strings.HasPrefix(path, "stdlib/") && os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
		page.Items, err = proposedListRows(raw)
		if err != nil {
			return page, HandleErrorRespectJSON("%v", err)
		}
		return page, nil
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		return page, HandleErrorRespectJSON("%v", err)
	}
	return page, nil
}

func desiredModeOutput(cmd *cobra.Command, v any) error {
	mode, _ := cmd.Flags().GetString("output-mode")
	switch mode {
	case "raw", "json", "text", "markdown":
	default:
		return HandleErrorRespectJSON("unknown output mode %q", mode)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return bdpPrint(cmd.OutOrStdout(), mode, raw, false)
}

func desiredCollection(t httpclient.Target, cmd *cobra.Command, path string, argv []string) error {
	if cmd.Flags().Changed("cursor") {
		return HandleErrorRespectJSON("this listing supports offsets, not continuation channels")
	}
	if cmd.Flags().Changed("repo") {
		return HandleErrorRespectJSON("--repo is unavailable on a connected workspace")
	}
	switch path {
	case "stdlib/query":
		in, err := gatherQueryInput(cmd, argv)
		if err != nil {
			return err
		}
		if in.parseOnly {
			return printParsedQuery(in.expression)
		}
		req := in.request
		req.Expression, req.Limit = "", nil
		args := []wire.CallArgument{arg("q", in.expression), arg("limit", in.limit), arg("options", req)}
		if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
			args, err = proposedQueryArgs(in.request)
			if err != nil {
				return err
			}
		}
		page, err := desiredFetchPage(t, path, args)
		if err != nil {
			return err
		}
		if cmd.Flags().Changed("output-mode") {
			return desiredModeOutput(cmd, page.Items)
		}
		if jsonOutput {
			if err := outputJSON(page.Items); err != nil {
				return err
			}
		} else {
			outputQueryResults(queryPageIssues(page.Items), in.expression, in.longFormat)
		}
		printTruncationHint(page.HasMore, in.limit)
		return nil
	case "stdlib/search":
		text, _ := cmd.Flags().GetString("query")
		if len(argv) > 0 {
			text = strings.Join(argv, " ")
		}
		if text == "" {
			return HandleErrorRespectJSON("search query is required")
		}
		req, err := searchListRequest(cmd, text)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		limit := *req.Limit
		req.Query, req.Limit = "", nil
		args := []wire.CallArgument{arg("text", text), arg("limit", limit), arg("options", req)}
		if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
			req.SortBy, _ = cmd.Flags().GetString("sort")
			req.Reverse, _ = cmd.Flags().GetBool("reverse")
			args, err = proposedListArgs(cmd, path, listInput{ListRequest: req, effectiveLimit: limit}, args[:1])
			if err != nil {
				return err
			}
		}
		page, err := desiredFetchPage(t, path, args)
		if err != nil {
			return err
		}
		sortBy, _ := cmd.Flags().GetString("sort")
		reverse, _ := cmd.Flags().GetBool("reverse")
		workapi.SortIssuesWithCounts(page.Items, sortBy, reverse)
		if cmd.Flags().Changed("output-mode") {
			return desiredModeOutput(cmd, page.Items)
		}
		if jsonOutput {
			return outputJSON(page.Items)
		}
		long, _ := cmd.Flags().GetBool("long")
		outputSearchResults(queryPageIssues(page.Items), text, long)
		return nil
	}
	var in listInput
	var args []wire.CallArgument
	if path == "stdlib/children" {
		if len(argv) != 1 {
			return HandleErrorRespectJSON("children requires one parent")
		}
		parent, err := wire.ParseRef(argv[0])
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		args = append(args, arg("parent", parent))
		in.ParentID, in.Status = parent.ID, "all"
		in.effectiveLimit = desiredLimit(path)
		in.prettyFormat, _ = cmd.Flags().GetBool("pretty")
		in.prettyFormat = in.prettyFormat && !jsonOutput
	} else {
		var err error
		in, err = gatherListInput(cmd)
		if err != nil {
			return err
		}
		tests, _ := cmd.Flags().GetStringArray("where")
		if len(tests) > 0 {
			conditions := make([]bdproute.Condition, 0, len(tests))
			for _, test := range tests {
				cond, err := bdproute.ParseWhere(test)
				if err != nil {
					return HandleErrorRespectJSON("%v", err)
				}
				if field, ok := cond["field"].([]string); ok && len(field) > 0 && (field[len(field)-1] == "status" || field[len(field)-1] == "closedAt") {
					in.AllFlag = true
				}
				conditions = append(conditions, cond)
			}
			args = append(args, arg("where", conditions))
		}
	}
	if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
		var err error
		args, err = proposedListArgs(cmd, path, in, args)
		if err != nil {
			return err
		}
	} else {
		req := in.ListRequest
		req.Limit = nil
		if !jsonOutput && !cmd.Flags().Changed("output-mode") {
			req.SkipCounts = true
			req.IncludeComments = false
			args = append(args, arg("decorate", true))
			if in.prettyFormat && in.ParentID != "" && !in.ReadyFlag {
				args = append(args, arg("hierarchy", true))
			}
		}
		args = append(args, arg("options", req), arg("limit", in.effectiveLimit))
	}
	last := ""
	for {
		page, err := desiredFetchPage(t, path, args)
		if err != nil {
			return err
		}
		if cmd.Flags().Changed("output-mode") {
			return desiredModeOutput(cmd, page.Items)
		}
		if jsonOutput {
			var rows any = page.Items
			if in.SkipLabels {
				rows = newSkipLabelsListJSONResponse(page.Items)
			}
			if err := outputJSON(rows); err != nil {
				return err
			}
			printTruncationHint(page.HasMore, in.effectiveLimit)
			return nil
		}
		issues := queryPageIssues(page.Items)
		snapshot := issueSnapshot(issues)
		if !in.watchMode || snapshot != last || last == "" {
			if err := renderDesiredList(cmd, page, issues, in); err != nil {
				return err
			}
			last = snapshot
		}
		if !in.watchMode {
			return nil
		}
		select {
		case <-rootCtx.Done():
			return nil
		case <-time.After(listWatchPollInterval):
		}
	}
}

func renderDesiredList(cmd *cobra.Command, page desiredCollectionPage, issues []*types.Issue, in listInput) error {
	out := cmd.OutOrStdout()
	defer printTruncationHint(page.HasMore, in.effectiveLimit)
	if in.formatStr != "" {
		return outputFormattedList(out, issues, page.Edges, in.formatStr)
	}
	gated := gatesByIssueID(rootCtx, issues, page.Edges, nil, func(context.Context, []string) ([]*types.Issue, error) { return page.Targets, nil })
	if in.prettyFormat {
		if len(issues) == 0 && in.ParentID != "" {
			_, err := fmt.Fprintf(out, "Issue '%s' has no children\n", in.ParentID)
			return err
		}
		displayPrettyListWithDepsMode(issues, false, page.Edges, in.depsMode, page.HasMore, in.ReadyFlag, in.Status, in.SortBy, in.Reverse, gated)
		printSkipLabelsFooter(in.SkipLabels)
		return nil
	}
	blocking := newListBlocking(page.Blocking)
	var buf strings.Builder
	if in.longFormat && !ui.IsAgentMode() {
		fmt.Fprintf(&buf, "\nFound %d issues:\n\n", len(issues))
	}
	for _, issue := range issues {
		id := issue.ID
		switch {
		case ui.IsAgentMode():
			formatAgentIssue(&buf, issue, blocking.blockedBy[id], blocking.blocks[id], blocking.parent[id], gated[id])
		case in.longFormat:
			formatIssueLong(&buf, issue, issue.Labels, in.SkipLabels)
		default:
			formatIssueCompact(&buf, issue, issue.Labels, blocking.blockedBy[id], blocking.blocks[id], blocking.parent[id], gated[id])
		}
	}
	if in.SkipLabels && !isQuiet() {
		buf.WriteString(skipLabelsFooterText())
	}
	return ui.ToPager(buf.String(), ui.PagerOptions{NoPager: in.noPager})
}

func proposedStatuses(t httpclient.Target) error {
	var meta map[string]json.RawMessage
	raw, err := desiredViewCallWithMetadata(rootCtx, t, desiredConfigList, nil, "", &meta)
	if err != nil {
		return err
	}
	if _, err := decodeDesiredSettings(raw); err != nil {
		return err
	}
	// Raw status.custom can be stale or absent. Require the same effective
	// workspace vocabulary that a direct read would have returned.
	var custom []types.CustomStatus
	if json.Unmarshal(meta["beads.customStatuses"], &custom) != nil || custom == nil {
		return HandleErrorRespectJSON("server did not return effective custom statuses")
	}
	return renderStatuses(custom)
}

func proposedReady(t httpclient.Target, cmd *cobra.Command, in readyInput) error {
	if extra := bdpChangedFlags(cmd, "json", "plain", "pretty", "flat", "sort", "limit", "include-deferred", "mol"); len(extra) > 0 || len(in.dirLabels) > 0 {
		return HandleErrorRespectJSON("unsupported proposed ready filters: %v", extra)
	}
	args := []wire.CallArgument{}
	if in.molID != "" {
		if cmd.Flags().Changed("limit") || cmd.Flags().Changed("sort") || in.IncludeDeferred {
			return HandleErrorRespectJSON("molecule steps cannot be paged or filtered")
		}
		ref, err := wire.ParseRef(in.molID)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		args = append(args, arg("mol", ref), arg("limit", 100), arg("sort", "priority"))
	} else {
		if in.IncludeDeferred {
			args = append(args, arg("includeDeferred", true))
		}
		// Request the complete frontier so native output can retain the total.
		args = append(args, arg("limit", 0))
		if in.Sort != "" {
			args = append(args, arg("sort", in.Sort))
		}
	}
	var meta map[string]json.RawMessage
	raw, err := desiredViewCallWithMetadata(rootCtx, t, "issue/ready", args, currentActor(), &meta)
	if err != nil {
		return err
	}
	if in.molID != "" {
		var reps []proposedIssueResource
		if err := json.Unmarshal(raw, &reps); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		var summary struct {
			MoleculeID, MoleculeTitle string
			TotalSteps                *int
			ParallelGroups            map[string][]string
		}
		if json.Unmarshal(meta["beads.readyMolecule"], &summary) != nil || summary.MoleculeID != in.molID || summary.TotalSteps == nil || *summary.TotalSteps < len(reps) {
			return HandleErrorRespectJSON("invalid molecule summary")
		}
		result := MoleculeReadyOutput{
			MoleculeID: summary.MoleculeID, MoleculeTitle: summary.MoleculeTitle,
			TotalSteps: *summary.TotalSteps, ReadySteps: len(reps), ParallelGroups: summary.ParallelGroups,
		}
		for _, rep := range reps {
			var info ParallelInfo
			if err := json.Unmarshal(rep.Body["parallelInfo"], &info); err != nil || info.StepID != rep.ID.ID {
				return HandleErrorRespectJSON("invalid molecule step")
			}
			issue := new(types.Issue)
			if err := rep.decode(issue); err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			result.Steps = append(result.Steps, &MoleculeReadyStep{Issue: issue, ParallelInfo: &info, ParallelGroup: info.ParallelGroup})
		}
		if jsonOutput {
			return outputJSON(result)
		}
		return renderDesiredMoleculeSteps(result)
	}
	items, err := proposedListRows(raw)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	total := len(items)
	var pagination *PaginationMeta
	if n := *in.Limit; n > 0 && n < total {
		items = items[:n]
		pagination = &PaginationMeta{Returned: n, Truncated: true, Total: total}
	}
	if cap := in.filter.MaxRows; cap > 0 && len(items) > cap {
		return HandleErrorRespectJSON("ready exceeds --max-rows %d", cap)
	}
	if jsonOutput {
		return outputJSONWithPagination(items, pagination)
	}
	renderDesiredReadyText(in, queryPageIssues(items), nil, pagination != nil, total)
	return nil
}

func proposedBlocked(t httpclient.Target, cmd *cobra.Command) error {
	if extra := bdpChangedFlags(cmd, "json"); len(extra) > 0 {
		return HandleErrorRespectJSON("unsupported proposed blocked flags: %v", extra)
	}
	raw, err := desiredViewRead(rootCtx, t, "issue/blocked", []wire.CallArgument{})
	if err != nil {
		return err
	}
	var reps []struct {
		Issue     proposedIssueResource
		BlockedBy []wire.Ref
	}
	if err := json.Unmarshal(raw, &reps); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	rows := make([]*types.BlockedIssue, 0, len(reps))
	for _, rep := range reps {
		row := new(types.BlockedIssue)
		if err := rep.Issue.decode(row); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		for _, ref := range rep.BlockedBy {
			row.BlockedBy = append(row.BlockedBy, ref.ID)
		}
		rows = append(rows, row)
	}
	return renderDesiredBlocked(rows)
}

func desiredBlocked(t httpclient.Target, cmd *cobra.Command) error {
	if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
		return proposedBlocked(t, cmd)
	}
	flags, _ := cmd.Flags().GetBool("flags")
	if flags {
		for _, name := range blockedFlagFilterFlags {
			if cmd.Flags().Changed(name) {
				return HandleErrorRespectJSON("--flags takes no --%s", name)
			}
		}
		ids, err := readBlockedFlagIDs(cmd.InOrStdin())
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if ids == nil {
			ids = []string{}
		}
		raw, _ := cmd.Flags().GetBool("raw")
		data, err := desiredViewRead(rootCtx, t, "issue/blocked", []wire.CallArgument{arg("ids", ids), arg("raw", raw)})
		if err != nil {
			return err
		}
		var states map[string]bool
		if err := json.Unmarshal(data, &states); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		rows := []blockedFlagRow{}
		for _, id := range ids {
			if blocked, ok := states[id]; ok {
				delete(states, id)
				rows = append(rows, blockedFlagRow{ID: id, IsBlocked: blocked})
				if !jsonOutput {
					state := "not blocked"
					if blocked {
						state = "blocked"
					}
					fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\n", id, state)
				}
			}
		}
		if jsonOutput {
			return outputJSON(rows)
		}
		return nil
	}
	if cmd.Flags().Changed("raw") {
		return HandleErrorRespectJSON("--raw requires --flags")
	}
	data, err := desiredViewRead(rootCtx, t, "issue/blocked", []wire.CallArgument{arg("options", blockedRequestFromFlags(cmd))})
	if err != nil {
		return err
	}
	var rows []*types.BlockedIssue
	if err := json.Unmarshal(data, &rows); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return renderDesiredBlocked(rows)
}

func (p desiredCollectionPage) GetStatistics(context.Context) (*types.Statistics, error) {
	if p.Summary == nil {
		return nil, fmt.Errorf("missing ready summary")
	}
	return p.Summary, nil
}

func desiredReady(t httpclient.Target, cmd *cobra.Command) error {
	claim, _ := cmd.Flags().GetBool("claim")
	ttl, err := leaseTTLFromFlags(cmd, "--claim", claim)
	if err != nil {
		return err
	}
	if ttl > 0 {
		return HandleErrorRespectJSON("--ttl is not supported by the remote claim-next operation")
	}
	in, err := gatherReadyInput(cmd, resolveMaxRows)
	if err != nil {
		return err
	}
	if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
		return proposedReady(t, cmd, in)
	}
	if in.claim {
		return desiredClaimNext(t, cmd, in)
	}
	if in.molID != "" {
		ref, err := wire.ParseRef(in.molID)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		raw, err := desiredViewRead(rootCtx, t, "issue/readyRead", []wire.CallArgument{arg("mol", ref)})
		if err != nil {
			return err
		}
		if jsonOutput {
			return printDesiredJSONValue(raw)
		}
		var result MoleculeReadyOutput
		if err := json.Unmarshal(raw, &result); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return renderDesiredMoleculeSteps(result)
	}
	if in.gated || in.explain {
		mode := "explain"
		if in.gated {
			mode = "gated"
		}
		raw, err := desiredViewRead(rootCtx, t, "issue/readyRead", []wire.CallArgument{arg(mode, true)})
		if err != nil {
			return err
		}
		if in.gated {
			var rows []*GatedMolecule
			if err := json.Unmarshal(raw, &rows); err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			return renderGatedReadyMolecules(rows)
		}
		var explanation types.ReadyExplanation
		if err := json.Unmarshal(raw, &explanation); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return renderDesiredExplanation(explanation)
	}
	req := readyRoleRequest(in)
	req.Offset = in.Offset
	args := []wire.CallArgument{arg("options", req), arg("limit", *in.Limit)}
	if !jsonOutput {
		args = append(args, arg("decorate", true))
	}
	page, err := desiredFetchPage(t, "issue/readyRead", args)
	if err != nil {
		return err
	}
	if cap := in.filter.MaxRows; cap > 0 && len(page.Items) > cap {
		return HandleErrorRespectJSON("ready exceeds --max-rows %d", cap)
	}
	if jsonOutput {
		var pagination *PaginationMeta
		if page.HasMore {
			pagination = &PaginationMeta{Returned: len(page.Items), Truncated: true, Total: page.Total}
		}
		return outputJSONWithPagination(page.Items, pagination)
	}
	issues := queryPageIssues(page.Items)
	if len(issues) == 0 {
		printReadyEmptyState(rootCtx, in, page)
		return nil
	}
	parents := map[string]string{}
	for _, p := range page.Targets {
		if p != nil && p.IssueType == types.TypeEpic {
			parents[p.ID] = p.Title
		}
	}
	titles := map[string]string{}
	for id, deps := range page.Edges {
		for _, dep := range deps {
			if dep != nil && dep.Type == types.DepParentChild {
				titles[id] = parents[dep.DependsOnID]
			}
		}
	}
	renderDesiredReadyText(in, issues, titles, page.HasMore, page.Total)
	return nil
}

func desiredClaimNext(t httpclient.Target, cmd *cobra.Command, in readyInput) error {
	CheckReadonly("ready --claim")
	req := claimNextRequest(in)
	if req.Actor == "" || t.ExpectProjectID == "" {
		return HandleErrorRespectJSON("claim requires a verified project and actor")
	}
	cat, err := bdpcatalog.Runtime()
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	op := cat.Op("issue/claimNext")
	if op == nil || op.Safe {
		return HandleErrorRespectJSON("claim operation unavailable")
	}
	conn, err := httpclient.Dial(t, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	if _, err := conn.Handshake(rootCtx); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	ws := bdpWorkspace{command: op.Path, caller: req.Actor, conn: conn, serverURL: t.String()}
	var raw json.RawMessage
	if _, err := ws.callOp(rootCtx, op.Path, []wire.CallArgument{arg("options", req.Filter)}, &raw, rejectMissing); err != nil {
		return err
	}
	if err := cat.ValidateType(op.Returns, raw); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	var rows []*types.IssueWithCounts
	if err := json.Unmarshal(raw, &rows); err != nil || len(rows) > 1 {
		return HandleErrorRespectJSON("invalid ready claim result")
	}
	if len(rows) > 0 {
		row := rows[0]
		commandDidWrite.Store(true)
		audit.LogClaimed(row.ID, req.Actor, string(row.Status), row.Assignee)
		SetLastTouchedID(row.ID)
	}
	if jsonOutput {
		return outputJSON(rows)
	}
	if len(rows) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No ready work to claim")
		return nil
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s Claimed issue: %s\n", ui.RenderPass("✓"), formatFeedbackID(rows[0].ID, rows[0].Title))
	return nil
}

type desiredCurrentQuerier struct{ target httpclient.Target }

func (q desiredCurrentQuerier) Query(_ context.Context, req issueops.QueryRequest) (issueops.IssuePage, error) {
	args := []wire.CallArgument{arg("q", req.Expression)}
	if req.Limit != nil {
		args = append(args, arg("limit", *req.Limit))
	}
	if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
		var err error
		args, err = proposedQueryArgs(req)
		if err != nil {
			return issueops.IssuePage{}, err
		}
	} else {
		req.Limit, req.Expression = nil, ""
		args = append(args, arg("options", req))
	}
	page, err := desiredFetchPage(q.target, "stdlib/query", args)
	return issueops.IssuePage{Items: page.Items, HasMore: page.HasMore}, err
}

func proposedShowRows(ctx context.Context, t httpclient.Target, ids []string) ([]*types.IssueDetails, error) {
	refs := make([]wire.Ref, 0, len(ids))
	for _, id := range ids {
		ref, err := wire.ParseRef(id)
		if err != nil || ref.ID == "" || ref.Pinned() {
			return nil, HandleErrorRespectJSON("expected a local, unversioned issue ID")
		}
		refs = append(refs, ref)
	}
	raw, err := desiredViewRead(ctx, t, "stdlib/show", []wire.CallArgument{arg("scope", nil), arg("refs", refs)})
	if err != nil {
		return nil, err
	}
	var result struct {
		Found []struct {
			Ref      wire.Ref
			Resource proposedIssueResource
		}
		Missing []struct{ Ref wire.Ref }
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, HandleErrorRespectJSON("%v", err)
	}
	if len(result.Missing) > 0 {
		return nil, HandleErrorRespectJSON("issue %s not found", result.Missing[0].Ref.ID)
	}
	if len(result.Found) != len(refs) {
		return nil, HandleErrorRespectJSON("incomplete stdlib/show response")
	}
	rows := make([]*types.IssueDetails, len(refs))
	for i, hit := range result.Found {
		if hit.Ref != refs[i] || hit.Resource.ID.ID != refs[i].ID {
			return nil, HandleErrorRespectJSON("unexpected stdlib/show identity")
		}
		row := new(types.IssueDetails)
		if err := hit.Resource.decode(row); err != nil {
			return nil, HandleErrorRespectJSON("%v", err)
		}
		rows[i] = row
	}
	return rows, nil
}

func desiredShow(t httpclient.Target, cmd *cobra.Command, argv []string) error {
	in := gatherShowProxiedInput(cmd, argv)
	if err := validateCommentsTail(in.commentsTail); err != nil {
		return err
	}
	if in.head {
		if err := validateShowHead(cmd); err != nil {
			return err
		}
		in.commentsTail = resolveHeadCommentsTail(cmd, in.commentsTail)
	}
	if in.asOfRef != "" {
		return HandleErrorRespectJSON("--as-of requires a versioned scope")
	}
	proposed := os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1"
	if proposed && (in.currentMode || in.thread || in.refs || in.children || in.watchMode || in.briefDeps) {
		return HandleErrorRespectJSON("unsupported proposed show view")
	}
	if in.currentMode {
		if len(in.ids) > 0 {
			return HandleErrorRespectJSON("--current cannot be combined with explicit issue IDs")
		}
		id, err := resolveCurrentIssueIDFrom(rootCtx, desiredCurrentQuerier{t}, getActorWithGit, GetLastTouchedID)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if id == "" {
			return HandleErrorRespectJSON("no current issue found")
		}
		in.ids = []string{id}
	}
	if len(in.ids) == 0 {
		return HandleErrorRespectJSON("at least one issue ID is required")
	}
	if len(in.ids) > 1 && (in.watchMode || in.thread) {
		return HandleErrorRespectJSON("this view requires one issue ID")
	}
	omit, _ := cmd.Flags().GetBool("no-relationships")
	omitIn, _ := cmd.Flags().GetBool("no-inbound")
	omitOut, _ := cmd.Flags().GetBool("no-outbound")
	var results []any
	relations := map[string][]*types.IssueWithDependencyMetadata{}
	var found []*types.IssueDetails
	if proposed {
		var err error
		found, err = proposedShowRows(rootCtx, t, in.ids)
		if err != nil {
			return err
		}
	}
	for index, id := range in.ids {
		ref, err := wire.ParseRef(id)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		args := []wire.CallArgument{arg("ref", ref)}
		if in.thread {
			raw, err := desiredViewRead(rootCtx, t, "issue/show", append(args, arg("thread", true)))
			if err != nil {
				return err
			}
			var thread struct {
				Root      *types.Issue
				Messages  []*types.Issue
				RepliesTo map[string]string
			}
			if err := json.Unmarshal(raw, &thread); err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			return renderDesiredThread(thread.Root, thread.Messages, thread.RepliesTo, jsonOutput)
		}
		if in.refs || in.children {
			raw, err := desiredViewRead(rootCtx, t, "issue/show", append(args, arg("relations", true)))
			if err != nil {
				return err
			}
			var refs []*types.IssueWithDependencyMetadata
			if err := json.Unmarshal(raw, &refs); err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			relations[id] = []*types.IssueWithDependencyMetadata{}
			for _, row := range refs {
				if in.refs || row.DependencyType == types.DepParentChild {
					relations[id] = append(relations[id], row)
				}
			}
			continue
		}
		req := in.getRequest(id)
		if !jsonOutput {
			req.IncludeComments = true
			req.IncludeDependents = true
			req.BriefDeps = false
		}
		args = append(args, arg("includeComments", req.IncludeComments), arg("includeDependents", req.IncludeDependents && !omitIn && !omit), arg("briefDeps", req.BriefDeps))
		fetch := func() (*types.IssueDetails, error) {
			var row types.IssueDetails
			if proposed {
				row = *found[index]
				if !req.IncludeComments {
					row.Comments = nil
					if row.CommentCount != nil && *row.CommentCount > 0 {
						omitted := true
						row.CommentsOmitted = &omitted
					}
				}
				if !req.IncludeDependents {
					row.Dependents = nil
					row.UnresolvableDependents = nil
				}
			} else {
				raw, err := desiredViewRead(rootCtx, t, "issue/show", args)
				if err != nil {
					return nil, err
				}

				if err := json.Unmarshal(raw, &row); err != nil {
					return nil, HandleErrorRespectJSON("%v", err)
				}
			}
			if row.ID != ref.ID {
				return nil, HandleErrorRespectJSON("unexpected issue id")
			}
			if omit || omitIn {
				row.Dependents = nil
				row.DependentCount = nil
				row.UnresolvableDependents = nil
			}
			if omit || omitOut {
				row.Dependencies = nil
				row.DependencyCount = nil
				row.Parent = nil
				row.GatedBy = nil
				row.UnresolvableDependencies = nil
			}
			return &row, nil
		}
		if in.watchMode {
			return runIssueWatch(rootCtx, issueWatchSource{
				render: func(context.Context) *types.Issue {
					row, err := fetch()
					if err != nil {
						return nil
					}
					if err := renderDesiredShow(row, in); err != nil {
						return nil
					}
					return &row.Issue
				},
				fetch: func(context.Context) (*types.Issue, error) {
					row, err := fetch()
					if err != nil {
						return nil, err
					}
					return &row.Issue, nil
				},
			})
		}
		row, err := fetch()
		if err != nil {
			return err
		}
		if in.shortMode {
			fmt.Fprintln(cmd.OutOrStdout(), formatShortIssue(&row.Issue))
			continue
		}
		if jsonOutput || cmd.Flags().Changed("output-mode") {
			if in.head {
				results = append(results, newHeadDetails(row, in.commentsTail))
			} else {
				results = append(results, row)
			}
			continue
		}
		if index > 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "\n"+ui.RenderMuted(strings.Repeat("─", 60))+"\n")
		}
		if err := renderDesiredShow(row, in); err != nil {
			return err
		}
	}
	if in.refs {
		return renderDesiredRefs(relations, jsonOutput)
	}
	if in.children {
		return renderDesiredChildren(relations, jsonOutput, in.shortMode)
	}
	if cmd.Flags().Changed("output-mode") {
		return desiredModeOutput(cmd, results)
	}
	if jsonOutput && !in.shortMode {
		return outputJSON(results)
	}
	return nil
}

// A reference alone cannot say whether the member has a record. Never
// present a nonempty report as partial or manufacture missing issue data.
func proposedCycleReport(raw json.RawMessage) (issueops.CycleReport, error) {
	var refs [][]wire.Ref
	if err := json.Unmarshal(raw, &refs); err != nil {
		return issueops.CycleReport{}, err
	}
	if refs == nil {
		return issueops.CycleReport{}, fmt.Errorf("missing issue/dep/cycles result")
	}
	if len(refs) > 0 {
		return issueops.CycleReport{}, fmt.Errorf("issue/dep/cycles returned %d cycles as references only. Native output requires member issue details", len(refs))
	}
	return issueops.CycleReport{Cycles: []issueops.Cycle{}}, nil
}

func proposedDepRows(raw json.RawMessage, anchor wire.Ref, direction string) ([]*issueops.RelatedIssue, error) {
	var edges []json.RawMessage
	if err := json.Unmarshal(raw, &edges); err != nil {
		return nil, err
	}
	rows := make([]*issueops.RelatedIssue, 0, len(edges))
	for _, data := range edges {
		var edge struct {
			Type string
			Body struct{ Related proposedIssueResource }
		}
		if err := json.Unmarshal(data, &edge); err != nil {
			return nil, err
		}
		kind, ok := strings.CutPrefix(edge.Type, "issue/")
		row := &issueops.RelatedIssue{DependencyType: types.DependencyType(kind)}
		if !ok || !row.DependencyType.IsWellKnown() {
			return nil, fmt.Errorf("unknown dependency type %q", edge.Type)
		}
		if err := edge.Body.Related.decode(&row.Issue); err != nil {
			return nil, fmt.Errorf("missing or invalid related issue: %w", err)
		}
		source, target := anchor, wire.Ref{ID: row.ID}
		if direction == "up" {
			source, target = target, source
		}
		if err := validateDesiredEdgeKind(desiredDepAdd, data, source, target, edge.Type); err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func proposedDepTree(raw json.RawMessage, root string, maxRows int, source string) ([]*types.TreeNode, error) {
	var rows []struct {
		Issue               proposedIssueResource
		Depth               int
		Parent              *wire.Ref
		Edge                types.DependencyType
		Truncated, Repeated bool
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	if maxRows > 0 && len(rows) > maxRows {
		return nil, handleMaxRowsError(&storageops.ErrTooManyRows{Found: len(rows), Cap: maxRows, Source: source})
	}
	nodes := make([]*types.TreeNode, 0, len(rows))
	for _, row := range rows {
		node := &types.TreeNode{Depth: row.Depth, EdgeFromParent: row.Edge, Truncated: row.Truncated, Deduped: row.Repeated}
		if err := row.Issue.decode(&node.Issue); err != nil {
			return nil, err
		}
		if row.Depth == 0 {
			if node.ID != root || row.Parent != nil {
				return nil, fmt.Errorf("mismatched dependency tree root for %s", root)
			}
		} else {
			if row.Depth < 0 || row.Parent == nil || row.Parent.ID == "" || row.Parent.Pinned() {
				return nil, fmt.Errorf("invalid parent for %s", node.ID)
			}
			node.ParentID = row.Parent.ID
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}

func desiredDepRead(t httpclient.Target, cmd *cobra.Command, path string, argv []string) error {
	flags := cmd.Flags()
	proposed := os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1"
	if path == "issue/dep/cycles" {
		tracks, _ := flags.GetBool("include-tracks")
		limit, _ := flags.GetInt("limit")
		args := []wire.CallArgument{arg("includeTracks", tracks)}
		if proposed {
			args = append(args, arg("limit", 0)) // limit is a rendering cap in native bd.
		}
		raw, err := desiredViewRead(rootCtx, t, path, args)
		if err != nil {
			return err
		}
		var report issueops.CycleReport
		if proposed {
			report, err = proposedCycleReport(raw)
		} else {
			err = json.Unmarshal(raw, &report.Cycles)
		}
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return renderDesiredCycles(report, limit)
	}
	refs := make([]wire.Ref, len(argv))
	for i, v := range argv {
		ref, err := wire.ParseRef(v)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		refs[i] = ref
	}
	if len(refs) == 0 {
		return HandleErrorRespectJSON("expected at least one issue")
	}
	direction, _ := flags.GetString("direction")
	if path == "issue/dep/list" {
		if direction == "" {
			direction = "down"
		}
		kind, _ := flags.GetString("type")
		args := []wire.CallArgument{arg("refs", refs), arg("direction", direction)}
		if proposed {
			if len(refs) != 1 {
				return HandleErrorRespectJSON("proposed dep list requires one anchor")
			}
			if kind != "" {
				where := map[string]any{"kind": "cond", "condition": bdproute.Condition{"kind": "compare", "field": []string{"type"}, "op": "eq", "value": "issue/" + kind}}
				args = append([]wire.CallArgument{arg("where", where)}, args...)
			}
		} else {
			args = append(args, arg("type", kind))
		}
		raw, err := desiredViewRead(rootCtx, t, path, args)
		if err != nil {
			return err
		}
		if direction == "down" && len(refs) > 1 {
			var anchors []issueops.AnchorEdges
			if err := json.Unmarshal(raw, &anchors); err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			return printDepListEdges(anchors)
		}
		var rows []*issueops.RelatedIssue
		if proposed {
			rows, err = proposedDepRows(raw, refs[0], direction)
		} else {
			err = json.Unmarshal(raw, &rows)
		}
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		return renderDesiredDepRows(rows, argv, direction)
	}
	depth, _ := flags.GetInt("max-depth")
	if depth < 1 {
		return HandleErrorRespectJSON("--max-depth must be >= 1")
	}
	if direction == "" {
		direction = "down"
		if reverse, _ := flags.GetBool("reverse"); reverse {
			direction = "up"
		}
	}
	status, _ := flags.GetString("status")
	format, _ := flags.GetString("format")
	if strings.EqualFold(format, "json") {
		jsonOutput = true
		format = ""
	}
	cap, source, err := resolveMaxRows(cmd)
	if err != nil {
		return err
	}
	args := []wire.CallArgument{arg("ref", refs[0]), arg("direction", direction), arg("maxDepth", depth)}
	if status != "" || !proposed {
		args = append(args, arg("status", status))
	}
	if !proposed {
		args = append(args, arg("maxRows", cap), arg("maxRowsSource", source))
	}
	raw, err := desiredViewRead(rootCtx, t, path, args)
	if err != nil {
		return err
	}
	var nodes []*types.TreeNode
	if proposed {
		nodes, err = proposedDepTree(raw, refs[0].ID, cap, source)
	} else {
		err = json.Unmarshal(raw, &nodes)
	}
	if err != nil {
		if isReportedExit(err) {
			return err
		}
		return HandleErrorRespectJSON("%v", err)
	}
	return renderDesiredTree(nodes, argv[0], refs[0].ID, format, issueops.TreeDirection(direction), depth)
}

func desiredOrphans(t httpclient.Target, cmd *cobra.Command) error {
	var args []wire.CallArgument
	for flag, param := range map[string]string{"label": "labels", "label-any": "labelsAny"} {
		labels, _ := cmd.Flags().GetStringSlice(flag)
		if len(labels) > 0 {
			args = append(args, arg(param, labels))
		}
	}
	details, _ := cmd.Flags().GetBool("details")
	fix, _ := cmd.Flags().GetBool("fix")
	var in desiredOrphanCandidates
	if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
		if fix || len(args) > 0 {
			return HandleErrorRespectJSON("proposed orphans supports unfiltered reads only")
		}
		args = []wire.CallArgument{arg("details", details)}
		raw, err := desiredViewCall(rootCtx, t, "issue/orphans", args, currentActor())
		if err != nil {
			return err
		}
		var reps []proposedIssueResource
		if err := json.Unmarshal(raw, &reps); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		for i, rep := range reps {
			issue := new(types.Issue)
			if err := rep.decode(issue); err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			if i == 0 && json.Unmarshal(rep.Body["issuePrefix"], &in.Prefix) != nil {
				return HandleErrorRespectJSON("missing issue prefix")
			}
			in.Candidates = append(in.Candidates, issue)
		}
	} else {
		raw, err := desiredViewRead(rootCtx, t, "issue/orphansRead", args)
		if err != nil {
			return err
		}

		if err := json.Unmarshal(raw, &in); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
	}
	rows, err := findOrphanedIssuesWithProvider(".", &in)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return reportOrphans(rows, fix, details)
}

func proposedExport(t httpclient.Target, tests []string, limit int) error {
	if limit != 0 {
		return HandleErrorRespectJSON("partial exports are unavailable")
	}
	args := []wire.CallArgument{arg("scope", nil)}
	var terms []any
	for _, test := range tests {
		cond, err := bdproute.ParseWhere(test)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		terms = append(terms, map[string]any{"kind": "cond", "condition": cond})
	}
	exclude := func(field []string, op string, value any) {
		cond := bdproute.Condition{"kind": "compare", "field": field, "op": op, "value": value}
		terms = append(terms, map[string]any{"kind": "not", "expr": map[string]any{"kind": "cond", "condition": cond}})
	}
	if !exportAll {
		exclude([]string{"storageClass"}, "eq", "ephemeral")
		exclude([]string{"body", "isTemplate"}, "eq", true)
		if !exportIncludeInfra {
			var infra []string
			for _, name := range (workapi.ListConfig{}).InfraTypes() {
				infra = append(infra, "issue/"+name)
			}
			exclude([]string{"type"}, "in", infra)
		}
	}
	if len(terms) > 0 {
		args = append(args, arg("where", map[string]any{"kind": "all", "of": terms}))
	}
	if len(exportExcludeOwners) > 0 {
		args = append(args, arg("excludeOwner", exportExcludeOwners))
	}
	args = append(args, arg("includeMemories", (exportAll || exportIncludeMemories) && !exportNoMemories))
	data, err := desiredViewRead(rootCtx, t, "stdlib/export", args)
	if err != nil {
		return err
	}
	var records []json.RawMessage
	if json.Unmarshal(data, &records) != nil || len(records) < 2 {
		return HandleErrorRespectJSON("invalid export framing")
	}
	var begin struct{ Kind string }
	var end struct {
		Kind  string
		Count int
	}
	if json.Unmarshal(records[0], &begin) != nil || begin.Kind != "export-begin" || json.Unmarshal(records[len(records)-1], &end) != nil || end.Kind != "export-end" || end.Count != len(records)-2 {
		return HandleErrorRespectJSON("incomplete export")
	}
	src := desiredExportSource{Memories: map[string]string{}}
	for _, record := range records[1 : len(records)-1] {
		var rep proposedIssueResource
		if err := json.Unmarshal(record, &rep); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if rep.typeName() == "memory/memory" {
			var value string
			if err := json.Unmarshal(rep.Body["body"], &value); err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			src.Memories[rep.ID.ID] = value
			continue
		}
		row := &types.IssueWithCounts{Issue: &types.Issue{}}
		if err := rep.decode(row); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		src.Rows = append(src.Rows, issueops.ExportRow{Issue: row.Issue, DependencyCount: row.DependencyCount, DependentCount: row.DependentCount, CommentCount: row.CommentCount})
	}
	return runExportFromSource(rootCtx, &src)
}

func desiredExport(t httpclient.Target, cmd *cobra.Command) error {
	flags := cmd.Flags()
	if flags.Changed("output-mode") {
		if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
			return HandleErrorRespectJSON("proposed export does not support --output-mode")
		}

		if _, err := bdpOutputMode(cmd); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
	}
	if flags.Changed("cursor") || flags.Changed("revisions") {
		return HandleErrorRespectJSON("export has no continuation or revision history in this scope")
	}
	var err error
	exportFormat, err = readExportFormat(cmd)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	exportOutput, _ = flags.GetString("output")
	exportAll, _ = flags.GetBool("all")
	exportIncludeInfra, _ = flags.GetBool("include-infra")
	exportNoMemories, _ = flags.GetBool("no-memories")
	exportIncludeMemories, _ = flags.GetBool("include-memories")
	exportScrub, _ = flags.GetBool("scrub")
	exportExcludeOwners, _ = flags.GetStringArray("exclude-owner")
	exportVerbose, _ = flags.GetBool("verbose")
	limit, _ := flags.GetInt("limit")
	if exportFormat == recordFormatNative && (flags.Changed("limit") || flags.Changed("where")) {
		return HandleErrorRespectJSON("native export requires the complete set")
	}
	args := []wire.CallArgument{arg("all", exportAll), arg("includeInfra", exportIncludeInfra), arg("includeMemories", (exportAll || exportIncludeMemories) && !exportNoMemories), arg("limit", limit)}
	tests, _ := flags.GetStringArray("where")
	if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
		return proposedExport(t, tests, limit)
	}
	if len(tests) > 0 {
		var conditions []bdproute.Condition
		for _, test := range tests {
			c, err := bdproute.ParseWhere(test)
			if err != nil {
				return HandleErrorRespectJSON("%v", err)
			}
			conditions = append(conditions, c)
		}
		args = append(args, arg("where", conditions))
	}
	data, err := desiredViewRead(rootCtx, t, "stdlib/export", args)
	if err != nil {
		return err
	}
	var src desiredExportSource
	if err := json.Unmarshal(data, &src); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}
	return runExportFromSource(rootCtx, &src)
}

// A MoleculeProgress carries step references. Native renderers need the
// full issues and edges, so select the scope's computed subgraph instead.
func proposedMolGraph(t httpclient.Target, ref wire.Ref) (*issueops.MoleculeGraph, error) {
	args := []wire.CallArgument{arg("scope", nil), arg("refs", []wire.Ref{ref}), arg("select", map[string][]string{"include": {"/body/subgraph"}})}
	raw, err := desiredViewRead(rootCtx, t, "stdlib/show", args)
	if err != nil {
		return nil, err
	}
	var reply struct {
		Found []struct {
			Ref      wire.Ref
			Resource proposedIssueResource
		}
		Missing []struct{ Ref wire.Ref }
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, HandleErrorRespectJSON("%v", err)
	}
	if len(reply.Missing) != 0 || len(reply.Found) != 1 || reply.Found[0].Ref != ref || reply.Found[0].Resource.ID.ID != ref.ID {
		return nil, HandleErrorRespectJSON("missing or mismatched graph for %s", ref.ID)
	}
	var subgraph struct {
		Nodes []proposedIssueResource
		Edges []*types.Dependency
	}
	if err := json.Unmarshal(reply.Found[0].Resource.Body["subgraph"], &subgraph); err != nil || len(subgraph.Nodes) == 0 || subgraph.Nodes[0].ID.ID != ref.ID {
		return nil, HandleErrorRespectJSON("invalid molecule graph for %s", ref.ID)
	}
	graph := &issueops.MoleculeGraph{Dependencies: subgraph.Edges, IssueMap: map[string]*types.Issue{}}
	for _, node := range subgraph.Nodes {
		issue := new(types.Issue)
		if err := node.decode(issue); err != nil {
			return nil, HandleErrorRespectJSON("%v", err)
		}
		if graph.IssueMap[issue.ID] != nil {
			return nil, HandleErrorRespectJSON("duplicate node in molecule graph")
		}
		graph.Issues = append(graph.Issues, issue)
		graph.IssueMap[issue.ID] = issue
	}
	for _, edge := range graph.Dependencies {
		if edge == nil || graph.IssueMap[edge.IssueID] == nil || graph.IssueMap[edge.DependsOnID] == nil {
			return nil, HandleErrorRespectJSON("invalid edge in molecule graph")
		}
	}
	graph.Root = graph.Issues[0]
	return graph, nil
}

func desiredMolGraph(t httpclient.Target, path string, ref wire.Ref) (*issueops.MoleculeGraph, error) {
	if os.Getenv("BD_EXPERIMENTAL_PROPOSED") == "1" {
		return proposedMolGraph(t, ref)
	}
	raw, err := desiredViewRead(rootCtx, t, path, []wire.CallArgument{arg("ref", ref)})
	if err != nil {
		return nil, err
	}
	var graph issueops.MoleculeGraph
	if json.Unmarshal(raw, &graph) != nil || graph.Root == nil || graph.Root.ID != ref.ID {
		return nil, HandleErrorRespectJSON("unexpected molecule graph")
	}
	return &graph, nil
}

func desiredMolTemplate(graph *issueops.MoleculeGraph) *TemplateSubgraph {
	graph.IssueMap = make(map[string]*types.Issue, len(graph.Issues))
	for _, row := range graph.Issues {
		graph.IssueMap[row.ID] = row
	}
	return &TemplateSubgraph{Root: graph.Root, Issues: graph.Issues, Dependencies: graph.Dependencies, IssueMap: graph.IssueMap}
}

func desiredMolView(t httpclient.Target, cmd *cobra.Command, path string, argv []string) error {
	if len(argv) > 1 || len(argv) == 0 && path == "issue/mol/show" {
		return HandleErrorRespectJSON("expected one molecule id")
	}
	agent, _ := cmd.Flags().GetString("for")
	limit, _ := cmd.Flags().GetInt("limit")
	span, _ := cmd.Flags().GetString("range")
	var start, end int
	if span != "" {
		var err error
		start, end, err = parseRange(span)
		if err != nil {
			return HandleErrorRespectJSON("invalid range '%s': %v", span, err)
		}
	}
	if len(argv) == 0 {
		if agent == "" {
			agent = currentActor()
		}
		raw, err := desiredViewRead(rootCtx, t, "issue/mol/active", []wire.CallArgument{arg("agent", agent)})
		if err != nil {
			return err
		}
		var graphs []issueops.MoleculeGraph
		if err := json.Unmarshal(raw, &graphs); err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		progress := make([]*MoleculeProgress, 0, len(graphs))
		for i := range graphs {
			graph := &graphs[i]
			desiredMolTemplate(graph)
			progress = append(progress, moleculeProgressOf(issueops.MoleculeViewOf(graph)))
		}
		return renderCurrentMolecules(progress, agent)
	}
	ref, err := wire.ParseRef(argv[0])
	if err != nil || ref.Pinned() || ref.ID == "" {
		return HandleErrorRespectJSON("expected an unversioned molecule id")
	}
	graph, err := desiredMolGraph(t, path, ref)
	if err != nil {
		return err
	}
	sub := desiredMolTemplate(graph)
	if path == "issue/mol/show" {
		if parallel, _ := cmd.Flags().GetBool("parallel"); parallel {
			return showMoleculeWithParallel(sub)
		}
		return showMolecule(sub)
	}
	progress := moleculeProgressOf(issueops.MoleculeViewOf(graph))
	if span != "" {
		progress.Steps = filterStepsByRange(progress.Steps, start, end)
	} else if limit > 0 && len(progress.Steps) > limit {
		progress.Steps = progress.Steps[:limit]
	}
	return renderCurrentMolecules([]*MoleculeProgress{progress}, agent)
}
