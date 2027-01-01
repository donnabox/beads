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
