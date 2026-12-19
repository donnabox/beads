package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/ado"
	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog"
	"github.com/steveyegge/beads/internal/storage/domain"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/internal/tracker"
	"github.com/steveyegge/beads/internal/types"
)

type ossSyncMemory struct {
	tracker.Store
	rows  []*types.Issue
	saved []string
}

func (s *ossSyncMemory) SearchIssues(context.Context, string, types.IssueFilter) ([]*types.Issue, error) {
	return s.rows, nil
}
func (s *ossSyncMemory) GetLocalMetadata(context.Context, string) (string, error) { return "", nil }
func (s *ossSyncMemory) SetLocalMetadata(_ context.Context, key, _ string) error {
	s.saved = append(s.saved, key)
	return nil
}
func (s *ossSyncMemory) GetConfig(context.Context, string) (string, error) { return "", nil }

type ossSyncProvider struct {
	tracker.IssueTracker
	name  string
	reads int
}

func (p *ossSyncProvider) Init(context.Context, tracker.Store) error { return nil }
func (p *ossSyncProvider) Validate() error                           { return nil }
func (p *ossSyncProvider) ConfigPrefix() string                      { return p.name }
func (p *ossSyncProvider) DisplayName() string                       { return p.name }
func (p *ossSyncProvider) Name() string                              { return p.name }
func (p *ossSyncProvider) FetchIssues(context.Context, tracker.FetchOptions) ([]tracker.TrackerIssue, error) {
	p.reads++
	return nil, nil
}
func (p *ossSyncProvider) FieldMapper() tracker.FieldMapper { return nil }

func TestOSSTrackerEngine(t *testing.T) {
	cat, err := bdpcatalog.OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ado", "github", "gitlab", "jira", "linear", "notion"} {
		for _, verb := range []string{"pull", "push", "sync"} {
			t.Run(name+"/"+verb, func(t *testing.T) {
				c, _, err := rootCmd.Find([]string{name, verb})
				if err != nil || ossTrackerWriteMember(commandRegistryPath(c)) != name+"/"+verb {
					t.Fatalf("unbound %s %s", name, verb)
				}
				for _, preview := range []bool{true, false} {
					p := &ossSyncProvider{name: name}
					st := &ossSyncMemory{}
					a := ossTrackerArgs{}
					if preview {
						a["dryRun"] = json.RawMessage("true")
					}
					o, err := a.options(name, verb)
					if err != nil {
						t.Fatal(err)
					}
					v, err := runOSSTracker(t.Context(), st, p, name, verb, a, "fixture", o)
					if err != nil {
						t.Fatal(err)
					}
					raw, err := json.Marshal(v)
					if err != nil {
						t.Fatal(err)
					}
					op := cat.Op("beads-oss/synchronization/" + name + "/" + verb)
					if op == nil || op.ValidateResult(raw) != nil {
						t.Fatalf("bad result %s", raw)
					}
					if (p.reads == 1) != (verb != "push") || (len(st.saved) == 1) != (verb != "push" && !preview) {
						t.Fatalf("reads=%d saved=%v preview=%t", p.reads, st.saved, preview)
					}
				}
			})
		}
	}
}
func TestOSSTrackerWriteOptIn(t *testing.T) {
	providers := []string{"ado", "github", "gitlab", "jira", "linear", "notion"}
	var allowed []string
	for _, p := range providers {
		for _, verb := range []string{"pull", "push", "sync"} {
			allowed = append(allowed, p+"/"+verb)
		}
	}
	t.Setenv("BD_EXPERIMENTAL_OSS_TRACKERS", strings.Join(providers, ","))
	t.Setenv("BD_EXPERIMENTAL_OSS_JIRA_PULL_PORT", "")
	t.Setenv("BD_EXPERIMENTAL_OSS_TRACKER_WRITES", strings.Join(allowed, ",")+",unknown/sync")
	s := &ossSyncMemory{}
	opts := serveOptions{Protocol: "bdp"}
	if len(ossTrackerWrites(opts, s, nil)) != 0 {
		t.Fatal("unauthenticated write")
	}
	opts.Auth = &httpapi.TokenFileAuth{}
	if n := len(ossTrackerWrites(opts, s, nil)); n != 18 {
		t.Fatalf("writes=%d", n)
	}
	opts.AllowNonLoopback = true
	if len(ossTrackerWrites(opts, s, nil)) != 0 {
		t.Fatal("non-loopback write")
	}
}
func TestOSSTrackerSelection(t *testing.T) {
	c := &cobra.Command{Use: "push"}
	c.Flags().Bool("dry-run", false, "")
	if err := c.Flags().Set("dry-run", "false"); err != nil {
		t.Fatal(err)
	}
	ids := []string{"bd-z", "bd-a"}
	args, err := ossTrackerArguments(c, "github/push", ids)
	if err != nil || len(args) != 2 || args[0].Name != "beadIds" || !reflect.DeepEqual(args[0].Value, ids) || args[1].Name != "dryRun" || args[1].Value != false {
		t.Fatalf("%+v %v", args, err)
	}
	s := &tracker.ServiceStore{Store: &ossSyncMemory{rows: []*types.Issue{{ID: "bd-a"}, {ID: "bd-b", IssueType: "bdp"}, {ID: "bd-z"}}}, Order: ids}
	rows, err := s.AllIssues(t.Context())
	if err != nil || len(rows) != 2 || rows[0].ID != "bd-z" || rows[1].ID != "bd-a" {
		t.Fatalf("%v %v", rows, err)
	}
	for _, vs := range []string{"", "false", "true"} {
		a := ossTrackerArgs{}
		if vs != "" {
			a["noEphemeral"] = json.RawMessage(vs)
		}
		o, err := a.options("gitlab", "sync")
		if err != nil || o.ExcludeEphemeral != (vs != "false") {
			t.Fatalf("%q: %+v, %v", vs, o, err)
		}
	}
	base := &ossSyncMemory{}
	s = &tracker.ServiceStore{Store: base, PendingCursor: "stamp"}
	result := &tracker.SyncResult{Success: true, Warnings: []string{"sentinel private"}}
	_, err = finishOSSTracker(t.Context(), s, &ossSyncProvider{name: "github"}, "github", "pull", nil, tracker.SyncOptions{Pull: true}, result)
	if err != nil || result.Success || len(base.saved) != 0 || strings.Contains(strings.Join(result.Warnings, " "), "sentinel") {
		t.Fatalf("unsafe partial pull %+v %v", result, err)
	}
}

// Exercise the real Notion client against a closed in-process transport.
// The production endpoint remains fixed and no request leaves the test.
type ossNotionUOW struct {
	uow.UnitOfWork
	values  map[string]string
	commits int
}
type ossNotionSettings struct {
	domain.ConfigUseCase
	tx *ossNotionUOW
}
type ossNotionProvider struct {
	uow.UnitOfWorkProvider
	tx *ossNotionUOW
}

func (p ossNotionProvider) NewUOW(context.Context) (uow.UnitOfWork, error) { return p.tx, nil }
func (tx *ossNotionUOW) Close(context.Context)                             {}
func (tx *ossNotionUOW) Commit(context.Context, string) error              { tx.commits++; return nil }
func (tx *ossNotionUOW) ConfigUseCase() domain.ConfigUseCase               { return ossNotionSettings{tx: tx} }
func (c ossNotionSettings) SetConfig(_ context.Context, key, v string) error {
	c.tx.values[key] = v
	return nil
}

func TestOSSTrackerNotion(t *testing.T) {
	const id = "329e5bf9-7fae-8080-bb4a-d94e1387655d"
	const url = "https://www.notion.so/workspace/329e5bf97fae8080bb4ad94e1387655d"
	t.Setenv("NOTION_TOKEN", "fixture-only")
	t.Setenv("NOTION_DATA_SOURCE_ID", id)
	t.Setenv("BD_EXPERIMENTAL_OSS_TRACKERS", "notion")
	t.Setenv("BD_EXPERIMENTAL_OSS_TRACKER_WRITES", "notion/init,notion/connect,notion/pull,notion/push,notion/sync")
	orig := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = orig })
	hits := map[string]int{}
	http.DefaultTransport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() != "api.notion.com" {
			return nil, errOSSSelection
		}
		key := r.Method + " " + r.URL.Path
		hits[key]++
		var raw string
		switch key {
		case "POST /v1/databases":
			raw = `{"id":"db_123","url":"` + url + `","data_sources":[{"id":"` + id + `","name":"Beads Issues"}]}`
		case "GET /v1/data_sources/" + id:
			raw = `{"id":"` + id + `","properties":{"Name":{"type":"title"},"Beads ID":{"type":"rich_text"},"Status":{"type":"select"},"Priority":{"type":"select"},"Type":{"type":"select"},"Description":{"type":"rich_text"},"Assignee":{"type":"rich_text"},"Labels":{"type":"multi_select"}}}`
		case "POST /v1/data_sources/" + id + "/query":
			raw = `{"results":[],"has_more":false}`
		default:
			t.Errorf("unexpected request %s", key)
			return nil, errOSSSelection
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(raw)), Request: r}, nil
	})
	tx := &ossNotionUOW{values: map[string]string{}}
	st := &ossSyncMemory{}
	opts := serveOptions{Protocol: "bdp", Auth: &httpapi.TokenFileAuth{}}
	for _, v := range []string{"init", "connect", "pull", "push", "sync"} {
		t.Run(v, func(t *testing.T) {
			target := url
			a := ossTrackerArgs{"dryRun": json.RawMessage("true")}
			switch v {
			case "init":
				target = id
				a = ossTrackerArgs{"parent": json.RawMessage(strconv.Quote(id))}
			case "connect":
				a = ossTrackerArgs{"url": json.RawMessage(strconv.Quote(url))}
			}
			t.Setenv("BD_EXPERIMENTAL_OSS_NOTION_TARGET", target)
			ops := ossTrackerWrites(opts, st, ossNotionProvider{tx: tx})
			if len(ops) != 5 {
				t.Fatalf("installed %d", len(ops))
			}
			_, err := ops["notion/"+v](t.Context(), a, "fixture")
			if err != nil {
				t.Fatal(err)
			}
		})
	}
	if tx.commits != 2 || tx.values["notion.data_source_id"] != id || tx.values["notion.view_url"] != url || hits["POST /v1/databases"] != 1 || hits["POST /v1/data_sources/"+id+"/query"] < 2 || len(st.saved) != 0 {
		t.Fatalf("config=%v commits=%d requests=%v cursors=%v", tx.values, tx.commits, hits, st.saved)
	}
}

func (s *ossSyncMemory) GetIssueByExternalRef(context.Context, string) (*types.Issue, error) {
	return nil, nil
}
func (s *ossSyncMemory) UpdateIssue(_ context.Context, id string, _ map[string]any, _ string) error {
	s.saved = append(s.saved, id)
	return nil
}

func TestOSSTrackerBootstrapPreview(t *testing.T) {
	row := &types.Issue{ID: "bd-local", SourceSystem: "ado:42", Title: "existing"}
	st := &tracker.ServiceStore{Store: &ossSyncMemory{rows: []*types.Issue{row}}, Dry: true}
	b := &ossADOBootstrap{}
	h := &tracker.PullHooks{}
	if err := b.bind(t.Context(), st, &ado.Tracker{}, "actor", h, true, true); err != nil {
		t.Fatal(err)
	}
	ext := &tracker.TrackerIssue{ID: "42", Identifier: "42", URL: "https://dev.azure.com/org/project/_workitems/edit/42"}
	if !h.ShouldImport(ext) || b.matches != 1 || b.err != nil {
		t.Fatalf("preview failed: %+v", b)
	}
	got, err := st.GetIssueByExternalRef(t.Context(), ext.URL)
	if err != nil || got == nil || got.ID != row.ID || row.ExternalRef != nil {
		t.Fatalf("alias %v row %v err %v", got, row, err)
	}
	if err := b.bind(t.Context(), st, &ado.Tracker{}, "actor", h, false, true); err != nil {
		t.Fatal(err)
	}
	if h.ShouldImport(&tracker.TrackerIssue{ID: "99", Identifier: "99", URL: "https://dev.azure.com/org/project/_workitems/edit/99"}) {
		t.Fatal("unmatched external issue should be skipped")
	}
}
func TestOSSTrackerBacklinkControl(t *testing.T) {
	base := &ossSyncMemory{}
	st := &tracker.ServiceStore{Store: base, SkipPushBacklinks: true}
	for _, skip := range []bool{true, false} {
		st.SkipPushBacklinks = skip
		if err := st.UpdateIssue(t.Context(), "bd-1", map[string]any{"external_ref": "example"}, "actor"); err != nil {
			t.Fatal(err)
		}
		if (len(base.saved) == 0) != skip {
			t.Fatal("wrong backlink persistence")
		}
	}
}
