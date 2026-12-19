package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

func TestOSSTrackerStatusRedactsCredentials(t *testing.T) {
	cfg := desiredSettings{"ado.org": "acme", "ado.url": "https://name:sentinel@example.invalid/base?key=sentinel#sentinel", "ado.pat": "sentinel", "ado.projects": "one,two,one"}
	got, err := ossTrackerStatus(context.Background(), "ado", cfg.GetConfig, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sentinel") {
		t.Fatal("credential appeared in status")
	}
	status := got.(adoStatusResult)
	if !status.Configured || !status.HasToken || status.URL != "https://example.invalid/base" || status.Project != "one" || len(status.Projects) != 2 {
		t.Fatal("incorrect status")
	}
}

func TestOSSTrackerStatusJiraCounts(t *testing.T) {
	cfg := desiredSettings{"jira.url": "https://example.invalid", "jira.projects": "ONE,TWO", "jira.last_sync": "yesterday"}
	linked, other := "https://example.invalid/browse/ONE-1", "https://other.invalid/browse/ONE-2"
	got, err := ossTrackerStatus(context.Background(), "jira", cfg.GetConfig, func(context.Context) ([]*types.Issue, error) {
		return []*types.Issue{{}, {ExternalRef: &linked}, {ExternalRef: &other}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	status := got.(map[string]any)
	if status["configured"] != true || status["jira_project"] != "ONE" || status["total_issues"] != 3 || status["with_jira_ref"] != 1 || status["pending_push"] != 1 || status["last_sync"] != "yesterday" {
		t.Fatalf("wrong counts: %v", status)
	}
}

func TestOSSTrackerStatusReadFailure(t *testing.T) {
	_, err := ossTrackerStatus(context.Background(), "jira", func(context.Context, string) (string, error) { return "", errors.New("sentinel") }, nil)
	if err == nil || strings.Contains(err.Error(), "sentinel") {
		t.Fatal("expected a sanitized read failure")
	}
}

func TestOSSTrackerReadsRequireOptIn(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_OSS_TRACKERS", "")
	if len(ossTrackerReads(nil)) != 0 {
		t.Fatal("tracker installed by default")
	}
	t.Setenv("BD_EXPERIMENTAL_OSS_TRACKERS", "jira,unknown,ado")
	cfg := desiredSettings{"ado.org": "demo", "ado.pat": "fixture", "ado.project": "one"}
	reads := ossTrackerReads(func(ctx context.Context, read ossTrackerQuery) (any, error) { return read(ctx, cfg.GetConfig, nil) })
	if len(reads) != 3 || reads["jira/status"] == nil || reads["ado/projects"] == nil || reads["ado/status"] == nil {
		t.Fatal("unexpected provider selection")
	}
	value, err := reads["ado/status"](context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !value.(adoStatusResult).Configured {
		t.Fatal("wrong tracker selected")
	}
}
