package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/steveyegge/beads/internal/audit"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/workapi"
	"github.com/steveyegge/beads/issueops"
)

// Maintenance is deliberately per-member, pinned to the startup branch and
// never inherited from the workspace's dotenv file.
func configureOSSMaintenance(cfg *httpapi.Config, src storage.DoltStorage) error {
	raw := config.PrivateGetenv("BD_EXPERIMENTAL_OSS_MAINTENANCE")
	if raw == "" || config.PrivateGetenv("BD_EXPERIMENTAL_BEADS_OSS") != "1" {
		return nil
	}
	deny := httpapi.ErrOSSAdministrationDenied
	if cfg.Protocol != httpapi.ServeProtocolBDP || cfg.AllowNonLoopback || src == nil || usesProxiedServer() {
		return deny
	}
	branch, err := src.CurrentBranch(rootCtx)
	if err != nil || branch == "" {
		return deny
	}
	var mu sync.Mutex
	calls := map[string]func(context.Context, map[string]json.RawMessage, string) (any, error){}
	for _, member := range strings.Split(raw, ",") {
		if calls[member] != nil || cfg.EventsJournalEnabled && member != "events/prune" {
			return deny
		}
		switch member {
		case "admin/compact", "compact", "gc", "flatten", "migrate/issues", "migrate/sync", "migrate/schema", "conflicts/resolve", "restore", "admin/cleanup", "prune":
		case "events/prune":
			if _, ok := storage.UnwrapStore(src).(storage.EventsJournalAccessor); !ok && uowProvider == nil {
				return deny
			}
		case "sql":
			db, ok := storage.UnwrapStore(src).(storage.RawDBAccessor)
			if !ok || db.UnderlyingDB() == nil {
				return deny
			}
		case "audit/record", "audit/label":
			if !ossAuditAllowed(cfg.Workspace.BeadsDir) {
				return deny
			}
		default:
			return deny
		}
		calls[member] = func(ctx context.Context, args map[string]json.RawMessage, actor string) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			active, err := src.CurrentBranch(ctx)
			if err != nil || branch != active {
				return nil, deny
			}
			switch member {
			case "admin/compact", "compact", "gc", "flatten":
				return ossHistoryCall(ctx, src, member, args, actor)
			case "migrate/issues", "migrate/schema", "migrate/sync", "conflicts/resolve":
				return ossMigrationCall(ctx, src, member, args, actor)
			}
			var a ossMaintenanceArgs
			b, err := json.Marshal(args)
			if err != nil {
				return nil, deny
			}
			if err = json.Unmarshal(b, &a); err != nil {
				return nil, deny
			}
			return a.call(ctx, src, member, actor, cfg.Workspace.BeadsDir)
		}
	}
	cfg.OSSMaintenance = calls
	return nil
}

func ossAuditAllowed(dir string) bool {
	path, err := audit.Path()
	if err != nil || !audit.Enabled() || filepath.Dir(path) != filepath.Clean(dir) {
		return false
	}
	info, err := os.Lstat(path)
	return errors.Is(err, os.ErrNotExist) || err == nil && info.Mode().IsRegular()
}

type ossMaintenanceArgs struct {
	IssueID, EntryID, Label, Reason, Kind, Model, Prompt, Response, ToolName, Error, Pattern, Query string
	ExitCode                                                                                        *int
	Before                                                                                          int64
	OlderThan                                                                                       json.RawMessage
	DryRun, Force, Cascade, Ephemeral, IgnoreReferences, RetainIDs, Apply                           bool
}

func (a ossMaintenanceArgs) call(ctx context.Context, src storage.DoltStorage, member, actor, dir string) (any, error) {
	deny := httpapi.ErrOSSAdministrationDenied
	switch member {
	case "events/prune":
		if a.Before <= 0 {
			return nil, deny
		}
		n, err := pruneJournal(ctx, a.Before, config.GetInt("events-journal-retain-days"), config.GetInt("events-journal-retain-rows"))
		return map[string]any{"pruned": n}, err
	case "audit/record", "audit/label":
		if !ossAuditAllowed(dir) {
			return nil, deny
		}
		if a.ExitCode != nil && *a.ExitCode < 0 {
			a.ExitCode = nil
		}
		e := audit.Entry{Kind: a.Kind, Actor: actor, IssueID: a.IssueID, Model: a.Model, Prompt: a.Prompt, Response: a.Response, ToolName: a.ToolName, ExitCode: a.ExitCode, Error: a.Error}
		if member == "audit/label" {
			if a.EntryID == "" || a.Label == "" {
				return nil, deny
			}
			e = audit.Entry{Kind: "label", Actor: actor, ParentID: a.EntryID, Label: a.Label, Reason: a.Reason}
		} else if a.Kind == "" || a.Kind == "label" {
			return nil, deny
		}
		id, err := audit.AppendIfEnabled(&e)
		if err != nil || id == "" {
			return nil, deny
		}
		if member == "audit/label" {
			return map[string]string{"id": id, "parent_id": a.EntryID, "label": a.Label}, nil
		}
		return map[string]string{"id": id, "kind": a.Kind}, nil
	case "sql":
		return ossMaintenanceQuery(ctx, src, a.Query)
	case "restore":
		issue, err := src.GetIssue(ctx, a.IssueID)
		if err != nil {
			return nil, err
		}
		if issue == nil || issue.CompactionLevel == 0 {
			return nil, deny
		}
		snap, err := src.GetCompactionSnapshot(ctx, a.IssueID)
		if err != nil {
			return nil, err
		}
		if a.Apply {
			if snap == nil {
				return nil, deny
			}
			restored, err := src.RestoreFromSnapshot(ctx, a.IssueID)
			if err != nil || restored == nil {
				return nil, deny
			}
			return src.GetIssue(ctx, a.IssueID)
		}
		if snap != nil {
			return snapshotView(issue, snap), nil
		}
		history, err := src.History(ctx, a.IssueID)
		if err != nil {
			return nil, err
		}
		var best *types.Issue
		for _, h := range history {
			if h.Issue != nil && (best == nil || issueContentSize(h.Issue) > issueContentSize(best)) {
				best = h.Issue
			}
		}
		if best == nil || issueContentSize(best) <= issueContentSize(issue) {
			return nil, deny
		}
		return best, nil
	case "prune":
		req := issueops.SweepRequest{Actor: actor, Tier: issueops.SweepDurable, IDPattern: a.Pattern, ProtectReferenced: !a.IgnoreReferences, ProtectLiveDependents: true, RetainIDs: a.RetainIDs, DryRun: a.DryRun || !a.Force}
		var older string
		if len(a.OlderThan) > 0 && json.Unmarshal(a.OlderThan, &older) != nil {
			return nil, deny
		}
		if older != "" {
			age, err := parseOlderThan(older)
			if err != nil || age <= 0 {
				return nil, deny
			}
			cutoff := time.Now().UTC().Add(-age)
			req.ClosedBefore = &cutoff
		}
		if err := workapi.ValidateSweepRequest(req); err != nil {
			return nil, deny
		}
		sw, err := src.Sweeper()
		if err != nil {
			return nil, err
		}
		result, err := sw.Sweep(ctx, req)
		if err != nil {
			return nil, err
		}
		if req.DryRun {
			return map[string]any{"dry_run": true, "prune_count": result.Swept}, nil
		}
		return map[string]any{"pruned_count": result.Swept}, nil
	case "admin/cleanup":
		var days int
		if len(a.OlderThan) > 0 && json.Unmarshal(a.OlderThan, &days) != nil || days < 0 || days > 365000 {
			return nil, deny
		}
		filter := cleanupFilter(days, a.Ephemeral)
		rows, retained, err := storage.SearchIssuesWithConfig(ctx, src, "", filter, issueops.SettingKeyTypesRetained)
		if err != nil {
			return nil, err
		}
		sel, err := selectCleanupCandidates(rows, retained, a.Cascade)
		if err != nil {
			return nil, deny
		}
		if len(sel.IDs) > 0 && !a.DryRun && !a.Force {
			return nil, deny
		}
		req := issueops.DeleteRequest{Actor: actor, IDs: sel.IDs, Cascade: a.Cascade, Force: a.Force, DryRun: a.DryRun || !a.Force}
		n := 0
		if len(sel.IDs) > 0 {
			del, err := src.Deleter()
			if err != nil {
				return nil, err
			}
			result, err := del.Delete(ctx, req)
			if err != nil {
				return nil, err
			}
			n = result.Deleted
		}
		if req.DryRun {
			return map[string]any{"preview": true, "dry_run": true, "issue_ids": append([]string{}, sel.IDs...), "cascade": a.Cascade, "would_delete": n}, nil
		}
		return map[string]any{"deleted_count": n, "retention_required": sel.RetentionRequired}, nil
	}
	return nil, deny
}

// Dispatch fixed read templates only. Client SQL never reaches the driver.
func ossMaintenanceQuery(ctx context.Context, src storage.DoltStorage, q string) (any, error) {
	var statement string
	switch strings.ToLower(strings.Join(strings.Fields(strings.TrimSuffix(strings.TrimSpace(q), ";")), " ")) {
	case "select count(*) as total from issues":
		statement = "SELECT COUNT(*) AS total FROM issues"
	case "select 1 as ok":
		statement = "SELECT 1 AS ok"
	default:
		return nil, httpapi.ErrOSSAdministrationDenied
	}
	db, ok := storage.UnwrapStore(src).(storage.RawDBAccessor)
	if !ok || db.UnderlyingDB() == nil {
		return nil, httpapi.ErrOSSAdministrationDenied
	}
	var n int64
	if err := db.UnderlyingDB().QueryRowContext(ctx, statement).Scan(&n); err != nil {
		return nil, err
	}
	key := "total"
	if statement == "SELECT 1 AS ok" {
		key = "ok"
	}
	return []map[string]int64{{key: n}}, nil
}
