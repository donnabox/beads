package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/schema"
	"github.com/steveyegge/beads/internal/utils"
)

// These calls operate on the store serve opened. They must never run the CLI
// pre-run hooks, set process-wide consent flags or open a caller-named store.
func ossMigrationCall(ctx context.Context, src storage.DoltStorage, member string, args map[string]json.RawMessage, actor string) (any, error) {
	if src == nil || strings.TrimSpace(actor) == "" {
		return nil, errOSSAdminDenied
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch member {
	case "migrate/schema":
		var force bool
		if err := ossMigrationArgs(args, map[string]any{"force": &force}); err != nil || force {
			return nil, errOSSAdminDenied
		}
		migrator, ok := storage.UnwrapStore(src).(storage.SchemaMigrator)
		if !ok {
			return nil, errOSSAdminDenied
		}
		applied, err := migrator.ApplySchemaMigrations(ctx)
		if err != nil {
			return nil, err
		}
		status := "current"
		if applied > 0 {
			status = "applied"
		}
		return map[string]any{"status": status, "applied": applied, "latest_version": schema.LatestVersion()}, nil
	case "migrate/sync":
		var branch string
		var dry bool
		if err := ossMigrationArgs(args, map[string]any{"branch": &branch, "dryRun": &dry}); err != nil || !ossBranchName.MatchString(branch) {
			return nil, errOSSAdminDenied
		}
		current, err := src.GetConfig(ctx, "sync.branch")
		if err != nil {
			return nil, err
		}
		if dry {
			return map[string]any{"branch": branch, "previous": current, "dry_run": true, "changed": current != branch}, nil
		}
		if current == branch {
			return map[string]any{"branch": branch, "status": "unchanged", "message": "sync.branch already set to this value"}, nil
		}
		if err := src.SetConfig(ctx, "sync.branch", branch); err != nil {
			return nil, err
		}
		return map[string]any{"status": "success", "previous": current, "branch": branch, "message": "Enabled separate branch workflow"}, nil
	case "migrate/issues":
		return ossMigrateIssues(ctx, src, args, actor)
	case "conflicts/resolve":
		return ossResolve(ctx, src, args)
	}
	return nil, errOSSAdminDenied
}

func ossMigrationArgs(args map[string]json.RawMessage, fields map[string]any) error {
	for k, v := range args {
		if dest, ok := fields[k]; !ok || strings.TrimSpace(string(v)) == "null" || json.Unmarshal(v, dest) != nil {
			return errOSSAdminDenied
		}
	}
	return nil
}

func ossMigrateIssues(ctx context.Context, src storage.DoltStorage, args map[string]json.RawMessage, actor string) (any, error) {
	p := migrateIssuesParams{priority: -1, withinFromOnly: true, include: "none"}
	err := ossMigrationArgs(args, map[string]any{
		"fromRepo": &p.from, "toRepo": &p.to, "id": &p.ids, "label": &p.labels, "priority": &p.priority, "type": &p.issueType, "status": &p.status,
		"strict": &p.strict, "dryRun": &p.dryRun, "include": &p.include, "withinFromOnly": &p.withinFromOnly, "yes": &p.yes,
	})
	// SourceRepo stores a label, not an instruction to visit a path.
	if err != nil || !ossBranchName.MatchString(p.from) || !ossBranchName.MatchString(p.to) || p.from == p.to || p.priority < -1 || p.priority > 4 || !p.withinFromOnly || (!p.dryRun && !p.yes) {
		return nil, errOSSAdminDenied
	}
	switch p.include {
	case "none", "upstream", "downstream", "closure":
	default:
		return nil, errOSSAdminDenied
	}
	p.labels = utils.NormalizeLabels(p.labels)
	if args["label"] != nil && len(p.labels) == 0 || args["id"] != nil && len(p.ids) == 0 {
		return nil, errOSSAdminDenied
	}
	candidates, err := findCandidateIssues(ctx, src, p)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		if p.strict {
			return nil, errOSSAdminDenied
		}
		return map[string]string{"message": "No issues match the specified filters"}, nil
	}
	ids, stats, err := expandMigrationSet(ctx, src, candidates, p)
	if err != nil {
		return nil, err
	}
	orphans, err := checkOrphanedDependencies(ctx, src)
	if err != nil {
		return nil, err
	}
	if len(orphans) != 0 && p.strict {
		return nil, errOSSAdminDenied
	}
	plan := buildMigrationPlan(candidates, ids, stats, orphans, p.from, p.to)
	for _, id := range ids {
		row, err := src.GetIssue(ctx, id)
		if err != nil || row == nil || row.ID != id || row.IssueType == "bdp" || row.SourceRepo != p.from {
			return nil, errOSSAdminDenied
		}
	}
	if p.dryRun {
		return map[string]any{"plan": plan, "dry_run": true}, nil
	}
	err = src.RunInTransaction(ctx, fmt.Sprintf("bd: migrate %d issues to %s", len(ids), p.to), func(tx storage.Transaction) error {
		for _, id := range ids {
			row, err := tx.GetIssue(ctx, id)
			if err != nil || row == nil || row.ID != id || row.IssueType == "bdp" || row.SourceRepo != p.from {
				return errOSSAdminDenied
			}
			if err := tx.UpdateIssue(ctx, id, map[string]any{"source_repo": p.to}, actor); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"plan": plan, "success": true}, nil
}

func ossResolve(ctx context.Context, src storage.DoltStorage, args map[string]json.RawMessage) (any, error) {
	var ids []string
	var table, strategy string
	var all, noCommit, ours, theirs, conclude bool
	err := ossMigrationArgs(args, map[string]any{"issueIds": &ids, "all": &all, "table": &table, "strategy": &strategy, "ours": &ours, "theirs": &theirs, "noCommit": &noCommit, "conclude": &conclude})
	if err != nil || table != "" && table != "issues" || ours && theirs {
		return nil, errOSSAdminDenied
	}
	if conclude {
		if len(ids) > 0 || all || ours || theirs || strategy != "" || table != "" || noCommit {
			return nil, errOSSAdminDenied
		}
	} else {
		if all == (len(ids) > 0) || all && table != "issues" {
			return nil, errOSSAdminDenied
		}
		if ours && strategy != "" && strategy != "ours" || theirs && strategy != "" && strategy != "theirs" {
			return nil, errOSSAdminDenied
		}
		if ours {
			strategy = "ours"
		}
		if theirs {
			strategy = "theirs"
		}
		if strategy != "ours" && strategy != "theirs" {
			return nil, errOSSAdminDenied
		}
	}
	raw := storage.UnwrapStore(src)
	inspector, ok := raw.(storage.MergeBlockerInspector)
	if !ok {
		return nil, errOSSAdminDenied
	}
	recompute, canRecompute := blockedAfterMergeRecomputerFor(src)
	if !noCommit && !canRecompute {
		return nil, errOSSAdminDenied
	}
	before, err := src.GetCurrentCommit(ctx)
	if err != nil {
		return nil, err
	}
	resolved := 0
	if !conclude {
		rows, ok := raw.(storage.ConflictInspector)
		if !ok {
			return nil, errOSSAdminDenied
		}
		if all {
			live, err := rows.GetConflictRows(ctx, "issues")
			if err != nil {
				return nil, err
			}
			if len(live) > 0 {
				if err := src.ResolveConflicts(ctx, "issues", strategy); err != nil {
					return nil, err
				}
				resolved = len(live)
			}
		} else {
			resolved, err = rows.ResolveConflictRows(ctx, "issues", ids, strategy)
			if err != nil {
				return nil, err
			}
		}
	}
	conflicts, err := src.GetConflicts(ctx)
	if err != nil {
		return nil, err
	}
	remaining := 0
	for _, c := range conflicts {
		remaining += c.Count
	}
	blockers, err := inspector.GetMergeBlockers(ctx)
	if err != nil {
		return nil, err
	}
	commit := shouldCommitResolution(resolved, remaining, noCommit, blockers)
	if conclude {
		if remaining != 0 || blockers.Blocked() {
			return nil, errOSSAdminDenied
		}
		commit = blockers.Merging
	}
	if commit {
		if err := src.CommitMergeResolution(ctx, "bd: conclude resolved merge"); err != nil {
			return nil, err
		}
		if err := recompute.RecomputeBlockedAfterMerge(ctx, before); err != nil {
			return nil, err
		}
		blockers, err = inspector.GetMergeBlockers(ctx)
		if err != nil || blockers.Merging {
			return nil, errOSSAdminDenied
		}
	}
	return map[string]any{"resolved": resolved, "strategy": strategy, "remaining": remaining, "committed": commit, "blockers": blockers, "merging": blockers.Merging}, nil
}
