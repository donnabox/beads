package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"
	"github.com/zalando/go-keyring"
	"golang.org/x/term"

	"github.com/steveyegge/beads/internal/atomicfile"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/lockfile"
)

// The resource address never includes an identity. Only the user selects
// the account. The keyring address is independent of the remote's name.
type remoteAccount struct {
	Env string `json:"token_env,omitempty"`
}
type remoteLogins struct {
	Default  string                   `json:"default,omitempty"`
	Accounts map[string]remoteAccount `json:"accounts"`
}
type loginBook struct {
	Version int                      `json:"version"`
	Scopes  map[string]*remoteLogins `json:"scopes"`
}
type loginSelection struct {
	scope, account string
	candidate      string // only for the duration of a login handshake
}

var selectedLogin atomic.Pointer[loginSelection]
var accountLabel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9@._+-]{0,126}$`)
var tokenVariable = regexp.MustCompile(`^BD_TOKEN_[A-Z0-9_]+$`)

func loginScope(u *url.URL) (string, error) {
	if u == nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" || u.RawQuery != "" || u.ForceQuery || u.RawPath != "" || strings.ContainsAny(u.Path, "\\%") || strings.Contains(u.Path, "//") {
		return "", fmt.Errorf("login requires an HTTP(S) base URL without credentials, query or ambiguous path")
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return "", fmt.Errorf("login URL must not contain dot segments")
		}
	}
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	return (&url.URL{Scheme: u.Scheme, Host: net.JoinHostPort(host, port), Path: strings.TrimSuffix(u.Path, "/")}).String(), nil
}

func loginFile() (string, error) {
	file, err := config.UserConfigYamlPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(file), "auth.json"), nil
}

func loadLoginBook(file string) (loginBook, error) {
	b := loginBook{Version: 1, Scopes: map[string]*remoteLogins{}}
	data, err := os.ReadFile(file) // #nosec G304 -- fixed auth.json under the personal config directory
	if errors.Is(err, os.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return b, err
	}
	var saved loginBook
	if json.Unmarshal(data, &saved) != nil || saved.Version != 1 || saved.Scopes == nil {
		return b, fmt.Errorf("invalid bd auth.json, restore the user authentication file")
	}
	for _, row := range saved.Scopes {
		if row == nil || row.Accounts == nil {
			return b, fmt.Errorf("invalid bd auth.json account list")
		}
	}
	return saved, nil
}

func (b loginBook) save(file string) error {
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(file, append(data, '\n'), 0600)
}

func keyringService(scope string) string {
	return fmt.Sprintf("bd.http.%x", sha256.Sum256([]byte(scope)))
}
func checkBearer(s string) error {
	if s == "" || len(s) > 65536 || strings.IndexFunc(s, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return fmt.Errorf("expected one non-empty bearer token without whitespace")
	}
	return nil
}

func (a remoteAccount) token(scope, name string) (string, error) {
	if !accountLabel.MatchString(name) {
		return "", fmt.Errorf("invalid account label")
	}
	var token string
	if a.Env != "" {
		if !tokenVariable.MatchString(a.Env) {
			return "", fmt.Errorf("expected a token variable named BD_TOKEN_ followed by uppercase letters, digits or underscores")
		}
		token = config.PrivateGetenv(a.Env)
		if token == "" {
			return "", fmt.Errorf("account %q requires %s in the caller's environment", name, a.Env)
		}
	} else {
		var err error
		token, err = keyring.Get(keyringService(scope), name)
		if err != nil {
			return "", fmt.Errorf("cannot read account %q from the OS keyring, unlock it or run bd login again", name)
		}
	}
	if err := checkBearer(token); err != nil {
		return "", err
	}
	return token, nil
}

// Snapshot the identity when constructing a provider. A refresh must never
// switch accounts or fall through to a legacy host-wide token.
func personalBearer(base *url.URL) func() (string, error) {
	fail := func(err error) func() (string, error) { return func() (string, error) { return "", err } }
	file, err := loginFile()
	if err != nil {
		return fail(err)
	}
	book, err := loadLoginBook(file)
	if err != nil {
		return fail(err)
	}
	sel := selectedLogin.Load()
	if len(book.Scopes) == 0 && sel == nil {
		return nil
	}
	scope, err := loginScope(base)
	if err != nil {
		return fail(err)
	}
	logins := book.Scopes[scope]
	name := ""
	if sel != nil {
		if sel.scope != scope {
			return fail(fmt.Errorf("selected login does not match this service URL"))
		}
		if sel.candidate != "" {
			return func() (string, error) { return sel.candidate, nil }
		}
		name = sel.account
	}
	if name == "" && logins != nil {
		name = logins.Default
	}
	if name == "" {
		return nil
	}
	if logins != nil {
		if account, ok := logins.Accounts[name]; ok {
			return func() (string, error) { return account.token(scope, name) }
		}
	}
	return fail(fmt.Errorf("no login for account %q at this endpoint, run bd login again", name))
}

// Probe before changing the saved selection. Remote error bodies and
// headers may contain the submitted secret, so report only local guidance.
func verifyLogin(target httpclient.Target, scope, token string) error {
	prior := selectedLogin.Swap(&loginSelection{scope: scope, candidate: token})
	defer selectedLogin.Store(prior)
	probe := remoteProbe{target: target}
	if err := probe.verify(target.Protocol, target.Protocol != "", ""); err != nil {
		return fmt.Errorf("login check failed at %s, check the token, service URL, TLS and project pin", scope)
	}
	return nil
}

// A service can advertise different capabilities for each account.
// Skip the URL-only disk cache on authenticated routes.
func usesPersonalLogin(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && personalBearer(u) != nil
}

func readLoginToken(cmd *cobra.Command, stdin bool) (string, error) {
	if stdin {
		data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 65539))
		if err != nil {
			return "", fmt.Errorf("cannot read token from stdin")
		}
		return strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r"), nil
	}
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", fmt.Errorf("use --with-token to read a bearer from stdin or --token-env BD_TOKEN_NAME")
	}
	fmt.Fprint(cmd.ErrOrStderr(), "Bearer token (hidden): ")
	data, err := term.ReadPassword(fd)
	fmt.Fprintln(cmd.ErrOrStderr())
	if err != nil {
		return "", fmt.Errorf("cannot read token from terminal")
	}
	return string(data), nil
}

func init() {
	auth := &cobra.Command{Use: "auth", Short: "Inspect and switch HTTP accounts", GroupID: "setup"}
	for _, op := range []struct{ name, help string }{
		{"login", "Save a bearer login for a remote or HTTP(S) base URL"},
		{"logout", "Remove a local login for this URL and account"},
		{"discover", "Inspect public OAuth resource metadata without signing in"},
		{"status", "Show local account selection without reading secrets"},
		{"switch", "Select a saved account for a remote or URL"},
	} {
		c := &cobra.Command{Use: op.name + " NAME_OR_URL", Short: op.help, Args: cobra.ExactArgs(1), Annotations: map[string]string{skipStoreAnnotation: "1"}, SilenceUsage: true, SilenceErrors: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := runRemoteAuth(cmd, args[0]); err != nil {
					return HandleErrorRespectJSON("%v", err)
				}
				return nil
			}}
		if op.name == "login" || op.name == "switch" {
			c.Flags().String("account", "", "Local account label (required)")
		}
		if op.name == "login" {
			c.Flags().Bool("with-token", false, "Read one bearer from stdin and store in the OS keyring")
			c.Flags().String("token-env", "", "Read the bearer at use time from a BD_TOKEN_ variable")
			c.MarkFlagsMutuallyExclusive("with-token", "token-env")
			c.Long = "Save a login for an existing HTTP remote or a base URL. Use --account LABEL and enter the bearer at the hidden prompt, or select a token source below. Reusing a URL and label updates all callers of that account."
		}
		if op.name == "login" || op.name == "logout" {
			c.GroupID = "setup"
			rootCmd.AddCommand(c)
		} else {
			auth.AddCommand(c)
		}
	}
	rootCmd.AddCommand(auth)
	bdpClassify(bdpClassClient, "", "login", "logout", "auth")
}

func isLoginCommand(path string) bool {
	return path == "login" || path == "logout" || path == "auth" || strings.HasPrefix(path, "auth ")
}

func runRemoteAuth(cmd *cobra.Command, arg string) error {
	op := cmd.Name()
	account, _ := cmd.Flags().GetString("account")
	if (op == "login" || op == "switch") && !accountLabel.MatchString(account) {
		return fmt.Errorf("provide --account LABEL, for example --account personal")
	}
	file, err := loginFile()
	if err != nil {
		return err
	}
	if op != "status" && op != "discover" {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			return err
		}
		lock, err := os.OpenFile(file+".lock", os.O_CREATE|os.O_RDWR, 0600) // #nosec G304 -- fixed user auth lock adjacent to auth.json
		if err != nil {
			return err
		}
		defer lock.Close()
		if err := lockfile.FlockExclusiveNonBlocking(lock); err != nil {
			return fmt.Errorf("cannot lock login settings, retry after other login commands finish: %w", err)
		}
		defer func() { _ = lockfile.FlockUnlock(lock) }()
	}
	r, err := config.LoadPersonalRemotes()
	if err != nil {
		return err
	}
	entry, named := r.Remotes[arg]
	if !named {
		if !strings.Contains(arg, "://") {
			return fmt.Errorf("unknown remote %q, run bd remote list or supply an HTTP(S) URL", arg)
		}
		entry.URL = arg
	}
	target, err := remoteEndpoint(entry)
	if err != nil {
		return err
	}
	if op == "discover" {
		return discoverOAuth(cmd, entry.URL, target)
	}
	if requiresPlaintextConsent(target.BaseURL) {
		return fmt.Errorf("use HTTPS for a saved login outside loopback")
	}
	scope, err := loginScope(target.BaseURL)
	if err != nil {
		return err
	}
	book, err := loadLoginBook(file)
	if err != nil {
		return err
	}
	row := book.Scopes[scope]
	if row == nil {
		row = &remoteLogins{Accounts: map[string]remoteAccount{}}
		book.Scopes[scope] = row
	}
	current := entry.Account
	if current == "" {
		current = row.Default
	}
	switch op {
	case "status":
		account = current
	case "login", "switch":
		source, known := row.Accounts[account]
		if op == "switch" && !known {
			return fmt.Errorf("no saved account %q here, use bd login with --account", account)
		}
		var token string
		if op == "login" {
			source.Env, _ = cmd.Flags().GetString("token-env")
		}
		if op == "login" && source.Env == "" {
			stdin, _ := cmd.Flags().GetBool("with-token")
			token, err = readLoginToken(cmd, stdin)
		} else {
			token, err = source.token(scope, account)
		}
		if err != nil {
			return err
		}
		if err := checkBearer(token); err != nil {
			return err
		}
		if err := verifyLogin(target, scope, token); err != nil {
			return err
		}
		if op == "login" {
			if known && source.Env != "" && row.Accounts[account].Env == "" {
				return fmt.Errorf("log out of the keyring account first or use another label")
			}
			if source.Env == "" {
				if err := keyring.Set(keyringService(scope), account, token); err != nil {
					return fmt.Errorf("cannot save bearer to OS keyring, unlock it or use --token-env BD_TOKEN_NAME")
				}
			}
			row.Accounts[account] = source
		}
		if !named {
			row.Default = account
		}
	case "logout":
		account = current
		source, ok := row.Accounts[account]
		if !ok {
			return fmt.Errorf("no saved login selected for this destination")
		}
		if source.Env == "" {
			if err := keyring.Delete(keyringService(scope), account); err != nil && !errors.Is(err, keyring.ErrNotFound) {
				return fmt.Errorf("cannot remove login from OS keyring")
			}
		}
		delete(row.Accounts, account)
		// Keep the selection after logout. Otherwise a URL login would
		// silently switch to any legacy host credential on the next call.
		if len(row.Accounts) == 0 && row.Default == "" {
			delete(book.Scopes, scope)
		}
	}
	if op != "status" {
		if err := book.save(file); err != nil {
			return err
		}
		if named && op != "logout" {
			entry.Account = account
			r.Remotes[arg] = entry
			if err := r.Save(); err != nil {
				return fmt.Errorf("login saved, selection failed: %w", err)
			}
		}
	}
	labels := make([]string, 0, len(row.Accounts))
	for name := range row.Accounts {
		labels = append(labels, name)
	}
	slices.Sort(labels)
	_, saved := row.Accounts[account]
	if jsonOutput {
		return outputJSON(map[string]any{"url": scope, "account": account, "saved": saved, "accounts": labels})
	}
	if op == "logout" {
		fmt.Printf("Removed local login %s at %s\n", account, scope)
		return nil
	}
	if account == "" {
		fmt.Printf("%s: no account selected (legacy credential lookup)\n", scope)
	} else if !saved {
		fmt.Printf("%s: account %s has no login, use bd login or bd auth switch\n", scope, account)
	} else {
		fmt.Printf("%s: selected account %s (local settings)\n", scope, account)
	}
	if len(labels) > 0 {
		fmt.Println("Saved accounts:", strings.Join(labels, ", "))
	}
	return nil
}

// Inspect only the selected mount. This path never opens the login book,
// invokes a credential provider or follows an advertised issuer.
func discoverOAuth(cmd *cobra.Command, resource string, target httpclient.Target) error {
	u := *target.BaseURL
	if u.Scheme != "https" || u.String() != resource {
		return fmt.Errorf("OAuth discovery requires an exact HTTPS resource URL")
	}
	// Reuse path validation only. OAuth identifier comparison is literal.
	if _, err := loginScope(&u); err != nil {
		return err
	}
	transport, err := httpclient.TransportFor(target)
	if err != nil {
		return err
	}
	const prefix = "/.well-known/oauth-protected-resource"
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	endpoint := "https://" + u.Host + prefix + path
	req, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	client := http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req) // #nosec G704 -- explicit CLI HTTPS destination or personal alias, fixed discovery path, no credentials or redirects
	if err != nil {
		return fmt.Errorf("fetch public OAuth metadata: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("OAuth metadata at %s returned HTTP %d, check the mount and RFC 9728 support", endpoint, resp.StatusCode)
	}
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return fmt.Errorf("expected application/json for OAuth metadata")
	}
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return err
	}
	if len(data) > limit {
		return fmt.Errorf("OAuth metadata exceeds 64 KiB")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		return fmt.Errorf("invalid OAuth metadata JSON")
	}
	var id string
	if json.Unmarshal(fields["resource"], &id) != nil || id != resource {
		return fmt.Errorf("OAuth resource does not exactly match %s, check the mount and trailing slash", resource)
	}
	result := map[string]any{"resource": id}
	for _, k := range []string{"authorization_servers", "scopes_supported", "dpop_signing_alg_values_supported", "dpop_bound_access_tokens_required"} {
		raw, ok := fields[k]
		if !ok {
			continue
		}
		if k == "dpop_bound_access_tokens_required" {
			var required *bool
			if json.Unmarshal(raw, &required) != nil || required == nil {
				return fmt.Errorf("invalid OAuth metadata field %s", k)
			}
			result[k] = *required
			continue
		}
		var values []string
		if json.Unmarshal(raw, &values) != nil || values == nil {
			return fmt.Errorf("invalid OAuth metadata field %s", k)
		}
		for _, v := range values {
			if v == "" {
				return fmt.Errorf("empty value in OAuth metadata field %s", k)
			}
			if k == "authorization_servers" {
				issuer, err := url.Parse(v)
				if err != nil || issuer.Scheme != "https" || issuer.Hostname() == "" || issuer.User != nil || strings.ContainsAny(v, "?#") {
					return fmt.Errorf("expected an HTTPS issuer without user information, query or fragment")
				}
			}
		}
		result[k] = values
	}
	return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
}
