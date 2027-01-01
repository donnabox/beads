package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

func projectTestServer(t *testing.T, protocol ServeProtocol) *testServer {
	t.Helper()
	reader := &roleReader{page: issueops.IssuePage{Items: countedPage()}}
	return newTestServer(t, rolesConfig(Config{Protocol: protocol, Reader: reader}), useProjectHandler(t))
}

func projectGET(t *testing.T, ts *testServer, path, media string, status int, versions ...string) []byte {
	t.Helper()
	h := http.Header{"Accept": {media}}
	for _, v := range versions {
		h.Add("BDP-Version", v)
	}
	r := ts.do(t, "GET", path, h)
	defer r.Body.Close()
	raw, err := io.ReadAll(r.Body)
	if err != nil || r.StatusCode != status {
		t.Fatalf("%s: %v %d %s", path, err, r.StatusCode, raw)
	}
	if status == 200 && strings.HasPrefix(path, projectMount) && (r.Header.Get("BDP-Version") != projectVersion || r.Header.Get("Content-Type") != media) {
		t.Fatalf("%s: %v", path, r.Header)
	}
	return raw
}

func TestProjectReads(t *testing.T) {
	for _, mode := range []ServeProtocol{ServeProtocolBoth, ServeProtocolBDP} {
		t.Run(string(mode), func(t *testing.T) {
			ts := projectTestServer(t, mode)
			for _, path := range []string{"", "-/capabilities", "-/operations", "-/types"} {
				raw := projectGET(t, ts, projectMount+path, projectJSON, 200, projectVersion)
				if !json.Valid(raw) {
					t.Fatalf("%s: %s", path, raw)
				}
			}
			raw := projectGET(t, ts, projectMount+"-/list", projectJSON, 200)
			var rows []bdpProjectIssue
			if json.Unmarshal(raw, &rows) != nil || len(rows) != 2 {
				t.Fatalf("unexpected list %s", raw)
			}
			path := projectMount + "-/list?bdp-page-size=1"
			for i, row := range rows {
				var page projectWindow
				first := projectGET(t, ts, path, projectPage, 200)
				if json.Unmarshal(first, &page) != nil || len(page.Items) != 1 || page.Items[0].ID.ID != row.ID.ID {
					t.Fatalf("page %d: %s", i, first)
				}
				show := projectGET(t, ts, projectMount+row.ID.ID, projectJSON, 200)
				var item bdpProjectIssue
				if json.Unmarshal(show, &item) != nil || !reflect.DeepEqual(item, row) || item.Body == nil || item.Body.ID != row.ID.ID {
					t.Fatalf("show: %s", show)
				}
				if i == 0 {
					if !strings.HasPrefix(page.Next, ts.base+projectMount+"-/pages/") {
						t.Fatalf("next %q", page.Next)
					}
					path = strings.TrimPrefix(page.Next, ts.base)
				} else if page.Next != "" || string(first) != string(projectGET(t, ts, path, projectPage, 200)) {
					t.Fatal("unstable final page")
				}
			}
			status := 200
			if mode == ServeProtocolBDP {
				status = 404
			}
			projectGET(t, ts, "/v0/beads/issues", projectJSON, status)
		})
	}
}

func TestProjectRefusals(t *testing.T) {
	ts := projectTestServer(t, ServeProtocolBoth)
	for _, tc := range []struct {
		path     string
		status   int
		versions []string
	}{
		{"", 406, []string{"0.2.3"}}, {"", 400, []string{"invalid"}}, {"", 400, []string{projectVersion, projectVersion}},
		{"-/list?bdp-format=json&bdp-format=json", 400, nil}, {"-/list?bdp-format=page&bdp-page-size=0", 400, nil},
		{"bd-1/-/revisions", 501, nil}, {"%2D/list", 400, nil}, {"bd%2F1", 400, nil}, {"bd-1?rev=stale", 400, nil}, {"bd-10", 404, nil},
	} {
		raw := projectGET(t, ts, projectMount+tc.path, projectJSON, tc.status, tc.versions...)
		var problem bdpProblem
		if json.Unmarshal(raw, &problem) != nil || problem.Status != tc.status || problem.Code == "" {
			t.Errorf("%s: %s", tc.path, raw)
		}
	}
	projectGET(t, projectTestServer(t, ServeProtocolV0), projectMount, projectJSON, 404)
}

func TestProjectAuthentication(t *testing.T) {
	auth, _, _ := newAuthForTest(t, "good-token\n")
	ts := newTestServer(t, Config{Protocol: ServeProtocolBoth, Auth: auth}, useProjectHandler(t))
	projectGET(t, ts, projectMount, projectJSON, 200)
	for _, path := range []string{"-/capabilities", "-/list", "bd-1"} {
		projectGET(t, ts, projectMount+path, projectJSON, 401)
	}
	r := ts.do(t, "GET", projectMount+"-/capabilities", http.Header{"Authorization": {"Bearer good-token"}, "Accept": {projectJSON}})
	defer r.Body.Close()
	if r.StatusCode != 200 {
		t.Fatal(r.Status)
	}
}

func TestProjectIDWindow(t *testing.T) {
	items := countedPage()
	items[0], items[1] = items[1], items[0]
	ts := newTestServer(t, rolesConfig(Config{Protocol: ServeProtocolBoth, Reader: &roleReader{page: issueops.IssuePage{Items: items}}}), useProjectHandler(t))
	for _, tc := range []struct{ suffix, id string }{
		{"", "bd-1"}, {"&afterId=a%5Cb", "bd-1"}, {"&afterId=bd-1", "bd-2"}, {"&afterId=bd-1%2Fx", "bd-2"}, {"&afterId=bd-2", ""},
	} {
		raw := projectGET(t, ts, projectMount+"-/list?orderById=true&limit=1"+tc.suffix, projectJSON, 200)
		var rows []bdpProjectIssue
		if json.Unmarshal(raw, &rows) != nil || tc.id == "" && len(rows) != 0 || tc.id != "" && (len(rows) != 1 || rows[0].ID.ID != tc.id) {
			t.Errorf("window %s: %s", tc.suffix, raw)
		}
	}
	for _, q := range []string{"orderById=false", "afterId=x", "orderById=true&afterId=a%2F-%2Fb", "orderById=true&afterId=", "orderById=true&afterId=a@r", "orderById=true&orderById=true"} {
		projectGET(t, ts, projectMount+"-/list?"+q, projectJSON, 400)
	}
}
func TestProjectImportKeys(t *testing.T) {
	ts := projectTestServer(t, ServeProtocolBoth)
	for _, tc := range []struct {
		method, path string
		keys         []string
		status       int
	}{
		{"GET", "-/list", []string{"abc"}, 400},
		{"POST", "-/import", []string{"abc"}, 400},
		{"POST", "-/import?segmented=true", nil, 400},
		{"POST", "-/import?segmented=true", []string{"abc", "abc"}, 400},
		{"POST", "-/import?segmented=true", []string{"bad!"}, 400},
		{"POST", "-/import?segmented=true", []string{"test_a-1"}, 501},
	} {
		r := ts.do(t, tc.method, projectMount+tc.path, http.Header{"BDP-Import-Key": tc.keys})
		r.Body.Close()
		if r.StatusCode != tc.status {
			t.Errorf("%s %s %q: got %d want %d", tc.method, tc.path, tc.keys, r.StatusCode, tc.status)
		}
	}
}

func TestProjectMethodPrecedence(t *testing.T) {
	ts := projectTestServer(t, ServeProtocolBoth)
	for _, path := range []string{"-/list", "-/types", "-/operations", "-/capabilities"} {
		r := ts.do(t, "POST", projectMount+path, http.Header{"BDP-Import-Key": {"misplaced"}})
		r.Body.Close()
		if r.StatusCode != 405 || r.Header.Get("Allow") != "GET" {
			t.Errorf("%s: %s Allow %q", path, r.Status, r.Header.Get("Allow"))
		}
	}
}

func TestProjectActionRoutes(t *testing.T) {
	ts := projectTestServer(t, ServeProtocolBoth)
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"PUT", "bd-1/-/call", 501}, {"GET", "nested/bd-1/-/call", 501}, {"POST", "-/imports/t", 501}, {"POST", "-/imports/t/extra", 404}, {"GET", "-/pages/t/extra", 404}, {"GET", "-/unknown/-/call", 404}, {"GET", "bd-1/-/other/-/revisions", 404},
	} {
		r := ts.do(t, tc.method, projectMount+tc.path, nil)
		r.Body.Close()
		if r.StatusCode != tc.status || r.Header.Get("Allow") != "" {
			t.Errorf("%s %s: %s Allow %q", tc.method, tc.path, r.Status, r.Header.Get("Allow"))
		}
	}
}

func TestProjectRestart(t *testing.T) {
	dir := projectCacheDir(t)
	open := func() *projectWalks {
		c, err := openProjectWalks(dir)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := open()
	owner := projectOwner{"localhost", "test", "alice"}
	source := &types.Issue{ID: "two", Labels: []string{"original"}}
	walk := &projectWalk{rows: []bdpProjectIssue{projectIssue(&types.Issue{ID: "one"}), projectIssue(source)}, size: 1}
	pos := projectPosition{1, projectPage}
	token, status := c.issue(owner, walk, pos)
	if status != 200 {
		t.Fatal(status)
	}
	source.Title = "changed"
	source.Labels[0] = "edited"
	check := func() *projectWalk {
		t.Helper()
		got, p, status := c.lookup(owner, token)
		if status != 200 || p != pos {
			t.Fatalf("replay %v %d", p, status)
		}
		row := got.rows[1].Body
		if row.Title != "" || row.ID != "two" || !reflect.DeepEqual(row.Labels, []string{"original"}) {
			t.Fatalf("changed replay %q %v", row.Title, row.Labels)
		}
		return got
	}
	check()
	check()
	walk.timer.Stop()
	c = open()
	check()
	got := check()
	for _, other := range []projectOwner{{"other", "test", "alice"}, {"localhost", "test", "bob"}, {"localhost", "other", "alice"}} {
		if _, _, status := c.lookup(other, token); status != 404 {
			t.Fatalf("owner %v: %d", other, status)
		}
	}
	if _, _, status := c.lookup(owner, token+"x"); status != 404 {
		t.Fatalf("unknown %d", status)
	}
	got.timer.Stop()
	past := time.Now().Add(-2 * projectTTL)
	path := filepath.Join(dir, "walk-"+got.id)
	if err := os.Chtimes(path, past, past); err != nil {
		t.Fatal(err)
	}
	c = open()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expired snapshot retained %v", err)
	}
	if _, _, status := c.lookup(owner, token); status != 410 {
		t.Fatalf("expired %d", status)
	}
	if _, _, status := c.lookup(projectOwner{}, token); status != 404 {
		t.Fatalf("disclosed expired %d", status)
	}
}

func projectCacheDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "pages")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestProjectCacheLifecycle(t *testing.T) {
	dir := projectCacheDir(t)
	c, err := openProjectWalks(dir)
	if err != nil {
		t.Fatal(err)
	}
	walk := &projectWalk{rows: []bdpProjectIssue{{}, {}}, size: 1}
	if _, status := c.issue(projectOwner{}, walk, projectPosition{1, projectPage}); status != 200 {
		t.Fatal(status)
	}
	// Simulate a callback that wakes before a restored wall-clock deadline.
	walk.timer.Stop()
	c.expire(walk)
	if !walk.timer.Stop() {
		t.Fatal("early cleanup did not reschedule")
	}
	walk.expires = time.Now().Add(-time.Second)
	c.expire(walk)
	if len(c.active) != 0 || c.bytes != 0 {
		t.Fatal("expired walk retained")
	}
	if _, err := os.Stat(filepath.Join(dir, "walk-"+walk.id)); !os.IsNotExist(err) {
		t.Fatalf("snapshot removal: %v", err)
	}
}

func useProjectHandler(t *testing.T) func(*Server) {
	t.Helper()
	return func(s *Server) {
		h, err := s.projectHandler(projectCacheDir(t))
		if err != nil {
			t.Fatal(err)
		}
		s.http.Handler = h
	}
}

func TestProjectCacheBudget(t *testing.T) {
	dir := projectCacheDir(t)
	c, err := openProjectWalks(dir)
	if err != nil {
		t.Fatal(err)
	}
	c.bytes = projectCacheBytes - 1
	walk := &projectWalk{rows: []bdpProjectIssue{{}, {}}, size: 1}
	if _, status := c.issue(projectOwner{}, walk, projectPosition{1, projectPage}); status != 429 || len(c.active) != 0 {
		t.Fatalf("capacity %d", status)
	}
	path := filepath.Join(dir, "walk-large")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, projectCacheBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, err := openProjectWalks(dir); err == nil {
		t.Fatal("accepted oversized snapshot")
	}
}

func TestProjectOversize(t *testing.T) {
	dir := projectCacheDir(t)
	c, err := openProjectWalks(dir)
	if err != nil {
		t.Fatal(err)
	}
	c.capacity = 1
	walk := &projectWalk{rows: []bdpProjectIssue{{}, {}}, size: 1}
	w := httptest.NewRecorder()
	c.deliver(w, httptest.NewRequest(http.MethodGet, projectMount+"-/list", nil), walk, 0, projectPage)
	var problem map[string]any
	if json.Unmarshal(w.Body.Bytes(), &problem) != nil || w.Code != 422 || problem["code"] != "limit-exceeded" || problem["next"] != nil || problem["items"] != nil {
		t.Fatalf("oversize: %d %s", w.Code, w.Body.String())
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "key" || len(c.active) != 0 {
		t.Fatalf("retained %v %v", entries, err)
	}
}
