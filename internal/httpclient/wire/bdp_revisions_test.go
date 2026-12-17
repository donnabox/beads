package wire

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestBDPRevisionsSendsTheParameters: revisions is GET {base}/{id}/-/revisions,
// the id's slashes kept and the action right of the fence, carrying each
// parameter it is given under core.lumen#revisions' own name and none it is
// not; the page comes back as the service wrote it.
func TestBDPRevisionsSendsTheParameters(t *testing.T) {
	const page = `{"items":[{"id":{"id":"notes/hi","rev":"r2"},"type":"note","body":{"title":"Hi"}}],"cursor":"c2","head":false}`
	c, rec := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, page)
	})
	res, err := c.Revisions(context.Background(), "notes/hi", RevisionsParams{Select: []byte(`{"include":["/body/title"]}`), Limit: 2, After: "c1"})
	if err != nil {
		t.Fatalf("Revisions: %v", err)
	}
	if res.Status != 200 || string(res.Page) != page || res.Problem != nil {
		t.Errorf("got status %d page %s problem %s", res.Status, res.Page, res.Problem)
	}
	got := rec.at(t, 0)
	if got.method != http.MethodGet || got.rawPath != "/notes/hi/-/revisions" {
		t.Errorf("sent %s %s, want GET /notes/hi/-/revisions", got.method, got.rawPath)
	}
	q, _ := url.ParseQuery(got.rawQuery)
	want := url.Values{"select": {`{"include":["/body/title"]}`}, "limit": {"2"}, "after": {"c1"}}
	if len(q) != len(want) {
		t.Errorf("query = %v, want %v", q, want)
	}
	for k, v := range want {
		if q.Get(k) != v[0] {
			t.Errorf("query %s = %q, want %q", k, q.Get(k), v[0])
		}
	}

	refused, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = io.WriteString(w, `{"status":405,"code":"capability-not-supported"}`)
	})
	res, err = refused.Revisions(context.Background(), "notes/hi", RevisionsParams{})
	if err != nil || res.Status != 405 || res.Page != nil || !strings.Contains(string(res.Problem), "capability-not-supported") {
		t.Errorf("refusal: %v %+v; want the Problem kept beside its status", err, res)
	}

	for _, bad := range []string{"notes/-/hi", "/notes/hi", "notes/hi?x=1"} {
		if _, err := c.Revisions(context.Background(), bad, RevisionsParams{}); err == nil {
			t.Errorf("Revisions(%q) was sent", bad)
		}
	}
	v0, _ := newTestClient(t, Options{}, nil, func(http.ResponseWriter, *http.Request) {})
	if _, err := v0.Revisions(context.Background(), "notes/hi", RevisionsParams{}); err == nil {
		t.Error("a v0 client sent revisions")
	}
}

func TestBDPRevisionsWindows(t *testing.T) {
	for _, tc := range []struct{ name, link string }{
		{"foreign", "<https://other.invalid/a?after=b&limit=1>; rel=next"},
		{"scope", "</elsewhere/-/revisions?after=b&limit=1>; rel=next"},
		{"lostLimit", "<?after=b>; rel=next"},
		{"duplicate", "<?after=a&limit=1>; rel=next, <?after=b&limit=1>; rel=next"},
		{"empty", "<?after=&limit=1>; rel=next"},
		{"extra", "<?after=a&limit=1&select=x>; rel=next"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("after") != "" {
					t.Error("followed invalid link")
				}
				w.Header().Set("Link", tc.link)
				_, _ = io.WriteString(w, "[]")
			})
			if _, err := c.RevisionHistory(t.Context(), "notes/hi", 1); err == nil {
				t.Fatal("accepted invalid next link")
			}
		})
	}
	for _, last := range []string{"ok", "expired", "cycle", "changed"} {
		t.Run(last, func(t *testing.T) {
			c, _ := newTestClient(t, Options{Protocol: ProtocolBDP}, nil, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.Method != "GET" || !strings.HasSuffix(r.URL.Path, "/notes/hi/-/revisions") || q.Get("limit") != "1" {
					t.Errorf("bad request %s %s", r.Method, r.URL)
				}
				switch q.Get("after") {
				case "":
					w.Header().Set("Link", `</elsewhere>; rel=prev; title="a,b", <?after=h%2B7&limit=1>; rel="next"`)
					_, _ = io.WriteString(w, `[{"id":{"id":"notes/hi","rev":"r1"}}]`)
				case "h+7":
					if last == "expired" {
						w.WriteHeader(410)
						_, _ = io.WriteString(w, `{"status":410,"code":"cursor-expired"}`)
						return
					}
					if last == "changed" {
						_, _ = io.WriteString(w, `{"items":[]}`)
						return
					}
					w.Header().Set("Link", "<"+r.URL.Path+"?after=last&limit=1>; rel=next")
					_, _ = io.WriteString(w, `[{"id":{"id":"notes/hi","rev":"r2"}}]`)
				case "last":
					if last == "cycle" {
						w.Header().Set("Link", "<?after=h%2B7&limit=1>; rel=next")
					}
					_, _ = io.WriteString(w, `[{"id":{"id":"notes/hi","rev":"r3"},"retired":true}]`)
				default:
					t.Errorf("bad cursor %s", r.URL)
				}
			})
			res, err := c.RevisionHistory(t.Context(), "notes/hi", 1)
			switch last {
			case "ok":
				if err != nil || string(res.Page) != `{"items":[{"id":{"id":"notes/hi","rev":"r1"}},{"id":{"id":"notes/hi","rev":"r2"}},{"id":{"id":"notes/hi","rev":"r3"},"retired":true}]}` {
					t.Fatalf("%+v %v", res, err)
				}
			case "expired":
				if err != nil || res.Status != 410 || res.Page != nil {
					t.Fatalf("%+v %v", res, err)
				}
			default:
				if err == nil || res != nil {
					t.Fatalf("accepted broken traversal %+v %v", res, err)
				}
			}
		})
	}
}
