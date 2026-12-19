package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/internal/utils"
	"github.com/steveyegge/beads/internal/workapi"
)

type ossWorkflow struct {
	provider uow.UnitOfWorkProvider
	local    storage.DoltStorage
}

func (w ossWorkflow) read(ctx context.Context, read workflowRead) (any, error) {
	if w.provider == nil {
		return read(ctx, w.local)
	}
	return uow.RunTxRead(ctx, w.provider, func(ctx context.Context, uw uow.UnitOfWork) (any, error) {
		return read(ctx, uowMolReader{uw: uw})
	})
}

func installOSSWorkflowOps(cfg *httpapi.Config) {
	if config.PrivateGetenv("BD_EXPERIMENTAL_BEADS_OSS") != "1" || cfg.Protocol != httpapi.ServeProtocolBDP || cfg.AllowNonLoopback {
		return
	}
	w := ossWorkflow{provider: cfg.Provider}
	if cfg.Provider == nil {
		w.local = storage.UnwrapStore(store)
	}
	if w.local == nil && w.provider == nil {
		return
	}
	ops := map[string]httpapi.OSSWorkflowOp{"mol/ready": w.ready}
	cfg.OSSWorkflowOps = ops
	if root, err := ossOrphanRoot(cfg.Workspace.BeadsDir); err == nil && config.PrivateGetenv("BD_EXPERIMENTAL_OSS_ORPHANS") == "1" {
		ops["orphans"] = func(ctx context.Context, _ string, raw json.RawMessage) (any, error) {
			var in struct {
				Label, LabelAny []string
				Details         bool
			}
			if json.Unmarshal(raw, &in) != nil {
				return nil, httpapi.ErrOSSWorkflowInput
			}
			return ossOrphanReport(ctx, w.read, root, in.Label, in.LabelAny)
		}
	}
	if cfg.EventsJournalEnabled {
		return
	}
	ops["epic/closeEligible"] = w.closeEligible
	if config.PrivateGetenv("BD_EXPERIMENTAL_OSS_WORKFLOW_MAINTENANCE") == "1" && !usesProxiedServer() && store != nil {
		maintenance := w
		maintenance.local = storage.UnwrapStore(store)
		maintenance.installMaintenance(ops)
	}
	if w.provider == nil {
		return
	}
	ops["mol/pour"] = w.spawn(false)
	ops["mol/wisp/create"] = w.spawn(true)
	ops["mol/bond"] = w.bond
	ops["mol/wisp/gc"] = w.gc
	w.installDiscovery(cfg)
}

func (w ossWorkflow) ready(ctx context.Context, _ string, _ json.RawMessage) (any, error) {
	return w.read(ctx, func(ctx context.Context, r molReader) (any, error) {
		rows, err := findGateReadyMolecules(ctx, r)
		if err != nil {
			return nil, err
		}
		if rows == nil {
			rows = []*GatedMolecule{}
		}
		return GatedReadyOutput{Molecules: rows, Count: len(rows)}, nil
	})
}

func (w ossWorkflow) recompute(ctx context.Context, _ string, _ json.RawMessage) (any, error) {
	result, err := storage.RecomputeBlocked(ctx, w.local)
	if err != nil {
		return nil, err
	}
	if result.MaintainedBy == storage.BlockedMaintainedByServer {
		return nil, fmt.Errorf("requires local store")
	}
	return map[string]int{"rows_corrected": result.RowsCorrected, "rows_abstained": result.RowsAbstained}, nil
}

func (w ossWorkflow) closeEligible(ctx context.Context, actor string, raw json.RawMessage) (any, error) {
	in := struct {
		DryRun bool
		Reason string
	}{Reason: "All children completed"}
	if json.Unmarshal(raw, &in) != nil || validateCloseReasons([]string{in.Reason}) != nil {
		return nil, httpapi.ErrOSSWorkflowInput
	}
	if w.provider != nil {
		return ossCloseEligibleWithProvider(ctx, w.provider, in.Reason, actor, in.DryRun)
	}
	rows, err := w.local.GetEpicsEligibleForClosure(ctx)
	if err != nil {
		return nil, err
	}
	return ossCloseEligible(rows, in.Reason, in.DryRun, func(id string) error { return w.local.CloseIssue(ctx, id, in.Reason, actor, "") })
}

// ossOrphanRoot limits Git history reads to a standalone workspace repository.
func ossOrphanRoot(beadsDir string) (string, error) {
	root := filepath.Dir(beadsDir)
	info, err := os.Lstat(filepath.Join(root, ".git"))
	if !filepath.IsAbs(beadsDir) || filepath.Base(beadsDir) != ".beads" || err != nil || !info.IsDir() || os.Getenv("GIT_DIR") != "" || os.Getenv("GIT_WORK_TREE") != "" || os.Getenv("GIT_COMMON_DIR") != "" {
		return "", fmt.Errorf("orphans requires a standalone workspace Git repository without Git directory overrides")
	}
	return root, nil
}

type ossOrphanInventory struct {
	issues []*types.Issue
	prefix string
}

func (p *ossOrphanInventory) GetIssuePrefix() string { return p.prefix }
func (p *ossOrphanInventory) GetOpenIssues(ctx context.Context) ([]*types.Issue, error) {
	return p.issues, ctx.Err()
}

func ossOrphanReport(ctx context.Context, withReader func(context.Context, workflowRead) (any, error), root string, all, one []string) (any, error) {
	if _, err := ossOrphanRoot(filepath.Join(root, ".beads")); err != nil {
		return nil, err
	}
	inv := &ossOrphanInventory{prefix: config.GetString("issue-prefix")}
	_, err := withReader(ctx, func(ctx context.Context, r molReader) (any, error) {
		if inv.prefix == "" {
			prefix, err := r.GetConfig(ctx, "issue_prefix")
			if err != nil {
				return nil, err
			}
			if prefix == "" {
				prefix = "bd"
			}
			inv.prefix = prefix
		}
		for _, status := range []types.Status{types.StatusOpen, types.StatusInProgress} {
			rows, err := r.SearchIssues(ctx, "", workapi.BuildOSSOrphanFilter(status, utils.NormalizeLabels(all), utils.NormalizeLabels(one)))
			if err != nil {
				return nil, err
			}
			for _, issue := range rows {
				if issue != nil && issue.IssueType != "bdp" {
					inv.issues = append(inv.issues, issue)
				}
			}
		}
		return inv, nil
	})
	if err != nil {
		return nil, err
	}
	// Release the database reader before invoking Git.
	rows, err := findOrphanedIssuesWithProvider(root, inv)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		rows = []orphanIssueOutput{}
	}
	return rows, ctx.Err()
}

type ossEpicClosure struct {
	Closed []string `json:"closed"`
	Count  *int     `json:"count"`
	Reason string   `json:"reason"`
}

// Keep native eligibility and best-effort closure semantics. A preview never
// calls closeEpic. A subsequent apply always gets a fresh eligibility set.
func ossCloseEligible(epics []*types.EpicStatus, reason string, dry bool, closeEpic func(string) error) (any, error) {
	eligible := filterEligibleEpics(epics)
	if dry && len(eligible) > 0 {
		return eligible, nil
	}
	closed := []string{}
	for _, entry := range eligible {
		if err := closeEpic(entry.Epic.ID); err == nil {
			closed = append(closed, entry.Epic.ID)
		}
	}
	count := len(closed)
	return ossEpicClosure{Closed: closed, Count: &count, Reason: reason}, nil
}
func ossCloseEligibleWithProvider(ctx context.Context, provider uow.UnitOfWorkProvider, reason, actor string, dry bool) (any, error) {
	if err := validateCloseReasons([]string{reason}); err != nil {
		return nil, err
	}
	if dry {
		return uow.RunTxRead(ctx, provider, func(ctx context.Context, uw uow.UnitOfWork) (any, error) {
			rows, err := uw.IssueUseCase().GetEpicsEligibleForClosure(ctx)
			if err != nil {
				return nil, err
			}
			return ossCloseEligible(rows, reason, true, nil)
		})
	}
	return uow.RunTxResult(ctx, provider, func(ctx context.Context, uw uow.UnitOfWork) (any, string, error) {
		rows, err := uw.IssueUseCase().GetEpicsEligibleForClosure(ctx)
		if err != nil {
			return nil, "", err
		}
		result, err := ossCloseEligible(rows, reason, false, func(id string) error {
			_, err := uw.IssueUseCase().CloseIssue(ctx, id, domain.CloseIssueParams{Reason: reason}, actor)
			return err
		})
		return result, "epic: close eligible", err
	})
}
