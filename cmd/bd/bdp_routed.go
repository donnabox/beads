package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/httpapi"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/remedy"
)

// The five core commands on a native BDP service (gastownhall/bdp#737).
//
// A workspace connected over BDP to a service that offers none of bd's
// as-built operations had no way to run show, list, create, update or
// delete. Each is now routed: internal/bdproute reads the command line as a
// plan, picks the one request that carries it on this service, and bd sends
// that request. A command line no single request can carry is refused
// (exit 3), never split into several.
//
// A service that offers the as-built operations (bd serve) is untouched:
// its commands take the path they always have.

// The record of what routing needs to know about a service is kept in the
// user's cache directory, one file per service URL. bd connect writes it,
// so a routed command is one request, not one request plus discovery. It
// is a cache: a workspace with none reads the service once and keeps what
// it said, and bd drops it when the service refuses what it promised.

// routedProfilePath is the record's file for serverURL, or "" when there
// is no user cache directory.
func routedProfilePath(serverURL string) string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(serverURL))
	return filepath.Join(dir, "beads", "bdp-profile", hex.EncodeToString(sum[:16])+".json")
}

// routedProfileRecord is one such file.
type routedProfileRecord struct {
	Basis bool `json:"basis,omitempty"`
	// Service is the URL the record describes.
	Service string `json:"service"`
	// RecordedAt is when bd read the service.
	RecordedAt string `json:"recorded_at"`
	// Core is the service's Core capabilities, by primitive.
	Core map[string]json.RawMessage `json:"core"`
	// Reflect says the service answered stdlib reflect; Members is what it
	// reflected.
	Reflect     bool              `json:"reflect"`
	Members     []bdproute.Member `json:"members,omitempty"`
	CoreTargets map[string]string `json:"coreTargets,omitempty"`
	CoreWrites  []string          `json:"coreWrites,omitempty"`
	// Cache only a discovery hint. Effective limits must be current.
	HasCoreReads   bool `json:"hasCoreReads,omitempty"`
	reads          map[string]*coreRead
	stdlibReads    map[string]string
	rc7Stdlib      map[string]bool
	rc7Graph       bool
	graphInline    bool
	HasStdlibReads bool `json:"hasStdlibReads,omitempty"`
}

func (r routedProfileRecord) profile() bdproute.Profile {
	pr := bdproute.NewProfile(r.Service, r.Core, r.Reflect, r.Members)
	pr.ListAsOperation = routedListAsOperation()
	pr.CoreWrites = r.CoreWrites
	return pr
}

// discoverRoutedProfile reads a service's capabilities and reflected
// operations: the two discovery reads.
func discoverRoutedProfile(ctx context.Context, conn *httpclient.Conn, serverURL string) (routedProfileRecord, error) {
	rec := routedProfileRecord{Service: serverURL, RecordedAt: time.Now().UTC().Format(time.RFC3339)}
	core, split, err := conn.DiscoveryCapabilities(ctx)
	if err != nil {
		return rec, err
	}
	rec.Core = core
	rec.Basis = split
	rows, err := discoverOperations(ctx, conn, split, true)
	if err != nil {
		return rec, err
	}
	if rows == nil {
		return rec, nil
	}
	var members []reflectedMember
	for _, row := range rows {
		var m reflectedMember
		if err := json.Unmarshal(row, &m); err != nil {
			return rec, fmt.Errorf("invalid operation at %s: %w", serverURL, err)
		}
		members = append(members, m)
	}
	rec.Reflect = true
	var verify httpapi.RC7Verifier
	for _, m := range members {
		installed, err := installedRead(m.raw, true)
		if err != nil {
			return rec, err
		}
		if installed == nil {
			var member struct {
				ID   wire.Ref
				Type string
				Body struct{ Limits struct{ Selector bool } }
			}
			if json.Unmarshal(m.raw, &member) == nil && member.Type == "Operation" && strings.HasPrefix(member.ID.ID, "sys/packages/stdlib/") {
				if verify == nil {
					verify, err = projectionVerifier()
					if err != nil {
						return rec, err
					}
				}
				if verify(member.ID.ID, m.raw) {
					name := strings.TrimPrefix(member.ID.ID, "sys/packages/stdlib/")
					installed = &coreRead{Name: name, Path: member.ID.ID}
					if rec.rc7Stdlib == nil {
						rec.rc7Stdlib = map[string]bool{}
					}
					rec.rc7Stdlib[name] = true
					if name == "graph" {
						rec.rc7Graph = true
						rec.graphInline = member.Body.Limits.Selector
					}
				}
			}
		}
		if installed != nil {
			if rec.stdlibReads == nil {
				rec.stdlibReads = map[string]string{}
			}
			if rec.stdlibReads[installed.Name] != "" {
				return rec, fmt.Errorf("ambiguous Stdlib %s installation", installed.Name)
			}
			rec.stdlibReads[installed.Name] = installed.Path
			if installed.Name != "graph" || !rec.rc7Graph {
				rec.HasStdlibReads = true
			}
			continue
		}
		snapshot, err := snapshotCoreBinding(m.raw, &verify)
		if err != nil {
			return rec, err
		}
		read, err := boundCoreRead(m.raw, snapshot)
		if err != nil {
			return rec, err
		}
		if read != nil {
			if rec.reads == nil {
				rec.reads = make(map[string]*coreRead)
			}
			if rec.reads[read.Name] != nil {
				return rec, fmt.Errorf("ambiguous Core %s installation", read.Name)
			}
			rec.reads[read.Name] = read
			rec.HasCoreReads = true
		}
		if split {
			name, path, err := installedCoreWriter(m.raw)
			if snapshot != nil {
				// Import uses the intrinsic JSONL endpoint, never a Call target.
				if read != nil || snapshot.Path == "core/import" {
					continue
				}
				name, path = snapshot.Path, snapshot.InstalledID
			}
			if err != nil {
				return rec, err
			}
			if name != "" {
				if rec.CoreTargets == nil {
					rec.CoreTargets = map[string]string{}
				}
				if rec.CoreTargets[name] != "" {
					return rec, fmt.Errorf("ambiguous %s installation", name)
				}
				rec.CoreTargets[name] = path
				rec.CoreWrites = append(rec.CoreWrites, name)
				continue
			}
			if modelOperation(m.raw) {
				continue
			}
		}
		// Only the installed ID locates a writer. A member named "create"
		// in a different package does not implement core/create.
		var whole struct {
			ID   wire.Ref
			Type string
		}
		if json.Unmarshal(m.raw, &whole) == nil && whole.Type == "package/Operation" {
			op, ok := strings.CutPrefix(whole.ID.ID, wire.PackagesPath)
			if ok && (op == "core/create" || op == "core/update" || op == "core/delete") {
				rec.CoreWrites = append(rec.CoreWrites, op)
			}
			continue
		}
		rec.Members = append(rec.Members, bdproute.Member{Authority: m.PackageAuthority.ID, Name: m.MemberName})
	}
	// The Core package can be installed without Issue. Bind this vocabulary
	// only when the same local verifier accepts both installed descriptors.
	if list := rec.reads["list"]; list != nil && list.Limits != nil && verify != nil {
		for _, m := range members {
			var d struct {
				ID   wire.Ref
				Body struct{ MemberName, PackageAuthority string }
			}
			if json.Unmarshal(m.raw, &d) != nil {
				continue
			}
			switch d.Body.MemberName {
			case "listReadyWork":
				if verify(d.ID.ID, m.raw) {
					list.Limits.issueAuthority = d.Body.PackageAuthority
				}
			case "addLabels":
				// Bind the type to the same verified Annotation package as the writer.
				if verify(d.ID.ID, m.raw) {
					list.Limits.annotationAuthority = d.Body.PackageAuthority
				}
			}
		}
	}
	return rec, nil
}

// saveRoutedProfile writes the record. Failing to is not an error: the
// next routed command reads the service again.
func saveRoutedProfile(rec routedProfileRecord) {
	path := routedProfilePath(rec.Service)
	raw, err := json.MarshalIndent(rec, "", "  ")
	if path == "" || err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	_ = os.WriteFile(path, append(raw, '\n'), 0o600)
}

// loadRoutedProfile reads the record for serverURL. ok is false when
// there is none.
func loadRoutedProfile(serverURL string) (rec routedProfileRecord, ok bool) {
	path := routedProfilePath(serverURL)
	if path == "" {
		return routedProfileRecord{}, false
	}
	// #nosec G304 - the path is under the user's own cache directory
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &rec) != nil || rec.Service != serverURL {
		return routedProfileRecord{}, false
	}
	return rec, true
}

// routedProfileTrust is how long a stored record of what a service offers
// is as good as one read now. Before bd refuses a command for something
// the record says the service lacks, it reads an older record again once:
// a service gains capabilities, and a refusal from a stale record would
// otherwise last until the user reconnects. A command that is carried
// never pays for this.
var routedProfileTrust = time.Minute

// routedReread reads the service again when rec is older than
// routedProfileTrust, and keeps what it said. ok is false when rec is
// recent enough, or the service could not be read.
func routedReread(ctx context.Context, conn *httpclient.Conn, serverURL string, rec routedProfileRecord) (routedProfileRecord, bool) {
	if at, err := time.Parse(time.RFC3339, rec.RecordedAt); err == nil && time.Since(at) < routedProfileTrust {
		return rec, false
	}
	fresh, err := discoverRoutedProfile(ctx, conn, serverURL)
	if err != nil {
		return rec, false
	}
	saveRoutedProfile(fresh)
	return fresh, true
}

// dropRoutedProfile removes the record, so the next routed command reads
// the service again.
func dropRoutedProfile(serverURL string) {
	if path := routedProfilePath(serverURL); path != "" {
		_ = os.Remove(path)
	}
}

// recordRoutedProfile reads a native BDP service and records what it
// offers. bd connect calls it; it is best effort.
func recordRoutedProfile(ctx context.Context, target httpclient.Target) {
	serverURL := target.String()
	target.ExpectProjectID = ""
	target.V0NotOffered = false
	conn, err := httpclient.Dial(target, httpclient.DialOptions{
		UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix,
	})
	if err != nil {
		return
	}
	if rec, err := discoverRoutedProfile(ctx, conn, serverURL); err == nil {
		saveRoutedProfile(rec)
	}
}

// The flags the routed commands have only for a BDP service. Each is
// refused in any other workspace, where it would be ignored.
func init() {
	for _, cmd := range []*cobra.Command{showCmd, listCmd, createCmd, updateCmd, deleteCmd, historyCmd} {
		cmd.Flags().StringVar(&bdpOutputModeFlag, "output-mode", "", "How a BDP service's answer is printed: markdown (source), text (alias), json (pretty) or raw (compact). Defaults to bdp.output-mode or Markdown rendered on terminals")
	}
	listCmd.Flags().String("cursor", "", "Continue an earlier list on a BDP service after this cursor, the one its last page printed. The filter, order and selector are not given again")
}

// routedOnlyFlags refuses the named flags outside a workspace connected to
// a BDP service: there the command runs as it always has and would ignore
// them.
func routedOnlyFlags(cmd *cobra.Command, names ...string) error {
	// A nil command is a caller with no flags, so none was given.
	if cmd == nil {
		return nil
	}
	for _, name := range names {
		if f := cmd.Flags().Lookup(name); f != nil && f.Changed {
			return HandleErrorRespectJSON("--%s applies only in a workspace connected to a BDP service, for now", name)
		}
	}
	return nil
}

// runRouted runs command by the router when the workspace is connected to
// a native BDP service. handled is false for every other workspace, and
// the command then runs as it always has.
func runRouted(cmd *cobra.Command, command string, args []string) (handled bool, err error) {
	beadsDir := resolveInitBeadsDir()
	if beadsDir == "" {
		return false, nil
	}
	target, lerr := workspaceHTTPTarget(beadsDir)
	if lerr != nil || target.Protocol != string(wire.ProtocolBDP) || !target.V0NotOffered {
		return false, nil
	}
	return true, routedRun(cmd, command, args, target)
}

func routedRun(cmd *cobra.Command, command string, args []string, target httpclient.Target) error {
	mode, err := bdpOutputMode(cmd)
	if err != nil {
		return bdpLocalError("%v", err)
	}
	in, planFlags, err := routedInput(cmd, command, args)
	if err != nil {
		return bdpLocalError("%v", err)
	}
	return routedRunInput(mode, command, in, planFlags, target, routedSend)
}

// routedSender sends the one request a routed command was lowered to and
// prints its answer.
type routedSender func(ctx context.Context, conn *httpclient.Conn, mode, serverURL string, req bdproute.Request) error

// routedRunInput routes in, the command line as the router reads it, and
// sends it with send. bd priority and bd q are another command's routed
// form: they build the input themselves and come in here.
func routedRunInput(mode, command string, in bdproute.Input, planFlags []string, target httpclient.Target, send routedSender) error {
	plan, err := bdproute.BuildPlan(command, planFlags, len(in.IDs))
	if err != nil {
		return bdpLocalError("%v", err)
	}

	// The primitives are BDP's own, not v0 operations: no project pin (a v0
	// handshake check) applies.
	serverURL := target.String()
	bdpAnswerScope = serverURL
	target.ExpectProjectID = ""
	target.V0NotOffered = false
	conn, err := httpclient.Dial(target, httpclient.DialOptions{
		UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix,
	})
	if err != nil {
		return bdpLocalError("%v", err)
	}
	ctx := context.Background()
	rec, ok := loadRoutedProfile(serverURL)
	reading := command == "show" || command == "list"
	refreshStdlib := command == "query" && ok && (rec.HasStdlibReads || rec.HasCoreReads)
	refreshReads := reading && ok && rec.HasCoreReads
	if refreshReads || refreshStdlib {
		ok = false
	}
	readNow := !ok
	if !ok {
		// A workspace connected before bd recorded this: read the service
		// once, and keep what it said.
		if rec, err = discoverRoutedProfile(ctx, conn, serverURL); err != nil {
			return bdpLocalError("reading what %s offers: %v", serverURL, err)
		}
		if refreshReads && !rec.HasCoreReads {
			return bdpLocalError("missing Core %s operation after rediscovery", command)
		}
		saveRoutedProfile(rec)
	}

	if command == "query" && (refreshStdlib || rec.HasStdlibReads) {
		path := rec.stdlibReads["query"]
		if path == "" {
			return bdpLocalError("missing installed Stdlib query")
		}
		return runStdlibQuery(ctx, conn, mode, serverURL, path, in, rec)
	}
	if reading && rec.HasCoreReads {
		if op := rec.reads[command]; op != nil {
			return op.run(ctx, conn, mode, serverURL, in, nativeIssueView(in, mode, rec.reads["list"]))
		}
		return bdpLocalError("missing Core %s operation", command)
	}
	refuse := func(reasons ...string) error {
		fmt.Fprintf(os.Stderr, "Error: bd %s cannot be sent to the BDP service at %s as one request:\n", command, serverURL)
		for _, r := range reasons {
			fmt.Fprintf(os.Stderr, "  %s\n", r)
		}
		fmt.Fprintf(os.Stderr, "(bd bdp explain %s ... shows the plan and what the service offers)\n", command)
		return &exitError{Code: bdpExitNotSupported}
	}
	// decide is the request the command is sent as on a service that
	// offers profile, or the reasons no single request carries it there.
	decide := func(profile bdproute.Profile) (req bdproute.Request, listOperation bool, reasons []string, err error) {
		rt := bdproute.Choose(plan, profile)
		if len(rt.Refused) > 0 {
			return req, false, rt.Refused, nil
		}
		listOperation = rt.Carrier == bdproute.CarrierListOperation
		// A command that is an operation is sent as its call, or as the pull
		// that continues it.
		ownOperation := bdproute.Commands[command].Operation != "" &&
			(rt.Carrier == "call "+bdproute.Commands[command].Operation || rt.Carrier == "pull")
		// A list the service's own list cannot order goes as the standard
		// library's query, and several ids go as its show (stdlib/show, or
		// an earlier name on a service that has not moved to it).
		calls := func(ops ...string) bool {
			for _, op := range ops {
				if rt.Carrier == "call "+op {
					return true
				}
			}
			return false
		}
		listQuery := command == "list" && rt.Carrier == "call "+bdproute.StdlibQueryOperation
		showMany := command == "show" && calls(bdproute.ShowOperation, bdproute.ShowResourcesOperation, bdproute.ShowManyOperation, bdproute.GetManyOperation)
		// Several ids to delete go as the standard library's delete
		// (stdlib/delete, or an earlier name on a service that has not
		// moved to it), and several to update as one atomic batch of
		// patches.
		deleteMany := command == "delete" && calls(bdproute.DeleteOperation, bdproute.DeleteResourcesOperation, bdproute.DeleteManyOperation)
		updateMany := command == "update" && rt.Carrier == "call "+bdproute.BatchOperation
		coreWrite := profile.CoreWrite(command, len(in.IDs))
		if coreWrite == "" && !listOperation && !ownOperation && !listQuery && !showMany && !deleteMany && !updateMany && rt.Carrier != bdproute.Commands[command].Primitive {
			return req, false, nil, bdpLocalError("bd %s would be sent as %q, which bd does not send yet", command, rt.Carrier)
		}
		switch {
		case listQuery:
			req, err = bdproute.LowerListAsQuery(in, profile)
		case showMany:
			req, err = bdproute.LowerShowMany(in)
			req.Operation = strings.TrimPrefix(rt.Carrier, "call ")
		case deleteMany:
			req, err = bdproute.LowerDeleteMany(in, profile)
			req.Operation = strings.TrimPrefix(rt.Carrier, "call ")
		case updateMany:
			req, err = bdproute.LowerUpdateMany(in, profile)
		default:
			req, err = bdproute.Lower(in, profile)
		}
		var needs *bdproute.NeedsError
		if errors.As(err, &needs) {
			return req, false, []string{needs.Error()}, nil
		}
		var refusal *bdproute.RefusalError
		if errors.As(err, &refusal) {
			return req, false, []string{refusal.Reason}, nil
		}
		if err != nil {
			return req, false, nil, bdpLocalError("%v", err)
		}
		return req, listOperation, nil, nil
	}
	req, listOperation, reasons, err := decide(rec.profile())
	if err == nil && len(reasons) > 0 && !readNow {
		// The record may predate something the service has since gained:
		// before refusing, read an old record again, once.
		if fresh, ok := routedReread(ctx, conn, serverURL, rec); ok {
			rec = fresh
			req, listOperation, reasons, err = decide(fresh.profile())
		}
	}
	if err != nil {
		return err
	}
	if len(reasons) > 0 {
		return refuse(reasons...)
	}
	req.Basis = rec.Basis
	req.CallTarget = rec.CoreTargets[req.Operation]
	if command == "export" && rec.HasCoreReads {
		coreIssueFilter(in, req.Where)
	}
	if listOperation {
		err = routedSendListOperation(ctx, conn, mode, serverURL, req)
	} else {
		err = send(ctx, conn, mode, serverURL, req)
	}
	var exit *exitError
	if errors.As(err, &exit) && exit.Code == bdpExitNotSupported {
		// The record said the service would take this. It is out of date.
		dropRoutedProfile(serverURL)
	}
	return err
}

// routedInput reads the command line cobra parsed into the router's input:
// the values of the flags it set, and the ids it names. planFlags is every
// flag it set, for the plan; in.Flags leaves out the ones only bd reads.
func routedInput(cmd *cobra.Command, command string, args []string) (in bdproute.Input, planFlags []string, err error) {
	in = bdproute.Input{Command: command, Flags: map[string][]string{}, Now: time.Now()}
	local := map[string]bool{}
	cmd.LocalFlags().VisitAll(func(f *pflag.Flag) { local[f.Name] = true })
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if !local[f.Name] || f.Name == "help" {
			return
		}
		name := f.Name
		if of, isAlias := bdproute.Aliases[command][name]; isAlias {
			name = of
		}
		// These default-off flags are lowered by presence. Passing false
		// must not widen an export or request a delete capability.
		if (command == "delete" || command == "export") && f.Value.Type() == "bool" && f.Value.String() == "false" {
			return
		}
		planFlags = append(planFlags, name)
		if bdproute.Rules[command][name].Class == bdproute.ClientOnly {
			return
		}
		var values []string
		switch f.Value.Type() {
		case "stringSlice":
			values, _ = cmd.Flags().GetStringSlice(f.Name)
		case "stringArray":
			values, _ = cmd.Flags().GetStringArray(f.Name)
		default:
			values = []string{f.Value.String()}
		}
		in.Flags[name] = append(in.Flags[name], values...)
	})

	// Text that may come from a file or stdin is read here, once, and
	// travels as its flag's value.
	if command == "create" || command == "update" {
		if text, changed, err := getDescriptionFlag(cmd); err != nil {
			return in, nil, err
		} else if changed {
			in.Flags["description"] = []string{text}
		}
		if text, changed, err := getDesignFlag(cmd); err != nil {
			return in, nil, err
		} else if changed {
			in.Flags["design"] = []string{text}
		}
	}

	switch command {
	case "create":
		if len(args) > 1 {
			return in, nil, fmt.Errorf("bd create takes one title; quote it if it has spaces")
		}
		if len(args) == 1 {
			in.Title = args[0]
			if len(in.Flags["title"]) == 0 {
				planFlags = append(planFlags, "title")
			}
		}
	case "list":
		if len(args) > 0 {
			return in, nil, fmt.Errorf("bd list takes no arguments, only flags")
		}
	case "query":
		// With --cursor there is no expression: the service has it.
		if len(args) > 0 {
			if in.Query, err = routedParseQuery(args); err != nil {
				return in, nil, err
			}
		} else if !cmd.Flags().Changed("cursor") {
			return in, nil, fmt.Errorf("bd query needs an expression, such as \"status=open AND priority<2\"")
		}
	case "export":
		if len(args) > 0 {
			return in, nil, fmt.Errorf("bd export takes no arguments, only flags")
		}
		routedExportFlags(cmd)
	case "show":
		ids, _ := cmd.Flags().GetStringArray("id")
		in.IDs = append(append(in.IDs, args...), ids...)
	case "delete":
		in.IDs = append(in.IDs, args...)
		if file, _ := cmd.Flags().GetString("from-file"); file != "" {
			fromFile, err := readIssueIDsFromFile(file)
			if err != nil {
				return in, nil, fmt.Errorf("--from-file: %v", err)
			}
			in.IDs = append(in.IDs, fromFile...)
		}
	default:
		in.IDs = append(in.IDs, args...)
	}
	if bdproute.Commands[command].TakesIDs && len(in.IDs) == 0 {
		return in, nil, fmt.Errorf("bd %s needs an id on a BDP service", command)
	}
	return in, planFlags, nil
}

// routedCreateDoc is the body of a create's request.
func routedCreateDoc(req bdproute.Request) json.RawMessage {
	doc := map[string]any{"type": req.Type, "body": req.Body}
	if req.Metadata != nil {
		doc["metadata"] = req.Metadata
	}
	if req.RequestedID != "" {
		doc["requestedId"] = map[string]any{"kind": "exact", "value": req.RequestedID}
	}
	raw, _ := json.Marshal(doc)
	return raw
}

// routedWrite preserves the installed path chosen by the planner, including
// for bd q and bd priority. A refused call never becomes a primitive retry.
func routedWrite(ctx context.Context, conn *httpclient.Conn, req bdproute.Request) (*wire.WriteResult, error) {
	if req.Primitive == "call" {
		return routedCoreWrite(ctx, conn, req)
	}
	guards := wire.WriteGuards{IfRevision: req.IfRevision}
	if len(req.Precondition) > 0 {
		guards.Precondition, _ = json.Marshal(req.Precondition)
	}
	switch req.Primitive {
	case "create":
		return conn.Create(ctx, routedCreateDoc(req), "")
	case "patch":
		raw, _ := json.Marshal(req.Patch)
		return conn.Patch(ctx, req.ID, raw, guards)
	case "delete":
		return conn.Delete(ctx, req.ID, guards, wire.DeleteOptions{Cascade: req.Cascade, DryRun: req.DryRun})
	}
	return nil, fmt.Errorf("unknown write %q", req.Primitive)
}

func routedCoreWrite(ctx context.Context, conn *httpclient.Conn, req bdproute.Request) (*wire.WriteResult, error) {
	args := []wire.CallArgument{}
	if req.Operation == "core/create" {
		args = append(args, arg("type", req.Type), arg("body", req.Body))
		if req.Metadata != nil {
			args = append(args, arg("metadata", req.Metadata))
		}
		if req.RequestedID != "" {
			args = append(args, arg("requestedId", map[string]string{"kind": "exact", "value": req.RequestedID}))
		}
	} else {
		target, err := wire.ParseRef(req.ID)
		if err != nil {
			return nil, err
		}
		if target.Pinned() {
			return nil, fmt.Errorf("%s requires an unpinned target, use --if-revision for a guard", req.Operation)
		}
		args = append(args, arg("target", target))
		if req.IfRevision != "" {
			args = append(args, arg("ifRevision", req.IfRevision))
		}
		if len(req.Precondition) > 0 {
			args = append(args, arg("precondition", req.Precondition))
		}
		switch req.Operation {
		case "core/update":
			if req.Type != "" {
				args = append(args, arg("type", req.Type))
			}
			if req.Body != nil {
				args = append(args, arg("body", map[string]any{"kind": "merge", "value": req.Body}))
			}
			if req.Metadata != nil {
				args = append(args, arg("metadata", map[string]any{"kind": "merge", "value": req.Metadata}))
			}
		case "core/delete":
			args = append(args, arg("dryRun", req.DryRun))
			if req.Cascade {
				args = append(args, arg("cascade", true))
			}
		default:
			return nil, fmt.Errorf("unknown Core write %q", req.Operation)
		}
	}
	invoke := conn.CallAs
	if req.Basis {
		invoke = conn.CallUnkeyed
	}
	path := req.CallTarget
	if path == "" {
		path = wire.PackagesPath + req.Operation
	}
	call, err := invoke(ctx, path, args, currentActor())
	if err != nil {
		return nil, err
	}
	if call.Problem != nil {
		return &wire.WriteResult{Status: call.Status, Problem: call.Problem}, nil
	}
	var outcome struct {
		Value   json.RawMessage
		Problem json.RawMessage
	}
	if err := json.Unmarshal(call.Outcome, &outcome); err != nil {
		return nil, err
	}
	if call.Kind != "success" {
		var problem struct{ Status int }
		if json.Unmarshal(outcome.Problem, &problem) == nil && problem.Status >= 400 {
			return &wire.WriteResult{Status: problem.Status, Problem: outcome.Problem}, nil
		}
		return nil, fmt.Errorf("%s did not succeed: %s", req.Operation, call.Kind)
	}
	if req.Operation == "core/delete" {
		var result struct {
			DryRun          *bool
			CascadeRequired *bool
			Affected        []wire.Ref
		}
		if json.Unmarshal(outcome.Value, &result) != nil || result.DryRun == nil || *result.DryRun != req.DryRun || result.CascadeRequired == nil || len(result.Affected) == 0 {
			return nil, fmt.Errorf("core/delete returned an invalid or inconsistent receipt")
		}
	} else {
		var result struct {
			ID   wire.Ref
			Type string
		}
		if json.Unmarshal(outcome.Value, &result) != nil || result.ID.ID == "" || result.Type == "" || (req.RequestedID != "" && result.ID.ID != req.RequestedID) {
			return nil, fmt.Errorf("%s returned an invalid resource", req.Operation)
		}
	}
	return &wire.WriteResult{Status: call.Status, Answer: outcome.Value}, nil
}

// routedSend sends the one request and prints its answer.
func routedSend(ctx context.Context, conn *httpclient.Conn, mode, serverURL string, req bdproute.Request) error {
	switch req.Primitive {
	case "get":
		ref, err := wire.ParseRef(req.ID)
		if err != nil {
			return bdpLocalError("%v", err)
		}
		res, err := conn.GetSelect(ctx, ref, routedShowSelector(req))
		if err != nil {
			return bdpLocalError("%v", err)
		}
		if res.Representation == nil {
			return bdpReportProblem(os.Stdout, mode, "get", serverURL, res.Status, res.Problem)
		}
		if err := routedPrintShow(os.Stdout, os.Stderr, mode, req, res.Representation); err != nil {
			return bdpLocalError("printing the answer: %v", err)
		}
		return nil

	case "revisions":
		ref, err := wire.ParseRef(req.ID)
		if err != nil {
			return bdpLocalError("%v", err)
		}
		res, err := conn.RevisionHistory(ctx, ref.ID, req.Limit)
		if err != nil {
			return bdpLocalError("%v", err)
		}
		if res.Page == nil {
			return bdpReportProblem(os.Stdout, mode, "revisions", serverURL, res.Status, res.Problem)
		}
		page, err := bdpNewestFirst(res.Page, req.Keep)
		if err != nil {
			return bdpLocalError("revisions of %s at %s: %v", req.ID, serverURL, err)
		}
		if err := bdpPrintHistory(mode, page); err != nil {
			return bdpLocalError("printing the answer: %v", err)
		}
		return nil

	case "call":
		switch req.Operation {
		case "core/create", "core/update", "core/delete":
			res, err := routedWrite(ctx, conn, req)
			return bdpReportWrite(mode, req.Operation, serverURL, res, err)
		case bdproute.QueryOperation:
			return routedSendQuery(ctx, conn, mode, serverURL, req)
		case bdproute.ShowOperation, bdproute.ShowResourcesOperation, bdproute.ShowManyOperation, bdproute.GetManyOperation:
			return routedSendGetMany(ctx, conn, mode, serverURL, req)
		case bdproute.DeleteOperation, bdproute.DeleteResourcesOperation, bdproute.DeleteManyOperation:
			return routedSendDeleteMany(ctx, conn, mode, serverURL, req)
		case bdproute.BatchOperation:
			return routedSendUpdateMany(ctx, conn, mode, serverURL, req)
		}

	case "pull":
		return routedSendQueryResume(ctx, conn, mode, serverURL, req)

	case "export":
		return routedSendExport(ctx, conn, mode, serverURL, req)

	case "list":
		res, err := conn.List(ctx, routedListParams(req))
		if err != nil {
			return bdpLocalError("%v", err)
		}
		primitive := map[bool]string{true: "list", false: "enumerate"}[req.OldList]
		if res.Page == nil {
			return bdpReportProblem(os.Stdout, mode, primitive, serverURL, res.Status, res.Problem)
		}
		page, err := bdpResumable(res.Page, "")
		if err != nil {
			return bdpLocalError("%s at %s: %v", primitive, serverURL, err)
		}
		return routedPrintPage(mode, req, page)

	case "create":
		res, err := routedWrite(ctx, conn, req)
		return bdpReportWrite(mode, "create", serverURL, res, err)

	case "patch":
		res, err := routedWrite(ctx, conn, req)
		if err == nil && res.Status == 412 && len(req.Guards) > 0 {
			// The id goes into a command the user may paste, so it is
			// spelled as one shell argument.
			idArg, note := remedy.CommandArg(runtime.GOOS, req.ID, "<id>")
			fmt.Fprintf(os.Stderr, "Hint: bd sent this change only if %s. To see what the issue is now: bd show %s%s\n", strings.Join(req.Guards, ", and "), idArg, note)
		}
		return bdpReportWrite(mode, "patch", serverURL, res, err)

	case "delete":
		res, err := routedWrite(ctx, conn, req)
		if err == nil && res.Problem == nil && req.DryRun && (mode == "text" || mode == "markdown") {
			fmt.Fprintf(os.Stdout, "Preview only: nothing was deleted. Pass --force to delete %s.\n", req.ID)
		}
		return bdpReportWrite(mode, "delete", serverURL, res, err)
	}
	return bdpLocalError("no way to send %q", strings.TrimSpace(req.Primitive))
}

// bdpNewestFirst is a page of one resource's revisions, which Core lists
// oldest first, as bd history prints it: newest first, and only the
// newest keep of them when keep is more than 0. The newest are the last
// ones the service lists, so when its answer says more remain (a channel,
// or a cursor) they are not in hand, and one request cannot show them:
// that is an error, not a page of the oldest.
func bdpNewestFirst(page json.RawMessage, keep int) (json.RawMessage, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(page, &members); err != nil || members == nil {
		return nil, fmt.Errorf("the answer is not a page")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(members["items"], &items); err != nil {
		return nil, fmt.Errorf("the answer's items are not a list")
	}
	var cursor string
	_ = json.Unmarshal(members["cursor"], &cursor)
	channel := bytes.TrimSpace(members["channel"])
	if cursor != "" || (len(channel) > 0 && string(channel) != "null") {
		return nil, fmt.Errorf("the history is longer than the %d revisions the service gives in one answer, and it lists the newest last, so one request cannot show them; a service with the standard library's showHistory answers newest first", len(items))
	}
	for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
		items[i], items[j] = items[j], items[i]
	}
	if keep > 0 && len(items) > keep {
		items = items[:keep]
	}
	if items == nil {
		items = []json.RawMessage{}
	}
	list, _ := json.Marshal(items)
	return bdpSetMembers(page, map[string]json.RawMessage{"items": list})
}

// A legacy Core service can decline reflection when constructing a route
// profile. A Basis service must implement operations even when it has none.
func discoverOperations(ctx context.Context, conn *httpclient.Conn, split, profile bool) ([]json.RawMessage, error) {
	if split {
		return conn.Installed(ctx, "operations")
	}
	var args []wire.CallArgument
	if profile {
		args = []wire.CallArgument{{Name: "memberType", Value: "operation"}}
	}
	res, err := conn.Call(ctx, reflectOp, args)
	if err != nil {
		return nil, err
	}
	if res.Kind != "success" {
		if profile {
			return nil, nil
		}
		return nil, fmt.Errorf("service refused stdlib/reflect (HTTP %d)", res.Status)
	}
	var o struct{ Value []json.RawMessage }
	if err := json.Unmarshal(res.Outcome, &o); err != nil {
		return nil, fmt.Errorf("%s: invalid member list: %w", reflectOp, err)
	}
	return o.Value, nil
}
