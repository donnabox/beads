package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/steveyegge/beads/internal/config"
	"golang.org/x/net/http2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAuthnPrivateSession(t *testing.T) {
	for _, mode := range []string{"valid", "c0", "c0-cross", "c0-version", "keyed", "media", "opaque", "missing", "null", "reordered", "malformed", "refused", "blocked"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = listener.Close() }()
			done := make(chan struct{})
			const sentinel = "private-synthetic-marker"
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/":
					if mode == "c0-version" {
						fmt.Fprint(w, `{"version":"0.2.3","links":{"serviceMeta":"http://stdio.invalid/-/capabilities"}}`)
						return
					}
					link := "http://stdio.invalid/-/capabilities"
					if mode == "c0-cross" {
						link = "http://usp.invalid/-/capabilities"
					}
					fmt.Fprintf(w, `{"version":"0.2.3-rc.7.0","links":{"serviceMeta":%q}}`, link)
				case "/-/capabilities":
					if mode != "c0" || r.Host != "stdio.invalid" {
						t.Error("unexpected C0 discovery")
					}
					fmt.Fprint(w, `{"basis":{"call":{},"operations":{}}}`)
				case "/sys/capabilities":
					if strings.HasPrefix(mode, "c0") {
						t.Error("unexpected discovery fallback")
					}
					if mode == "media" {
						w.Header().Set("Content-Type", "text/plain")
					}
					if mode == "keyed" {
						fmt.Fprint(w, `{"body":{"basis":{"call":{"keyRequired":true},"operations":{}}}}`)
						return
					}
					if mode == "null" {
						fmt.Fprint(w, `{"body":{"basis":{"call":null,"operations":{}}}}`)
						return
					}
					fmt.Fprint(w, `{"body":{"basis":{"call":{},"operations":{}}}}`)
				case "/-/operations":
					var rows []any
					for name, sig := range authnSignatures {
						if mode == "missing" && name == "cancelLogin" {
							continue
						}
						params, result, _ := strings.Cut(sig, ":")
						if mode == "reordered" && name == "login" {
							params = "input,resource,issuer?,previousAccount?"
						}
						rows = append(rows, map[string]any{"id": map[string]string{"id": "sys/packages/authn/" + name}, "body": map[string]any{"packageAuthority": map[string]string{"id": "authn", "rev": "0.1.0"}, "signature": map[string]any{"parameters": strings.Split(params, ","), "result": result}}})
					}
					_ = json.NewEncoder(w).Encode(rows)
				case "/sys/packages/authn/describe/-/call":
					switch mode {
					case "opaque":
						fmt.Fprint(w, `{"outcome":{"kind":"success","value":{"methods":["provision"],"canIdentify":false,"acceptsNonce":false,"canRevoke":false}}}`)
					case "reordered", "missing", "null":
						t.Error("invoked provider with incompatible signature")
					case "blocked":
						cancel()
						<-r.Context().Done()
					case "malformed":
						fmt.Fprint(w, sentinel)
					case "refused":
						fmt.Fprintf(w, `{"outcome":{"kind":"failure","error":%q}}`, sentinel)
					default:
						fmt.Fprint(w, `{"outcome":{"kind":"success","value":{"methods":["provision"],"canIdentify":true,"acceptsNonce":false,"canRevoke":false}}}`)
					}
				default:
					t.Error("unexpected provider call")
				}
			})
			go func() {
				defer close(done)
				c, err := listener.Accept()
				if err != nil {
					return
				}
				server := http2.Server{}
				server.ServeConn(c, &http2.ServeConnOpts{Handler: handler})
			}()
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			tr := http2.Transport{}
			cc, err := tr.NewClientConn(conn)
			if err != nil {
				_ = conn.Close()
				t.Fatal(err)
			}
			s := privateSession{conn: cc}
			profile := ""
			if strings.HasPrefix(mode, "c0") {
				profile = "c0"
			}
			err = s.verify(ctx, providerSpec{Profile: profile, Methods: []string{"device", "provision"}}, "https://example.invalid")
			_ = conn.Close()
			if (err == nil) != (mode == "valid" || mode == "c0" || mode == "opaque") || (err != nil && strings.Contains(err.Error(), sentinel)) {
				t.Fatalf("invalid outcome in %s", mode)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("transport still serving")
			}
		})
	}
}

func TestAuthnProviderTrust(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "provider")
	data := []byte("fixture")
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	p := providerSpec{ID: "fixture", Resources: []string{"https://example.invalid/one"}, Endpoint: "https://example.invalid", SHA256: digest}
	if _, err := p.open(t.Context(), p.Resources[0]); err == nil {
		t.Fatal("accepted network transport")
	}
	script := filepath.Join(dir, "entry.py")
	if err := os.WriteFile(script, data, 0600); err != nil {
		t.Fatal(err)
	}
	p.Endpoint = fmt.Sprintf(`stdio:%q -I %q '["literal $HOME"]'`, path, script)
	if _, err := p.verifiedLaunch(p.Resources[0]); err != errTrust {
		t.Fatal("accepted unpinned script")
	}
	p.Files = map[string]string{script: digest}
	launch, err := p.verifiedLaunch(p.Resources[0])
	if err != nil || launch.executable == path || launch.argv0 != path || launch.pipe || len(launch.args) != 3 || launch.args[1] == script || launch.args[2] != `["literal $HOME"]` {
		t.Fatal("expected a verified executable with one literal argument")
	}
	defer launch.cleanup()
	if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(launch.executable); err != nil || string(b) != string(data) {
		t.Fatal("launch did not retain the checked bytes")
	}
	if _, err := p.verifiedLaunch(p.Resources[0]); err != errTrust {
		t.Fatal("accepted changed executable")
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{"pipe:relative", "stdio:" + path + "\nignored", "pipe:" + path + "\x00arg"} {
		bad := p
		bad.Endpoint = endpoint
		if _, err := bad.verifiedLaunch(p.Resources[0]); err != errTrust {
			t.Fatal("accepted malformed or relative launch")
		}
	}
	if err := os.WriteFile(script, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(launch.args[1]); err != nil || string(b) != string(data) {
		t.Fatal("launch did not retain the checked script")
	}
	if _, err := p.verifiedLaunch(p.Resources[0]); err != errTrust {
		t.Fatal("accepted changed provider dependency")
	}
	p.Files = nil
	prior := p.pin()
	p.Endpoint = "pipe:" + path
	if p.pin() == prior {
		t.Fatal("catalog pin did not cover the launch spec")
	}
	if _, err := p.open(t.Context(), "https://example.invalid/two"); err != errTrust {
		t.Fatal("accepted a sibling resource")
	}
}

func TestAuthnCatalogLocations(t *testing.T) {
	home := t.TempDir()
	xdg := filepath.Join(home, "custom")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	cli := newRemoteCommand()
	login, _, err := cli.Find([]string{"login"})
	if err != nil {
		t.Fatal(err)
	}
	if err := login.Flags().Parse([]string{"--provider", "bearer", "--with-token"}); err != nil {
		t.Fatal(err)
	}
	const resource = "https://example.invalid/api"
	if _, _, err := selectProvider(login, config.NamedRemote{}, resource); err == nil {
		t.Fatal("missing external provider silently selected keyring")
	}
	for i, root := range []string{filepath.Join(home, ".config"), xdg} {
		dir := filepath.Join(root, "bd")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, "authn.json")
		if err := os.WriteFile(file, []byte(`[{"id":"bearer","methods":["provision"],"resources":["https://example.invalid/api"]}]`), 0600); err != nil {
			t.Fatal(err)
		}
		_, _, err := selectProvider(login, config.NamedRemote{}, resource)
		if i == 0 && err != nil {
			t.Fatal(err)
		}
		if i == 1 && (err == nil || classifyRemote(err).Code != "conflict") {
			t.Fatal("competing catalogs should fail closed")
		}
	}
}

func TestAuthnIssuerPolicy(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://issuer.example/path":      true,
		"http://127.0.0.1:8080":            true,
		"http://127.0.0.2":                 false,
		"http://localhost":                 false,
		"http://[::1]":                     false,
		"http://[::ffff:127.0.0.1]":        false,
		"http://127.0.0.1.example":         false,
		"http://user@127.0.0.1":            false,
		"http://127.0.0.1?query":           false,
		"https://issuer.example/#fragment": false,
		"ftp://127.0.0.1":                  false,
	} {
		if validProviderIssuer(raw) != want {
			t.Errorf("validProviderIssuer(%q) should be %t", raw, want)
		}
	}
}

func TestAuthnIdentityEvidence(t *testing.T) {
	id := providerIdentity{"identified", "https://issuer.example", "acct-1", "2026-12-01T01:02:03Z"}
	if !id.valid() {
		t.Fatal("rejected verified identity")
	}
	row := bearerReport{Identity: &id, Name: "work"}
	public := row.public("whoami", false)
	if public["state"] != "identified" || public["subject"] != id.Subject || public["issuer"] != id.Issuer || public["observedAt"] != id.ObservedAt {
		t.Fatal("identity evidence missing")
	}
	for _, invalid := range []providerIdentity{
		{"identified", "", id.Subject, id.ObservedAt},
		{"identified", id.Issuer, " ", id.ObservedAt},
		{"identified", id.Issuer, "bad\nsubject", id.ObservedAt},
		{"identified", id.Issuer, id.Subject, "yesterday"},
	} {
		if invalid.valid() {
			t.Fatal("accepted malformed identity")
		}
	}
}

func TestAuthnFailureProjection(t *testing.T) {
	seen := map[string]bool{}
	for _, code := range []string{"credentialUnavailable", "interactionRequired", "unsupportedMethod", "credentialRejected", remoteCanceled, "unknown"} {
		err := providerFault("fault", json.RawMessage(fmt.Sprintf(`{"code":%q,"message":"sensitive-marker"}`, code)))
		if seen[err.Error()] || strings.Contains(err.Error(), "sensitive-marker") {
			t.Fatal("unsafe or ambiguous provider diagnostic")
		}
		seen[err.Error()] = true
	}
}

func TestAuthnLoginBookPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"scopes":{"scope":{"accounts":{"alias":{"provider":"work","handle":"x"}}}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadLoginBook(path); err == nil {
		t.Fatal("accepted unpinned external account")
	}
}

func TestAuthnAccountOwnership(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	dir := filepath.Join(home, ".config", "bd")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const resource = "https://example.invalid"
	p := providerSpec{ID: "fixture", Methods: []string{"provision"}, Resources: []string{resource}}
	write := func() {
		t.Helper()
		data, err := json.Marshal([]providerSpec{p})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "authn.json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	a := remoteAccount{Provider: p.ID, Handle: "shared", Pin: p.pin()}
	if a.mayDiscard(resource) {
		t.Fatal("default allowed automatic logout")
	}
	row := remoteLogins{Accounts: map[string]remoteAccount{"old": a}}
	if err := row.forget(resource, "old", func() error { return nil }, false); err != nil || len(row.Accounts) != 0 {
		t.Fatal("retiring a shared login tried to contact the provider")
	}
	p.FreshAccounts = true
	write()
	if a.mayDiscard(resource) {
		t.Fatal("new policy authorized removal retroactively")
	}
	a.Pin = p.pin()
	if !a.mayDiscard(resource) || a.mayDiscard(resource+"/other") {
		t.Fatal("incorrect scope or ownership check")
	}
	p.FreshAccounts = false
	write()
	if a.mayDiscard(resource) {
		t.Fatal("accepted changed installation")
	}
}
