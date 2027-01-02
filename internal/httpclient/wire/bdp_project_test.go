package wire

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

const readRoot = `{"version":"` + projectReadVersion + `","revision":"` + projectReadRevision + `"}`
const readCaps = `{"scope":{"revisionModel":"unversioned"},"intrinsics":{"operations":{},"show":{},"list":{}}}`
const readRow = `{"id":{"id":"a/b+c"},"type":"v0/Issue","storageClass":"durable","body":{"id":"a/b+c","serial":9007199254740993,"flag":false}}`

func readFixture(t *testing.T, overrides map[string]string) (*Client, *recorder) {
	t.Helper()
	replies := map[string]string{"/": readRoot, "/-/capabilities": readCaps, "/-/operations": "[]", "/-/list": "[" + readRow + "]", "/a/b+c": readRow}
	for k, v := range overrides {
		replies[k] = v
	}
	return newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("BDP-Version", projectReadVersion)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, replies[r.URL.Path])
	})
}

func TestProjectWireReads(t *testing.T) {
	c, rec := readFixture(t, nil)
	ctx := context.Background()
	got, err := c.ProjectShow(ctx, "a/b+c")
	if err != nil || string(got) != readRow {
		t.Fatalf("Show %s %v", got, err)
	}
	got, err = c.ProjectList(ctx, 1)
	if err != nil || string(got) != "["+readRow+"]" {
		t.Fatalf("List %s %v", got, err)
	}
	if rec.count() != 8 {
		t.Fatal(rec.count())
	}
	for i, path := range []string{"/", "/-/capabilities", "/-/operations", "/a/b+c", "/", "/-/capabilities", "/-/operations", "/-/list"} {
		r := rec.at(t, i)
		version := projectReadVersion
		if path == "/" {
			version = ""
		}
		query := ""
		if i == 7 {
			query = "limit=1"
		}
		if r.method != "GET" || r.path != path || r.rawQuery != query || r.header.Get("BDP-Version") != version || r.header.Get("Accept") != "application/json" {
			t.Fatalf("request %d: %+v", i, r)
		}
	}
}

func TestProjectWireRefusal(t *testing.T) {
	ctx := context.Background()
	for i, tc := range []struct {
		path, body string
		count      int
	}{
		{"/", `{"version":"0.2.3-rc.4"}`, 1},
		{"/", `{"version":"old",` + readRoot[1:], 1},
		{"/-/capabilities", `{"intrinsics":{"operations":{},"list":{}}}`, 2},
		{"/-/operations", "null", 3},
		{"/-/operations", "[{}]", 3},
		{"/-/list", `{"items":[]}`, 4},
		{"/-/list", `[{"id":{"id":"x","scope":null},"type":"t"}]`, 4},
	} {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			c, rec := readFixture(t, map[string]string{tc.path: tc.body})
			if _, err := c.ProjectList(ctx, 0); err == nil || rec.count() != tc.count {
				t.Fatalf("count %d err %v", rec.count(), err)
			}
		})
	}
	c, rec := readFixture(t, nil)
	for _, id := range []string{"", "a/-/call", "../x", "a//b", "a\\b"} {
		if _, err := c.ProjectShow(ctx, id); err == nil || rec.count() != 0 {
			t.Fatalf("accepted %q", id)
		}
	}
	if _, err := c.ProjectList(ctx, -1); err == nil || rec.count() != 0 {
		t.Fatal("negative limit")
	}
}

func TestProjectWireIdentity(t *testing.T) {
	ctx := context.Background()
	for _, id := range []string{"a@r", "a\tb", "a\u2028b", " a", "a,b"} {
		c, rec := readFixture(t, nil)
		if _, err := c.ProjectShow(ctx, id); err == nil || rec.count() != 0 {
			t.Errorf("sent invalid ID %q", id)
		}
	}
	for _, row := range []string{
		`{"id":{"id":"a/b+c"},"type":"v0/Issue"}`,
		strings.Replace(readRow, "v0/Issue", "other", 1),
		strings.Replace(readRow, `"body":{`, `"retired":true,"body":{`, 1),
		strings.Replace(readRow, `"body":{"id":"a/b+c"`, `"body":{"id":"another"`, 1),
		strings.ReplaceAll(readRow, "a/b+c", "other"),
	} {
		c, _ := readFixture(t, map[string]string{"/a/b+c": row})
		if _, err := c.ProjectShow(ctx, "a/b+c"); err == nil {
			t.Errorf("accepted %s", row)
		}
	}
	for _, rows := range []string{
		readRow + "," + strings.ReplaceAll(readRow, "a/b+c", "b"),
		strings.ReplaceAll(readRow, "a/b+c", "a/../b"),
		strings.ReplaceAll(readRow, "a/b+c", "a/-/call"),
		strings.ReplaceAll(readRow, "a/b+c", "sys/x"),
	} {
		c, _ := readFixture(t, map[string]string{"/-/list": "[" + rows + "]"})
		if _, err := c.ProjectList(ctx, 1); err == nil {
			t.Errorf("accepted %s", rows)
		}
	}
}

func TestProjectWireProblem(t *testing.T) {
	const valid = `{"status":404,"code":"resource-not-found","title":"Missing","type":"tag:bdp.dev,2026:problem/resource-not-found","retry":"after-state-change","extra":{"serial":9007199254740993}}`
	for _, tc := range []struct {
		media, body string
		valid       bool
	}{
		{"application/problem+json", valid, true},
		{"text/plain", valid, false},
		{"application/problem+json", strings.ReplaceAll(valid, "resource-not-found", "unknown"), false},
		{"application/problem+json", strings.ReplaceAll(valid, "resource-not-found", "forbidden"), false},
		{"application/problem+json", strings.Replace(valid, "tag:bdp.dev,2026:problem/resource-not-found", "urn:test:x", 1), false},
		{"application/problem+json", strings.Replace(valid, "after-state-change", "never", 1), false},
		{"application/problem+json", strings.Replace(valid, "extra", "detail", 1), false},
		{"application/problem+json", strings.Replace(valid, "tag:bdp.dev,2026:problem/resource-not-found", "relative", 1), false},
		{"application/problem+json", `{"status":409,"code":"conflict"}`, false},
		{"application/problem+json", `{"status":409,"status":404,"code":"conflict"}`, false},
	} {
		c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("BDP-Version", projectReadVersion)
			w.Header().Set("Content-Type", tc.media)
			w.WriteHeader(404)
			_, _ = io.WriteString(w, tc.body)
		})
		_, err := c.ProjectList(context.Background(), 0)
		fault, ok := err.(*ProjectFault)
		if err == nil || ok != tc.valid || rec.count() != 1 || ok && (fault.Status != 404 || string(fault.Body) != valid) {
			t.Fatalf("refusal %v requests %d", err, rec.count())
		}
	}
}

func TestProjectWireVersionFault(t *testing.T) {
	for _, tc := range []struct {
		version, code string
		valid         bool
	}{
		{"", "unsupported-version", true}, {"", "not-acceptable", false}, {"old", "not-acceptable", false}, {projectReadVersion, "not-acceptable", true},
	} {
		h := make(http.Header)
		h.Set("Content-Type", "application/problem+json")
		if tc.version != "" {
			h.Set("BDP-Version", tc.version)
		}
		data := fmt.Sprintf(`{"type":"tag:bdp.dev,2026:problem/%s","title":"Not acceptable","status":406,"retry":"never","code":%q}`, tc.code, tc.code)
		if (projectFault(&response{header: h, status: 406, body: []byte(data)}) != nil) != tc.valid {
			t.Errorf("case %+v", tc)
		}
	}
}

func TestProjectWireScan(t *testing.T) {
	ctx := context.Background()
	c, rec := readFixture(t, nil)
	if _, err := c.ProjectScan(ctx, 2, "a /+%é\\x"); err != nil {
		t.Fatal(err)
	}
	if want, got := "afterId=a%20%2F%2B%25%C3%A9%5Cx&limit=2&orderById=true", rec.at(t, 3).rawQuery; want != got {
		t.Fatalf("query %s want %s", got, want)
	}
	for _, bad := range []string{"a/-/b", "a//b", "a@r", "x/.."} {
		if _, err := c.ProjectScan(ctx, 0, bad); err == nil || rec.count() != 4 {
			t.Errorf("sent boundary %q", bad)
		}
	}
	later := strings.ReplaceAll(readRow, "a/b+c", "b")
	for _, tc := range []struct{ after, rows string }{
		{"a/b+c", readRow}, {"b", readRow}, {"", later + "," + readRow}, {"", readRow + "," + readRow},
	} {
		client, _ := readFixture(t, map[string]string{"/-/list": "[" + tc.rows + "]"})
		if got, err := client.ProjectScan(ctx, 0, tc.after); err == nil || got != nil {
			t.Errorf("accepted %s after %q", tc.rows, tc.after)
		}
	}
}

func TestProjectWireMaximum(t *testing.T) {
	for _, maximum := range []string{"1.0", "1e0", "100e-2", "1e20"} {
		caps := strings.Replace(readCaps, `"list":{}`, `"list":{"maxResultSize":`+maximum+"}", 1)
		c, _ := readFixture(t, map[string]string{"/-/capabilities": caps, "/-/list": "[" + readRow + "]"})
		if _, err := c.ProjectList(context.Background(), 1); err != nil {
			t.Errorf("maximum %s: %v", maximum, err)
		}
	}
	for _, tc := range []struct {
		maximum      string
		limit, count int
		wantLimit    bool
	}{
		{"1.0", 2, 3, true}, {"1e0", 2, 3, true}, {"1.0000000000000001", 1, 3, false}, {"1", 2, 3, true}, {"1", 0, 4, false}, {"0", 1, 3, false}, {"null", 1, 3, false}, {`"1"`, 1, 3, false},
	} {
		caps := strings.Replace(readCaps, `"list":{}`, `"list":{"maxResultSize":`+tc.maximum+`}`, 1)
		c, rec := readFixture(t, map[string]string{"/-/capabilities": caps, "/-/list": "[" + readRow + "," + strings.ReplaceAll(readRow, "a/b+c", "b") + "]"})
		if _, err := c.ProjectList(context.Background(), tc.limit); err == nil || (err == ErrProjectLimit) != tc.wantLimit || rec.count() != tc.count {
			t.Errorf("case %+v: err %v count %d", tc, err, rec.count())
		}
	}
}

func TestProjectWireSelection(t *testing.T) {
	const minimal = `{"id":{"id":"a/b+c"},"type":"v0/Issue"}`
	const partial = `{"id":{"id":"a/b+c"},"type":"v0/Issue","body":{"serial":9007199254740993}}`
	ctx := context.Background()
	s := ProjectSelector{Include: []string{"/body/serial", "/x,y +%", "/a~1b~0c", "/body/serial"}, Omit: []string{"/foo", "/bar"}, Expand: []string{"owner", "A_1-b"}}
	offer := strings.Replace(readCaps, `"show":{}`, `"show":{"expand":true}`, 1)
	c, r := readFixture(t, map[string]string{"/a/b+c": partial, "/-/capabilities": offer})
	got, err := c.ProjectShowSelected(ctx, "a/b+c", s)
	if err != nil || string(got) != partial {
		t.Fatalf("%s %v", got, err)
	}
	const query = "select=%7B%22expand%22%3A%5B%22owner%22%2C%22A_1-b%22%5D%2C%22include%22%3A%5B%22%2Fbody%2Fserial%22%2C%22%2Fx%2Cy%20%2B%25%22%2C%22%2Fa~1b~0c%22%2C%22%2Fbody%2Fserial%22%5D%2C%22omit%22%3A%5B%22%2Ffoo%22%2C%22%2Fbar%22%5D%7D"
	if actual := r.at(t, 3).rawQuery; actual != query {
		t.Fatal(actual)
	}
	for _, bad := range []ProjectSelector{{Include: []string{"a"}}, {Omit: []string{"/~"}}, {Include: []string{"/\xff"}}, {Expand: []string{""}}, {Expand: []string{"1a"}}, {Expand: []string{"x,y"}}} {
		if _, err := c.ProjectShowSelected(ctx, "a/b+c", bad); err == nil || r.count() != 4 {
			t.Errorf("accepted %+v", bad)
		}
	}
	empty := ProjectSelector{Include: []string{}}
	for _, tc := range []struct {
		sel   ProjectSelector
		row   string
		valid bool
	}{
		{empty, minimal, true}, {empty, readRow, false}, {empty, strings.Replace(minimal, "a/b+c", "x", 1), false},
		{empty, strings.Replace(minimal, "v0/Issue", "Other", 1), false},
		{ProjectSelector{Omit: []string{"/body/id"}}, partial, true},
		{ProjectSelector{Include: []string{""}}, partial, false},
		{ProjectSelector{Include: []string{"/body"}}, partial, false},
		{ProjectSelector{Include: []string{"/body/id"}}, minimal, false},
		{ProjectSelector{Omit: []string{"/body/other"}}, minimal, false},
		{ProjectSelector{Expand: []string{"owner"}}, minimal, false},
		{ProjectSelector{Include: []string{"/body"}, Omit: []string{""}}, minimal, true},
	} {
		c, r := readFixture(t, map[string]string{"/a/b+c": tc.row, "/-/capabilities": offer})
		got, err := c.ProjectShowSelected(ctx, "a/b+c", tc.sel)
		if (err == nil) != tc.valid || !tc.valid && got != nil {
			t.Errorf("%+v: %s %v", tc, got, err)
		}
		if tc.sel.Include != nil && len(tc.sel.Include) == 0 && r.at(t, 3).rawQuery != "select=%7B%22include%22%3A%5B%5D%7D" {
			t.Fatal("lost empty array")
		}
	}
}

func TestProjectWireExpansionOffer(t *testing.T) {
	ctx := context.Background()
	for _, show := range []string{`{}`, `{"expand":false}`, `{"expand":"true"}`, `{"expand":null}`} {
		caps := strings.Replace(readCaps, `"show":{}`, `"show":`+show, 1)
		c, r := readFixture(t, map[string]string{"/-/capabilities": caps})
		if got, err := c.ProjectShowSelected(ctx, "a/b+c", ProjectSelector{Expand: []string{"owner"}}); err == nil || got != nil || r.count() != 3 {
			t.Errorf("show %s: %s %v requests %d", show, got, err, r.count())
		}
	}
	c, r := readFixture(t, nil)
	got, err := c.ProjectShowSelected(ctx, "a/b+c", ProjectSelector{Expand: []string{}})
	if err != nil || string(got) != readRow || r.at(t, 3).rawQuery != "select=%7B%22expand%22%3A%5B%5D%7D" {
		t.Fatalf("%s %v", got, err)
	}
}

func TestProjectWireOrderedShow(t *testing.T) {
	ctx := context.Background()
	c, rec := readFixture(t, map[string]string{"/z": strings.ReplaceAll(readRow, "a/b+c", "z")})
	for _, ids := range [][]string{nil, {"z", "bad@r"}, {"z", "a/-/call"}} {
		if _, err := c.ProjectShowMany(ctx, ids, ProjectSelector{}); err == nil || rec.count() != 0 {
			t.Fatalf("accepted %q", ids)
		}
	}
	ids := []string{"z", "a/b+c", "z", "z", "a/b+c", "z"}
	rows, err := c.ProjectShowMany(ctx, ids, ProjectSelector{Omit: []string{"/other"}})
	if err != nil || len(rows) != len(ids) || rec.count() != 3+len(ids) {
		t.Fatalf("%d results, %d requests: %v", len(rows), rec.count(), err)
	}
	for i, id := range ids {
		r := rec.at(t, i+3)
		if r.method != "GET" || r.path != "/"+id || r.rawQuery != "select=%7B%22omit%22%3A%5B%22%2Fother%22%5D%7D" || rows[i].Fault != nil || string(rows[i].Body) != strings.ReplaceAll(readRow, "a/b+c", id) {
			t.Fatalf("operand %d: %s %s %s", i, r.path, r.rawQuery, rows[i].Body)
		}
	}
}

func TestProjectWirePage(t *testing.T) {
	const policy = `{"maxPageSize":1e0,"minLifetimeSeconds":300}`
	const page = `{"items":[` + readRow + `],"next":"http://HOST/-/pages/a+b?bdp-format=page"}`
	const empty = `{"items":[]}`
	two := `{"items":[` + readRow + "," + strings.ReplaceAll(readRow, "a/b+c", "b") + `]}`
	for _, tc := range []struct {
		name, body, media, policy string
		limit, count              int
		ok                        bool
	}{
		{"next", page, projectPageMedia, policy, 2, 4, true},
		{"empty", empty, projectPageMedia, "", 0, 4, true},
		{"null", `{"items":[],"next":null}`, projectPageMedia, "", 0, 4, false},
		{"emptyNext", strings.Replace(page, readRow, "", 1), projectPageMedia, "", 0, 4, false},
		{"badEscape", strings.Replace(page, "bdp-format=page", "cursor=%ZZ", 1), projectPageMedia, "", 0, 4, false},
		{"shortEscape", strings.Replace(page, "bdp-format=page", "cursor=%", 1), projectPageMedia, "", 0, 4, false},
		{"opaque", strings.Replace(page, "bdp-format=page", "cursor=a+b%25", 1), projectPageMedia, "", 0, 4, true},
		{"outside", strings.Replace(page, "HOST", "example.invalid", 1), projectPageMedia, "", 0, 4, false},
		{"quoted", page, `Application/JSON; BDP="page"; charset=UTF-8`, policy, 2, 4, true},
		{"continued", page, "application/json;bdp*0=page", policy, 2, 4, false},
		{"duplicateMedia", page, "application/json;bdp=page;bdp=page", policy, 2, 4, false},
		{"wrongMedia", page, "application/json", "", 0, 4, false},
		{"bare", "[" + readRow + "]", projectPageMedia, "", 0, 4, false},
		{"duplicate", `{"items":[],"items":[]}`, projectPageMedia, "", 0, 4, false},
		{"identity", strings.Replace(page, "a/b+c", "other", 1), projectPageMedia, "", 0, 4, false},
		{"repeat", strings.Replace(two, `"id":"b"`, `"id":"a/b+c"`, -1), projectPageMedia, "", 0, 4, false},
		{"ceiling", two, projectPageMedia, policy, 0, 4, false},
		{"limit", two, projectPageMedia, "", 1, 4, false},
		{"exhausted", page, projectPageMedia, "", 1, 4, false},
		{"badPolicy", empty, projectPageMedia, `{"maxPageSize":1}`, 0, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := readCaps
			if tc.policy != "" {
				caps = `{"pages":` + tc.policy + "," + readCaps[1:]
			}
			c, r := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("BDP-Version", projectReadVersion)
				if req.URL.Path == "/-/list" {
					w.Header().Set("Content-Type", tc.media)
					_, _ = io.WriteString(w, strings.ReplaceAll(tc.body, "HOST", req.Host))
					return
				}
				_, _ = io.WriteString(w, map[string]string{"/": readRoot, "/-/capabilities": caps, "/-/operations": "[]"}[req.URL.Path])
			})
			got, err := c.ProjectListPage(context.Background(), tc.limit, true, "a")
			if (err == nil) != tc.ok || r.count() != tc.count || !tc.ok && got != nil || tc.ok && string(got) != strings.ReplaceAll(tc.body, "HOST", c.base.Host) {
				t.Fatalf("%s %v requests %d", got, err, r.count())
			}
			if tc.count == 4 && r.at(t, 3).header.Get("Accept") != "application/json;bdp=page" {
				t.Error("wrong media request")
			}
		})
	}
}
func TestProjectWireNext(t *testing.T) {
	c, _ := readFixture(t, nil)
	c.base.Path = "/mount"
	prefix := "http://" + c.base.Host
	for _, bad := range []string{"/mount/-/pages/t", prefix + "/-/pages/t", prefix + "/mount/-/pages/t/x", prefix + "/mount/-/pages/a%2Fb", prefix + "/mount/-/pages/%2e%2e", prefix + "/mount/-/pages/t?opaque=%zz", prefix + "/mount/-/pages/t?opaque=%ff", prefix + "/mount/-/pages/t#", prefix + "/mount/-/pages/", "http://user@" + c.base.Host + "/mount/-/pages/t"} {
		if c.projectNext(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestProjectWireInventory(t *testing.T) {
	const caps = `{"scope":{"revisionModel":"unversioned"},"intrinsics":{"operations":{},"types":{}},"pages":{"maxPageSize":1,"minLifetimeSeconds":300}}`
	const op = `{"id":{"id":"actions/42"},"type":"Operation","body":{"n":9007199254740993}}`
	const typ = `{"id":{"id":"types/one"},"type":"BeadType","body":{}}`
	const next = "/mount/-/pages/a%2Bb?opaque=b+a%25&x=1"
	for _, mode := range []string{"ok", "empty", "duplicate", "wrong-kind", "cycle", "outside", "malformed", "late", "oversize", "no-types", "null-rev", "versioned", "foreign", "missing-rev", "alias", "types-only", "ops-only", "computed", "retired", "transaction", "missing-body", "explicit-scope", "null-scope", "wrong-scope", "duplicate-null", "duplicate-exact", "other-mount", "unexpected-ref"} {
		t.Run(mode, func(t *testing.T) {
			c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("BDP-Version", projectReadVersion)
				w.Header().Set("Content-Type", "application/json")
				want := "application/json"
				data := caps
				versioned := mode == "computed" || mode == "versioned" || mode == "missing-rev"
				switch r.RequestURI {
				case "/mount/":
					data = readRoot
				case "/mount/-/capabilities":
					if mode == "no-types" {
						data = readCaps
					}
					if versioned {
						data = strings.Replace(data, "unversioned", "versioned", 1)
					}
				default:
					want = projectPageMedia
					w.Header().Set("Content-Type", want)
					link := "http://" + r.Host + next
					data = `{"items":[]}`
					switch r.RequestURI {
					case "/mount/-/operations":
						if mode == "types-only" || mode == "empty" {
							break
						}
						if mode == "outside" {
							link = "http://" + r.Host + "/other/-/pages/t"
						}
						if mode == "malformed" {
							link += "%"
						}
						items := ""
						if mode == "duplicate" || mode == "duplicate-null" || mode == "duplicate-exact" {
							items = op
						}
						if mode == "oversize" {
							items = op + "," + strings.Replace(op, "42", "43", 1)
						}
						data = fmt.Sprintf(`{"items":[%s],"next":%q}`, items, link)
					case next:
						data = `{"items":[` + op + `]}`
						if mode == "cycle" {
							data = fmt.Sprintf(`{"items":[],"next":%q}`, link)
						}
						switch mode {
						case "null-scope", "duplicate-null":
							data = strings.Replace(data, `"id":"actions/42"`, `"id":"actions/42","scope":null`, 1)
						case "wrong-scope":
							data = strings.Replace(data, `"id":"actions/42"`, `"id":"actions/42","scope":false`, 1)
						case "unexpected-ref":
							data = strings.Replace(data, `"id":"actions/42"`, `"id":"actions/42","extra":null`, 1)
						case "other-mount":
							data = strings.Replace(data, `"id":"actions/42"`, fmt.Sprintf(`"id":"actions/42","scope":"http://%s/other/"`, r.Host), 1)
						case "explicit-scope", "duplicate-exact":
							data = strings.Replace(data, `"id":"actions/42"`, fmt.Sprintf(`"id":"actions/42","scope":"http://%s/mount/"`, r.Host), 1)
						case "computed":
							data = strings.Replace(data, `"type":`, `"storageClass":"intrinsic","type":`, 1)
						case "transaction":
							data = strings.Replace(data, `"type":`, `"transaction":{},"type":`, 1)
						case "retired":
							data = strings.Replace(data, `"type":`, `"retired":true,"type":`, 1)
						case "missing-body":
							data = strings.Replace(data, `"body":`, `"other":`, 1)
						}
						if mode == "null-rev" {
							data = strings.Replace(data, `"actions/42"`, `"actions/42","rev":null`, 1)
						}
						if mode == "foreign" {
							data = strings.Replace(data, `"actions/42"`, `"actions/42","scope":"https://example.invalid/"`, 1)
						}
					case "/mount/-/types":
						if mode == "ops-only" || mode == "empty" {
							break
						}
						data = `{"items":[` + typ + `]}`
						if mode == "late" {
							data = `{"items":null}`
						}
						if mode == "wrong-kind" {
							data = strings.Replace(data, "BeadType", "Type", 1)
						}
						if mode == "alias" {
							data = strings.Replace(data, "types/one", "actions/42", 1)
						}
					default:
						t.Errorf("unexpected request %s", r.RequestURI)
					}
					if versioned && !((mode == "missing-rev" || mode == "computed") && r.RequestURI == next) {
						data = strings.ReplaceAll(data, `"id":{"id":`, `"id":{"rev":"r1","id":`)
					}
				}
				if r.Method != "GET" || r.Header.Get("Accept") != want {
					t.Errorf("request %s %s", r.Method, r.Header.Get("Accept"))
				}
				_, _ = io.WriteString(w, data)
			})
			c.base.Path = "/mount"
			got, err := c.ProjectInventory(context.Background(), func([]any) (func(http.Header) bool, error) { return func(http.Header) bool { return true }, nil })
			switch mode {
			case "ops-only":
				if err != nil || len(got.Operations) != 1 || len(got.Types) != 0 || rec.count() != 5 {
					t.Fatalf("%+v %v", got, err)
				}
			case "types-only":
				if err != nil || len(got.Operations) != 0 || len(got.Types) != 1 || rec.count() != 4 {
					t.Fatalf("%+v %v", got, err)
				}
			case "ok", "versioned", "computed", "explicit-scope", "null-scope":
				if err != nil || len(got.Types) != 1 || len(got.Operations) != 1 || rec.count() != 5 || !strings.Contains(string(got.Operations[0]), "9007199254740993") {
					t.Fatalf("%+v %v requests %d", got, err, rec.count())
				}
			case "empty":
				if err != nil || len(got.Types)+len(got.Operations) != 0 || rec.count() != 4 {
					t.Fatalf("%+v %v", got, err)
				}
			default:
				want := 4
				switch mode {
				case "no-types":
					want = 2
				case "oversize", "outside", "malformed":
					want = 3
				case "late", "alias", "wrong-kind":
					want = 5
				}
				if err == nil || got != nil || rec.count() != want {
					t.Fatalf("partial inventory %+v %v count %d", got, err, rec.count())
				}
			}
		})
	}
}
