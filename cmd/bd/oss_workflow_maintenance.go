package main

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"sync"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
)

// Native renames commit per issue. Keep simultaneous workflow maintenance
// requests from interleaving and do not offer these on proxied stores.
func (w ossWorkflow) installMaintenance(ops map[string]httpapi.OSSWorkflowOp) {
	branch, err := w.local.CurrentBranch(rootCtx)
	if err != nil || branch == "" {
		return
	}
	var lock sync.Mutex
	for member, run := range map[string]httpapi.OSSWorkflowOp{"rename": w.rename, "renamePrefix": w.renamePrefix, "recomputeBlocked": w.recompute} {
		ops[member] = func(ctx context.Context, actor string, raw json.RawMessage) (any, error) {
			lock.Lock()
			defer lock.Unlock()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			active, err := w.local.CurrentBranch(ctx)
			if err != nil || active != branch {
				return nil, httpapi.ErrOSSAdministrationDenied
			}
			return run(ctx, actor, raw)
		}
	}
}

var ossWorkflowID = regexp.MustCompile("^[a-z]+-[a-zA-Z0-9._-]+$")

func (w ossWorkflow) rename(ctx context.Context, actor string, raw json.RawMessage) (any, error) {
	var in struct{ OldID, NewID string }
	if json.Unmarshal(raw, &in) != nil || in.OldID == "" || in.OldID == in.NewID || !ossWorkflowID.MatchString(in.NewID) {
		return nil, httpapi.ErrOSSWorkflowInput
	}
	row, err := w.local.GetIssue(ctx, in.OldID)
	if err != nil {
		return nil, err
	}
	if row == nil || row.IssueType == "bdp" || row.ID != in.OldID {
		return nil, httpapi.ErrOSSWorkflowInput
	}
	if _, err = w.local.GetIssue(ctx, in.NewID); err == nil {
		return nil, httpapi.ErrOSSWorkflowInput
	} else if !errors.Is(err, storage.ErrNotFound) {
		return nil, err
	}
	rows, err := w.local.SearchIssues(ctx, "", workapi.BuildOSSGateRenameFilter())
	if err != nil {
		return nil, err
	}
	prefix, err := w.local.GetConfig(ctx, "issue_prefix")
	if err != nil {
		return nil, err
	}
	allowed, err := w.local.GetConfig(ctx, "allowed_prefixes")
	if err != nil {
		return nil, err
	}
	if err := renameIssueKeepingBeadGates(ctx, w.local, row, in.NewID, beadGatesByTarget(rows)[in.OldID], actor); err != nil {
		return nil, err
	}
	short := renameShortForm(in.OldID, append([]string{prefix}, strings.Split(allowed, ",")...))
	report := updateReferencesInAllIssues(ctx, w.local, in.OldID, in.NewID, short, actor)
	var output strings.Builder
	output.WriteString("Renamed " + in.OldID + " -> " + in.NewID + "\n")
	report.write(&output, in.OldID, in.NewID)
	return output.String(), nil
}

func (w ossWorkflow) renamePrefix(ctx context.Context, actor string, raw json.RawMessage) (any, error) {
	var in struct {
		NewPrefix                string
		DryRun, MintOnly, Repair bool
	}
	if json.Unmarshal(raw, &in) != nil || in.MintOnly && in.Repair || validatePrefix(in.NewPrefix) != nil {
		return nil, httpapi.ErrOSSWorkflowInput
	}
	next := strings.TrimRight(in.NewPrefix, "-")
	old, err := w.local.GetConfig(ctx, "issue_prefix")
	if err != nil {
		return nil, err
	}
	old = strings.TrimRight(old, "-")
	if old == "" || next == "" {
		return nil, httpapi.ErrOSSWorkflowInput
	}
	if in.MintOnly {
		if old == next {
			return nil, httpapi.ErrOSSWorkflowInput
		}
		return mintOnlyPrefix(ctx, w.local, old, next, in.DryRun)
	}
	issues, err := w.local.SearchIssues(ctx, "", workapi.BuildInfoIssueFilter())
	if err != nil {
		return nil, err
	}
	for _, i := range issues {
		if i == nil || i.IssueType == "bdp" {
			return nil, httpapi.ErrOSSWorkflowInput
		}
	}
	prefixes := detectPrefixes(issues)
	if len(prefixes) > 1 {
		if !in.Repair {
			return nil, httpapi.ErrOSSWorkflowInput
		}
		return w.repair(ctx, actor, next, issues, prefixes, in.DryRun)
	}
	detected := old
	for prefix := range prefixes {
		detected = prefix
	}
	if detected == next && old == next {
		return nil, httpapi.ErrOSSWorkflowInput
	}
	result := map[string]any{"old_prefix": detected, "new_prefix": next, "issues_count": len(issues), "dry_run": in.DryRun}
	if detected == next {
		result["old_prefix"] = old
		result["issues_count"] = 0
		result["config_repaired"] = true
	}
	if in.DryRun {
		return result, nil
	}
	gates := beadGatesByTarget(issues)
	pattern := regexp.MustCompile(`\b` + regexp.QuoteMeta(detected) + `-(\d+)\b`)
	for _, issue := range issues {
		id := rewriteIssueID(detected, next, issue.ID)
		if id == issue.ID {
			continue
		}
		rewriteRepairText(issue, func(text string) string { return pattern.ReplaceAllString(text, next+"-$1") })
		if err := renameIssueKeepingBeadGates(ctx, w.local, issue, id, gates[issue.ID], actor); err != nil {
			return nil, err
		}
	}
	return result, w.local.SetConfig(ctx, "issue_prefix", next)
}

func (w ossWorkflow) repair(ctx context.Context, actor, next string, issues []*types.Issue, prefixes map[string]int, dry bool) (any, error) {
	known, err := repairKnownPrefixes(ctx, w.local, prefixes)
	if err != nil {
		return nil, err
	}
	plan, err := planPrefixRepair(ctx, next, issues, known, actor, repairRetiredLookup(w.local))
	if err != nil {
		return nil, err
	}
	var refused []unrepointedEdge
	if !dry {
		byID := make(map[string]*types.Issue, len(issues))
		for _, i := range issues {
			byID[i.ID] = i
		}
		gates := beadGatesByTarget(issues)
		pattern := regexp.MustCompile(`\b[a-z][a-z0-9-]*-[a-z0-9]+\b`)
		for _, move := range plan.Renames {
			issue := byID[move.OldID]
			rewriteRepairText(issue, func(text string) string {
				return pattern.ReplaceAllStringFunc(text, func(id string) string {
					if root, ok := plan.rootMap[id]; ok {
						return root
					}
					return id
				})
			})
			if err := renameIssueKeepingBeadGates(ctx, w.local, issue, move.NewID, gates[move.OldID], actor); err != nil {
				return nil, err
			}
		}
		refused, err = repointRepairedDependencies(ctx, w.local, plan, issues, actor)
		if err != nil {
			return nil, err
		}
		if err := w.local.SetConfig(ctx, "issue_prefix", next); err != nil {
			return nil, err
		}
	}
	renames := plan.Renames
	if renames == nil {
		renames = []prefixRepairRename{}
	}
	collisions := plan.Collisions
	if collisions == nil {
		collisions = []prefixRepairCollision{}
	}
	if refused == nil {
		refused = []unrepointedEdge{}
	}
	result := map[string]interface{}{
		"target_prefix":     next,
		"prefixes_found":    len(prefixes),
		"issues_repaired":   len(plan.Renames),
		"issues_unchanged":  plan.Unchanged,
		"dry_run":           dry,
		"renames":           renames,
		"collisions":        collisions,
		"unrepointed_edges": refused,
	}
	return result, nil
}
