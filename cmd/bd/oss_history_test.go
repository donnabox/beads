package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/types"
)

type ossHistoryStore struct {
	storage.DoltStorage
	storage.Flattener
}

func (ossHistoryStore) Log(context.Context, int) ([]storage.CommitInfo, error) {
	return []storage.CommitInfo{{Hash: "recent", Date: time.Now(), CommitOrder: 3}, {Hash: "old", Date: time.Now().AddDate(-1, 0, 0), CommitOrder: 2}, {Hash: "initial", Date: time.Now().AddDate(-2, 0, 0), CommitOrder: 1}}, nil
}
func (ossHistoryStore) GetTier1Candidates(context.Context) ([]*types.CompactionCandidate, error) {
	return []*types.CompactionCandidate{{IssueID: "bd-a", OriginalSize: 3}, {IssueID: "bd-b", OriginalSize: 3}}, nil
}
func (ossHistoryStore) GetIssue(_ context.Context, id string) (*types.Issue, error) {
	return &types.Issue{ID: id, Title: id, Description: "abc"}, nil
}
func TestOSSHistoryPreview(t *testing.T) {
	src := ossHistoryStore{}
	for _, tc := range []struct {
		member, extra, key string
		want               any
	}{
		{"flatten", "", "initial_hash", "initial"},
		{"compact", "", "old_commits", 2},
		{"gc", `,"skipDecay":true`, "dry_run", true},
		{"admin/compact", `,"limit":1`, "tier", 1},
	} {
		raw := `{"dryRun":true` + tc.extra + "}"
		var args map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			t.Fatal(err)
		}
		result, err := ossHistoryCall(context.Background(), src, tc.member, args, "pilot")
		if err != nil {
			t.Fatal(tc.member, err)
		}
		data := result.(map[string]any)
		if data[tc.key] != tc.want {
			t.Fatalf("%s: %+v", tc.member, data)
		}
		if tc.member == "admin/compact" && data["summary"].(map[string]int)["total_content_bytes"] != 3 {
			t.Fatal(data)
		}
		if tc.member == "gc" && data["phases"].([]map[string]any)[1]["detail"] != "3 commits (dry-run)" {
			t.Fatal(data)
		}
		if _, err := ossHistoryCall(context.Background(), src, tc.member, map[string]json.RawMessage{"force": []byte("true")}, "pilot"); !errors.Is(err, httpapi.ErrOSSMaintenanceUnsupported) {
			t.Fatalf("%s force: %v", tc.member, err)
		}
	}
}

type ossHistoryGuard struct {
	ossHistoryStore
	storage.RemoteRefPruner
	storage.FullGarbageCollector
	dirty    bool
	rewrites int
}

func (s *ossHistoryGuard) GetCurrentCommit(context.Context) (string, error) { return "head", nil }
func (s *ossHistoryGuard) ListRemoteRefs(context.Context) ([]string, error) { return nil, nil }
func (s *ossHistoryGuard) ListTags(context.Context) ([]string, error)       { return nil, nil }
func (s *ossHistoryGuard) ListBranches(context.Context) ([]string, error) {
	return []string{"main"}, nil
}
func (s *ossHistoryGuard) CurrentBranch(context.Context) (string, error) { return "main", nil }
func (s *ossHistoryGuard) Status(context.Context) (*storage.Status, error) {
	if s.dirty {
		return &storage.Status{Unstaged: []storage.StatusEntry{{}}}, nil
	}
	return &storage.Status{}, nil
}
func (s *ossHistoryGuard) Flatten(context.Context) error    { s.rewrites++; return nil }
func (s *ossHistoryGuard) DoltGCFull(context.Context) error { return errors.New("collection failed") }

func TestOSSHistoryApplyGuards(t *testing.T) {
	s := &ossHistoryGuard{}
	for _, tc := range []struct {
		member, policy string
		force, dirty   bool
	}{
		{"flatten", "", true, false}, {"flatten", "flatten@head", false, false}, {"flatten", "flatten@old", true, false}, {"flatten", "flatten@head", true, true}, {"compact", "compact/7@head", true, false}, {"gc", "gc@head", true, false},
	} {
		s.dirty = tc.dirty
		input := ossHistoryArgs{Force: tc.force, Days: 30}
		if _, err := input.applyHistory(context.Background(), s, tc.member, tc.policy); err == nil || s.rewrites != 0 {
			t.Fatalf("unprotected %+v", tc)
		}
	}
	result, err := (ossHistoryArgs{Force: true}).applyHistory(context.Background(), s, "flatten", "flatten@head")
	if err != nil || s.rewrites != 1 || result.(map[string]any)["message"] != "history rewritten; full garbage collection failed" {
		t.Fatal(result, err)
	}
}
