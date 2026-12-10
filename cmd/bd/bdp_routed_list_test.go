package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/bdproute"
)

func TestRoutedOmit(t *testing.T) {
	page := `{"items":[{"id":{"id":"a"},"type":"issue","body":{"title":"<T> & co","notes":"n","priority":2.50,"nested":{"notes":"stays"},"labels":["x"]}},` +
		`{"id":{"id":"b"},"type":"issue","body":{"title":"U","description":null}}],"notes":"not an item","head":"h"}`
	got, err := routedOmit([]byte(page), []string{"/body/notes", "/body/description", "/body/labels"})
	if err != nil {
		t.Fatal(err)
	}
	// The members named are gone from each item and from nowhere else.
	// What stays keeps its order and its spelling.
	want := `{"items":[{"id":{"id":"a"},"type":"issue","body":{"title":"<T> & co","priority":2.50,"nested":{"notes":"stays"}}},` +
		`{"id":{"id":"b"},"type":"issue","body":{"title":"U"}}],"notes":"not an item","head":"h"}`
	if string(got) != want {
		t.Errorf("routedOmit:\n got %s\nwant %s", got, want)
	}

	if got, err := routedOmit([]byte(`{"items":[]}`), []string{"/body/notes"}); err != nil || string(got) != `{"items":[]}` {
		t.Errorf("an empty page: %s, %v", got, err)
	}
	for _, bad := range []string{`{"items":[`, `{} {}`, ``} {
		if _, err := routedOmit([]byte(bad), nil); err == nil {
			t.Errorf("routedOmit(%q) did not fail", bad)
		}
	}
}

func TestRoutedListParams(t *testing.T) {
	req := bdproute.Request{
		Primitive: "list",
		Limit:     20,
		Where:     []bdproute.Condition{{"kind": "missing", "field": []string{"body", "closedAt"}}},
		Sort:      []bdproute.SortKey{{Field: []string{"body", "priority"}}, {Field: []string{"id"}, Direction: "desc"}},
		Omit:      []string{"/body/notes"},
		Expand:    []string{"dependencies"},
	}
	p := routedListParams(req)
	if p.Limit != 20 || string(p.Where) != `[{"field":["body","closedAt"],"kind":"missing"}]` {
		t.Errorf("limit %d, where %s", p.Limit, p.Where)
	}
	if string(p.Sort) != `[{"field":["body","priority"]},{"field":["id"],"direction":"desc"}]` {
		t.Errorf("sort %s", p.Sort)
	}
	if string(p.Select) != `{"expand":["dependencies"],"omit":["/body/notes"]}` {
		t.Errorf("select %s", p.Select)
	}

	// An omit bd does on the answer is not sent, and a list with neither
	// an order nor a selector sends neither parameter.
	req.OmitHere, req.Expand, req.Sort = true, nil, nil
	p = routedListParams(req)
	if len(p.Select) != 0 || len(p.Sort) != 0 {
		t.Errorf("select %q and sort %q, want neither", p.Select, p.Sort)
	}
	if strings.Contains(string(p.Where), "notes") {
		t.Errorf("where %s", p.Where)
	}
}

// The trial of list as an operation (gastownhall/bdp#804) is two requests:
// the call carries the filter, the order and the selector once, in its
// body, and one pull reads the first page of the channel it names.
func TestRoutedSendListOperationIsTwoRequests(t *testing.T) {
	type seen struct{ method, path, query, body string }
	var got []seen
	pulled := `{"items":[{"id":{"id":"bd-1"},"type":"issue","body":{"title":"T","notes":"n"}}],"cursor":"c2"}`
	called := `{"outcome":{"kind":"success","value":{"id":"sys/channels/list/abc"}},"callId":"k"}`
	pullStatus := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		q, _ := url.QueryUnescape(r.URL.RawQuery)
		got = append(got, seen{r.Method, r.URL.Path, q, string(b)})
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = io.WriteString(w, called)
			return
		}
		w.WriteHeader(pullStatus)
		_, _ = io.WriteString(w, pulled)
	}))
	t.Cleanup(srv.Close)
	conn, serverURL, err := dialBDPScope(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	req := bdproute.Request{
		Primitive: "list",
		Limit:     50,
		Where:     []bdproute.Condition{{"kind": "missing", "field": []string{"body", "closedAt"}}},
		Sort:      []bdproute.SortKey{{Field: []string{"body", "priority"}, Direction: "asc"}},
		Omit:      []string{"/body/notes"},
	}
	send := func() (string, string, error) {
		got = nil
		// captureStdout holds the lock captureStderr takes, so stderr goes
		// to a file for the length of the call.
		errFile, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
		if err != nil {
			t.Fatal(err)
		}
		var sendErr error
		stdout := captureStdout(t, func() error {
			old := os.Stderr
			os.Stderr = errFile
			defer func() { os.Stderr = old }()
			sendErr = routedSendListOperation(context.Background(), conn, "raw", serverURL, req)
			return nil
		})
		_ = errFile.Close()
		stderr, err := os.ReadFile(errFile.Name())
		if err != nil {
			t.Fatal(err)
		}
		return stdout, string(stderr), sendErr
	}

	stdout, stderr, err := send()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("%d requests, want 2: %+v", len(got), got)
	}
	if got[0].method != "POST" || got[0].path != "/stdlib/list/-/call" || got[0].query != "" {
		t.Errorf("the call was %s %s?%s", got[0].method, got[0].path, got[0].query)
	}
	var call struct {
		Arguments []struct {
			Name  string          `json:"name"`
			Value json.RawMessage `json:"value"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(got[0].body), &call); err != nil {
		t.Fatalf("the call's body %s: %v", got[0].body, err)
	}
	args := map[string]string{}
	for _, a := range call.Arguments {
		args[a.Name] = string(a.Value)
	}
	// No scope is sent: left out, it is the store bd is talking to.
	want := map[string]string{
		"where":  `[{"field":["body","closedAt"],"kind":"missing"}]`,
		"sort":   `[{"field":["body","priority"],"direction":"asc"}]`,
		"select": `{"omit":["/body/notes"]}`,
	}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("the call's arguments\n sent %v\n want %v", args, want)
	}
	// The page size goes on the pull, and the filter does not go again.
	if (got[1] != seen{"GET", "/sys/channels/list/abc/-/pull", "format=page&limit=50", ""}) {
		t.Errorf("the pull was %+v", got[1])
	}
	if strings.TrimSpace(stdout) != pulled {
		t.Errorf("printed %s, want the page as the service wrote it", stdout)
	}
	// A cursor means nothing without its channel.
	if !strings.Contains(stderr, "sys/channels/list/abc") {
		t.Errorf("more remain and stderr does not name the channel: %q", stderr)
	}

	// A service with no selector: bd leaves the members out itself, as it
	// does for the primitive, and sends no selector.
	req.OmitHere = true
	stdout, _, err = send()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got[0].body, "select") || strings.Contains(stdout, "notes") || !strings.Contains(stdout, `"title":"T"`) {
		t.Errorf("with the selector applied here: call %s, printed %s", got[0].body, stdout)
	}
	req.OmitHere = false

	// The last page has no cursor, and then nothing is said of the channel.
	pulled = `{"items":[]}`
	if _, stderr, err = send(); err != nil || stderr != "" {
		t.Errorf("the last page: err %v, stderr %q", err, stderr)
	}

	// A channel retired before it was read is the service's Problem.
	pullStatus, pulled = http.StatusGone, `{"type":"tag:bdp.dev,2026:problem/resource-erased","code":"resource-erased","status":410,"title":"gone","retry":"never"}`
	stdout, _, err = send()
	var exit *exitError
	if !errors.As(err, &exit) || !strings.Contains(stdout, "resource-erased") {
		t.Errorf("a retired channel: err %v, printed %s", err, stdout)
	}
	pullStatus = http.StatusOK

	// An answer that is not a reference to a channel is refused here, and
	// nothing is pulled.
	called = `{"outcome":{"kind":"success","value":{"items":[]}}}`
	_, _, err = send()
	if !errors.As(err, &exit) || exit.Code != bdpExitLocal || len(got) != 1 {
		t.Errorf("a call that names no channel: err %v, %d requests", err, len(got))
	}
}
