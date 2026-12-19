package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
)

// GitHub access is opt-in for one server-selected repository. Never follow
// a gate's metadata to a different repository with the server's identity.
func (w ossWorkflow) installDiscovery(cfg *httpapi.Config) {
	repo, err := validateGitHubRepo(config.PrivateGetenv("BD_EXPERIMENTAL_OSS_GATE_REPO"))
	if err != nil || strings.Count(repo, "/") != 1 || strings.HasPrefix(repo, "-") {
		return
	}
	q, err := uow.NewQuerier(w.provider)
	if err != nil {
		return
	}
	cfg.OSSWorkflowOps["gate/discover"] = func(ctx context.Context, actor string, raw json.RawMessage) (any, error) {
		in := struct {
			Branch, MaxAge string
			Limit          int
			DryRun         bool
		}{MaxAge: "30m", Limit: 10}
		if json.Unmarshal(raw, &in) != nil || in.Limit < 1 || in.Limit > 1000 || strings.HasPrefix(in.Branch, "-") {
			return nil, httpapi.ErrOSSWorkflowInput
		}
		age, err := time.ParseDuration(in.MaxAge)
		if err != nil || age <= 0 {
			return nil, httpapi.ErrOSSWorkflowInput
		}
		gates, err := findPendingGatesWith(ctx, q)
		if err != nil {
			return nil, err
		}
		if len(gates) == 0 {
			return map[string]int{"matched": 0}, nil
		}
		branch := in.Branch
		if branch == "" {
			branch = getGitBranchForGateDiscovery()
		}
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		matches := matchGatesToRuns(gates, age, func(selected, hint string) ([]GHWorkflowRun, error) {
			if selected != "" && !strings.EqualFold(selected, repo) || strings.HasPrefix(hint, "-") {
				return nil, httpapi.ErrOSSWorkflowInput
			}
			return queryGitHubRunsInRepoWithRunner(branchFilterForRepo(branch, selected, in.Branch != ""), in.Limit, repo, hint, func(args ...string) ([]byte, []byte, error) {
				cmd := exec.CommandContext(ctx, "gh", args...) // #nosec G204 -- fixed run list, explicit operator repository, no shell
				out, err := cmd.Output()
				return out, nil, err
			})
		})
		var matched []gateDiscoveryMatch
		for _, match := range matches {
			if match.err != nil {
				return nil, match.err
			}
			if match.run != nil {
				matched = append(matched, match)
			}
		}
		receipt := map[string]int{"matched": len(matched)}
		if in.DryRun || len(matched) == 0 {
			return receipt, nil
		}
		return uow.RunTxResult(ctx, w.provider, func(ctx context.Context, uw uow.UnitOfWork) (any, string, error) {
			writer := newUOWMolWriter(uw)
			for _, pair := range matched {
				gate, err := writer.GetIssue(ctx, pair.gate.ID)
				if err != nil {
					return nil, "", err
				}
				if gate == nil || gate.IssueType != types.TypeGate || gate.Status == types.StatusClosed || !needsDiscovery(gate) || !gate.UpdatedAt.Equal(pair.gate.UpdatedAt) || gate.AwaitID != pair.gate.AwaitID || pair.run.DatabaseID <= 0 {
					return nil, "", fmt.Errorf("stale gate match")
				}
				if err := writer.UpdateIssue(ctx, gate.ID, map[string]any{"await_id": strconv.FormatInt(pair.run.DatabaseID, 10)}, actor); err != nil {
					return nil, "", err
				}
			}
			return receipt, "bd: gate discover", nil
		})
	}
}
