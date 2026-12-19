package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/storage"
)

type ossAdminProbe struct {
	storage.DoltStorage
	branch, commit, backup string
	synced                 bool
}

func (p *ossAdminProbe) CurrentBranch(context.Context) (string, error) { return p.branch, nil }
func (p *ossAdminProbe) CommitAll(_ context.Context, msg string) (bool, error) {
	p.commit = msg
	return true, nil
}
func (p *ossAdminProbe) GetCurrentCommit(context.Context) (string, error) { return "saved", nil }
func (p *ossAdminProbe) BackupAdd(_ context.Context, _, url string) error { p.backup = url; return nil }
func (p *ossAdminProbe) BackupRemove(context.Context, string) error       { p.backup = ""; return nil }
func (p *ossAdminProbe) BackupSync(context.Context, string) error         { p.synced = true; return nil }
func (p *ossAdminProbe) BackupDatabase(context.Context, string) error     { panic("unexpected backup") }
func (p *ossAdminProbe) RestoreDatabase(context.Context, string, bool) error {
	panic("unexpected restore")
}

func TestOSSAdminCommitBoundary(t *testing.T) {
	p := &ossAdminProbe{branch: "main"}
	cfg := httpapi.Config{Protocol: httpapi.ServeProtocolBDP}
	t.Setenv("BD_EXPERIMENTAL_BEADS_OSS", "1")
	t.Setenv("BD_EXPERIMENTAL_OSS_ADMIN", `{"branch":"main","operations":["vc/commit","dolt/commit"]}`)
	cfg.AllowNonLoopback = true
	if configureOSSAdministration(&cfg, p) == nil {
		t.Fatal("accepted nonloopback")
	}
	cfg.AllowNonLoopback = false
	if err := configureOSSAdministration(&cfg, p); err != nil {
		t.Fatal(err)
	}
	if len(cfg.OSSAdministration) != 2 {
		t.Fatal("wrong installation")
	}
	call := cfg.OSSAdministration["beads-oss/vc/commit"]
	a := httpapi.OSSAdministrationArgs{Message: "checked"}
	v, err := call(context.Background(), a)
	if err != nil || p.commit != "checked" || v.(map[string]any)["hash"] != "saved" {
		t.Fatal(v, err, p.commit)
	}
	p.branch = "other"
	a.Message = "denied"
	if _, err := call(context.Background(), a); !errors.Is(err, errOSSAdminDenied) || p.commit != "checked" {
		t.Fatal("wrote wrong branch", err)
	}
}

func TestOSSAdminBackupBoundary(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "target")
	workspace := filepath.Join(root, "workspace")
	for _, d := range []string{dir, workspace} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	p := &ossAdminProbe{}
	s := ossAdminService{st: p, workspace: workspace, policy: ossAdminPolicy{Backup: dir}}
	if !s.allowed("backup/init") || s.directory(workspace) || s.directory(root) {
		t.Fatal("directory policy")
	}
	a := httpapi.OSSAdministrationArgs{}
	ctx := context.Background()
	if _, err := s.call(ctx, "backup/sync", a); err == nil || p.synced {
		t.Fatal("unowned registration")
	}
	a.Path = workspace
	if _, err := s.call(ctx, "backup/init", a); err == nil || p.backup != "" {
		t.Fatal("substituted destination")
	}
	a.Path = dir
	if _, err := s.call(ctx, "backup/init", a); err != nil || p.backup != "file://"+dir {
		t.Fatal("init", err)
	}
	if _, err := s.call(ctx, "backup/sync", a); err != nil || !p.synced {
		t.Fatal("sync", err)
	}
	if _, err := s.call(ctx, "backup/remove", a); err != nil || p.backup != "" {
		t.Fatal("remove", err)
	}
	a.Force = true
	if _, err := s.call(ctx, "backup/restore", a); err == nil {
		t.Fatal("forced restore")
	}
}

type ossAdminRemote struct {
	storage.DoltStorage
	rows   []storage.RemoteInfo
	pushes int
}

func (p *ossAdminRemote) ListRemotes(context.Context) ([]storage.RemoteInfo, error) {
	return p.rows, nil
}
func (p *ossAdminRemote) AddRemote(_ context.Context, name, url string) error {
	p.rows = []storage.RemoteInfo{{Name: name, URL: url}}
	return nil
}
func (p *ossAdminRemote) PushRemote(_ context.Context, name string, force bool) error {
	if name != "peer" || force {
		panic("invalid publish")
	}
	p.pushes++
	return nil
}
func (p *ossAdminRemote) RemoveRemote(_ context.Context, name string) error {
	if name != "peer" {
		panic("invalid peer")
	}
	p.rows = nil
	return nil
}

func TestOSSAdminRemoteBoundary(t *testing.T) {
	p := &ossAdminRemote{}
	s := ossAdminService{st: p, policy: ossAdminPolicy{Remote: "peer"}, remoteURL: "file:///approved"}
	ctx := t.Context()
	a := httpapi.OSSAdministrationArgs{Name: "peer", URL: "file:///other"}
	if _, err := s.call(ctx, "federation/addPeer", a); err == nil || len(p.rows) > 0 {
		t.Fatal("accepted unapproved URL")
	}
	a.URL = s.remoteURL
	if _, err := s.call(ctx, "federation/addPeer", a); err != nil || len(p.rows) != 1 {
		t.Fatal(err)
	}
	a = httpapi.OSSAdministrationArgs{Remote: "peer", Force: true}
	if _, err := s.call(ctx, "dolt/push", a); err == nil || p.pushes != 0 {
		t.Fatal("allowed force push")
	}
	a.Force = false
	p.rows[0].URL = "file:///other"
	if _, err := s.call(ctx, "dolt/push", a); err == nil || p.pushes != 0 {
		t.Fatal("allowed remote substitution")
	}
	p.rows[0].URL = s.remoteURL
	if _, err := s.call(ctx, "dolt/push", a); err != nil || p.pushes != 1 {
		t.Fatal("publish", err)
	}
	if _, err := s.call(ctx, "dolt/remote/remove", httpapi.OSSAdministrationArgs{Name: "peer"}); err != nil || len(p.rows) != 0 {
		t.Fatal("remove", err)
	}
}

func (p *ossAdminRemote) ListFederationPeers(context.Context) ([]*storage.FederationPeer, error) {
	return nil, nil
}

type ossRestoreProbe struct {
	storage.DoltStorage
	db *sql.DB
}

func (p *ossRestoreProbe) DB() *sql.DB           { return p.db }
func (p *ossRestoreProbe) UnderlyingDB() *sql.DB { return p.db }

func TestOSSAdminRestoreInto(t *testing.T) {
	for _, name := range []string{"", "../elsewhere", "sys", "mysql", "db; DROP", "--force", "origin/other"} {
		if ossRestoreTarget(name) {
			t.Fatalf("unsafe target %q", name)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	p := &ossRestoreProbe{db: db}
	s := ossAdminService{st: p, policy: ossAdminPolicy{Backup: root, RestoreInto: "recovered"}}
	if err := os.WriteFile(filepath.Join(root, "manifest"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	sqlStmt := regexp.QuoteMeta("CALL DOLT_BACKUP('restore', ?, ?)")
	mock.ExpectExec(sqlStmt).WithArgs("file://"+root, "recovered").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(sqlStmt).WithArgs("file://"+root, "recovered").WillReturnError(errors.New("database exists"))
	a := httpapi.OSSAdministrationArgs{Path: root}
	result, err := s.call(t.Context(), "backup/restore", a)
	if err != nil || result.(map[string]any)["source"] != root || result.(map[string]any)["restored"] != true {
		t.Fatal(result, err)
	}
	if _, err := s.call(t.Context(), "backup/restore", a); err == nil {
		t.Fatal("accepted repeat restore")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
