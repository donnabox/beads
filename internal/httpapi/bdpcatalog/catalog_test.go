package bdpcatalog

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"slices"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/steveyegge/beads/internal/httpapi/bdpcatalog/proposed"
)

// TestExperimentalCatalogMatchesPin: every vendored file is byte-identical to
// what scripts/bdp-asdesired-vendor.sh recorded in PIN, and nothing else is
// in the directory. A failure means the copy was edited by hand: rerun the
// script at the PIN's commit (or a later one) instead.
func TestExperimentalCatalogMatchesPin(t *testing.T) {
	checkCatalogPin(t, experimentalDir)
}

func TestProposedCatalogMatchesPin(t *testing.T) {
	if _, err := experimentalFiles.ReadFile("proposed/PIN"); err == nil {
		t.Fatal("production catalog embeds the archived fixture")
	}
	checkPinFiles(t, proposed.Files)
	previous := proposedFixture
	t.Cleanup(func() { proposedFixture = previous })
	RegisterProposedFixture(proposed.Files)
	t.Setenv("BD_EXPERIMENTAL_PROPOSED", "1")
	c, err := Runtime()
	if err != nil {
		t.Fatal(err)
	}
	if c.Pack != "proposed" || len(c.Ops()) != 90 || c.Commit != "334454a4fbece71f7b3c6ec14532acecd91de4b7" {
		t.Fatalf("unexpected proposed catalog %s %d %s", c.Pack, len(c.Ops()), c.Commit)
	}
	for _, op := range c.Ops() {
		if op.Revision != "a345fa869862692fd058191f1f64f73440783069ab739d0b13a506f9146ee40d" || op.Authority != "urn:beads:proposed:"+op.Package {
			t.Fatalf("wrong source for %s", op.Path)
		}
	}
	if c.Op("issue/createOne") != nil || c.Op("stdlib/list") == nil {
		t.Fatal("wrong operation inventory")
	}
}

func checkCatalogPin(t *testing.T, dir string) {
	t.Helper()
	sub, err := fs.Sub(experimentalFiles, dir)
	if err != nil {
		t.Fatal(err)
	}
	checkPinFiles(t, sub)
}

func TestProposedSwitchRetired(t *testing.T) {
	t.Setenv("BD_EXPERIMENTAL_PROPOSED", "1")
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "")
	if c, err := Runtime(); c != nil || err == nil || !strings.Contains(err.Error(), "retired") {
		t.Fatalf("retired switch selected a runtime catalog: %v", err)
	}
}

func checkPinFiles(t *testing.T, sub fs.FS) {
	t.Helper()
	pin, err := fs.ReadFile(sub, "PIN")
	if err != nil {
		t.Fatalf("PIN: %v", err)
	}
	want := map[string]string{}
	commit := ""
	sc := bufio.NewScanner(strings.NewReader(string(pin)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		switch {
		case len(f) == 0 || strings.HasPrefix(f[0], "#"):
		case f[0] == "commit" && len(f) == 2:
			commit = f[1]
		case f[0] == "file" && len(f) == 4:
			want[f[2]] = f[1]
		}
	}
	if len(commit) != 40 {
		t.Fatalf("PIN records no 40-hex commit (got %q)", commit)
	}
	entries, err := fs.ReadDir(sub, ".")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		if e.Name() == "PIN" {
			continue
		}
		got = append(got, e.Name())
		b, err := fs.ReadFile(sub, e.Name())
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		if w, ok := want[e.Name()]; !ok {
			t.Errorf("%s is not in PIN; regenerate the catalog", e.Name())
		} else if hex.EncodeToString(sum[:]) != w {
			t.Errorf("%s does not match PIN's sha256; regenerate the catalog, never edit by hand", e.Name())
		}
	}
	if len(got) != len(want) {
		sort.Strings(got)
		t.Errorf("directory holds %v, PIN lists %d files", got, len(want))
	}
}

// TestAsdesiredCatalogLoads: the vendored catalog loads, every parameter and
// return type resolves to a schema, and the operations the call layer serves
// by name are there.
func TestAsdesiredCatalogLoads(t *testing.T) {
	c, err := Asdesired()
	if err != nil {
		t.Fatalf("Asdesired: %v", err)
	}
	if c.Pack != "asdesired" {
		t.Errorf("pack = %q", c.Pack)
	}
	if len(c.Commit) != 40 {
		t.Errorf("commit = %q", c.Commit)
	}
	for _, p := range []string{"stdlib/create", "stdlib/update", "stdlib/delete", "stdlib/show", "issue/create", "issue/update", "issue/dep/add"} {
		if c.Op(p) == nil {
			t.Errorf("catalog lacks %s", p)
		}
	}
	if len(c.Ops()) < 80 {
		t.Errorf("catalog has %d operations; the design declares about 90", len(c.Ops()))
	}
}

func mustOp(t *testing.T, path string) *Operation {
	t.Helper()
	c, err := Asdesired()
	if err != nil {
		t.Fatal(err)
	}
	op := c.Op(path)
	if op == nil {
		t.Fatalf("no %s", path)
	}
	return op
}

// TestValidateArguments: each argument is checked against its parameter's
// lowered type, Core's and the packages' types included.
func TestValidateArguments(t *testing.T) {
	cases := []struct {
		op, param, value string
		ok               bool
	}{
		{"stdlib/update", "refs", `[{"id":"bd-1"}]`, true},
		{"stdlib/update", "refs", `[{"id":"bd-1","rev":"7"}]`, true},
		{"stdlib/update", "refs", `["bd-1"]`, false},
		{"stdlib/update", "refs", `[{"rev":"7"}]`, false},
		{"stdlib/update", "refs", `{"id":"bd-1"}`, false},
		{"stdlib/update", "unset", `[["body","assignee"]]`, true},
		{"stdlib/update", "unset", `[[1]]`, false},
		{"stdlib/create", "type", `"issue/task"`, true},
		{"stdlib/create", "type", `7`, false},
		{"stdlib/create", "scope", `null`, true},
		{"stdlib/create", "scope", `"uri"`, true},
		{"stdlib/create", "requestedId", `{"kind":"exact","value":"bd-9"}`, true},
		{"stdlib/create", "requestedId", `{"kind":"guess","value":"bd-9"}`, false},
		{"stdlib/create", "body", `{"anything":[1,2]}`, true},
		{"stdlib/delete", "dryRun", `true`, true},
		{"stdlib/delete", "dryRun", `"yes"`, false},
		{"issue/update", "priority", `0`, true},
		{"issue/update", "priority", `4`, true},
		{"issue/update", "priority", `5`, false},
		{"issue/update", "priority", `1.5`, false},
		{"issue/update", "status", `""`, false},
		{"issue/update", "addLabel", `["a","b"]`, true},
		{"issue/update", "addLabel", `"a"`, false},
		{"issue/create", "storageClass", `"ephemeral"`, true},
		{"issue/create", "storageClass", `"durable"`, false},
		{"issue/create", "waitsForGate", `"any-children"`, true},
		{"issue/create", "parent", `{"id":"bd-1"}`, true},
		{"stdlib/update", "precondition", `[]`, true},
	}
	for _, tc := range cases {
		op := mustOp(t, tc.op)
		p := op.Param(tc.param)
		if p == nil {
			t.Fatalf("%s has no parameter %s", tc.op, tc.param)
		}
		err := op.Validate(p, json.RawMessage(tc.value))
		if (err == nil) != tc.ok {
			t.Errorf("%s %s = %s: err %v, want ok=%v", tc.op, tc.param, tc.value, err, tc.ok)
		}
	}
}

// TestValidationErrorPointsAtTheOffender: the error names where in the value
// it broke, as a JSON Pointer.
func TestValidationErrorPointsAtTheOffender(t *testing.T) {
	op := mustOp(t, "stdlib/update")
	err := op.Validate(op.Param("refs"), json.RawMessage(`[{"id":"a"},{"id":5}]`))
	ve, ok := err.(*ValidationError)
	if !ok {
		t.Fatalf("err = %v (%T), want a *ValidationError", err, err)
	}
	if ve.Pointer != "/1/id" {
		t.Errorf("pointer = %q, want /1/id (%v)", ve.Pointer, ve)
	}
}

// TestTypeExpressions: the type lowering, on expressions the catalog uses.
func TestTypeExpressions(t *testing.T) {
	c, err := Asdesired()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		expr, value string
		ok          bool
	}{
		{`"a" | "b"`, `"a"`, true},
		{`"a" | "b"`, `"c"`, false},
		{`[ string ]`, `["x"]`, true},
		{`[ string ]`, `[1]`, false},
		{`ref<Issue>`, `{"id":"x"}`, true},
		{`rep<any>`, `{"id":{"id":"x"},"type":"issue/task","body":{}}`, true},
		{`rep<any>`, `{"id":{"id":"x"},"body":{}}`, false},
		{`integer`, `3`, true},
		{`integer`, `3.5`, false},
		{`any`, `null`, true},
		{`Rev | null`, `null`, true},
	} {
		err := c.ValidateType(tc.expr, json.RawMessage(tc.value))
		if (err == nil) != tc.ok {
			t.Errorf("%s ∋ %s: err %v, want ok=%v", tc.expr, tc.value, err, tc.ok)
		}
	}
	if err := c.ValidateType("NoSuchType", json.RawMessage(`1`)); err == nil {
		t.Error("an undeclared type name validated")
	}
}

// Check the original pinned read/write classifications after folding the
// additional command declarations into the same editable source.
func TestAsdesiredMemberSafety(t *testing.T) {
	demo, err := Asdesired()
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range demo.Ops() {
		var member struct {
			Body struct {
				MemberName string
				Safe       bool
			}
		}
		if err := json.Unmarshal(op.Member, &member); err != nil || member.Body.MemberName != op.Name || op.Safe != member.Body.Safe {
			t.Fatalf("%s: inconsistent member: %v", op.Path, err)
		}
	}
	if len(demo.Ops()) != 126 || demo.Op("memory/store") == nil || demo.Op("memory/store").Safe {
		t.Fatal("incomplete package or unsafe memory classification")
	}
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{`{"key":"a","value":"b","replaced":false}`, true},
		{`{"key":"a","value":"b"}`, false},
		{`{"key":"a","value":"b","replaced":"false"}`, false},
	} {
		if err := demo.ValidateType(demo.Op("memory/store").Returns, []byte(tc.body)); (err == nil) != tc.valid {
			t.Errorf("%s: %v", tc.body, err)
		}
	}
}

func TestAsdesiredReflectedPack(t *testing.T) {
	base, err := Asdesired()
	if err != nil {
		t.Fatal(err)
	}
	view, err := Reflected()
	if err != nil {
		t.Fatal(err)
	}
	if view.Pack != "reflected" || base.Pack != "asdesired" || view.Commit != base.Commit || len(view.Ops()) != len(base.Ops()) {
		t.Fatal("unexpected pack identity or size")
	}
	for _, op := range base.Ops() {
		if view.Op(op.Path) != op {
			t.Errorf("changed callable %s", op.Path)
		}
	}
}

func TestAsdesiredSourceRevision(t *testing.T) {
	source, err := experimentalFiles.ReadFile(experimentalDir + "/asdesired.lumen.md")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(source)
	revision := hex.EncodeToString(digest[:])
	c, err := Asdesired()
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range c.Ops() {
		if op.Revision != revision || op.Authority != AuthorityPrefix+op.Package {
			t.Errorf("%s: member authority does not match the editable source", op.Path)
		}
	}
}

func TestAsdesiredLiteralMarkers(t *testing.T) {
	c, err := Asdesired()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		typ, field string
		want       bool
	}{
		{"DemoSweepPreview", "DryRun", true},
		{"DemoSweepApplied", "DryRun", false},
		{"DesiredTemplate", "is_template", true},
	} {
		def, ok := c.schemas.bundles["asdesired.schema.json"][tc.typ].(map[string]any)
		if !ok {
			t.Fatalf("missing %s", tc.typ)
		}
		props, _ := def["properties"].(map[string]any)
		marker, _ := props[tc.field].(map[string]any)
		if marker["const"] != tc.want {
			t.Errorf("%s.%s: want literal %v, got %v", tc.typ, tc.field, tc.want, marker)
		}
	}
}

func TestProposedArrayMinimum(t *testing.T) {
	s := newSchemas()
	schema := map[string]any{"minItems": json.Number("1")}
	if s.checkArray("", schema, []any{}, "", 0) == nil {
		t.Fatal("accepted empty array")
	}
	if err := s.checkArray("", schema, []any{"application/json"}, "", 0); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogResponseFormat(t *testing.T) {
	formats, err := responseFormats(nil)
	if err != nil || !slices.Equal(formats, []string{"json"}) {
		t.Fatalf("omitted responseFormat: %v, %v", formats, err)
	}
	formats, err = responseFormats(json.RawMessage(`["jsonl","json"]`))
	if err != nil || !slices.Equal(formats, []string{"jsonl", "json"}) {
		t.Fatalf("lost preference order: %v, %v", formats, err)
	}
	for _, raw := range []string{`null`, `[]`, `"json"`, `["json","xml"]`, `["json","json"]`} {
		if _, err := responseFormats(json.RawMessage(raw)); err == nil {
			t.Errorf("accepted responseFormat %s", raw)
		}
	}
	c, err := StdlibReads()
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range c.Ops() {
		want := []string{"json"}
		if op.Path == "stdlib/query" {
			want = append(want, "jsonl")
		}
		if !slices.Equal(op.ResponseFormat, want) {
			t.Errorf("%s responseFormat = %v, want %v", op.Path, op.ResponseFormat, want)
		}
	}
}

func TestCatalogRejectsWrongModelAuthority(t *testing.T) {
	for _, dir := range []string{"core", "reads"} {
		t.Run(dir, func(t *testing.T) {
			files := fstest.MapFS{}
			for _, name := range []string{"members.json", "types.json", "core.schema.json"} {
				data, err := experimentalFiles.ReadFile(dir + "/" + name)
				if err != nil {
					t.Fatal(err)
				}
				files[name] = &fstest.MapFile{Data: data}
			}
			var rows []map[string]any
			if err := json.Unmarshal(files["members.json"].Data, &rows); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"scope", "id", "rev"} {
				authority := rows[0]["authority"].(map[string]any)
				before := authority[key]
				authority[key] = "wrong"
				data, err := json.Marshal(rows)
				if err != nil {
					t.Fatal(err)
				}
				files["members.json"].Data = data
				authority[key] = before
				if _, err := loadCatalog(files, "core", "https://pkg.gastownhall.dev/"); err == nil || !strings.Contains(err.Error(), "invalid Model authority") {
					t.Errorf("wrong %s: expected authority error, got %v", key, err)
				}
			}
		})
	}
}

func TestCoreWritesCatalog(t *testing.T) {
	checkCatalogPin(t, "core")
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	t.Setenv("BD_EXPERIMENTAL_PROPOSED", "1") // no fallback even with both switches
	c, err := Runtime()
	if err != nil {
		t.Fatal(err)
	}
	if c.Pack != "core" || c.Commit != "3cba332cfb16603cc965bd49fcd5eb4846c8948c" || len(c.Ops()) != 5 {
		t.Fatalf("unexpected profile %s %s %d", c.Pack, c.Commit, len(c.Ops()))
	}
	for _, typ := range []string{"Task", "Issue", "Duration", "CallerProvenance"} {
		if !c.Declares(typ) {
			t.Fatalf("missing %s", typ)
		}
	}
	for _, verb := range []string{"create", "update", "delete", "show", "list"} {
		op := c.Op("core/" + verb)
		safe := verb == "show" || verb == "list"
		if op == nil || op.Param("scope") != nil || op.Safe != safe {
			t.Fatalf("invalid %s operation: %+v", verb, op)
		}
		if err := c.ValidateType("Resource", op.Member); err != nil {
			t.Fatalf("%s resource: %v", verb, err)
		}
		var member struct {
			ID   struct{ ID, Rev string }
			Type string
			Body json.RawMessage
		}
		if err := json.Unmarshal(op.Member, &member); err != nil {
			t.Fatal(err)
		}
		if member.ID.ID != "sys/packages/"+op.Path || member.ID.Rev != c.Commit || member.Type != "Operation" {
			t.Fatalf("%s has wrong identity %v %s", verb, member.ID, member.Type)
		}
		if err := c.ValidateType("Operation", member.Body); err != nil {
			t.Fatalf("%s operation: %v", verb, err)
		}
		var body struct {
			PackageAuthority struct{ Scope string }
			ResponseFormat   []string
			LimitsFor        string
			Limits           json.RawMessage
		}
		if err := json.Unmarshal(member.Body, &body); err != nil {
			t.Fatal(err)
		}
		if body.PackageAuthority.Scope != "uri" || op.Authority != CoreAuthorityID || op.Revision != CoreAuthorityRevision {
			t.Fatalf("wrong %s authority: %s %s", verb, op.Authority, op.Revision)
		}
		if len(body.ResponseFormat) != 1 || body.ResponseFormat[0] != "json" {
			t.Fatalf("unexpected %s formats: %v", verb, body.ResponseFormat)
		}
		if verb == "list" {
			if err := c.ValidateType("ListLimits", body.Limits); err != nil {
				t.Fatal(err)
			}
			var limits map[string]int
			if err := json.Unmarshal(body.Limits, &limits); err != nil || body.LimitsFor != "0.2.3" || len(limits) != 1 || limits["maxLimit"] != CoreListMaxLimit {
				t.Fatalf("list limits %s: %s", body.LimitsFor, body.Limits)
			}
		} else if verb == "update" || verb == "delete" {
			schema := "UpdateLimits"
			if verb == "delete" {
				schema = "DeleteLimits"
			}
			if err := c.ValidateType(schema, body.Limits); err != nil {
				t.Fatal(err)
			}
			var limits map[string]bool
			if err := json.Unmarshal(body.Limits, &limits); err != nil {
				t.Fatal(err)
			}
			if enabled, present := limits["ifRevision"]; body.LimitsFor != "0.2.3" || !present || enabled || len(limits) != 1 {
				t.Fatalf("%s limits %s: %s", verb, body.LimitsFor, body.Limits)
			}
		} else if body.LimitsFor != "" || body.Limits != nil {
			t.Fatalf("unexpected limits on %s", verb)
		}
	}
	for _, test := range []struct {
		name, arg, value string
		valid            bool
	}{
		{"show", "target", `{"id":"one","rev":"r7"}`, true},
		{"show", "target", `[{"id":"one"}]`, false},
		{"show", "select", `{"include":["/body/title"]}`, true},
		{"list", "where", `[{"kind":"not","condition":{"kind":"missing","field":["body","title"]}}]`, true},
		{"list", "where", `{"kind":"all","of":[]}`, false},
		{"list", "sort", `[{"field":["id"],"direction":"desc"}]`, true},
		{"list", "sort", `[{"field":["id"],"direction":"down"}]`, false},
		{"list", "limit", "0", true},
		{"list", "limit", "3.5", false},
		{"update", "target", `{"id":"one","rev":"now"}`, false},
		{"delete", "target", `{"id":"one"}`, true},
		{"delete", "dryRun", "false", true},
		{"update", "body", `{"kind":"replace","value":7}`, true},
		{"update", "metadata", `{"kind":"replace","value":7}`, false},
		{"update", "metadata", `{"kind":"replace","value":{}}`, true},
	} {
		op := c.Op("core/" + test.name)
		p := op.Param(test.arg)
		if p == nil {
			t.Fatalf("%s missing %s", op.Path, test.arg)
		}
		if err := op.Validate(p, json.RawMessage(test.value)); (err == nil) != test.valid {
			t.Fatalf("%s %s %s expected valid=%v, err=%v", op.Path, test.arg, test.value, test.valid, err)
		}
	}
}

func TestStdlibReadsCatalog(t *testing.T) {
	checkCatalogPin(t, "reads")
	t.Setenv("BD_EXPERIMENTAL_CORE_WRITES", "1")
	t.Setenv("BD_EXPERIMENTAL_STDLIB_READS", "1")
	c, err := Runtime()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Ops()) != 9 || c.Op("stdlib/show") != nil {
		t.Fatalf("unexpected catalog: %v", c.order)
	}
	for _, path := range []string{"stdlib/query", "stdlib/count", "stdlib/search", "stdlib/graph"} {
		op := c.Op(path)
		if op == nil || !op.Safe || op.Param("scope") != nil || op.Revision != "3cba332cfb16603cc965bd49fcd5eb4846c8948c" {
			t.Fatalf("unexpected %s", path)
		}
	}
}

func TestOSSTrackerResultSchema(t *testing.T) {
	c, err := OSSPilot()
	if err != nil {
		t.Fatal(err)
	}
	op := c.Op("beads-oss/synchronization/ado/status")
	if op == nil {
		t.Fatal("missing Azure status")
	}
	if err := op.ValidateResult([]byte(`{"org":"example","project":"one","projects":["one","two"],"has_token":true,"configured":true}`)); err != nil {
		t.Fatal(err)
	}
	if err := op.ValidateResult([]byte(`{"org":"example","project":"one","has_token":true,"configured":true,"token":"bad"}`)); err == nil {
		t.Fatal("accepted undeclared field")
	}
}

func TestSnapshotCore(t *testing.T) {
	base, err := GenericCore()
	if err != nil {
		t.Fatal(err)
	}
	current, err := SnapshotCore()
	if err != nil {
		t.Fatal(err)
	}
	if len(current.Ops()) != 5 {
		t.Fatal("unexpected inventory")
	}
	for _, op := range current.Ops() {
		var m struct {
			Authority string
			ID        struct{ ID, Rev string }
			Body      struct{ PackageAuthority, MemberName string }
		}
		if err = json.Unmarshal(op.Member, &m); err != nil || m.Authority != SnapshotModelURI || m.Body.PackageAuthority != SnapshotCoreURI || m.Body.MemberName != op.Name || m.ID.ID != op.InstalledID || m.ID.Rev != op.Revision || m.ID.Rev == "" {
			t.Fatalf("wrong binding %s: %v", op.Path, err)
		}
		old := base.Op(op.Path)
		var fields struct{ Body map[string]json.RawMessage }
		if err := json.Unmarshal(op.Member, &fields); err != nil {
			t.Fatal(err)
		}
		for _, legacy := range []string{"responseFormat", "requestFormat"} {
			if _, ok := fields.Body[legacy]; ok {
				t.Errorf("%s declares %s", op.Path, legacy)
			}
		}
		if !strings.Contains(string(old.Member), `"responseFormat"`) {
			t.Errorf("%s lost earlier format", op.Path)
		}
		if old == op || old.Revision != GenericCoreRevision || old.InstalledID != op.InstalledID || strings.Contains(string(old.Member), SnapshotCoreURI) {
			t.Fatal("changed earlier catalog")
		}
	}
}

func TestSnapshotAbsentGuard(t *testing.T) {
	cat, err := SnapshotCore()
	if err != nil {
		t.Fatal(err)
	}
	old, err := GenericCore()
	if err != nil {
		t.Fatal(err)
	}
	op := cat.Op("core/update")
	p := op.Param("ifAbsent")
	if p == nil || p.Required || op.Params[len(op.Params)-1] != p || old.Op("core/update").Param("ifAbsent") != nil {
		t.Fatal("wrong presence or leaked guard")
	}
	for _, value := range []string{"true", "false", "null", "1", `"true"`, "[]"} {
		if (op.Validate(p, json.RawMessage(value)) == nil) != (value == "true" || value == "false") {
			t.Fatalf("guard acceptance %s", value)
		}
	}
	var desc struct {
		Body struct {
			Signature struct {
				Parameters []struct {
					Name     string
					Required bool
				}
			}
		}
	}
	if json.Unmarshal(op.Member, &desc) != nil {
		t.Fatal("invalid descriptor")
	}
	args := desc.Body.Signature.Parameters
	if len(args) != len(op.Params) || args[len(args)-1].Name != "ifAbsent" || args[len(args)-1].Required {
		t.Fatal("descriptor and binder disagree")
	}
}
