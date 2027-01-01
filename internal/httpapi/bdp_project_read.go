package httpapi

import (
	"net/http"
	"strings"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// The existing project is the scope. Use the same native body and type as
// the changefeed, without assigning a journal ordinal to a current read.
type bdpProjectIssue struct {
	ID struct {
		ID string `json:"id"`
	} `json:"id"`
	Type         string       `json:"type"`
	StorageClass string       `json:"storageClass"`
	Body         *types.Issue `json:"body"`
}

func projectIssue(is *types.Issue) bdpProjectIssue {
	rep := bdpProjectIssue{Type: bdpIssueType, StorageClass: "durable", Body: is}
	rep.ID.ID = is.ID
	if is.Ephemeral {
		rep.StorageClass = "ephemeral"
	}
	return rep
}

// BatchGetter returns the bare row and can omit dependencies. Filter the
// same native Reader used by List, then verify the exact public ID even
// if storage matched a prefix or used case-insensitive comparison.
func (s *Server) readProjectIssue(r *http.Request, id string) (*types.Issue, error) {
	if id == "" || strings.TrimSpace(id) != id || strings.Contains(id, ",") || types.CheckFieldLen("id", id) != nil || strings.ContainsFunc(id, isControlChar) {
		return nil, nil
	}
	release, err := s.acquire(r.Context(), requestInfo(r.Context()))
	if err != nil {
		return nil, err
	}
	defer release()
	reader, err := s.reader(r)
	if err != nil {
		return nil, err
	}
	req := projectReadRequest(0)
	req.IDFilter = id
	result, err := reader.List(r.Context(), req)
	if err != nil {
		return nil, err
	}
	for _, item := range result.Items {
		if item != nil && item.Issue != nil && item.Issue.ID == id {
			return item.Issue, nil
		}
	}
	return nil, nil
}

func projectReadRequest(limit int) issueops.ListRequest {
	return issueops.ListRequest{AllFlag: true, IncludeAllTypes: true, SkipCounts: true, SortBy: string(orderCreated), Limit: &limit}
}
