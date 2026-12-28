package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

func TestConnectProtocolAliases(t *testing.T) {
	cases := []struct {
		argv  []string
		want  string
		given bool
		bad   bool
	}{
		{nil, "", false, false},
		{[]string{"--bdp"}, "bdp", true, false},
		{[]string{"--v0"}, "v0", true, false},
		{[]string{"--protocol", "bdp"}, "bdp", true, false},
		{[]string{"--protocol", "bdp", "--bdp"}, "bdp", true, false},
		{[]string{"--protocol", "v0", "--v0"}, "v0", true, false},
		{[]string{"--bdp=false"}, "", false, false},
		{[]string{"--bdp", "--v0"}, "", true, true},
		{[]string{"--protocol", "v0", "--bdp"}, "", true, true},
		{[]string{"--protocol", "bdp", "--v0"}, "", true, true},
	}
	for _, tc := range cases {
		cmd := &cobra.Command{Use: "connect"}
		cmd.Flags().StringVar(&connectProtocol, "protocol", "", "")
		cmd.Flags().BoolVar(&connectBDP, "bdp", false, "")
		cmd.Flags().BoolVar(&connectV0, "v0", false, "")
		if err := cmd.Flags().Parse(tc.argv); err != nil {
			t.Fatalf("%q: %v", tc.argv, err)
		}
		got, given, err := connectProtocolChoice(cmd)
		if tc.bad {
			if err == nil {
				t.Errorf("%q = %q, want a usage error", tc.argv, got)
			}
			continue
		}
		if err != nil || got != tc.want || given != tc.given {
			t.Errorf("%q = %q, given=%v, %v; want %q, given=%v", tc.argv, got, given, err, tc.want, tc.given)
		}
	}
	connectProtocol, connectBDP, connectV0 = "", false, false
}

func TestMissingContextRoute(t *testing.T) {
	const miss = `{"code":"not_found","title":"Not Found","status":404,"request_id":"a","detail":"no such route on this server"}`
	const media = "application/problem+json"
	for _, tc := range []struct {
		name, raw, content string
		status             int
		want               bool
	}{
		{"native", miss, media + "; charset=utf-8", 404, true},
		{"generic", "{}", media, 404, false},
		{"duplicate", `{"code":"resource-not-found",` + miss[1:], media, 404, false},
		{"alias", `{"Code":"resource-not-found",` + miss[1:], media, 404, false},
		{"escaped", strings.Replace(miss, "such", `such\t`, 1), media, 404, false},
		{"media", miss, "application/json", 404, false},
		{"trailing", miss + "{}", media, 404, false},
		{"status", strings.Replace(miss, "404", "403", 1), media, 404, false},
		{"forbidden", miss, media, 403, false},
		{"denied", miss, media, 401, false},
		{"error", miss, media, 500, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != wire.PathContext || r.Method != "GET" {
					t.Error("unexpected request")
				}
				w.Header().Set("Content-Type", tc.content)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.raw)
			}))
			defer srv.Close()
			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			c, err := wire.New(u, nil, wire.Options{HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			ctx, missing := wire.ObserveContextRoute(t.Context())
			_, observed := c.GetContext(ctx)
			_, ordinary := c.GetContext(t.Context())
			if observed == nil || ordinary == nil || observed.Error() != ordinary.Error() || missing() != tc.want {
				t.Fatalf("observed %v ordinary %v eligible %v", observed, ordinary, missing())
			}
		})
	}
}

func TestDetectedDiscovery(t *testing.T) {
	const v = "0.2.3-rc.8.1.1"
	const root = `{"version":"0.2.3-rc.8.1.1"}`
	const caps = `{"scope":{"revisionModel":"unversioned","idModel":"reusable","storageClasses":["ephemeral"],"provenance":false},"intrinsics":{"show":{},"list":{},"types":{},"operations":{}}}`
	for _, mount := range []string{"/", "/v-bdp/"} {
		for _, tc := range []struct {
			name, service, capabilities string
			legs                        int
			success                     bool
		}{
			{"current", root, caps, 2, true},
			{"future", `{"version":"0.2.3-rc.9"}`, caps, 1, false},
			{"duplicate", `{"version":"0.2.3-rc.8.1.1","version":"0.2.3-rc.8.1.1"}`, caps, 1, false},
			{"omitted", `{"version":"0.2.3-rc.8.1.1","supportedVersions":[]}`, caps, 1, false},
			{"missingHeader", root, caps, 1, false},
			{"duplicateHeader", root, caps, 1, false},
			{"denied", root, `{"status":403}`, 2, false},
			{"badCaps", root, "{}", 2, false},
			{"truncated", root, "{", 2, false},
			{"wrongHeader", root, caps, 2, false},
		} {
			t.Run(tc.name+mount, func(t *testing.T) {
				var paths []string
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					paths = append(paths, r.RequestURI)
					if r.Method != "GET" || r.Header.Get("BDP-Version") != v || r.Header.Get("Accept") != "application/json" || r.Header.Get("Authorization") != "" {
						t.Error("unexpected discovery request")
					}
					w.Header().Set("Content-Type", "application/json")
					if tc.name != "missingHeader" {
						w.Header().Set("BDP-Version", v)
					}
					if tc.name == "duplicateHeader" {
						w.Header().Add("BDP-Version", v)
					}
					if r.RequestURI == mount {
						_, _ = io.WriteString(w, tc.service)
						return
					}
					if tc.name == "wrongHeader" {
						w.Header().Set("BDP-Version", "0.2.3")
					}
					if tc.name == "denied" {
						w.WriteHeader(403)
					}
					_, _ = io.WriteString(w, tc.capabilities)
				}))
				u, err := url.Parse(srv.URL + mount)
				if err != nil {
					t.Fatal(err)
				}
				c, err := wire.New(u, nil, wire.Options{Protocol: wire.ProtocolBDP, HTTPClient: srv.Client()})
				if err != nil {
					t.Fatal(err)
				}
				hs, err := checkDetected(t.Context(), c)
				srv.Close()
				if (err == nil) != tc.success || len(paths) != tc.legs || paths[0] != mount || tc.legs == 2 && paths[1] != mount+"-/capabilities" {
					t.Fatalf("requests %v, error %v", paths, err)
				}
				if tc.success && (hs.Context != nil || hs.BDPVersion != v || !hs.V0NotOffered) {
					t.Fatal(hs)
				}
			})
		}
	}
}
