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
