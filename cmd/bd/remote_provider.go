package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/shlex"
	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient"
	"golang.org/x/net/http2"
)

var errUnknownProvider = remoteProblem("unsupported", "unknown provider, run bd remote providers")
var errProvider = remoteProblem("unavailable", "external authentication failed, check the installed provider")
var errTrust = remoteProblem("untrusted", "check the local authentication catalog, permissions, digests and resource policy")

type providerSpec struct {
	ID            string            `json:"id"`
	FreshAccounts bool              `json:"freshAccounts,omitempty"`
	StateDir      string            `json:"stateDir,omitempty"`
	Profile       string            `json:"profile,omitempty"`
	Methods       []string          `json:"methods"`
	Resources     []string          `json:"resources"`
	Issuer        string            `json:"issuer"`
	Endpoint      string            `json:"endpoint"`
	SHA256        string            `json:"sha256"`
	Files         map[string]string `json:"files"`
	dir           string
}

func (p providerSpec) pin() string {
	data, _ := json.Marshal(p)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func validProviderIssuer(raw string) bool {
	issuer, err := url.Parse(raw)
	if err != nil || issuer.Host == "" || issuer.User != nil || issuer.RawQuery != "" || issuer.Fragment != "" {
		return false
	}
	if issuer.Scheme == "https" {
		return true
	}
	// Only the synthetic issuer's exact IPv4 address may use plain HTTP.
	addr, err := netip.ParseAddr(issuer.Hostname())
	return issuer.Scheme == "http" && err == nil && addr == netip.AddrFrom4([4]byte{127, 0, 0, 1})
}

func providerCatalog() ([]providerSpec, error) {
	if config.IsDotenvKey("HOME") || config.IsDotenvKey("XDG_CONFIG_HOME") {
		return nil, errTrust
	}
	root, err := config.UserConfigDir()
	if err != nil || !filepath.IsAbs(root) {
		return nil, errTrust
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return nil, errTrust
	}
	file := ""
	var info os.FileInfo
	for _, candidate := range []string{filepath.Join(root, "bd", "authn.json"), filepath.Join(home, ".config", "bd", "authn.json")} {
		if candidate == file {
			continue
		}
		st, statErr := os.Lstat(candidate)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return nil, errTrust
		}
		if file != "" && !os.SameFile(info, st) {
			return nil, remoteProblem("conflict", "found two authentication catalogs, keep only one")
		}
		file, info = candidate, st
	}
	if file == "" {
		return nil, nil
	}
	dir := filepath.Dir(file)
	if !info.Mode().IsRegular() || !providerOwner(info) || info.Mode().Perm()&0077 != 0 || info.Size() > 1<<20 {
		return nil, errTrust
	}
	if parent, err := os.Lstat(dir); err != nil || !parent.IsDir() || !providerOwner(parent) || parent.Mode().Perm()&0022 != 0 {
		return nil, errTrust
	}
	f, err := openPersonalFile(file)
	if err != nil {
		return nil, errTrust
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, errTrust
	}
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return nil, errTrust
	}
	var entries []providerSpec
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&entries) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errTrust
	}
	seen := map[string]bool{}
	for i := range entries {
		p := &entries[i]
		if (p.Profile != "" && p.Profile != "private" && p.Profile != "c0") || p.ID == "linked-bearer" || !personalName.MatchString(p.ID) || seen[p.ID] || len(p.Methods) == 0 || len(p.Resources) == 0 {
			return nil, errTrust
		}
		seen[p.ID] = true
		p.dir = dir
		for _, method := range p.Methods {
			if !slices.Contains([]string{"machine", "provision", "browser", "device"}, method) {
				return nil, errTrust
			}
			if (method != "provision" || p.Issuer != "") && !validProviderIssuer(p.Issuer) {
				return nil, errTrust
			}
		}
	}
	return entries, nil
}

func installedProvider(id, resource, pin string) (providerSpec, error) {
	entries, err := providerCatalog()
	if err != nil {
		return providerSpec{}, err
	}
	for _, p := range entries {
		if p.ID == id {
			if !slices.Contains(p.Resources, resource) || pin != "" && p.pin() != pin {
				return providerSpec{}, errTrust
			}
			return p, nil
		}
	}
	return providerSpec{}, errUnknownProvider
}

// Copy and hash the same open file in one pass. The private launch tree
// mirrors absolute paths so a script can locate pinned sibling resources.
func snapshotProviderFile(root, path, digest string, mode os.FileMode) (string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || len(digest) != 64 {
		return "", errTrust
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", errTrust
	}
	dir, err := os.OpenRoot(filepath.Dir(real))
	if err != nil {
		return "", errTrust
	}
	defer func() { _ = dir.Close() }()
	f, err := dir.Open(filepath.Base(real))
	if err != nil {
		return "", errTrust
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 {
		return "", errTrust
	}
	tree, err := os.OpenRoot(root)
	if err != nil {
		return "", errTrust
	}
	defer func() { _ = tree.Close() }()
	dst := strings.TrimPrefix(path, "/")
	if tree.MkdirAll(filepath.Dir(dst), 0700) != nil {
		return "", errTrust
	}
	out, err := tree.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", errTrust
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), f)
	if out.Close() != nil || err != nil || fmt.Sprintf("%x", h.Sum(nil)) != digest || tree.Chmod(dst, mode) != nil {
		return "", errTrust
	}
	return filepath.Join(root, dst), nil
}

type privateSession struct {
	methods     []string
	canIdentify bool
	origin      string
	conn        *http2.ClientConn
	close       func()
}

func (s *privateSession) request(ctx context.Context, path string, args any, out any) error {
	// Bound each exchange independently. Reading terminal input between
	// describe and login must not consume the next exchange's budget.
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	method := http.MethodGet
	var body []byte
	if args != nil {
		method = http.MethodPost
		var err error
		body, err = json.Marshal(map[string]any{"arguments": args})
		if err != nil {
			return errProvider
		}
	}
	// RoundTrip is bound to this inherited socket. No DNS, redirects,
	// proxies, HTTP tracing or automatic retries.
	req, err := http.NewRequestWithContext(ctx, method, s.origin+"/"+path, bytes.NewReader(body))
	if err != nil {
		return errProvider
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	res, err := s.conn.RoundTrip(req)
	if err != nil {
		return errProvider
	}
	defer func() { _ = res.Body.Close() }()
	media, _, parseErr := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if res.StatusCode != http.StatusOK || parseErr != nil || media != "application/json" {
		return errProvider
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
	if err != nil || len(data) > 1<<20 || json.Unmarshal(data, out) != nil {
		return errProvider
	}
	return nil
}

// Only project recognized categories. Provider text, flow handles and
// issuer responses must never become client diagnostics.
func providerFault(kind string, payload json.RawMessage) error {
	var fault struct{ Code, Kind string }
	_ = json.Unmarshal(payload, &fault)
	if fault.Code == "" {
		fault.Code = fault.Kind
	}
	switch fault.Code {
	case "unavailable", "credentialUnavailable":
		return remoteProblem("unavailable", "provider credential is unavailable")
	case "interactionRequired":
		return remoteProblem("unsupported", "provider requires an interactive login")
	case "unsupported", "unsupportedMethod":
		return remoteProblem("unsupported", "provider does not support this method")
	case remoteCanceled, "canceled":
		return remoteProblem(remoteCanceled, "provider interaction canceled")
	case "rejected", "credentialRejected":
		return remoteProblem("rejected", "provider rejected the credential")
	case "":
		if kind == "failure" {
			return remoteProblem("rejected", "provider refused the request")
		}
	}
	return errProvider
}

func (s *privateSession) call(ctx context.Context, op string, args any, out any) error {
	var result struct {
		Outcome struct {
			Kind         string
			Value        json.RawMessage
			Error, Fault json.RawMessage
		}
	}
	if err := s.request(ctx, "sys/packages/authn/"+op+"/-/call", args, &result); err != nil {
		return err
	}
	switch result.Outcome.Kind {
	case "failure":
		return providerFault("failure", result.Outcome.Error)
	case "fault":
		return providerFault("fault", result.Outcome.Fault)
	}
	if result.Outcome.Kind != "success" || json.Unmarshal(result.Outcome.Value, out) != nil {
		return errProvider
	}
	return nil
}

var authnSignatures = map[string]string{
	"describe":      "resource:Offer",
	"login":         "resource,input,issuer?,previousAccount?:LoginStep",
	"authorize":     "target,method,proofUri,rejection?:Authorization",
	"identity":      "target:Identity",
	"logout":        "target,revoke?:LogoutResult",
	"continueLogin": "flow:LoginStep",
	"cancelLogin":   "flow:Receipt",
}

func (s *privateSession) verify(ctx context.Context, p providerSpec, resource string) error {
	s.origin = "http://stdio.invalid"
	if strings.HasPrefix(p.Endpoint, "pipe:") {
		s.origin = "http://usp.invalid"
	}
	type capabilities struct {
		Basis map[string]map[string]json.RawMessage
	}
	var caps capabilities
	switch p.Profile {
	case "", "private":
		var envelope struct{ Body capabilities }
		if err := s.request(ctx, "sys/capabilities", nil, &envelope); err != nil {
			return err
		}
		caps = envelope.Body
	case "c0":
		var root struct {
			Version string
			Links   struct{ ServiceMeta string }
		}
		if err := s.request(ctx, "", nil, &root); err != nil {
			return err
		}
		if root.Version != "0.2.3-rc.7.0" || root.Links.ServiceMeta != s.origin+"/-/capabilities" {
			return errTrust
		}
		if err := s.request(ctx, "-/capabilities", nil, &caps); err != nil {
			return err
		}
	default:
		return errTrust
	}
	if caps.Basis["call"] == nil || len(caps.Basis["call"]) != 0 || caps.Basis["operations"] == nil {
		return errTrust
	}
	var ops []struct {
		ID   struct{ ID string }
		Body struct {
			PackageAuthority struct{ ID, Rev string }
			Signature        struct {
				Parameters []string
				Result     string
			}
		}
	}
	if err := s.request(ctx, "-/operations", nil, &ops); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, op := range ops {
		name, ok := strings.CutPrefix(op.ID.ID, "sys/packages/authn/")
		if !ok {
			continue
		}
		if name == "feedback" {
			// Nonce feedback is outside the supported provider profile.
			continue
		}
		a, sig := op.Body.PackageAuthority, op.Body.Signature
		want, known := authnSignatures[name]
		params, result, _ := strings.Cut(want, ":")
		if !known || seen[name] || a.ID != "authn" || a.Rev != "0.1.0" || !slices.Equal(sig.Parameters, strings.Split(params, ",")) || sig.Result != result {
			return errTrust
		}
		seen[name] = true
	}
	for op := range authnSignatures {
		if !seen[op] {
			return errTrust
		}
	}
	var offer struct {
		Methods                              []string
		CanIdentify, AcceptsNonce, CanRevoke *bool
	}
	if err := s.call(ctx, "describe", map[string]string{"resource": resource}, &offer); err != nil {
		return err
	}
	if offer.CanIdentify == nil || offer.CanRevoke == nil || offer.AcceptsNonce == nil || *offer.AcceptsNonce || *offer.CanRevoke {
		return errTrust
	}
	for i, m := range offer.Methods {
		if !slices.Contains(p.Methods, m) || slices.Contains(offer.Methods[:i], m) {
			return errTrust
		}
	}
	s.methods = offer.Methods
	s.canIdentify = *offer.CanIdentify
	return nil
}

// verifiedProviderLaunch contains only local catalog values. Service data
// may rule out a launch, but cannot supply the executable or its arguments.
type verifiedProviderLaunch struct {
	executable string
	argv0      string
	root       string
	args       []string
	pipe       bool
	dir        string
}

func (p providerSpec) verifiedLaunch(resource string) (verifiedProviderLaunch, error) {
	scheme, command, ok := strings.Cut(p.Endpoint, ":")
	if !ok || strings.ContainsAny(command, "\x00\r\n") || (scheme != "pipe" && scheme != "stdio") || !slices.Contains(p.Resources, resource) {
		return verifiedProviderLaunch{}, errTrust
	}
	argv, err := shlex.Split(command)
	if err != nil || len(argv) == 0 {
		return verifiedProviderLaunch{}, errTrust
	}
	root, err := os.MkdirTemp(p.dir, ".launch-")
	if err != nil {
		return verifiedProviderLaunch{}, errTrust
	}
	launch := verifiedProviderLaunch{argv0: argv[0], args: argv[1:], pipe: scheme == "pipe", dir: p.dir, root: root}
	ok = false
	defer func() {
		if !ok {
			launch.cleanup()
		}
	}()
	launch.executable, err = snapshotProviderFile(root, argv[0], p.SHA256, 0500)
	if err != nil {
		return verifiedProviderLaunch{}, err
	}
	for file, digest := range p.Files {
		if _, err = snapshotProviderFile(root, file, digest, 0400); err != nil {
			return verifiedProviderLaunch{}, err
		}
	}
	// An interpreter must start with a pinned script, optionally after
	// the Python isolation switch. No command strings or module lookup.
	if len(launch.args) > 0 {
		script := launch.args[0]
		if script == "-I" && len(launch.args) > 1 {
			script = launch.args[1]
		}
		if _, pinned := p.Files[script]; !pinned {
			return verifiedProviderLaunch{}, errTrust
		}
	}
	for i, arg := range launch.args {
		if _, pinned := p.Files[arg]; pinned {
			launch.args[i] = filepath.Join(root, arg)
		} else if filepath.IsAbs(arg) {
			if info, statErr := os.Lstat(arg); arg != p.StateDir || filepath.Clean(arg) != arg || statErr != nil || !info.IsDir() || !providerOwner(info) || info.Mode().Perm()&0077 != 0 {
				return verifiedProviderLaunch{}, errTrust
			}
		} else if arg != p.Issuer && !(i == 0 && arg == "-I") && !json.Valid([]byte(arg)) {
			return verifiedProviderLaunch{}, errTrust
		}
	}
	ok = true
	return launch, nil
}

func (launch verifiedProviderLaunch) cleanup() {
	if err := os.RemoveAll(launch.root); err != nil {
		fmt.Fprintln(os.Stderr, "Warning: failed to remove the private provider snapshot")
	}
}

func (p providerSpec) open(ctx context.Context, resource string) (*privateSession, error) {
	launch, err := p.verifiedLaunch(resource)
	if err != nil {
		return nil, err
	}
	conn, reap, err := launch.startProvider(ctx)
	if err != nil {
		launch.cleanup()
		return nil, err
	}
	stop := func() {
		reap()
		launch.cleanup()
	}
	tr := &http2.Transport{DisableCompression: true}
	cc, err := tr.NewClientConn(conn)
	if err != nil {
		stop()
		return nil, errProvider
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		stop()
		return nil, errProvider
	}
	s := &privateSession{conn: cc, close: stop}
	if err := s.verify(ctx, p, resource); err != nil {
		stop()
		return nil, err
	}
	return s, nil
}

func (a remoteAccount) invoke(ctx context.Context, resource, op string, args map[string]any, result any) error {
	if a.Pin == "" || a.Handle == "" {
		return errTrust
	}
	p, err := installedProvider(a.Provider, resource, a.Pin)
	if err != nil {
		return err
	}
	s, err := p.open(ctx, resource)
	if err != nil {
		return err
	}
	defer s.close()
	args["target"] = map[string]string{"resource": resource, "account": a.Handle}
	id, identity := result.(*providerIdentity)
	if identity && !s.canIdentify {
		id.Kind = "unknown"
		return nil
	}
	if err := s.call(ctx, op, args, result); err != nil {
		return err
	}
	if identity && id.Kind == "identified" && (p.Issuer == "" || id.Issuer != p.Issuer || !id.valid()) {
		return errTrust
	}
	return nil
}

func (a remoteAccount) authorize(resource string, req *http.Request) (string, error) {
	var resp struct {
		Attempt      string
		Presentation struct{ Kind, Token string }
		ExpiresAt    string
	}
	u := *req.URL
	u.User = nil
	u.Fragment, u.RawQuery, u.ForceQuery = "", "", false
	if err := a.invoke(req.Context(), resource, "authorize", map[string]any{"method": req.Method, "proofUri": u.String()}, &resp); err != nil {
		return "", err
	}
	if resp.ExpiresAt != "" {
		expiry, err := time.Parse(time.RFC3339, resp.ExpiresAt)
		if err != nil || !expiry.After(time.Now()) {
			return "", errProvider
		}
	}
	if resp.Attempt == "" || resp.Presentation.Kind != "bearer" || checkBearer(resp.Presentation.Token) != nil {
		return "", errProvider
	}
	return resp.Presentation.Token, nil
}

// private login state contains provider references only. Bearer secrets
// stay with the provider and are requested again for each transmission.
func externalBearer(base *url.URL) func(*http.Request) (string, error) {
	sel := selectedLogin.Load()
	if sel == nil || sel.external == nil {
		return nil
	}
	return func(req *http.Request) (string, error) {
		scope, err := httpclient.LoginScope(base)
		if err != nil || scope != sel.scope {
			return "", errTrust
		}
		return sel.external.authorize(scope, req)
	}
}

func (p providerSpec) login(ctx context.Context, cmd *cobra.Command, scope, method string) (remoteAccount, error) {
	var account remoteAccount
	s, err := p.open(ctx, scope)
	if err != nil {
		return account, err
	}
	defer s.close()
	if !slices.Contains(s.methods, method) {
		return account, remoteProblem("unsupported", "provider does not offer this method for the selected service")
	}
	input := map[string]string{"kind": method}
	if method == "provision" {
		stdin, _ := cmd.Flags().GetBool("with-token")
		token, err := readLoginToken(cmd, stdin)
		if err != nil {
			return account, err
		}
		if err := checkBearer(token); err != nil {
			return account, err
		}
		input["token"] = token
	}
	args := map[string]any{"input": input, "resource": scope}
	if p.Issuer != "" {
		args["issuer"] = p.Issuer
	}
	var result struct{ Kind, Account, Flow string }
	if err := s.call(ctx, "login", args, &result); err != nil {
		return account, err
	}
	if result.Kind == "pending" && result.Flow != "" {
		var receipt struct{ Accepted bool }
		if err := s.call(ctx, "cancelLogin", map[string]string{"flow": result.Flow}, &receipt); err != nil || !receipt.Accepted {
			return account, remoteProblem("unavailable", "provider did not confirm cancellation of pending login")
		}
		return account, remoteProblem("unsupported", "this client requires a provider that completes interaction locally")
	}
	if result.Kind != "complete" || result.Account == "" || len(result.Account) > 1024 {
		return account, errProvider
	}
	return remoteAccount{Provider: p.ID, Handle: result.Account, Pin: p.pin()}, nil
}

// A login book cannot establish whether another client uses this handle.
// Only an explicit promise from the original, still-pinned installation
// permits automatic removal. Explicit user logout is a separate operation.
func (a remoteAccount) mayDiscard(scope string) bool {
	if a.Provider == "" || a.Handle == "" || a.Pin == "" {
		return false
	}
	p, err := installedProvider(a.Provider, scope, a.Pin)
	return err == nil && p.FreshAccounts
}

func (a remoteAccount) logout(ctx context.Context, scope string, revoke bool) error {
	var result struct {
		Removed    bool
		Revocation string
	}
	if err := a.invoke(ctx, scope, "logout", map[string]any{"revoke": revoke}, &result); err != nil {
		return err
	}
	if !result.Removed || !slices.Contains([]string{"notRequested", "unsupported"}, result.Revocation) {
		return errProvider
	}
	return nil
}

func selectProvider(cmd *cobra.Command, entry config.NamedRemote, scope string) (*providerSpec, string, error) {
	provider, _ := cmd.Flags().GetString("provider")
	explicit := cmd.Flags().Changed("provider")
	if !explicit && entry.Provider != "" {
		provider = entry.Provider
	}
	browser, _ := cmd.Flags().GetBool("browser")
	device, _ := cmd.Flags().GetBool("device")
	if (provider == "bearer" && !explicit && entry.Provider == "") || provider == "linked-bearer" {
		if browser || device {
			return nil, "", remoteProblem("unsupported", "browser and device authorization are unsupported by bearer")
		}
		return nil, "", nil
	}
	p, err := installedProvider(provider, scope, "")
	if err != nil {
		if provider == "bearer" && entry.Provider == "" && errors.Is(err, errUnknownProvider) {
			// --token-env explicitly selects the linked environment source.
			// Do not prompt or touch the keyring for a missing external program.
			if cmd.Flags().Changed("token-env") {
				return nil, "", nil
			}
			return nil, "", remoteProblem("unsupported", "external bearer is not installed, use --provider linked-bearer for built-in login")
		}
		return nil, "", err
	}
	method := "provision"
	switch {
	case browser:
		method = "browser"
	case device:
		method = "device"
	case cmd.Flags().Changed("token-env"):
		return nil, "", remoteProblem("unsupported", "use --with-token with the external provisioning provider")
	case !cmd.Flags().Changed("with-token") && slices.Equal(p.Methods, []string{"machine"}):
		method = "machine"
	}
	if !slices.Contains(p.Methods, method) {
		return nil, "", remoteProblem("unsupported", "choose an installed method explicitly")
	}
	return &p, method, nil
}
