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
	for _, mode := range []string{"valid", "reordered", "malformed", "refused", "blocked"} {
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
				case "/sys/capabilities":
					fmt.Fprint(w, `{"body":{"basis":{"call":{},"operations":{}}}}`)
				case "/-/operations":
					var rows []any
					for name, sig := range authnSignatures {
						params, result, _ := strings.Cut(sig, ":")
						if mode == "reordered" && name == "login" {
							params = "input,resource,issuer?,previousAccount?"
						}
						rows = append(rows, map[string]any{"id": map[string]string{"id": "sys/packages/authn/" + name}, "body": map[string]any{"packageAuthority": map[string]string{"id": "authn", "rev": "0.1.0"}, "signature": map[string]any{"parameters": strings.Split(params, ","), "result": result}}})
					}
					_ = json.NewEncoder(w).Encode(rows)
				case "/sys/packages/authn/describe/-/call":
					switch mode {
					case "reordered":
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
			err = s.verify(ctx, providerSpec{Methods: []string{"provision"}}, "https://example.invalid")
			_ = conn.Close()
			if (err == nil) != (mode == "valid") || (err != nil && strings.Contains(err.Error(), sentinel)) {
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
	if !providerDigest(path, digest) || providerDigest(path, strings.Repeat("0", 64)) {
		t.Fatal("digest not enforced")
	}
	p := providerSpec{ID: "fixture", Resources: []string{"https://example.invalid/one"}, Endpoint: "https://example.invalid", SHA256: digest}
	if _, err := p.open(t.Context(), p.Resources[0]); err == nil {
		t.Fatal("accepted network transport")
	}
	p.Endpoint = fmt.Sprintf("stdio:%q 'literal $HOME'", path)
	launch, err := p.verifiedLaunch(p.Resources[0])
	if err != nil || launch.executable != path || launch.pipe || len(launch.args) != 1 || launch.args[0] != "literal $HOME" {
		t.Fatal("expected a verified executable with one literal argument")
	}
	for _, endpoint := range []string{"pipe:relative", "stdio:" + path + "\nignored", "pipe:" + path + "\x00arg"} {
		bad := p
		bad.Endpoint = endpoint
		if _, err := bad.verifiedLaunch(p.Resources[0]); err != errTrust {
			t.Fatal("accepted malformed or relative launch")
		}
	}
	p.Files = map[string]string{path: strings.Repeat("0", 64)}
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
