package main

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

type ossMigrationProbe struct {
	storage.DoltStorage
	repo, branch, resolution string
	migrations               int
}

func (p *ossMigrationProbe) ApplySchemaMigrations(context.Context) (int, error) {
	p.migrations++
	return 1, nil
}
func (p *ossMigrationProbe) GetConfig(context.Context, string) (string, error) { return p.branch, nil }
func (p *ossMigrationProbe) SetConfig(_ context.Context, k, v string) error {
	if k != "sync.branch" {
		panic(k)
	}
	p.branch = v
	return nil
}
func (p *ossMigrationProbe) SearchIssues(context.Context, string, types.IssueFilter) ([]*types.Issue, error) {
	return []*types.Issue{{ID: "demo-1", SourceRepo: p.repo}}, nil
}
func (p *ossMigrationProbe) GetAllDependencyRecords(context.Context) (map[string][]*types.Dependency, error) {
	return nil, nil
}
func (p *ossMigrationProbe) GetIssue(context.Context, string) (*types.Issue, error) {
	return &types.Issue{ID: "demo-1", SourceRepo: p.repo}, nil
}
func (p *ossMigrationProbe) GetCurrentCommit(context.Context) (string, error) { return "before", nil }
func (p *ossMigrationProbe) GetConflicts(context.Context) ([]storage.Conflict, error) {
	return nil, nil
}
func (p *ossMigrationProbe) GetConflictRows(context.Context, string) ([]storage.ConflictRow, error) {
	return nil, nil
}
func (p *ossMigrationProbe) ResolveConflictRows(_ context.Context, t string, ids []string, s string) (int, error) {
	if t != "issues" || len(ids) != 1 || ids[0] != "demo-1" {
		panic("wrong row")
	}
	p.resolution = s
	return 1, nil
}
func (p *ossMigrationProbe) GetMergeBlockers(context.Context) (storage.MergeBlockers, error) {
	return storage.MergeBlockers{Merging: true}, nil
}

func TestOSSMigrationGuards(t *testing.T) {
	p := &ossMigrationProbe{repo: "left", branch: "main"}
	run := func(member, payload string, ok bool) {
		t.Helper()
		var args map[string]json.RawMessage
		if err := json.Unmarshal([]byte(payload), &args); err != nil {
			t.Fatal(err)
		}
		result, err := ossMigrationCall(t.Context(), p, member, args, "operator")
		if (err == nil) != ok || ok && result == nil {
			t.Fatalf("%s %s = %v, %v", member, payload, result, err)
		}
	}
	run("migrate/schema", `{"force":true}`, false)
	run("migrate/schema", `{}`, true)
	if p.migrations != 1 {
		t.Fatal(p.migrations)
	}
	run("migrate/sync", `{"branch":"../escape"}`, false)
	run("migrate/sync", `{"branch":"next","dryRun":true}`, true)
	if p.branch != "main" {
		t.Fatal("dry run changed branch")
	}
	run("migrate/sync", `{"branch":"next"}`, true)
	if p.branch != "next" {
		t.Fatal("branch unchanged")
	}
	run("migrate/issues", `{"fromRepo":"left","toRepo":"right"}`, false)
	run("migrate/issues", `{"fromRepo":"left","toRepo":"right","label":[" "],"yes":true}`, false)
	run("migrate/issues", `{"fromRepo":"left","toRepo":"right","dryRun":true}`, true)
	run("conflicts/resolve", `{"table":"config","all":true,"ours":true}`, false)
	run("conflicts/resolve", `{"issueIds":["demo-1"],"ours":true,"theirs":true}`, false)
	run("conflicts/resolve", `{"issueIds":["demo-1"],"ours":true,"noCommit":true}`, true)
	if p.resolution != "ours" {
		t.Fatal("row resolution not invoked")
	}
}
