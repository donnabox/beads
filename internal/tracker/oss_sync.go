package tracker

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/types"
)

var errTrackerReadOnly = errors.New("tracker write unavailable")

// Buffer the completion cursor until *all* content and link passes succeed.
// Push hashes remain per-row so a partial remote success can be recognized.
type ServiceStore struct {
	Store
	Dry               bool
	PendingCursor     string
	Order             []string
	SkipPushBacklinks bool
	previewLinks      map[string]*types.Issue
}

func (s *ServiceStore) SetLocalMetadata(ctx context.Context, key, value string) error {
	if s.Dry {
		return errTrackerReadOnly
	}
	if strings.HasSuffix(key, ".last_sync") {
		s.PendingCursor = value
		return nil
	}
	return s.Store.SetLocalMetadata(ctx, key, value)
}
func (s *ServiceStore) ApplyIssueUpdate(ctx context.Context, id string, updates map[string]any, labels []string, actor string) error {
	up, ok := s.Store.(IssueUpdater)
	if s.Dry || !ok {
		return errTrackerReadOnly
	}
	return up.ApplyIssueUpdate(ctx, id, updates, labels, actor)
}
func (s *ServiceStore) CreateIssue(ctx context.Context, issue *types.Issue, actor string) error {
	if s.Dry || issue == nil || issue.IssueType == "bdp" {
		return errTrackerReadOnly
	}
	return s.Store.CreateIssue(ctx, issue, actor)
}
func (s *ServiceStore) UpdateIssue(ctx context.Context, id string, updates map[string]any, actor string) error {
	if s.Dry {
		return errTrackerReadOnly
	}
	// The engine records outbound links after a successful individual or
	// batch create via this exact single-field write. Imported content is
	// applied separately through ApplyIssueUpdate.
	if _, link := updates["external_ref"]; link && len(updates) == 1 && s.SkipPushBacklinks {
		return nil
	}
	return s.Store.UpdateIssue(ctx, id, updates, actor)
}
func (s *ServiceStore) AddDependency(ctx context.Context, dep *types.Dependency, actor string) error {
	if s.Dry {
		return errTrackerReadOnly
	}
	return s.Store.AddDependency(ctx, dep, actor)
}

// Keep generic metadata out of external issue trackers, including their
// dependency passes. Preserve positional order on explicit push selections.
func (s *ServiceStore) SearchIssues(ctx context.Context, q string, f types.IssueFilter) ([]*types.Issue, error) {
	rows, err := s.Store.SearchIssues(ctx, q, f)
	if err != nil {
		return nil, err
	}
	out := make([]*types.Issue, 0, len(rows))
	for _, row := range rows {
		if row != nil && row.IssueType != "bdp" {
			out = append(out, row)
		}
	}
	if len(s.Order) > 0 {
		ranks := make(map[string]int, len(s.Order))
		for i, id := range s.Order {
			ranks[id] = i + 1
		}
		slices.SortStableFunc(out, func(a, b *types.Issue) int { return ranks[a.ID] - ranks[b.ID] })
	}
	return out, nil
}

func (s *ServiceStore) AllIssues(ctx context.Context) ([]*types.Issue, error) {
	return s.SearchIssues(ctx, "", types.IssueFilter{})
}

// GetIssueByExternalRef includes links that would be established during a
// bootstrap preview. No preview state is shared by two tracker requests.
func (s *ServiceStore) GetIssueByExternalRef(ctx context.Context, ref string) (*types.Issue, error) {
	if row := s.previewLinks[ref]; row != nil {
		return row, nil
	}
	row, err := s.Store.GetIssueByExternalRef(ctx, ref)
	if row != nil && row.IssueType == "bdp" {
		return nil, errTrackerReadOnly
	}
	return row, err
}

// BindBootstrap never replaces another tracker link. A match made during
// a scan must still describe the same row at commit. Only external_ref
// is writable in the issue update API. Leave source_system untouched:
// it records origin and may already identify a different import source.
func (s *ServiceStore) BindBootstrap(ctx context.Context, before *types.Issue, ref, actor string) error {
	if before == nil || before.IssueType == "bdp" || (before.ExternalRef != nil && *before.ExternalRef != "") || ref == "" || actor == "" {
		return errTrackerReadOnly
	}
	if s.Dry {
		copy := *before
		copy.ExternalRef = &ref

		if s.previewLinks == nil {
			s.previewLinks = map[string]*types.Issue{}
		}
		s.previewLinks[ref] = &copy
		return nil
	}
	st, ok := s.Store.(*uowStore)
	if !ok {
		return errTrackerReadOnly
	}
	return uow.RunTx(ctx, st.provider, func(ctx context.Context, uw uow.UnitOfWork) (string, error) {
		ops := uw.IssueUseCase()
		row, err := ops.GetIssue(ctx, before.ID)
		if err != nil {
			return "", err
		}
		if row == nil || row.IssueType != before.IssueType || row.Title != before.Title || row.SourceSystem != before.SourceSystem || !row.UpdatedAt.Equal(before.UpdatedAt) || (row.ExternalRef != nil && *row.ExternalRef != "") {
			return "", errTrackerReadOnly
		}
		_, err = ops.ApplyUpdate(ctx, before.ID, domain.UpdateSpec{Fields: map[string]any{"external_ref": ref}}, actor)
		return "bd: bind tracker issue " + before.ID, err
	})
}
