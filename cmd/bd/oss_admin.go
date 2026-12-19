package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/versioncontrolops"
)

// The service operator chooses both the permitted operations and their targets.
// A configured service is single-branch. No remote adoption, network destinations,
// arbitrary paths, password prompts or interactive confirmation are supported.
type ossAdminPolicy struct {
	Operations                              []string
	Branch, MergeFrom, Remote, Backup, Repo string
	RestoreInto                             string
}
type ossAdminService struct {
	mu                   sync.Mutex
	backupRegistered     bool
	pinned               map[string]os.FileInfo
	policy               ossAdminPolicy
	remoteURL, workspace string
	st                   storage.DoltStorage
}

var errOSSAdminDenied = httpapi.ErrOSSAdministrationDenied

func configureOSSAdministration(cfg *httpapi.Config, st storage.DoltStorage) error {
	raw := config.PrivateGetenv("BD_EXPERIMENTAL_OSS_ADMIN")
	if raw == "" || config.PrivateGetenv("BD_EXPERIMENTAL_BEADS_OSS") != "1" {
		return nil
	}
	if cfg.Protocol != httpapi.ServeProtocolBDP || cfg.AllowNonLoopback || cfg.EventsJournalEnabled || st == nil || usesProxiedServer() {
		return errors.New("OSS administration requires direct loopback BDP without journal")
	}
	service := &ossAdminService{pinned: make(map[string]os.FileInfo), remoteURL: config.PrivateGetenv("BD_EXPERIMENTAL_OSS_REMOTE_URL"), workspace: cfg.Workspace.BeadsDir, st: st}
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&service.policy) != nil || d.Decode(new(any)) != io.EOF || len(service.policy.Operations) == 0 || !ossBranchName.MatchString(service.policy.Branch) {
		return errors.New("invalid OSS administration policy")
	}
	calls := make(map[string]httpapi.OSSAdministrationCall)
	for _, member := range service.policy.Operations {
		path := "beads-oss/" + member
		if calls[path] != nil || !service.allowed(member) {
			return errors.New("invalid OSS administration operation or target")
		}
		calls[path] = func(ctx context.Context, a httpapi.OSSAdministrationArgs) (any, error) {
			service.mu.Lock()
			defer service.mu.Unlock()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			branch, err := st.CurrentBranch(ctx)
			if err != nil || branch != service.policy.Branch || !service.allowed(member) {
				return nil, errOSSAdminDenied
			}
			return service.call(ctx, member, a)
		}
	}
	cfg.OSSAdministration = calls
	return nil
}

// Require already existing, canonical directories. Refuse substituted symlinks,
// roots, and workspace-internal destinations.
func (s *ossAdminService) directory(path string) bool {
	if path == "" || !filepath.IsAbs(path) || filepath.Dir(path) == path || filepath.Clean(path) != path || strings.ContainsAny(path, "?#%\r\n") {
		return false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path {
		return false
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	if s.pinned != nil {
		if saved, ok := s.pinned[path]; ok {
			if !os.SameFile(saved, info) {
				return false
			}
		} else {
			s.pinned[path] = info
		}
	}
	workspace, err := filepath.EvalSymlinks(s.workspace)
	if err != nil || !filepath.IsAbs(workspace) {
		return false
	}
	return !strings.HasPrefix(path+string(os.PathSeparator), workspace+string(os.PathSeparator)) && !strings.HasPrefix(workspace+string(os.PathSeparator), path+string(os.PathSeparator))
}

func (s *ossAdminService) allowed(member string) bool {
	p := s.policy
	switch member {
	case "dolt/commit", "vc/commit":
		return true
	case "vc/merge":
		return ossBranchName.MatchString(p.MergeFrom) && p.MergeFrom != p.Branch
	case "dolt/remote/add", "dolt/remote/remove", "dolt/push", "dolt/pull", "sync", "federation/addPeer", "federation/removePeer", "federation/status", "federation/sync":
		path, ok := strings.CutPrefix(s.remoteURL, "file://")
		return ok && s.directory(path) && ossBranchName.MatchString(p.Remote) && p.Remote != "origin"
	case "repo/add", "repo/remove", "repo/sync":
		return s.directory(p.Repo)
	case "backup/restore":
		db, ok := storage.UnwrapStore(s.st).(storage.RawDBAccessor)
		return ok && db.UnderlyingDB() != nil && ossRestoreTarget(p.RestoreInto) && s.directory(p.Backup)
	case "backup/init", "backup/remove", "backup/sync":
		_, ok := storage.UnwrapStore(s.st).(storage.BackupStore)
		return ok && s.directory(p.Backup)
	}
	return false
}

func (s *ossAdminService) call(ctx context.Context, member string, a httpapi.OSSAdministrationArgs) (any, error) {
	if a.Force || a.User != "" || a.Sovereignty != "" || a.AllowGitOrigin || (a.Strategy != "" && a.Strategy != "ours" && a.Strategy != "theirs") {
		return nil, errOSSAdminDenied
	}
	switch member {
	case "dolt/commit", "vc/commit":
		msg := a.Message
		if msg == "" && member == "dolt/commit" {
			msg = "bd: dolt commit (auto-commit) by bd serve"
		}
		if strings.TrimSpace(msg) == "" || len(msg) > 4096 || strings.ContainsRune(msg, 0) {
			return nil, errOSSAdminDenied
		}
		committed, err := s.st.CommitAll(ctx, msg)
		if err != nil && !isDoltNothingToCommit(err) {
			return nil, err
		}
		if member == "dolt/commit" {
			return committed, nil
		}
		result := map[string]any{"message": msg, "committed": committed}
		if committed {
			if hash, err := s.st.GetCurrentCommit(ctx); err == nil {
				result["hash"] = hash
			}
		}
		return result, nil
	case "vc/merge":
		if a.Branch != s.policy.MergeFrom {
			return nil, errOSSAdminDenied
		}
		if a.Strategy != "" {
			merger, ok := storage.UnwrapStore(s.st).(storage.StrategicMerger)
			if !ok {
				return nil, errOSSAdminDenied
			}
			conflicts, err := merger.MergeWithStrategy(ctx, a.Branch, a.Strategy)
			if err != nil {
				return nil, err
			}
			return map[string]any{"merged": a.Branch, "conflicts": len(conflicts), "resolved_with": a.Strategy}, nil
		}
		conflicts, err := s.st.Merge(ctx, a.Branch)
		if err != nil {
			return nil, err
		}
		result := map[string]any{"merged": a.Branch, "conflicts": 0}
		if len(conflicts) > 0 {
			rows := make([]map[string]string, 0, len(conflicts))
			for _, c := range conflicts {
				rows = append(rows, map[string]string{"IssueID": c.IssueID, "Field": c.Field})
			}
			result["conflicts"] = rows
		}
		return result, nil
	case "backup/init", "backup/sync", "backup/restore", "backup/remove":
		return s.backup(ctx, member, a)
	case "repo/add", "repo/sync", "repo/remove":
		return s.repo(ctx, member, a)
	}
	return s.remote(ctx, member, a)
}

func (s *ossAdminService) remote(ctx context.Context, member string, a httpapi.OSSAdministrationArgs) (any, error) {
	name := s.policy.Remote
	if a.Name != "" && a.Name != name || a.Remote != "" && a.Remote != name || a.Peer != "" && a.Peer != name || isDoltLocalOnly() {
		return nil, errOSSAdminDenied
	}
	// A peer record can redirect federation transport and supply credentials
	// independently of the SQL remote. Only the local-file form is authorized.
	peers, err := s.st.ListFederationPeers(ctx)
	if err != nil || len(peers) != 0 {
		return nil, errOSSAdminDenied
	}
	rows, err := s.st.ListRemotes(ctx)
	if err != nil {
		return nil, err
	}
	switch member {
	case "dolt/remote/add", "federation/addPeer":
		if a.Name != name || a.URL != s.remoteURL || len(rows) != 0 {
			return nil, errOSSAdminDenied
		}
		if err := s.st.AddRemote(ctx, name, s.remoteURL); err != nil {
			return nil, err
		}
		if member == "federation/addPeer" {
			return map[string]any{"added": name, "url": s.remoteURL, "has_auth": false, "sovereignty": ""}, nil
		}
		return map[string]string{"name": name, "url": s.remoteURL}, nil
	}
	if len(rows) != 1 || rows[0].Name != name || rows[0].URL != s.remoteURL || rows[0].Ref != "" || len(rows[0].CLIOnlyParams) > 0 {
		return nil, errOSSAdminDenied
	}
	switch member {
	case "dolt/remote/remove", "federation/removePeer":
		if a.Name != name {
			return nil, errOSSAdminDenied
		}
		if err := s.st.RemoveRemote(ctx, name); err != nil {
			return nil, err
		}
		if member == "federation/removePeer" {
			return map[string]string{"removed": name}, nil
		}
		return map[string]any{"name": name, "removed": true}, nil
	case "dolt/pull":
		if a.Strategy != "" {
			puller, ok := storage.UnwrapStore(s.st).(storage.StrategicPuller)
			if !ok {
				return nil, errOSSAdminDenied
			}
			err = puller.PullRemoteWithStrategy(ctx, name, a.Strategy)
		} else {
			err = s.st.PullRemote(ctx, name)
		}
		return map[string]string{"status": "ok"}, err
	case "dolt/push":
		if config.GetBool("no-push") {
			return nil, errOSSAdminDenied
		}
		return map[string]string{"status": "ok"}, s.st.PushRemote(ctx, name, false)
	case "federation/status":
		status, err := s.st.Status(ctx)
		if err != nil || status == nil {
			return nil, errOSSAdminDenied
		}
		if err := s.st.Fetch(ctx, name); err != nil {
			return nil, err
		}
		state, err := s.st.SyncStatus(ctx, name)
		if err != nil || state == nil {
			return nil, errOSSAdminDenied
		}
		return map[string]any{"pendingChanges": len(status.Staged) + len(status.Unstaged), "peers": []any{map[string]any{"Status": state, "URL": s.remoteURL, "Reachable": true, "ReachError": ""}}}, nil
	case "federation/sync":
		if config.GetBool("no-push") {
			return nil, errOSSAdminDenied
		}
		r, err := s.st.Sync(ctx, name, a.Strategy)
		if err != nil || r == nil || r.Error != nil || r.PushError != nil {
			return nil, errors.New("peer sync failed")
		}
		return map[string]any{"peers": []string{name}, "results": []any{map[string]any{"Peer": name, "StartTime": r.StartTime, "EndTime": r.EndTime, "Fetched": r.Fetched, "Merged": r.Merged, "Pushed": r.Pushed, "PulledCommits": r.PulledCommits, "PushedCommits": r.PushedCommits}}}, nil
	case "sync":
		return s.syncRemote(ctx, a)
	}
	return nil, errOSSAdminDenied
}

func (s *ossAdminService) syncRemote(ctx context.Context, a httpapi.OSSAdministrationArgs) (any, error) {
	attempts := defaultSyncAttempts
	if a.Attempts != nil {
		attempts = *a.Attempts
	}
	recomputer, ok := storage.UnwrapStore(s.st).(storage.BlockedRecomputer)
	if !ok || attempts < 1 || attempts > 10 {
		return nil, errOSSAdminDenied
	}
	noPush := config.GetBool("no-push")
	out, err := runSyncLoop(ctx, syncOps{
		pull: func(ctx context.Context) ([]string, error) {
			return classifyPullError(s.st.PullRemote(ctx, s.policy.Remote))
		},
		conflicts: func(ctx context.Context) ([]string, error) {
			cs, err := s.st.GetConflicts(ctx)
			if err != nil {
				return nil, err
			}
			return conflictTables(cs), nil
		},
		recompute:        recomputer.RecomputeAllBlocked,
		dirtyFingerprint: dirtyGraphFingerprintOp(s.st), mergeBlockers: mergeBlockersOp(s.st),
		push: func(ctx context.Context) error {
			if noPush {
				return nil
			}
			return s.st.PushRemote(ctx, s.policy.Remote, false)
		},
	}, attempts)
	if err != nil {
		return nil, err
	}
	if noPush && out.Pushed {
		out.Pushed = false
		out.PushSkipped = true
	}
	result := map[string]any{"status": out.Status, "attempts": out.Attempts,
		"rows_corrected": out.RowsCorrected, "pushed": out.Pushed, "pulled": out.Pulled,
		"push_skipped": out.PushSkipped, "conflicts_preexisting": out.ConflictsPreexisting, "conflicts_live": out.ConflictsLive}
	if len(out.Conflicts) > 0 {
		result["conflicts"] = out.Conflicts
	}
	return result, nil
}

// A connected database always exists. Restore only to a distinct new
// sibling, selected at startup. DOLT_BACKUP refuses occupied
// destinations when called without force. The service stays on its database.
func ossRestoreTarget(name string) bool {
	switch name {
	case "mysql", "information_schema", "sys", "performance_schema", "dolt", "dolt_cluster":
		return false
	}
	return ossBranchName.MatchString(name)
}

func (s *ossAdminService) restoreInto(ctx context.Context) (any, error) {
	target := s.policy.RestoreInto
	db, ok := storage.UnwrapStore(s.st).(storage.RawDBAccessor)
	if !ok || db.UnderlyingDB() == nil || !ossRestoreTarget(target) {
		return nil, errOSSAdminDenied
	}
	url, err := versioncontrolops.RestoreSourceURL(s.policy.Backup)
	if err != nil {
		return nil, err
	}
	conn, err := db.UnderlyingDB().Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	if err := versioncontrolops.BackupRestore(ctx, conn, url, target, false); err != nil {
		return nil, err
	}
	return map[string]any{"restored": true, "source": s.policy.Backup}, nil
}

// Keep the service registration separate from the user's default backup.
// A fresh process cannot sync or remove an unknown, pre-existing registration.
func (s *ossAdminService) backup(ctx context.Context, member string, a httpapi.OSSAdministrationArgs) (any, error) {
	const name = "beads-oss"
	if a.Force || a.Path != "" && a.Path != s.policy.Backup {
		return nil, errOSSAdminDenied
	}
	if member == "backup/restore" {
		return s.restoreInto(ctx)
	}
	bs, ok := storage.UnwrapStore(s.st).(storage.BackupStore)
	if !ok {
		return nil, errOSSAdminDenied
	}
	url := "file://" + s.policy.Backup
	switch member {
	case "backup/init":
		if a.Path != s.policy.Backup || s.backupRegistered {
			return nil, errOSSAdminDenied
		}
		if err := bs.BackupAdd(ctx, name, url); err != nil {
			return nil, err
		}
		s.backupRegistered = true
		return map[string]any{"backup_name": name, "backup_url": url, "initialized": true}, nil
	case "backup/sync":
		if !s.backupRegistered {
			return nil, errOSSAdminDenied
		}
		start := time.Now()
		if err := bs.BackupSync(ctx, name); err != nil {
			return nil, err
		}
		return map[string]any{"synced": true, "duration": time.Since(start).String()}, nil
	case "backup/remove":
		if !s.backupRegistered {
			return nil, errOSSAdminDenied
		}
		if err := bs.BackupRemove(ctx, name); err != nil {
			return nil, err
		}
		s.backupRegistered = false
		return map[string]bool{"removed": true}, nil

	}
	return nil, errOSSAdminDenied
}

func ossAdminRegular(path string) bool {
	actual, err := filepath.EvalSymlinks(path)
	if err != nil || actual != path {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() <= 64<<20
}

func (s *ossAdminService) repo(ctx context.Context, member string, a httpapi.OSSAdministrationArgs) (any, error) {
	repo := s.policy.Repo
	if a.Verbose || member != "repo/sync" && a.Path != repo {
		return nil, errOSSAdminDenied
	}
	configPath := filepath.Join(s.workspace, "config.yaml")
	if !ossAdminRegular(configPath) {
		return nil, errOSSAdminDenied
	}
	repos, err := config.ListRepos(configPath)
	if err != nil {
		return nil, err
	}
	if member == "repo/add" {
		if len(repos.Additional) != 0 || repos.Primary == repo || !s.directory(filepath.Join(repo, ".beads")) {
			return nil, errOSSAdminDenied
		}
		if err := config.AddRepo(configPath, repo); err != nil {
			return nil, err
		}
		return map[string]any{"path": repo, "added": true}, nil
	}
	if len(repos.Additional) != 1 || repos.Additional[0] != repo {
		return nil, errOSSAdminDenied
	}
	if member == "repo/remove" {
		n, err := s.st.DeleteIssuesBySourceRepo(ctx, repo)
		if err != nil {
			return nil, err
		}
		if err := s.st.ClearRepoMtime(ctx, repo); err != nil {
			return nil, err
		}
		if err := config.RemoveRepo(configPath, repo); err != nil {
			return nil, err
		}
		return map[string]any{"path": repo, "removed": true, "issues_deleted": n}, nil
	}
	source := filepath.Join(repo, ".beads", "issues.jsonl")
	if !ossAdminRegular(source) {
		return nil, errOSSAdminDenied
	}
	info, err := os.Stat(source)
	if err != nil {
		return nil, err
	}
	stamp := info.ModTime().UnixNano()
	cached, err := s.st.GetRepoMtime(ctx, repo)
	if err != nil {
		return nil, err
	}
	if stamp == cached {
		return map[string]any{"synced": true, "repos_synced": 0, "repos_skipped": 1, "issues_imported": 0}, nil
	}
	issues, err := parseIssuesFromJSONL(source)
	if err != nil {
		return nil, err
	}
	if len(issues) > 0 {
		for _, issue := range issues {
			var fields map[string]json.RawMessage
			if len(issue.Metadata) > 0 && json.Unmarshal(issue.Metadata, &fields) != nil {
				return nil, errOSSAdminDenied
			}
			if issue.IssueType == "bdp" || fields["$bdp"] != nil {
				return nil, errOSSAdminDenied
			}
			issue.SourceRepo = repo
		}
		if err := s.st.CreateIssuesWithFullOptions(ctx, issues, "repo-sync", storage.BatchCreateOptions{SkipPrefixValidation: true}); err != nil {
			return nil, err
		}
	}
	if err := s.st.SetRepoMtime(ctx, repo, source, stamp); err != nil {
		return nil, err
	}
	return map[string]any{"synced": true, "repos_synced": 1, "repos_skipped": 0, "issues_imported": len(issues)}, nil
}
