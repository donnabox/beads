package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
	"github.com/steveyegge/beads/issueops"
)

type ossHistoryArgs struct {
	DryRun, Force, Full, SkipDecay, SkipDolt         bool
	Days, OlderThan, Tier, Limit, BatchSize, Workers int
	All, Analyze, Apply, Auto, Dolt, Stats           bool
	ID, SummaryText, Actor                           string
}

// Use the same plans and candidate selection as the CLI. The separately
// authorized apply path uses the storage backend over its own connection;
// never run the path-based archiver or a summarizer on the caller's behalf.
func ossHistoryCall(ctx context.Context, src storage.DoltStorage, member string, args map[string]json.RawMessage, _ string) (any, error) {
	in := ossHistoryArgs{Days: 30, OlderThan: 90, Tier: 1, BatchSize: 10, Workers: 5}
	raw, err := json.Marshal(args)
	if err != nil || json.Unmarshal(raw, &in) != nil || in.Days < 0 || in.Days > 365000 || in.OlderThan < 0 || in.OlderThan > 365000 || in.Limit < 0 || in.Workers < 1 || in.BatchSize < 1 {
		return nil, httpapi.ErrOSSAdministrationDenied
	}
	if member == "admin/compact" {
		return in.compaction(ctx, src)
	}
	if !in.DryRun {
		return in.applyHistory(ctx, src, member, config.PrivateGetenv("BD_EXPERIMENTAL_OSS_HISTORY_APPLY"))
	}
	entries, err := src.Log(ctx, 0)
	if err != nil {
		return nil, err
	}
	switch member {
	case "compact":
		cutoff := time.Now().AddDate(0, 0, -in.Days)
		var plan compactPlan
		if len(entries) > 0 {
			plan = planCompaction(entries, cutoff)
		}
		out := map[string]any{"dry_run": true, "total_commits": len(entries), "old_commits": plan.oldCommits, "recent_commits": len(plan.recentHashes), "cutoff_days": in.Days, "cutoff_date": cutoff.Format("2006-01-02"), "initial_hash": plan.initialHash, "boundary_hash": plan.boundaryHash}
		if plan.refusal != nil {
			out["refusal"] = plan.refusal.jsonFields()
		}
		return out, nil
	case "flatten":
		if _, ok := storage.UnwrapStore(src).(storage.Flattener); !ok {
			return nil, httpapi.ErrOSSMaintenanceUnsupported
		}
		initial := ""
		if len(entries) > 0 {
			initial = entries[len(entries)-1].Hash
		}
		out := map[string]any{"dry_run": true, "commit_count": len(entries), "initial_hash": initial, "would_flatten": len(entries) > 1}
		if p, ok := storage.UnwrapStore(src).(storage.RemoteRefPruner); ok {
			refs, err := p.ListRemoteRefs(ctx)
			if err != nil {
				return nil, err
			}
			tags, err := p.ListTags(ctx)
			if err != nil {
				return nil, err
			}
			out["remote_refs"] = refs
			out["tags"] = tags
		}
		addGCSizeJSON(out, storeSizeBytesForStore(ctx, src), -1)
		return out, nil
	case "gc":
		return in.gcPlan(ctx, src, len(entries))
	}
	return nil, httpapi.ErrOSSMaintenanceUnsupported
}

func (in ossHistoryArgs) gcPlan(ctx context.Context, src storage.DoltStorage, commits int) (any, error) {
	started := time.Now()
	decay := map[string]any{"name": "Decay", "skipped": in.SkipDecay}
	compact := map[string]any{"name": "Compact", "skipped": false, "detail": "nothing to compact"}
	dolt := map[string]any{"name": "Dolt GC", "skipped": in.SkipDolt}
	out := map[string]any{"dry_run": true, "phases": []map[string]any{decay, compact, dolt}}
	if !in.SkipDecay {
		cutoff := started.UTC().AddDate(0, 0, -in.OlderThan)
		issues, retained, err := storage.SearchIssuesWithConfig(ctx, src, "", workapi.BuildOSSDecayFilter(cutoff), issueops.SettingKeyTypesRetained)
		if err != nil {
			return nil, err
		}
		candidates, _ := filterClosedDeletionCandidates(issues, &cutoff)
		candidates, kept := holdBackRetainedTypes(candidates, retained)
		decay["detail"] = fmt.Sprintf("would delete %d closed issue(s)", len(candidates))
		if kept > 0 {
			out["retention_required"] = kept
		}
	}
	if commits > 1 {
		compact["detail"] = fmt.Sprintf("%d commits (dry-run)", commits)
	}
	if !in.SkipDolt {
		_, ok := storage.UnwrapStore(src).(storage.GarbageCollector)
		switch {
		case !ok:
			dolt["detail"] = "not supported"
		case in.Full:
			dolt["detail"] = "would run full DOLT_GC()"
		default:
			dolt["detail"] = "would run DOLT_GC()"
		}
	}
	out["elapsed_ms"] = time.Since(started).Milliseconds()
	return out, nil
}

func (in ossHistoryArgs) compaction(ctx context.Context, src storage.DoltStorage) (any, error) {
	if in.Dolt || in.Apply || in.SummaryText != "" || in.Tier != 1 || in.Auto && !in.DryRun {
		return nil, httpapi.ErrOSSMaintenanceUnsupported
	}
	if in.Analyze && in.Auto || in.ID != "" && in.All {
		return nil, httpapi.ErrOSSAdministrationDenied
	}
	if in.Stats {
		tier1, err := src.GetTier1Candidates(ctx)
		if err != nil {
			return nil, err
		}
		tier2, err := src.GetTier2Candidates(ctx)
		if err != nil {
			return nil, err
		}
		sum := func(rows []*types.CompactionCandidate) int {
			total := 0
			for _, r := range rows {
				total += r.OriginalSize
			}
			return total
		}
		return map[string]any{"tier1": map[string]any{"candidates": len(tier1), "total_size": sum(tier1)}, "tier2": map[string]any{"candidates": len(tier2), "total_size": sum(tier2), "implemented": false}}, nil
	}
	if !in.Analyze && !in.DryRun {
		return nil, httpapi.ErrOSSMaintenanceUnsupported
	}
	ids := []string{}
	if in.ID != "" {
		if !in.Analyze && !in.Force {
			eligible, _, err := src.CheckEligibility(ctx, in.ID, in.Tier)
			if err != nil {
				return nil, err
			}
			if !eligible {
				return nil, httpapi.ErrOSSAdministrationDenied
			}
		}
		ids = append(ids, in.ID)
	} else {
		rows, err := src.GetTier1Candidates(ctx)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if in.Limit > 0 && len(ids) >= in.Limit {
				break
			}
			ids = append(ids, row.IssueID)
		}
	}
	candidates := make([]map[string]any, 0, len(ids))
	total := 0
	for _, id := range ids {
		i, err := src.GetIssue(ctx, id)
		if err != nil {
			return nil, err
		}
		if i == nil || i.IssueType == "bdp" {
			return nil, httpapi.ErrOSSAdministrationDenied
		}
		size := len(i.Description) + len(i.Design) + len(i.Notes) + len(i.AcceptanceCriteria)
		total += size
		row := map[string]any{"id": i.ID, "title": i.Title, "size_bytes": size, "tier": in.Tier, "compacted": i.CompactionLevel > 0}
		if in.Analyze {
			row["description"], row["design"], row["notes"], row["acceptance_criteria"] = i.Description, i.Design, i.Notes, i.AcceptanceCriteria
			age := 0
			if i.ClosedAt != nil {
				age = int(time.Since(*i.ClosedAt).Hours() / 24)
			}
			row["age_days"] = age
		}
		candidates = append(candidates, row)
	}
	return map[string]any{"dry_run": in.DryRun, "tier": in.Tier, "candidates": candidates, "summary": map[string]int{"total_candidates": len(candidates), "total_content_bytes": total}}, nil
}

// A separate process environment value pins the member, retention window
// and exact main HEAD. The maintenance allowlist and branch lock still apply.
// The native rewrite routines preserve incoming rows via soft reset, but
// intentionally rewrite commit identities. Do not prune remotes on a server.
func (in ossHistoryArgs) applyHistory(ctx context.Context, src storage.DoltStorage, member, policy string) (any, error) {
	unsupported, deny := httpapi.ErrOSSMaintenanceUnsupported, httpapi.ErrOSSAdministrationDenied
	if policy == "" {
		return nil, unsupported
	}
	if !in.Force {
		return nil, deny
	}
	pin := member
	switch member {
	case "compact":
		pin = fmt.Sprintf("compact/%d", in.Days)
	case "flatten":
	case "gc":
		// Native decay selects and then deletes in separate calls. A concurrently
		// reopened issue has no guarded delete on this surface.
		if !in.SkipDecay || in.SkipDolt {
			return nil, unsupported
		}
		if in.Full {
			pin = "gc/full"
		}
	default:
		return nil, unsupported
	}
	head, err := src.GetCurrentCommit(ctx)
	if err != nil || head == "" || policy != pin+"@"+head {
		return nil, deny
	}
	st := storage.UnwrapStore(src)
	refs, ok := st.(storage.RemoteRefPruner)
	if !ok {
		return nil, unsupported
	}
	remote, err := refs.ListRemoteRefs(ctx)
	if err != nil || len(remote) > 0 {
		return nil, deny
	}
	tags, err := refs.ListTags(ctx)
	if err != nil || len(tags) > 0 {
		return nil, deny
	}
	branches, err := src.ListBranches(ctx)
	if err != nil || len(branches) != 1 || branches[0] != "main" {
		return nil, deny
	}
	entries, err := src.Log(ctx, 0)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, deny
	}
	branch, err := src.CurrentBranch(ctx)
	if err != nil || branch != "main" {
		return nil, deny
	}
	status, err := src.Status(ctx)
	if err != nil || status == nil || len(status.Staged) > 0 || len(status.Unstaged) > 0 {
		return nil, deny
	}
	current, err := src.GetCurrentCommit(ctx)
	if err != nil || current != head {
		return nil, deny
	}
	started := time.Now()
	if member == "gc" {
		gc, ok := st.(storage.GarbageCollector)
		if !ok {
			return nil, unsupported
		}
		if _, ok := st.(storage.FullGarbageCollector); in.Full && !ok {
			return nil, unsupported
		}
		before := storeSizeBytesForStore(ctx, src)
		mode, err := runDoltGCPass(ctx, gc, in.Full)
		if err != nil {
			return nil, err
		}
		info := map[string]any{"mode": mode, "remote_refs": 0, "tags": 0}
		addGCSizeJSON(info, before, storeSizeBytesForStore(ctx, src))
		phases := []map[string]any{{"name": "Decay", "skipped": true}, {"name": "Compact", "skipped": false, "detail": fmt.Sprintf("%d commits", len(entries))}, {"name": "Dolt GC", "skipped": false, "detail": "complete"}}
		return map[string]any{"dry_run": false, "phases": phases, "elapsed_ms": time.Since(started).Milliseconds(), "dolt_gc": info}, nil
	}
	collector, ok := st.(storage.FullGarbageCollector)
	if !ok {
		return nil, unsupported
	}
	if member == "flatten" {
		f, ok := st.(storage.Flattener)
		if !ok {
			return nil, unsupported
		}
		if len(entries) <= 1 {
			return map[string]any{"success": true, "message": "already flat", "commit_count": len(entries)}, nil
		}
		if err := f.Flatten(ctx); err != nil {
			return nil, err
		}
	} else {
		compactor, ok := st.(storage.Compactor)
		if !ok {
			return nil, unsupported
		}
		plan := planCompaction(entries, started.AddDate(0, 0, -in.Days))
		if plan.headHash != head || plan.refusal != nil {
			return nil, deny
		}
		if plan.oldCommits <= 1 {
			return map[string]any{"success": true, "message": "nothing to compact", "total_commits": len(entries), "old_commits": plan.oldCommits}, nil
		}
		if plan.boundaryHash == "" {
			return nil, deny
		}
		if err := compactor.Compact(ctx, plan.initialHash, plan.boundaryHash, plan.headHash, plan.oldCommits, plan.recentHashes); err != nil {
			return nil, err
		}
	}
	// Report the observed history, not a guessed count. A follow-up collection
	// failure does not undo the rewrite and must not invite retrying that write.
	result := map[string]any{"success": true, "commits_before": len(entries)}
	if after, err := src.Log(ctx, 0); err == nil {
		result["commits_after"] = len(after)
	} else {
		result["message"] = "history rewritten; commit count unavailable"
	}
	if err := collector.DoltGCFull(ctx); err != nil {
		result["message"] = "history rewritten; full garbage collection failed"
	} else {
		result["gc_mode"] = gcModeFull
	}
	result["elapsed_ms"] = time.Since(started).Milliseconds()
	return result, nil
}
