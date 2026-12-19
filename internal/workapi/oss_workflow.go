package workapi

import (
	"time"

	"github.com/steveyegge/beads/internal/types"
)

// The native workflow sweeps have different visibility rules from bd list.
// In particular the gate retargeting scan also needs closed and template gates.
func BuildOSSGateRenameFilter() types.IssueFilter {
	gate := types.TypeGate
	return types.IssueFilter{IssueType: &gate}
}

func BuildOSSOrphanFilter(status types.Status, all, one []string) types.IssueFilter {
	return types.IssueFilter{Status: &status, Labels: all, LabelsAny: one}
}

func BuildOSSClosedWispFilter(exclude []types.IssueType, limit int) types.IssueFilter {
	closed, ephemeral := types.StatusClosed, true
	return types.IssueFilter{Status: &closed, Ephemeral: &ephemeral, ExcludeTypes: exclude, Limit: limit}
}

func BuildOSSDecayFilter(cutoff time.Time) types.IssueFilter {
	closed := types.StatusClosed
	return types.IssueFilter{Status: &closed, ClosedBefore: &cutoff}
}
