package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/steveyegge/beads/internal/bdproute"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// The commands that are not about issues, in a workspace connected to a
// native BDP service (gastownhall/bdp#810): key-value data, memories,
// comments, labels, versions and ping. Each is one request, sent as the
// operation it stands for where the service reflects it, and otherwise as
// the primitive that operation is a thin face of. Each prints through the
// native command's printer, so text and --json keep their native shape.
//
// In every other workspace these commands run as they always have.

// bdpWorkspace is a workspace connected to a native BDP service, as one of
// these commands uses it.
type bdpWorkspace struct {
	command   string
	conn      *httpclient.Conn
	serverURL string
	rec       routedProfileRecord
	profile   bdproute.Profile
	// reread says the record was read from the service in this run.
	reread bool
}

// bdpNativeTarget is the native BDP service the workspace is connected
// to. ok is false for every other workspace. It is a variable so a test
// can stand a service in for the workspace's.
var bdpNativeTarget = func() (target httpclient.Target, ok bool) {
	beadsDir := resolveInitBeadsDir()
	if beadsDir == "" {
		return target, false
	}
	target, err := httpclient.LoadTarget(beadsDir)
	if err != nil || target.Protocol != string(wire.ProtocolBDP) || !target.V0NotOffered {
		return target, false
	}
	return target, true
}

// openBDPWorkspace opens the workspace for command when it is connected to
// a native BDP service. ws is nil for every other workspace, and the
// command then runs as it always has.
func openBDPWorkspace(command string) (ws *bdpWorkspace, err error) {
	target, ok := bdpNativeTarget()
	if !ok {
		return nil, nil
	}
	return openBDPWorkspaceAt(command, target)
}

// openBDPWorkspaceAt opens the connection and the stored record of what
// the service offers, as routedRun does.
func openBDPWorkspaceAt(command string, target httpclient.Target) (*bdpWorkspace, error) {
	serverURL := target.String()
	bdpAnswerScope = serverURL
	target.ExpectProjectID = ""
	target.V0NotOffered = false
	conn, err := httpclient.Dial(target, httpclient.DialOptions{
		UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix,
	})
	if err != nil {
		return nil, bdpLocalError("%v", err)
	}
	ws := &bdpWorkspace{command: command, conn: conn, serverURL: serverURL}
	rec, ok := loadRoutedProfile(serverURL)
	if !ok {
		if rec, err = discoverRoutedProfile(context.Background(), conn, serverURL); err != nil {
			return nil, bdpLocalError("reading what %s offers: %v", serverURL, err)
		}
		saveRoutedProfile(rec)
		ws.reread = true
	}
	ws.rec, ws.profile = rec, rec.profile()
	return ws, nil
}

// refresh reads the service again, once, when the record is old. It
// reports whether the profile may have changed.
func (ws *bdpWorkspace) refresh(ctx context.Context) bool {
	if ws.reread {
		return false
	}
	ws.reread = true
	rec, ok := routedReread(ctx, ws.conn, ws.serverURL, ws.rec)
	if ok {
		ws.rec, ws.profile = rec, rec.profile()
	}
	return ok
}

// refuse says why bd sends nothing, and exits 3.
func (ws *bdpWorkspace) refuse(reasons ...string) error {
	fmt.Fprintf(os.Stderr, "Error: bd %s cannot be sent to the BDP service at %s as one request:\n", ws.command, ws.serverURL)
	for _, r := range reasons {
		fmt.Fprintf(os.Stderr, "  %s\n", r)
	}
	return &exitError{Code: bdpExitNotSupported}
}

// pick is how the command is sent: the operation op of package pkg where
// the service reflects it, else primitive. When the record says the
// service offers neither, an old record is read again before bd refuses.
func (ws *bdpWorkspace) pick(ctx context.Context, pkg, op, primitive string) (bdproute.Carrier, error) {
	c, refusal := bdproute.PickCarrier(ws.profile, pkg, op, primitive)
	if refusal != "" && ws.refresh(ctx) {
		c, refusal = bdproute.PickCarrier(ws.profile, pkg, op, primitive)
	}
	if refusal != "" {
		return c, ws.refuse(refusal)
	}
	return c, nil
}

// annotationFilter is bdproute.AnnotationFilter, with the same second look
// at an old record before bd refuses.
func (ws *bdpWorkspace) annotationFilter(ctx context.Context, typ, target string) ([]bdproute.Condition, error) {
	where, err := bdproute.AnnotationFilter(ws.profile, typ, target)
	if err != nil && ws.refresh(ctx) {
		where, err = bdproute.AnnotationFilter(ws.profile, typ, target)
	}
	var needs *bdproute.NeedsError
	if errors.As(err, &needs) {
		return nil, ws.refuse(needs.Error())
	}
	if err != nil {
		return nil, bdpLocalError("%v", err)
	}
	return where, nil
}

// mode is how a service's Problem is printed: as JSON under --json.
func (ws *bdpWorkspace) mode() string {
	if jsonOutput {
		return "json"
	}
	return "text"
}

// problem prints the service's refusal and picks the exit code. A refusal
// that says the service does not offer what the record promised drops the
// record.
func (ws *bdpWorkspace) problem(what string, status int, problem json.RawMessage) error {
	err := bdpReportProblem(os.Stdout, ws.mode(), what, ws.serverURL, status, problem)
	var exit *exitError
	if errors.As(err, &exit) && exit.Code == bdpExitNotSupported {
		dropRoutedProfile(ws.serverURL)
	}
	return err
}

// bdpListAllPages bounds how far listAll follows a cursor.
const bdpListAllPages = 1000

// bdpResource is the part of a resource these commands read.
type bdpResource struct {
	ID struct {
		ID  string `json:"id"`
		Rev string `json:"rev"`
	} `json:"id"`
	Type       json.RawMessage            `json:"type"`
	Body       map[string]json.RawMessage `json:"body"`
	Provenance struct {
		Principals []struct {
			ID          string `json:"id"`
			DisplayName string `json:"displayName"`
		} `json:"principals"`
		CommittedAt string `json:"committedAt"`
		Message     string `json:"message"`
	} `json:"provenance"`
	CreatedAt string `json:"createdAt"`
}

// text is the string member name of the body, or "".
func (r bdpResource) text(name string) string {
	var s string
	_ = json.Unmarshal(r.Body[name], &s)
	return s
}

// actor names who wrote the revision: the first principal's display name,
// else its id, else "".
func (r bdpResource) actor() string {
	for _, p := range r.Provenance.Principals {
		if p.DisplayName != "" {
			return p.DisplayName
		}
		if p.ID != "" {
			return p.ID
		}
	}
	return ""
}

// readPages reads a paged answer to its end: first is the first request,
// and next is the request that continues after a cursor. These commands
// natively print a whole set, in shapes with no place for a cursor, and a
// continued read is the same read: the cursor carries the selection.
func (ws *bdpWorkspace) readPages(what string, first func() (*wire.ListResult, error), next func(cursor string) (*wire.ListResult, error)) ([]bdpResource, error) {
	var all []bdpResource
	read := first
	for page := 0; ; page++ {
		if page == bdpListAllPages {
			return nil, bdpLocalError("%s at %s did not end within %d pages", what, ws.serverURL, bdpListAllPages)
		}
		res, err := read()
		if err != nil {
			return nil, bdpLocalError("%v", err)
		}
		if res.Page == nil {
			return nil, ws.problem(what, res.Status, res.Problem)
		}
		var p struct {
			Items  []bdpResource `json:"items"`
			Cursor string        `json:"cursor"`
		}
		if err := json.Unmarshal(res.Page, &p); err != nil {
			return nil, bdpLocalError("%s at %s did not answer with a page: %v", what, ws.serverURL, err)
		}
		all = append(all, p.Items...)
		if p.Cursor == "" {
			return all, nil
		}
		cursor := p.Cursor
		read = func() (*wire.ListResult, error) { return next(cursor) }
	}
}

// listAll lists every resource the filter selects.
func (ws *bdpWorkspace) listAll(ctx context.Context, where []bdproute.Condition) ([]bdpResource, error) {
	filter, _ := json.Marshal(where)
	return ws.readPages("list",
		func() (*wire.ListResult, error) { return ws.conn.List(ctx, wire.ListParams{Where: filter}) },
		func(cursor string) (*wire.ListResult, error) {
			return ws.conn.List(ctx, wire.ListParams{After: cursor})
		})
}

// call calls the operation and decodes its value into out. gone reports a
// not-found failure, which the reads and the removals treat as "nothing
// there".
func (ws *bdpWorkspace) call(ctx context.Context, op string, args []wire.CallArgument, out any) (gone bool, err error) {
	return ws.callOp(ctx, op, args, out, true)
}

// callWrite is call for an operation that stores something: a not-found
// or removed answer is a refusal there, never "nothing there".
func (ws *bdpWorkspace) callWrite(ctx context.Context, op string, args []wire.CallArgument, out any) error {
	_, err := ws.callOp(ctx, op, args, out, false)
	return err
}

func (ws *bdpWorkspace) callOp(ctx context.Context, op string, args []wire.CallArgument, out any, missingOK bool) (gone bool, err error) {
	path := wire.PackagesPath + op
	res, cerr := ws.conn.Call(ctx, path, args)
	if cerr != nil {
		return false, bdpLocalError("%v", cerr)
	}
	if res.Problem != nil {
		// Not there, or removed: one answer for bd. The code tells a
		// resource that is not there from an operation that is not there,
		// which is a bare 404 too.
		var p struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(res.Problem, &p)
		if missingOK && ((res.Status == 404 && (!res.NotOffered || p.Code == "resource-not-found")) || res.Status == 410) {
			return true, nil
		}
		return false, ws.problem(op, res.Status, res.Problem)
	}
	if res.Kind != "success" {
		var o struct {
			Problem json.RawMessage `json:"problem"`
			Error   json.RawMessage `json:"error"`
		}
		_ = json.Unmarshal(res.Outcome, &o)
		var p struct {
			Status int `json:"status"`
		}
		if o.Problem != nil && json.Unmarshal(o.Problem, &p) == nil {
			if missingOK && (p.Status == 404 || p.Status == 410) {
				return true, nil
			}
			return false, ws.problem(op, p.Status, o.Problem)
		}
		return false, bdpLocalError("%s at %s did not succeed: %s", op, ws.serverURL, res.Outcome)
	}
	if out == nil {
		return false, nil
	}
	var o struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(res.Outcome, &o); err != nil || json.Unmarshal(o.Value, out) != nil {
		return false, bdpLocalError("%s at %s answered a value bd cannot read: %s", op, ws.serverURL, res.Outcome)
	}
	return false, nil
}

// writeBody is the body of a create or a put: the type, as a plain type
// path, and the resource's own body.
func writeBody(typ string, body map[string]any) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"type": typ, "body": body})
	return raw
}

// written reads a write's answer. It returns the service's Problem as the
// command's error, except a 404, which the caller decides about.
func (ws *bdpWorkspace) written(what string, res *wire.WriteResult, err error) (status int, failed error) {
	if err != nil {
		return 0, bdpLocalError("%v", err)
	}
	if res.Problem != nil && res.Status != 404 && res.Status != 410 {
		return res.Status, ws.problem(what, res.Status, res.Problem)
	}
	return res.Status, nil
}
