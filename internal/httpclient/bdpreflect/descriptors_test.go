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

func TestBindings(t *testing.T) {
	const op = `{"id":{"id":"actions/42"},"type":"Operation","body":{"definition":{"id":"def"},"memberName":"notes/audit","packageAuthority":"urn:example:notes","signature":{}}}`
	const pkg = `{"id":{"id":"pkg"},"type":"Package","body":{"definition":{"id":"def"},"packageAuthority":"urn:example:notes","name":"archive","version":"1.0.0","imports":{},"members":{"notes/audit":{"id":"actions/42"}}}}`
	for _, mode := range []string{"whole", "paged", "explicit", "duplicate", "reverse", "foreign", "scope", "target", "authority", "name", "empty", "wrong-kind", "second-failure", "malformed-paths", "member-rev", "invalid-version", "versioned", "pin-drift", "no-own-rev", "whole-limit", "paged-limit", "cumulative", "exact", "bad-limit", "mixed", "two", "conflict", "reversed", "no-authority"} {
		t.Run(mode, func(t *testing.T) {
			operation, pack := op, pkg
			isolated := mode == "conflict" || mode == "reversed" || mode == "no-authority"
			versioned := mode == "versioned" || mode == "pin-drift" || mode == "no-own-rev"
			if versioned {
				operation = strings.NewReplacer(`"id":"def"`, `"id":"def","rev":"d"`, `"id":"actions/42"`, `"id":"actions/42","rev":"o"`).Replace(operation)
				pack = strings.Replace(pack, `"id":"def"`, `"id":"def","rev":"d"`, 1)
				if mode != "no-own-rev" {
					pack = strings.Replace(pack, `"id":"pkg"`, `"id":"pkg","rev":"p"`, 1)
				}
			}
			switch mode {
			case "whole", "versioned":
				operation = strings.Replace(operation, `"signature":{}`, `"signature":{"parameters":[{"name":"source","type":{"kind":"ref"}}]}`, 1)
			case "two":
				operation = strings.Replace(operation, `"type":`, `"metadata":{"extern.cli":{"longHelp":"Use the current archive."}},"type":`, 1)
				operation = strings.Replace(operation, `"signature":{}`, `"about":"Inspect notes. Details follow.","signature":{"parameters":[{"name":"noteTitle","type":{"kind":"scalar","of":"string"},"about":"Note title.","metadata":{"extern.cli":{"aliases":["title"],"short":"T"}}}]}`, 1)
			case "explicit", "conflict", "reversed", "no-authority":
				operation = strings.Replace(operation, `"type":`, `"metadata":{"bdp.cli.paths":[{"words":["foo"],"outside":false}]},"type":`, 1)
				if mode == "no-authority" {
					operation = strings.Replace(operation, `"packageAuthority":"urn:example:notes",`, "", 1)
				}
				if mode == "conflict" || mode == "reversed" {
					paths := `{"words":["foo"],"outside":false},{"words":["foo"],"outside":true}`
					if mode == "reversed" {
						paths = `{"words":["foo"],"outside":true},{"words":["foo"],"outside":false}`
					}
					operation = strings.Replace(operation, `{"words":["foo"],"outside":false}`, paths, 1)
				}
			case "malformed-paths":
				operation = strings.Replace(operation, `"type":`, `"metadata":{"bdp.cli.paths":null},"type":`, 1)
			case "scope":
				pack = strings.Replace(pack, `"id":"def"`, `"id":"def","scope":null`, 1)
			case "member-rev":
				pack = strings.Replace(pack, `"id":"actions/42"`, `"id":"actions/42","rev":"r"`, 1)
			case "authority":
				pack = strings.Replace(pack, "urn:example:notes", "urn:example:other", 1)
			case "name":
				pack = strings.Replace(pack, "notes/audit", "audit", 1)
			case "target":
				pack = strings.Replace(pack, "actions/42", "actions/43", 1)
			case "foreign":
				pack = strings.Replace(pack, `"id":"pkg"`, `"id":"pkg","scope":"https://other.invalid/"`, 1)
			case "wrong-kind":
				pack = strings.Replace(pack, "Package", "Operation", 1)
			case "invalid-version":
				pack = strings.Replace(pack, `"1.0.0"`, "null", 1)
			case "pin-drift":
				pack = strings.Replace(pack, `"rev":"d"`, `"rev":"e"`, 1)
			}
			sibling := strings.NewReplacer("actions/42", "actions/43", "notes/audit", "notes/read").Replace(operation)
			if isolated {
				sibling = strings.NewReplacer("actions/42", "actions/43", "notes/audit", "notes/read").Replace(op)
			}
			if mode == "mixed" || isolated {
				sibling = strings.Replace(sibling, `"type":`, `"metadata":{"bdp.cli.paths":[{"words":["read"],"outside":false}]},"type":`, 1)
			} else if mode == "two" {
				pack = strings.Replace(pack, `"members":{`, `"members":{"notes/read":{"id":"actions/43"},`, 1)
			}
			other := strings.NewReplacer(`"pkg"`, `"pkg2"`, "archive", "alternative").Replace(pack)
			extra := func(n string) string {
				return strings.NewReplacer("pkg2", "pkg"+n, "alternative", "alternate"+n, "actions/42", "other"+n).Replace(other)
			}
			var paths []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.RequestURI)
				if r.Method != "GET" {
					t.Errorf("unexpected method %s", r.Method)
				}
				w.Header().Set("BDP-Version", "0.2.3-rc.8.1.3")
				w.Header().Set("Content-Type", "application/json")
				data := operation
				switch r.RequestURI {
				case "/m/":
					data = `{"version":"0.2.3-rc.8.1.3","revision":"db8d9f78f0b7dd55ae11afba614b3c210d430424"}`
				case "/m/-/capabilities":
					data = `{"scope":{"revisionModel":"unversioned"},"intrinsics":{"list":{},"show":{},"operations":{},"types":{}}}`
					if mode == "whole-limit" || mode == "paged-limit" {
						data = strings.Replace(data, `"list":{}`, `"list":{"maxResultSize":1}`, 1)
					}
					if mode == "exact" || mode == "cumulative" {
						limit := 3
						if mode == "exact" {
							limit = 4
						}
						data = strings.Replace(data, `"list":{}`, fmt.Sprintf(`"list":{"maxResultSize":%d}`, limit), 1)
					}
					if mode == "bad-limit" {
						data = strings.Replace(data, `"list":{}`, `"list":{"maxResultSize":0}`, 1)
					}
					if versioned {
						data = strings.Replace(data, "unversioned", "versioned", 1)
					}
				case "/m/-/operations", "/m/-/types":
					w.Header().Set("Content-Type", "application/json;bdp=page")
					if r.URL.Path == "/m/-/operations" {
						items := operation
						if mode == "mixed" || mode == "two" || isolated {
							items += "," + sibling
						}
						data = `{"items":[` + items + `]}`
					} else {
						data = `{"items":[]}`
					}
				case "/m/actions/43":
					data = sibling
				case "/m/actions/42":
				case "/m/-/list?includeSystem=true&type=Package":
					data = "[" + pack + "]"
					switch mode {
					case "whole-limit":
						data = "[" + pack + "," + strings.Replace(other, "actions/42", "other", 1) + "]"
					case "mixed", "empty":
						data = "[]"
					case "exact", "cumulative", "paged", "paged-limit", "duplicate", "reverse", "second-failure":
						w.Header().Set("Content-Type", "application/json;bdp=page")
						first := pack
						if mode == "exact" || mode == "cumulative" {
							first = extra("2") + "," + extra("3")
						}
						if mode == "reverse" {
							first = other
						}
						if mode == "paged-limit" || mode == "paged" {
							first = strings.Replace(other, "actions/42", "other", 1)
						}
						data = fmt.Sprintf(`{"items":[%s],"next":"http://%s/m/-/pages/t?q=+%%25"}`, first, r.Host)
					}
				case "/m/-/pages/t?q=+%25":
					w.Header().Set("Content-Type", "application/json;bdp=page")
					if mode == "second-failure" {
						w.WriteHeader(410)
						return
					}
					if mode == "duplicate" {
						pack = other
					}
					data = `{"items":[` + pack + `]}`
					if mode == "exact" || mode == "cumulative" {
						data = `{"items":[` + pack + "," + extra("4") + `]}`
					}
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
			got, err := ReadBindings(t.Context(), c)
			tree := NewCommandTree(got)
			if mode == "whole" || mode == "versioned" {
				cmd, found := tree.Lookup("archive", "notes", "audit")
				if !found {
					t.Fatalf("missing mounted command: %v", err)
				}
				explicit := fmt.Sprintf(`{"id":"notes/42","scope":%q}`, base.String())
				if _, e := cmd.DecodeArgv([]string{"--source", explicit}); e != nil {
					t.Fatal(e)
				}
				for _, token := range []string{"notes/42@r@1", `{"id":"notes/42","rev":"r@1"}`} {
					args, e := cmd.DecodeArgv([]string{"--source", token})
					if !versioned {
						if e == nil || args != nil {
							t.Fatal("accepted pin on unversioned mount")
						}
						continue
					}
					ref, _ := args["source"].(map[string]any)
					if e != nil || ref["id"] != "notes/42" || ref["rev"] != "r@1" {
						t.Fatalf("reference %v %v", args, e)
					}
				}
			}
			if mode == "two" {
				entries := tree.Listings("archive", "notes")
				cmd, ok := tree.Lookup("archive", "notes", "audit")
				h := cmd.Help()
				typed, decodeErr := cmd.DecodeArgv([]string{"--title=0"}, "--scope")
				if decodeErr != nil || len(typed) != 1 || typed["noteTitle"] != "0" {
					t.Errorf("mounted conversion: %v %v", typed, decodeErr)
				}
				plan, planErr := cmd.Parameters("--scope")
				args, bindErr := cmd.BindArgv([]string{"-T", "a,b"}, "--scope")
				if bindErr != nil || len(args) != 1 || len(args["noteTitle"]) != 1 || args["noteTitle"][0] != "a,b" {
					t.Errorf("mounted binding: %v %v", args, bindErr)
				}
				if planErr != nil || len(plan) != 1 || plan[0].Name != "noteTitle" || !plan[0].Required || plan[0].Short != "T" || fmt.Sprint(plan[0].Flags) != "[note-title title]" {
					t.Errorf("mounted parameter plan: %+v %v", plan, planErr)
				}
				if !ok || len(entries) != 2 || entries[0] != (Listing{"audit", "Inspect notes."}) || h.LongHelp != "Use the current archive." || len(h.Parameters) != 1 || h.Parameters[0].About != "Note title." {
					t.Errorf("mounted help: %+v %+v %v", entries, h, err)
				}
			}
			srv.Close()
			count := 6
			switch mode {
			case "explicit", "malformed-paths", "bad-limit":
				count = 5
			case "exact", "cumulative", "paged", "two", "mixed", "duplicate", "reverse", "second-failure":
				count = 7
			}
			if len(paths) != count {
				t.Fatalf("requests %v error %v", paths, err)
			}
			switch mode {
			case "explicit":
				if err != nil || len(got) != 1 || got[0].Err != nil || got[0].Package != nil {
					t.Fatalf("explicit: %v %v", got, err)
				}
			case "mixed", "conflict", "reversed", "no-authority":
				if err != nil || len(got) != 2 || got[0].Err == nil || got[1].Err != nil || got[1].Package != nil {
					t.Fatalf("mixed: %+v %v", got, err)
				}
				if cmd, ok := tree.Lookup("read"); !ok || cmd.Target != "actions/43" || fmt.Sprint(tree.Children()) != "[read]" {
					t.Fatalf("lost explicit sibling: %v", tree.Children())
				}
			case "two":
				if err != nil || len(got) != 2 || got[0].Err != nil || got[1].Err != nil || string(got[1].Package) != pack {
					t.Fatalf("two: %+v %v", got, err)
				}
				if words := tree.Children("archive", "notes"); fmt.Sprint(words) != "[audit read]" {
					t.Fatalf("unexpected mounted children: %v", words)
				}
			case "exact", "whole", "paged", "versioned":
				if err != nil || len(got) != 1 || got[0].Err != nil || string(got[0].Package) != pack || string(got[0].Operation) != operation {
					t.Fatalf("join: %v %v", got, err)
				}
			default:
				if err != nil || len(got) != 1 || got[0].Err == nil || got[0].Package != nil {
					t.Fatalf("accepted %s", mode)
				}
			}
		})
	}
}

func TestPrepare(t *testing.T) {
	const op = `{"id":{"id":"actions/42"},"type":"Operation","body":{"definition":{"id":"def"},"memberName":"audit","packageAuthority":"urn:example:notes","signature":{"parameters":[{"name":"body","type":{"kind":"scalar","of":"string"},"metadata":{"extern.cli":{"source":{"file":"body-file"}}}}]}}}`
	const pkg = `{"id":{"id":"pkg"},"type":"Package","body":{"definition":{"id":"def"},"packageAuthority":"urn:example:notes","name":"archive","version":"1.0.0","imports":{},"members":{"audit":{"id":"actions/42"}}}}`
	for _, mode := range []string{"stable", "scope", "signature", "move", "replace", "lost", "collision", "native", "missing", "unknown", "initial", "unplaced", "late-unplaced", "hint", "marked-hint", "service-default", "absent", "null", "extra", "lost-call", "new-call", "metadata-drift", "bad-metadata"} {
		t.Run(mode, func(t *testing.T) {
			rounds, requests, reads := 0, 0, 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.Method != "GET" {
					t.Errorf("unexpected %s", r.Method)
				}
				w.Header().Set("BDP-Version", "0.2.3-rc.8.1.3")
				w.Header().Set("Content-Type", "application/json")
				operation, pack := op, pkg
				switch mode {
				case "hint", "marked-hint", "service-default":
					operation = strings.Replace(operation, `"signature":`, `"safe":true,"signature":`, 1)
					if mode == "service-default" {
						operation = strings.Replace(operation, `"metadata":`, `"default":"x","metadata":`, 1)
					} else {
						operation = strings.Replace(operation, `"source":`, `"default":"x","source":`, 1)
						if mode == "marked-hint" {
							operation = strings.Replace(operation, `"extern.cli":`, `"sensitive":true,"extern.cli":`, 1)
						}
					}
				}
				if rounds == 2 {
					switch mode {
					case "scope":
						operation = strings.Replace(op, `"id":"actions/42"`, `"scope":null,"id":"actions/42"`, 1)
					case "signature":
						operation = strings.Replace(op, "body-file", "other-file", 1)
					case "move":
						pack = strings.Replace(pkg, "archive", "moved", 1)
					case "replace":
						pack = strings.Replace(pkg, `"pkg"`, `"pkg2"`, 1)
					}
				}
				sibling := strings.NewReplacer("actions/42", "actions/43", `"type":"Operation"`, `"metadata":{"extern.cli":{"hidden":true},"bdp.cli.paths":[{"words":["archive","audit"],"outside":false}]},"type":"Operation"`).Replace(op)
				unplaced := mode == "unplaced" || mode == "late-unplaced" && rounds == 2
				if unplaced {
					sibling = strings.NewReplacer("actions/42", "actions/43", "audit", "unbound").Replace(op)
				}
				data := operation
				switch r.RequestURI {
				case "/m/":
					rounds++
					data = `{"version":"0.2.3-rc.8.1.3","revision":"db8d9f78f0b7dd55ae11afba614b3c210d430424"}`
				case "/m/-/capabilities":
					data = `{"scope":{"revisionModel":"unversioned"},"intrinsics":{"list":{},"show":{},"operations":{},"types":{}}}`
					if mode == "bad-metadata" || mode == "metadata-drift" && rounds == 2 {
						decl := `{"name":"extra","type":{"kind":"scalar","of":"string"}}`
						if mode == "bad-metadata" {
							decl = "null"
						}
						data = strings.Replace(data, `"scope":`, `"replyMetadata":[`+decl+`],"scope":`, 1)
					}
					if mode != "absent" && !(mode == "lost-call" && rounds == 2) && !(mode == "new-call" && rounds == 1) {
						offer := "{}"
						if mode == "null" {
							offer = "null"
						}
						if mode == "extra" {
							offer = `{"enabled":true}`
						}
						data = strings.Replace(data, `"list":`, `"call":`+offer+`,"list":`, 1)
					}
				case "/m/-/operations", "/m/-/types":
					w.Header().Set("Content-Type", "application/json;bdp=page")
					items := ""
					if r.URL.Path == "/m/-/operations" {
						items = operation
						if unplaced || mode == "initial" || mode == "collision" && rounds == 2 {
							items += "," + sibling
						}
					}
					data = `{"items":[` + items + `]}`
				case "/m/actions/42":
					if rounds == 2 && mode == "lost" {
						w.WriteHeader(404)
						return
					}
				case "/m/actions/43":
					data = sibling
				case "/m/-/list?includeSystem=true&type=Package":
					data = "[" + pack + "]"
				default:
					t.Errorf("unexpected %s", r.RequestURI)
				}
				_, _ = io.WriteString(w, data)
			}))
			defer srv.Close()
			base, _ := url.Parse(srv.URL + "/m/")
			c, err := wire.New(base, nil, wire.Options{Protocol: wire.ProtocolBDP, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			in := Invocation{Words: []string{"archive", "audit"}, Args: []string{"--body-file=a"}, ReadFile: func(path string) (string, error) {
				if requests != 6 {
					t.Errorf("source read after %d requests", requests)
				}
				reads++
				return path, nil
			}}
			wantReads, wantRequests := 1, 12
			switch mode {
			case "hint", "marked-hint", "service-default":
				in.Args = nil
				wantReads = 0
			case "bad-metadata":
				wantReads, wantRequests = 0, 2
			case "absent", "null", "extra", "new-call":
				wantReads, wantRequests = 0, 6
			case "native":
				in.NativeRoots = []string{"archive"}
				wantReads, wantRequests = 0, 0
			case "missing":
				in.Args = nil
				wantReads, wantRequests = 0, 6
			case "unknown":
				in.Words[1] = "other"
				wantReads, wantRequests = 0, 6
			case "initial", "unplaced":
				wantReads, wantRequests = 0, 7
			case "lost":
				wantRequests = 11
			case "collision", "late-unplaced":
				wantRequests = 13
			}
			got, err := Prepare(t.Context(), c, in)
			if mode == "hint" || mode == "marked-hint" || mode == "service-default" {
				if err != nil || reads != 0 || requests != 12 {
					t.Fatal(err, reads, requests)
				}
				req, err := got.jsonRequest(t.Context(), CallPolicy{AllowQuery: true, QueryBudget: 256})
				if err != nil || req.URL.EscapedPath() != "/m/actions/42/-/call" || req.URL.Host != base.Host || req.Header.Get("Accept") != "application/json" || req.Header.Get("BDP-Version") != "0.2.3-rc.8.1.3" {
					t.Fatal(req, err)
				}
				if mode == "marked-hint" {
					if req.Method != "POST" || req.URL.RawQuery != "" || req.Header.Get("Content-Type") != "application/json" || req.Body == nil {
						t.Fatal(req)
					}
					data, e := io.ReadAll(req.Body)
					_ = req.Body.Close()
					if e != nil || string(data) != `{"arguments":{"body":"x"},"outputFormat":"json"}` {
						t.Fatal(string(data), e)
					}
				} else if req.Method != "GET" || req.Body != nil || req.Header.Get("Content-Type") != "" {
					t.Fatal(req)
				}
				plan, e := got.PlanCall(CallPolicy{AllowQuery: true, QueryBudget: 256})
				if e == nil && req.URL.RawQuery != plan.Query {
					t.Fatal(req.URL.RawQuery)
				}
				if mode == "service-default" {
					if e != nil || plan.Query != "bdp-args=%7B%7D" {
						t.Fatal(plan, e)
					}
				} else if mode == "marked-hint" {
					if e != nil || plan.Method != "POST" || plan.Query != "" || string(plan.Arguments) != `{"body":"x"}` {
						t.Fatal(plan, e)
					}
				} else if e != nil || plan.Method != "GET" || plan.Query != "bdp-args=%7B%22body%22%3A%22x%22%7D" {
					t.Fatal(plan, e)
				}
				return
			}
			valid := mode == "stable" || mode == "scope"
			if (err == nil) != valid || (got != nil) != valid || reads != wantReads || requests != wantRequests {
				t.Fatalf("got %v err %v reads %d requests %d", got, err, reads, requests)
			}
			if valid {
				plan, e := got.PlanCall(CallPolicy{AllowQuery: true, QueryBudget: 256})
				if e != nil || plan.Method != "POST" || string(plan.Arguments) != `{"body":"a"}` || plan.Query != "" {
					t.Fatal(plan, e)
				}
			}
			if valid && (got.Command.Target != "actions/42" || got.Arguments["body"] != "a") {
				t.Fatal(got)
			}
		})
	}
}

func TestDiscoveryReplyFields(t *testing.T) {
	const op = `{"id":{"id":"actions/42"},"type":"Operation","body":{"definition":{"id":"def"},"memberName":"audit","packageAuthority":"urn:example:notes","signature":{}}}`
	const pkg = `{"id":{"id":"pkg"},"type":"Package","body":{"definition":{"id":"def"},"packageAuthority":"urn:example:notes","name":"archive","version":"1.0.0","imports":{},"members":{"audit":{"id":"actions/42"}}}}`
	for _, bad := range []int{-1, 0, 1, 2, 3, 4, 5, 6, 7, 8} {
		t.Run(fmt.Sprint(bad), func(t *testing.T) {
			count := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				count++
				if r.Header.Get("BDP-Meta-Trace") != "" {
					t.Error("forwarded reply header")
				}
				w.Header().Set("BDP-Version", "0.2.3-rc.8.1.3")
				w.Header().Set("Content-Type", "application/json;bdp=page")
				if count != bad {
					w.Header().Set("BDP-Meta-TrAcE", `"ok"`)
				} else if bad == 1 {
					w.Header().Set("BDP-Meta-Trace", "1")
				} else if bad == 2 {
					w.Header().Add("BDP-Meta-Trace", `"a"`)
					w.Header().Add("BDP-Meta-Trace", `"b"`)
				}
				var data string
				switch r.RequestURI {
				case "/m/":
					w.Header().Set("Content-Type", "application/json")
					data = `{"version":"0.2.3-rc.8.1.3","revision":"db8d9f78f0b7dd55ae11afba614b3c210d430424"}`
				case "/m/-/capabilities":
					w.Header().Set("Content-Type", "application/json")
					data = `{"scope":{"revisionModel":"unversioned"},"intrinsics":{"show":{},"list":{},"operations":{},"types":{}},"replyMetadata":[{"name":"trace","type":{"kind":"scalar","of":"string"},"required":true}]}`
					if bad == -1 {
						data = strings.Replace(data, `"kind":"scalar","of":"string"`, `"kind":"union","options":[{"kind":"literal","value":"ok"},{"kind":"literal","value":"\ud800"}]`, 1)
					}
				case "/m/-/operations":
					data = `{"items":[],"next":"http://` + r.Host + `/m/-/pages/ops"}`
				case "/m/-/pages/ops":
					data = `{"items":[` + op + `]}`
				case "/m/-/types":
					data = `{"items":[]}`
				case "/m/actions/42":
					w.Header().Set("Content-Type", "application/json")
					data = op
				case "/m/-/list?includeSystem=true&type=Package":
					data = `{"items":[` + pkg + `],"next":"http://` + r.Host + `/m/-/pages/pkgs"}`
				case "/m/-/pages/pkgs":
					data = `{"items":[]}`
				default:
					t.Error(r.RequestURI)
				}
				_, _ = io.WriteString(w, data)
			}))
			defer srv.Close()
			base, _ := url.Parse(srv.URL + "/m/")
			c, err := wire.New(base, nil, wire.Options{Protocol: wire.ProtocolBDP, HTTPClient: srv.Client()})
			if err != nil {
				t.Fatal(err)
			}
			got, err := ReadBindings(t.Context(), c)
			if bad == 0 {
				if err != nil || len(got) != 1 || got[0].Err != nil || count != 8 {
					t.Fatalf("%v %v %d", got, err, count)
				}
			} else if err == nil || got != nil || count != max(2, bad) {
				t.Fatalf("count %d err %v", count, err)
			}
		})
	}
}
