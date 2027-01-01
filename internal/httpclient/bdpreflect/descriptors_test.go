package bdpreflect

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/httpclient/wire"
)

func TestContractPin(t *testing.T) {
	if got := fmt.Sprintf("%x", sha256.Sum256(contract)); got != "ccea368a2338360af93e55ba5805430684be914c004e09e4309afe3bb175e43c" {
		t.Fatalf("unexpected schema digest %s", got)
	}
	if _, err := schemas(); err != nil {
		t.Fatal(err)
	}
}

func TestRead(t *testing.T) {
	const op = `{"id":{"id":"action"},"type":"Operation","body":{"memberName":"probe","signature":{}}}`
	const typ = `{"id":{"id":"type"},"type":"BeadType","body":{"memberName":"Note","bodySchema":{"kind":"record","properties":[]},"supertypes":[]}}`
	for _, tc := range []struct {
		name, ops, types string
		valid            bool
	}{
		{"empty", "", "", true}, {"both", op, typ, true}, {"relationship", "", strings.Replace(typ, "BeadType", "RelationshipType", 1), true},
		{"missing signature", strings.Replace(op, `,"signature":{}`, "", 1), typ, false},
		{"bad parameters", strings.Replace(op, "{}", `{"parameters":[{}]}`, 1), typ, false},
		{"bad body schema", op, strings.Replace(typ, "record", "unknown", 1), false},
		{"missing supertypes", op, strings.Replace(typ, `,"supertypes":[]`, "", 1), false},
		{"bad envelope", strings.Replace(op, `"type":`, `"extra":true,"type":`, 1), typ, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("BDP-Version", "0.2.3-rc.8.1.3")
				w.Header().Set("Content-Type", "application/json")
				switch r.RequestURI {
				case "/":
					_, _ = io.WriteString(w, `{"version":"0.2.3-rc.8.1.3","revision":"db8d9f78f0b7dd55ae11afba614b3c210d430424"}`)
				case "/-/capabilities":
					_, _ = io.WriteString(w, `{"scope":{"revisionModel":"unversioned"},"intrinsics":{"operations":{},"types":{}}}`)
				case "/-/operations", "/-/types":
					w.Header().Set("Content-Type", "application/json;bdp=page")
					items := tc.ops
					if r.URL.Path == "/-/types" {
						items = tc.types
					}
					_, _ = fmt.Fprintf(w, `{"items":[%s]}`, items)
				default:
					t.Errorf("unexpected request %s", r.RequestURI)
				}
			}))
			defer srv.Close()
			base, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			c, err := wire.New(base, nil, wire.Options{Protocol: wire.ProtocolBDP, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			got, err := Read(t.Context(), c)
			if (err == nil) != tc.valid || (got != nil) != tc.valid {
				t.Fatalf("got %+v err %v", got, err)
			}
		})
	}
}
