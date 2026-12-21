//go:build cgo

package bdpbead

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/embeddeddolt"
	"github.com/steveyegge/beads/internal/types"
)

// Mimic a backend silently changing text. The adapter must detect this
// inside the same transaction, even when the SQL write itself succeeded.
type lossyTx struct{ storage.Transaction }

func (tx lossyTx) UpdateIssue(ctx context.Context, id string, patch map[string]any, actor string) error {
	patch["description"] = "truncated"
	return tx.Transaction.UpdateIssue(ctx, id, patch, actor)
}

func TestEmbeddedGenericMemory(t *testing.T) {
	ctx := t.Context()
	store, err := embeddeddolt.Open(ctx, filepath.Join(t.TempDir(), ".beads"), "bd", "main")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(store.SetConfig(ctx, "issue_prefix", "bd"))
	effective, err := store.GetCustomTypes(ctx)
	check(err)
	register := func(tx storage.Transaction) error { return RegisterFresh(ctx, tx, effective) }
	check(store.RunInTransaction(ctx, "reserve marker", register))
	if store.RunInTransaction(ctx, "duplicate marker", register) == nil {
		t.Fatal("reclaimed custom type")
	}

	r := registry(t)
	b := Bead{"policy/build", memory, object(t, `{"heading":"Plan","text":"old","status":"ratified"}`), object(t, `{"public":true}`)}
	check(store.RunInTransaction(ctx, "create", func(tx storage.Transaction) error {
		if err := tx.CreateIssue(ctx, &types.Issue{ID: "bd-abc", Title: "Native", Status: types.StatusOpen, IssueType: types.TypeTask, Priority: 2}, "test"); err != nil {
			return err
		}
		return r.Create(ctx, tx, "bd-def", "test", b)
	}))
	check(store.RunInTransaction(ctx, "read projections", func(tx storage.Transaction) error {
		got, err := r.Read(ctx, tx, "policy/build")
		if err != nil {
			return err
		}
		if !equal(got, b) {
			t.Fatal("public name mismatch")
		}
		if _, err := r.Read(ctx, tx, "bd-def"); err == nil {
			t.Fatal("native ID leaked")
		}
		rows, err := tx.SearchIssues(ctx, "", types.IssueFilter{})
		if err != nil {
			return err
		}
		var matches int
		for _, row := range rows {
			ok, err := r.Match(row, card, nil)
			if err != nil {
				return err
			}
			if ok {
				matches++
			}
		}
		t.Logf("unfiltered native rows=%d, Card matches=%d", len(rows), matches)
		if matches != 1 {
			t.Errorf("expected one declared Card")
		}
		ids, err := tx.SearchIssueIDs(ctx, "", types.IssueFilter{ExcludeTypes: []types.IssueType{Marker}})
		if err != nil {
			return err
		}
		if len(ids) != 1 || ids[0] != "bd-abc" {
			t.Errorf("Issue projection returned %v", ids)
		}
		return nil
	}))
	rev, err := store.GetCurrentCommit(ctx)
	check(err)
	update := func(guard TypeRef, body, md Object) error {
		return store.RunInTransaction(ctx, "update", func(tx storage.Transaction) error { return r.Update(ctx, tx, b.ID, "test", guard, body, md) })
	}
	if update(TypeRef{memory.Authority, "review"}, Object{}, nil) == nil {
		t.Fatal("prefix guard accepted")
	}
	check(update(card, b.Body, nil))
	head, err := store.GetCurrentCommit(ctx)
	check(err)
	if head != rev {
		t.Fatal("unexpected revision")
	}
	err = store.RunInTransaction(ctx, "lossy write", func(tx storage.Transaction) error {
		return r.Update(ctx, lossyTx{tx}, b.ID, "test", card, object(t, `{"text":"complete"}`), nil)
	})
	if err == nil || !strings.Contains(err.Error(), "lossy storage projection") {
		t.Fatalf("expected refused lossy projection, got %v", err)
	}
	head, err = store.GetCurrentCommit(ctx)
	check(err)
	if head != rev {
		t.Fatal("lossy projection committed")
	}
	before := b
	for _, name := range []string{"policy/build", "bd-abc"} {
		dup := b
		dup.ID = name
		if err := store.RunInTransaction(ctx, "duplicate", func(tx storage.Transaction) error { return r.Create(ctx, tx, "bd-ghi", "test", dup) }); err == nil || !strings.Contains(err.Error(), "public ID already") {
			t.Fatalf("collision on %s: %v", name, err)
		}
	}
	b.Body = object(t, `{"heading":"","text":"new","status":"ratified"}`)
	check(update(card, b.Body, nil))
	verify := func(want Bead) {
		row, err := store.GetIssue(ctx, "bd-def")
		check(err)
		// Verify the physical contract independently of the adapter decoder.
		var md struct {
			Private struct{ ID, Authority, Type string } `json:"$bdp"`
		}
		if err := json.Unmarshal(row.Metadata, &md); err != nil || row.ID != "bd-def" || row.IssueType != "bdp" || md.Private.ID != "policy/build" || md.Private.Authority != want.Authority || md.Private.Type != want.Type {
			t.Fatalf("wrong stored identity: %s (%v)", row.Metadata, err)
		}
		got, err := r.Decode(row)
		check(err)
		if !equal(got, want) || row.Status != types.StatusOpen {
			t.Fatalf("wrong stored body %s", row.Metadata)
		}
	}
	verify(b)
	row, err := store.GetIssue(ctx, "bd-def")
	check(err)
	matches, err := r.Match(row, card, func(v Bead) bool {
		return string(v.Body["status"]) == `"ratified"` && string(v.Body["heading"]) == `""`
	})
	check(err)
	if !matches {
		t.Fatal("filter used native title or status")
	}
	b.Metadata = object(t, `{"public":false}`)
	check(update(memory, nil, b.Metadata))
	verify(b)
	old, err := store.AsOf(ctx, "bd-def", rev)
	check(err)
	historic, err := r.Decode(old)
	if len(old.Metadata) == 0 {
		if err == nil {
			t.Fatal("reconstructed history without private metadata")
		}
		t.Log("native historical read lacks metadata, generic pinned read unavailable")
	} else if err != nil || !equal(historic, before) {
		t.Fatal("historical body changed")
	}
	native, err := store.GetIssue(ctx, "bd-abc")
	check(err)
	if _, err := r.Decode(native); err == nil {
		t.Fatal("native issue decoded")
	}
	large := object(t, `{"n":9007199254740993}`)
	check(update(card, large, nil))
	b.Body = large
	verify(b)
	for _, raw := range []string{`{}`, `{"text":null,"heading":null}`, `{"text":"","heading":""}`, `{"heading":"` + strings.Repeat("é", 251) + `","text":"# Hello"}`} {
		b.Body = object(t, raw)
		check(update(card, b.Body, nil))
		verify(b)
	}
}

func TestEmbeddedWorkspace(t *testing.T) {
	ctx := t.Context()
	db, err := embeddeddolt.Open(ctx, filepath.Join(t.TempDir(), ".beads"), "bd", "main")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SetConfig(ctx, "issue_prefix", "bd"); err != nil {
		t.Fatal(err)
	}
	r := registry(t)
	if _, err := Open(ctx, db, r, false); err == nil {
		t.Fatal("adopted unconfigured store")
	}
	if _, err := Open(ctx, db, r, true); err != nil {
		t.Fatal(err)
	}
	w, err := Open(ctx, db, r, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, db, r, true); err == nil {
		t.Fatal("reprovisioned marker")
	}
	if _, err := OpenPinned(ctx, db, r, false, "another-manifest"); err == nil {
		t.Fatal("changed package pin accepted")
	}
	race := func(want error, fn func(int) error) int {
		t.Helper()
		type result struct {
			i   int
			err error
		}
		start := make(chan struct{})
		results := make(chan result, 2)
		for i := range 2 {
			go func() { <-start; results <- result{i, fn(i)} }()
		}
		close(start)
		a, b := <-results, <-results
		if a.err != nil {
			a, b = b, a
		}
		if a.err != nil || !errors.Is(b.err, want) {
			t.Fatalf("expected one success and %v, got %v and %v", want, a.err, b.err)
		}
		return a.i
	}
	b := Bead{"policy/build", memory, object(t, `{"heading":"initial","n":9007199254740993}`), Object{}}
	keys := []string{"bd-one", "bd-two"}
	createdIndex := race(ErrNameTaken, func(i int) error { return w.Create(ctx, keys[i], "tester", b) })
	// The adapter owns the entire store, including searches by explicit type.
	marker := "bdp"
	if rows, err := db.SearchIssues(ctx, "", types.IssueFilter{}); err != nil || len(rows) != 0 {
		t.Fatal("native list exposed private rows", rows, err)
	}
	if rows, err := db.SearchIssuesWithCounts(ctx, "", types.IssueFilter{Limit: 1}); err != nil || len(rows) != 0 {
		t.Fatal("native page exposed private rows", rows, err)
	}
	if total, err := db.CountReadyWork(ctx, types.WorkFilter{}); err != nil || total != 0 {
		t.Fatal("native ready count", total, err)
	}
	if n, err := db.CountIssues(ctx, "", types.IssueFilter{}); err != nil || n != 0 {
		t.Fatal("native count", n, err)
	}
	if groups, err := db.CountIssuesByGroup(ctx, types.IssueFilter{}, "status"); err != nil || len(groups) != 0 {
		t.Fatal("grouped counts", groups, err)
	}
	if ready, err := db.GetReadyWork(ctx, types.WorkFilter{Type: marker}); err != nil || len(ready) != 0 {
		t.Fatal("native queue", ready, err)
	}
	if ready, total, err := db.GetReadyWorkWithCountsAndTotal(ctx, types.WorkFilter{}); err != nil || len(ready) != 0 || total != 0 {
		t.Fatal("native queue count", ready, total, err)
	}
	if all, err := w.Snapshot(ctx); err != nil || len(all) != 1 || all[0].ID != b.ID {
		t.Fatal("adapter visibility", all, err)
	}
	physical := keys[createdIndex]
	for _, patch := range []map[string]any{{"title": "corrupted"}, {"issue_type": "task"}, {"metadata": json.RawMessage(`{}`)}} {
		if err := db.RunInTransaction(ctx, "native edit", func(tx storage.Transaction) error { return tx.UpdateIssue(ctx, physical, patch, "native") }); err == nil || !strings.Contains(err.Error(), "requires adapter writes") {
			t.Fatalf("native edit guard: %v", err)
		}
	}
	if err := db.RunInTransaction(ctx, "native delete", func(tx storage.Transaction) error { return tx.DeleteIssue(ctx, physical) }); err == nil || !strings.Contains(err.Error(), "requires adapter writes") {
		t.Fatalf("native delete guard: %v", err)
	}
	if _, err := db.DeleteIssues(ctx, []string{physical}, true, true, false); err == nil || !strings.Contains(err.Error(), "requires adapter writes") {
		t.Fatalf("bulk delete guard: %v", err)
	}
	if err := db.RunInTransaction(ctx, "native import", func(tx storage.Transaction) error {
		return tx.CreateIssues(ctx, []*types.Issue{{ID: physical, Title: "corrupted", Status: types.StatusOpen, IssueType: types.TypeTask, Priority: 2}}, "native")
	}); err == nil || !strings.Contains(err.Error(), "requires adapter writes") {
		t.Fatalf("bulk guard: %v", err)
	}
	before, err := w.Read(ctx, b.ID, "")
	if err != nil || !equal(before, b) {
		t.Fatal(before, err)
	}
	for _, key := range keys {
		if _, err := w.Read(ctx, key, ""); err == nil {
			t.Fatal("physical ID exposed")
		}
	}
	if _, err := w.Read(ctx, b.ID, "pin"); !errors.Is(err, ErrHistoryUnavailable) {
		t.Fatal("incomplete historical projection", err)
	}
	edits := []Object{object(t, `{"text":"left"}`), object(t, `{"text":"right"}`)}
	winner := race(ErrPrecondition, func(i int) error { return w.Replace(ctx, "tester", before, card, edits[i], nil) })
	after, err := w.Read(ctx, b.ID, "")
	b.Body = edits[winner]
	if err != nil || !equal(after, b) {
		t.Fatal("wrong winner", after, err)
	}
	rev, err := db.GetCurrentCommit(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Replace(ctx, "tester", before, card, Object{}, nil); !errors.Is(err, ErrPrecondition) {
		t.Fatal("accepted stale edit", err)
	}
	if err := w.Delete(ctx, before, false); !errors.Is(err, ErrPrecondition) {
		t.Fatal("accepted stale delete", err)
	}
	if err := w.Delete(ctx, after, true); err != nil {
		t.Fatal(err)
	}
	head, err := db.GetCurrentCommit(ctx)
	if err != nil || head != rev {
		t.Fatal("stale edit changed revision", head, rev, err)
	}
	race(ErrMissing, func(int) error { return w.Delete(ctx, after, false) })
	// Simulate a legacy writer that erased the private envelope. Reopening
	// must identify the damaged physical row and must not recreate its ID.
	if err := w.Create(ctx, "bd-broken", "tester", b); err != nil {
		t.Fatal(err)
	}
	if err := db.RunInTransaction(ctx, "simulate damaged metadata", func(tx storage.Transaction) error {
		return tx.UpdateIssue(storage.WithGenericWrite(ctx, "bd-broken"), "bd-broken", map[string]any{"metadata": json.RawMessage(`{"public":true}`)}, "legacy")
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, db, r, false); err == nil || !strings.Contains(err.Error(), "bd-broken") {
		t.Fatalf("opened damaged workspace: %v", err)
	}
	if _, err := w.Read(ctx, b.ID, ""); err == nil || !strings.Contains(err.Error(), "bd-broken") {
		t.Fatalf("read damaged row: %v", err)
	}
	if err := w.Create(ctx, "bd-another", "tester", b); err == nil {
		t.Fatal("reallocated a name from a damaged workspace")
	}
	if err := db.SetConfig(ctx, OwnerKey, "foreign"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, db, r, false); err == nil {
		t.Fatal("adopted foreign marker")
	}
	if err := w.Replace(ctx, "tester", after, card, Object{}, nil); err == nil {
		t.Fatal("write after ownership loss")
	}
}

type inventoryRows struct {
	Tx
	rows []*types.Issue
}

func (f inventoryRows) SearchIssues(_ context.Context, _ string, filter types.IssueFilter) ([]*types.Issue, error) {
	if !filter.Lite {
		panic("expected one Lite scan")
	}
	return f.rows, nil
}

func TestGenericIndexDeclaredOnly(t *testing.T) {
	defs := definitions()
	defs[1].Fields = append(defs[1].Fields, Field{Name: "supersededBy", Stored: true, Declaration: "ref<Memory>"}, Field{Name: "links", Stored: true, Declaration: "set<ResourceRef>"})
	r, err := Compile(defs)
	if err != nil {
		t.Fatal(err)
	}
	a, err := r.Encode("bd-a", Bead{"memo/old", memory, object(t, `{"heading":"A","text":"a","supersededBy":{"id":"memo/new"},"links":[{"scope":"elsewhere","id":"memo/new"},{"id":"memo/new","rev":"r"}],"decoy":{"id":"ignored"}}`), nil})
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.Encode("bd-b", Bead{"memo/new", memory, object(t, `{"heading":"B","text":"b"}`), nil})
	if err != nil {
		t.Fatal(err)
	}
	rows := inventoryRows{rows: []*types.Issue{a, b}}
	v, err := r.inventory(t.Context(), rows)
	if err != nil || len(v.ids) != 2 || len(v.edges) != 3 || v.ids["memo/new"] != "bd-b" {
		t.Fatalf("%+v %v", v, err)
	}
	for _, edge := range v.edges {
		if edge.owner != "bd-a" || edge.target != "memo/new" || (edge.path == "/supersededBy") != (edge.scope == "" && edge.rev == "") {
			t.Fatal(edge)
		}
	}
	rows.rows = append(rows.rows, a)
	if _, err = r.inventory(t.Context(), rows); err == nil {
		t.Fatal("accepted duplicate")
	}
}

func TestEmbeddedGenericSuccession(t *testing.T) {
	ctx := t.Context()
	db, err := embeddeddolt.Open(ctx, filepath.Join(t.TempDir(), ".beads"), "bd", "main")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.SetConfig(ctx, "issue_prefix", "bd"); err != nil {
		t.Fatal(err)
	}
	defs := definitions()
	defs[0].Fields = append(defs[0].Fields, Field{Name: "supersededBy", Stored: true, Declaration: "ref<Memory>"})
	r, err := Compile(defs)
	if err != nil {
		t.Fatal(err)
	}
	w, err := Open(ctx, db, r, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"aaa", "bbb", "ccc", "ddd", "eee", "fff", "ggg"} {
		body := object(t, `{"heading":"A","text":"body"}`)
		if key == "fff" {
			body["supersededBy"] = json.RawMessage(`{"id":"missing"}`)
		}
		if key == "ggg" {
			body["supersededBy"] = json.RawMessage(`{"id":"mem/ccc","scope":"foreign"}`)
		}
		if err = w.Create(ctx, "bd-"+key, "test", Bead{"mem/" + key, memory, body, nil}); err != nil {
			t.Fatal(err)
		}
	}
	link := func(a, b string, want error) {
		t.Helper()
		old, err := w.SupersedeMemory(ctx, memory, "tester", "mem/"+a, "mem/"+b, 10)
		if !errors.Is(err, want) || err == nil && old.ID != "mem/"+a {
			t.Fatalf("%s -> %s: %v, want %v", a, b, err, want)
		}
	}
	link("aaa", "bbb", nil)
	link("bbb", "ccc", nil)
	link("ddd", "ccc", nil)
	link("aaa", "bbb", ErrExistingSuccessor)
	link("aaa", "ddd", ErrExistingSuccessor)
	link("ccc", "aaa", ErrCycle)
	link("eee", "eee", ErrCycle)
	link("eee", "zzz", ErrEndpoint)
	ids, err := w.Current(ctx, memory, []string{"mem/aaa", "mem/eee", "mem/ccc"}, 2)
	if err != nil || strings.Join(ids, ",") != "mem/ccc,mem/eee,mem/ccc" {
		t.Fatal(ids, err)
	}
	for _, key := range []string{"mem/aaa", "mem/fff", "mem/ggg"} {
		if part, err := w.Current(ctx, memory, []string{"mem/eee", key}, 1); err == nil || part != nil {
			t.Fatal(key, part, err)
		}
	}
	chain, err := w.SuccessorChain(ctx, memory, "mem/aaa", 2)
	if err != nil || len(chain) != 2 || chain[0].ID != "mem/bbb" || chain[1].ID != "mem/ccc" {
		t.Fatal(chain, err)
	}
	inverse, err := w.Supersedes(ctx, memory, "mem/ccc")
	if err != nil || len(inverse) != 2 || inverse[0].ID != "mem/bbb" || inverse[1].ID != "mem/ddd" {
		t.Fatal(inverse, err)
	}
}

func TestDependencyClasses(t *testing.T) {
	r := Registry{issueBase: TypeRef{Authority: "urn:test:issue", Type: "Issue"}}
	keys := map[int64]string{}
	for tag, name := range dependencyNames {
		want := ""
		for _, word := range strings.Split(tag, "-") {
			want += strings.ToUpper(word[:1]) + word[1:]
		}
		links, err := nativeLinks([]*types.Dependency{{DependsOnID: "b", Type: types.DependencyType(tag)}})
		if err != nil || len(links) != 1 {
			t.Fatalf("%s: %v", tag, err)
		}
		d := links[0].Class
		ref := r.issueRelationship(d)
		key := graphTypeKey(ref)
		if name != want || ref.Type != want || ref.Authority != "urn:test:issue" || keys[key] != "" {
			t.Fatalf("bad binding %s %v %s", tag, ref, keys[key])
		}
		keys[key] = tag
		parent := TypeRef{"urn:test:issue", "Dependency"}
		if d.scheduling() {
			parent.Type = "SchedulingDependency"
		}
		if !ValidDependencyBinding(tag, name, parent, ref.Authority) || ValidDependencyBinding(tag, "Dependency", parent, ref.Authority) || ValidDependencyBinding(tag, name, parent, "urn:other") {
			t.Fatal(tag)
		}
		if d.scheduling() != (tag == "blocks" || tag == "conditional-blocks" || tag == "parent-child") {
			t.Fatal(tag)
		}
		raw, err := json.Marshal(Edge{IssueRef{"a"}, links[0]})
		if err != nil || string(raw) != `{"source":{"id":"a"},"dependency":{"kind":"`+tag+`","target":{"id":"b"}}}` {
			t.Fatalf("%s %v", raw, err)
		}
	}
	if len(keys) != 19 {
		t.Fatal(keys)
	}
	for _, tag := range []string{"", "Dependency", "SchedulingDependency", "other"} {
		if _, err := nativeLinks([]*types.Dependency{{DependsOnID: "b", Type: types.DependencyType(tag)}}); err == nil {
			t.Fatalf("accepted %q", tag)
		}
	}
	if _, err := nativeLinks([]*types.Dependency{{DependsOnID: "b", Type: "related"}, {DependsOnID: "b", Type: "blocks"}}); err == nil {
		t.Fatal("accepted ambiguous pair")
	}
}

func TestIssueWorkSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 19, 21, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, metadata string
		closed         int
		want           bool
	}{
		{"all incomplete", "", 1, true},
		{"all complete", "", 2, false},
		{"any incomplete", `{"gate":"any-children"}`, 0, true},
		{"any complete", `{"gate":"any-children"}`, 1, false},
		{"also blocks", `{"also_blocks":true}`, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := DependencyView{Issues: map[string]Bead{}, order: []string{"a", "b", "c", "d", "e", "f"}, links: map[string][]Link{}}
			for _, id := range g.order {
				g.Issues[id] = Bead{ID: id, Body: Object{"status": json.RawMessage(`"open"`)}}
			}
			for _, id := range []string{"c", "d"}[:tc.closed] {
				g.Issues[id].Body["closedAt"] = json.RawMessage(`"2026-12-19T20:00:00Z"`)
			}
			parent := func(id string) []Link { return []Link{{Target: IssueRef{id}, Class: dependency("parent-child")}} }
			g.links["c"], g.links["d"] = parent("b"), parent("b")
			g.links["e"] = parent("a")
			g.links["a"] = []Link{{Target: IssueRef{"b"}, Class: dependency("waits-for"), Metadata: json.RawMessage(tc.metadata)}}
			g.Issues["a"].Body["assignee"] = json.RawMessage(`"pat"`)
			g.Issues["b"].Body["deferUntil"] = json.RawMessage(`"2026-12-19T21:00:01Z"`)
			q, err := g.Work(now)
			if err != nil || (len(q.Direct) == 1) != tc.want || (len(q.Blocked) == 2) != tc.want {
				t.Fatalf("unexpected block state %v %v", q, err)
			}
			ids := func(q WorkQueue) string {
				var s string
				for _, b := range q.Ready {
					s += b.ID
				}
				return s
			}
			want := "aef"
			if tc.want {
				want = "f"
			}
			if ids(q) != want {
				t.Fatalf("ready %s, want %s", ids(q), want)
			}
			q, err = g.Work(now.Add(time.Second))
			if err != nil || !strings.Contains(ids(q), "b") {
				t.Fatalf("expired deferral: %v %v", q, err)
			}
			delete(g.Issues, "b")
			if _, err = g.Work(now); !errors.Is(err, ErrMissing) {
				t.Fatalf("missing hop: %v", err)
			}
		})
	}
}

func TestIssueNativeVocabulary(t *testing.T) {
	base := TypeRef{Authority: "urn:test:issue", Type: "Issue"}
	r := Registry{issueBase: base, types: map[TypeRef]compiled{}}
	for _, enum := range append(append([]types.IssueType{}, types.AllIssueTypes...), types.TypeEvent) {
		name := issueTypes[enum]
		if name == "" || strings.ToLower(name) != string(enum) {
			t.Fatal(enum, name)
		}
		ref := TypeRef{Authority: base.Authority, Type: name}
		r.types[ref] = compiled{ancestors: map[TypeRef]bool{base: true, ref: true}}
		got, err := r.nativeType(&types.Issue{IssueType: enum})
		if err != nil || got != ref {
			t.Fatal(enum, got, err)
		}
		back, err := r.issueEnum(ref)
		if err != nil || back != enum {
			t.Fatal(ref, back, err)
		}
	}
	for _, bad := range []TypeRef{base, {Authority: "urn:other", Type: "Task"}, {Authority: base.Authority, Type: "task"}, {Authority: base.Authority, Type: "Custom"}} {
		r.types[bad] = compiled{ancestors: map[TypeRef]bool{base: true}}
		if _, err := r.issueEnum(bad); err == nil {
			t.Fatal(bad)
		}
	}
	if _, err := r.nativeType(&types.Issue{IssueType: "custom"}); err == nil {
		t.Fatal("accepted unknown enum")
	}
}

func TestStoredIssueDecimal(t *testing.T) {
	value := func(s string) Bead { return Bead{Metadata: Object{"k": json.RawMessage(s)}} }
	for _, pair := range [][2]string{{"0", "0.0"}, {"100", "100.000"}, {`[{"n":1.5}]`, `[{"n":1.500}]`}} {
		a, b := value(pair[0]), value(pair[1])
		if !storedIssueEqual(a, b) || equal(a, b) {
			t.Fatal(pair)
		}
	}
	for _, pair := range [][2]string{{"10", "1.0"}, {"9007199254740992", "9007199254740993.0"}, {"1", "1.00000000000000001"}, {"1.0", `"1.0"`}, {"1e10", "1e1"}} {
		if storedIssueEqual(value(pair[0]), value(pair[1])) {
			t.Fatal(pair)
		}
	}
}

func TestGateDurationAndPresence(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"P1W": 168 * time.Hour, "PT0S": 0, "P1DT2H3M4.000000001S": 26*time.Hour + 3*time.Minute + 4*time.Second + 1,
		"PT9223372036.854775807S": 1<<63 - 1,
	} {
		if got, err := gateTimeout(raw); err != nil || got != want {
			t.Fatal(raw, got, err)
		}
	}
	for _, bad := range []string{"", "P", "PT", "P1DT", "PT1M2H", "P1M", "P1Y", "PT-1S", "PT1.0000000001S", "PT9223372036.854775808S", "P9999999999999999999999D"} {
		if _, err := gateTimeout(bad); err == nil {
			t.Fatal("accepted", bad)
		}
	}
	row := &types.Issue{IssueType: types.TypeGate, Timeout: 15 * time.Minute}
	for _, bad := range []string{`{"gateV1":{"title":"injected"}}`, `{"gateV1":{"timeout":"PT0S"}}`, `{"gateV1":{"waiters":["a"]}}`, `{"gateV1":{"awaitId":"b"}}`, `{"gateV1":{"sourceFormula":null}}`, `{"gateV1":{},"v":1}`} {
		if readGateExtension(row, Object{privateKey: json.RawMessage(bad)}, map[string]any{}) == nil {
			t.Fatal("accepted", bad)
		}
	}
}

func TestIssueTimeExtension(t *testing.T) {
	instant := time.Date(2099, 3, 4, 5, 6, 7, 123456789, time.UTC)
	md := Object{privateKey: json.RawMessage(`{"gateV1":{"timeout":"PT0S"}}`), "dueAt": json.RawMessage(`"public"`)}
	encoded, err := addIssueTimes(md, map[string]time.Time{"dueAt": instant})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(encoded)
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]any{"dueAt": instant.Truncate(time.Second)}
	if err := restoreIssueTimes(encoded, fields); err != nil || fields["dueAt"] != instant || string(encoded[privateKey]) != string(md[privateKey]) || string(encoded["dueAt"]) != `"public"` {
		t.Fatalf("private extension: %v %v %v", err, fields, encoded)
	}
	for _, field := range []map[string]any{{}, {"dueAt": instant.Add(time.Second).Truncate(time.Second)}} {
		var invalid Object
		if err := json.Unmarshal(raw, &invalid); err != nil {
			t.Fatal(err)
		}
		if restoreIssueTimes(invalid, field) == nil {
			t.Fatal("accepted stale timestamp")
		}
	}
	updates := map[string]any{}
	if err := workflowTime(&types.Issue{Metadata: raw}, updates, "dueAt", nil); err != nil {
		t.Fatal(err)
	}
	var cleared Object
	if json.Unmarshal(updates["metadata"].(json.RawMessage), &cleared) != nil || string(cleared[privateKey]) != string(md[privateKey]) || string(cleared["dueAt"]) != `"public"` {
		t.Fatal("clearing affected other metadata")
	}
}
