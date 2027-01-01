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

func TestOperationPoints(t *testing.T) {
	const op = `{"id":{"id":"actions/a+b%2Fc"},"type":"Operation","body":{"definition":{"id":"defs/1"},"memberName":"probe","signature":{}},"metadata":{"x":9007199254740993}}`
	for _, mode := range []string{"same", "local", "null", "number", "versioned", "drift", "rev", "definition", "extra", "foreign", "precision", "missing", "no-show", "bad-definition", "no-definition", "bad-pin", "late", "late-definition", "point-scope", "point-pin", "point-signature", "duplicate-key", "space-id", "space-rev", "changed-id", "changed-rev", "empty-id", "empty-rev", "null-rev"} {
		t.Run(mode, func(t *testing.T) {
			var paths []string
			versioned := mode == "space-rev" || mode == "changed-rev" || mode == "empty-rev" || mode == "null-rev" || mode == "versioned" || mode == "rev" || mode == "bad-pin"
			row := op
			if versioned {
				row = strings.Replace(row, `"actions/a+b%2Fc"`, `"actions/a+b%2Fc","rev":"r1"`, 1)
				if mode != "bad-pin" {
					row = strings.Replace(row, `"defs/1"`, `"defs/1","rev":"d1"`, 1)
				}
			}
			switch mode {
			case "space-id", "changed-id":
				row = strings.Replace(row, `"defs/1"`, `" "`, 1)
			case "space-rev", "changed-rev":
				row = strings.Replace(row, `"d1"`, `" "`, 1)
			case "empty-id":
				row = strings.Replace(row, `"defs/1"`, `""`, 1)
			case "empty-rev":
				row = strings.Replace(row, `"d1"`, `""`, 1)
			case "null-rev":
				row = strings.Replace(row, `"d1"`, `null`, 1)
			}
			if mode == "bad-definition" {
				row = strings.Replace(row, `"defs/1"`, `"defs/1","scope":null`, 1)
			}
			if mode == "no-definition" {
				row = strings.Replace(row, `"definition":{"id":"defs/1"},`, "", 1)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.RequestURI)
				if r.Method != "GET" {
					t.Errorf("unexpected %s", r.Method)
				}
				w.Header().Set("BDP-Version", "0.2.3-rc.8.1.3")
				w.Header().Set("Content-Type", "application/json")
				data := row
				switch r.RequestURI {
				case "/m/":
					data = `{"version":"0.2.3-rc.8.1.3","revision":"db8d9f78f0b7dd55ae11afba614b3c210d430424"}`
				case "/m/-/capabilities":
					data = `{"scope":{"revisionModel":"unversioned"},"intrinsics":{"show":{},"operations":{},"types":{}}}`
					if versioned {
						data = strings.Replace(data, "unversioned", "versioned", 1)
					}
					if mode == "no-show" {
						data = strings.Replace(data, `"show":{},`, "", 1)
					}
				case "/m/-/operations", "/m/-/types":
					w.Header().Set("Content-Type", "application/json;bdp=page")
					items := ""
					if r.URL.Path == "/m/-/operations" {
						items = row
						if mode == "late-definition" {
							second := strings.Replace(row, "actions/a+b%2Fc", "second", 1)
							items += "," + strings.Replace(second, `"defs/1"`, `"defs/1","scope":null`, 1)
						}
						if mode == "late" {
							items += "," + strings.Replace(row, "actions/a+b%2Fc", "second", 1)
						}
					}
					data = `{"items":[` + items + `]}`
				case "/m/actions/a+b%252Fc":
					switch mode {
					case "changed-id", "changed-rev":
						data = strings.Replace(data, `" "`, `"  "`, 1)
					case "point-scope":
						data = strings.Replace(data, `"defs/1"`, `"defs/1","scope":null`, 1)
					case "point-pin":
						data = strings.Replace(data, `"defs/1"`, `"defs/1","rev":"r"`, 1)
					case "point-signature":
						data = strings.Replace(data, `"signature":{}`, `"signature":false`, 1)
					case "duplicate-key":
						data = strings.Replace(data, `"x":`, `"x":1,"x":`, 1)
					case "local":
						data = strings.Replace(data, `"id":{"id":`, `"id":{"scope":"http://`+r.Host+`/m/","id":`, 1)
					case "null":
						data = strings.Replace(data, `"id":{"id":`, `"id":{"scope":null,"id":`, 1)
					case "number":
						data = strings.Replace(data, "9007199254740993", "9007199254740993.0", 1)
					case "precision":
						data = strings.Replace(data, "9007199254740993", "9007199254740992", 1)
					case "drift":
						data = strings.Replace(data, "probe", "changed", 1)
					case "rev":
						data = strings.Replace(data, "r1", "r2", 1)
					case "definition":
						data = strings.Replace(data, "defs/1", "defs/2", 1)
					case "extra":
						data = strings.Replace(data, `"x":`, `"new":null,"x":`, 1)
					case "foreign":
						data = strings.Replace(data, `"id":{"id":`, `"id":{"scope":"http://`+r.Host+`/other/","id":`, 1)
					case "missing":
						w.WriteHeader(404)
						return
					}
				case "/m/second":
					data = row
				default:
					t.Errorf("unexpected %s", r.RequestURI)
				}
				_, _ = io.WriteString(w, data)
			}))
			defer srv.Close()
			base, err := url.Parse(srv.URL + "/m/")
			if err != nil {
				t.Fatal(err)
			}
			c, err := wire.New(base, nil, wire.Options{Protocol: wire.ProtocolBDP, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			got, err := ReadForHelp(t.Context(), c)
			srv.Close()
			count := 5
			valid := false
			switch mode {
			case "space-id", "space-rev", "same", "local", "null", "number", "versioned":
				valid = true
			case "empty-id", "empty-rev", "null-rev", "late-definition", "no-show", "bad-definition", "no-definition", "bad-pin":
				count = 4
			case "late":
				count = 6
			}
			if (err == nil) != valid || (got != nil) != valid || len(paths) != count {
				t.Fatalf("got %+v err %v paths %v", got, err, paths)
			}
		})
	}
}
