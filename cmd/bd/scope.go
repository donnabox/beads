package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/rc8read"
	"github.com/steveyegge/beads/internal/ui"
)

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use: "operations", Short: "Read the saved BDP operation inventory", GroupID: "setup",
		Args: cobra.NoArgs, Annotations: map[string]string{skipStoreAnnotation: "1"},
		RunE: func(cmd *cobra.Command, _ []string) error { return showSavedDiscovery(cmd) },
	})
	rootCmd.AddCommand(&cobra.Command{
		Use: "scope", Short: "Read the saved BDP service descriptor and capabilities", GroupID: "setup",
		Args: cobra.NoArgs, Annotations: map[string]string{skipStoreAnnotation: "1"},
		RunE: func(cmd *cobra.Command, _ []string) error { return showSavedDiscovery(cmd) },
	})
}

type inventoryTargetKey struct{}
type indexFormatKey struct{}

// activeTarget ignores detached sidecars. An unreadable active backend
// cannot establish that a local command is safe to run.
func activeTarget(cmd *cobra.Command) (*httpclient.Target, error) {
	dir := selectedNoDBBeadsDir(cmd)
	if dir == "" {
		return nil, nil
	}
	cfg, err := configfile.LoadForDiscovery(dir)
	if err != nil {
		return nil, bdpLocalError("reading workspace configuration: %v", err)
	}
	if cfg == nil || cfg.GetBackend() != httpclient.Backend {
		return nil, nil
	}
	target, err := httpclient.LoadTarget(dir)
	if err != nil {
		return nil, bdpLocalError("reading %s: %v", httpclient.TargetFileName, err)
	}
	return &target, nil
}

// Only the current anonymous discriminator reroutes the native types command.
func selectSavedTypes(cmd *cobra.Command) (bool, error) {
	target, err := activeTarget(cmd)
	if err != nil || target == nil || !target.AnonymousBDP {
		return false, err
	}
	cmd.SetContext(context.WithValue(cmd.Context(), inventoryTargetKey{}, *target))
	return true, nil
}

// savedReader keeps the CA but never resolves credentials.
func savedReader(cmd *cobra.Command) (*httpclient.Conn, string, error) {
	target, ok := cmd.Context().Value(inventoryTargetKey{}).(httpclient.Target)
	if !ok {
		t, err := activeTarget(cmd)
		if err != nil {
			return nil, "", err
		}
		if t == nil {
			return nil, "", bdpLocalError("%s requires a saved BDP target, run 'bd connect <url>'", cmd.Name())
		}
		target = *t
	}
	if target.Protocol != string(wire.ProtocolBDP) {
		return nil, "", bdpLocalError("%s requires a saved BDP target, this workspace uses v0", cmd.Name())
	}
	if target.ExpectProjectID != "" {
		return nil, "", bdpLocalError("cannot confirm the saved project pin through BDP discovery")
	}
	conn, err := httpclient.DialWith(target, nil, httpclient.DialOptions{UserAgent: "bd/" + Version + " " + httpclient.WireUserAgentSuffix})
	if err != nil {
		return nil, "", bdpLocalError("connecting to the saved target: %v", err)
	}
	return conn, target.String(), nil
}

func showSavedDiscovery(cmd *cobra.Command) error {
	ctx := cmd.Context()
	conn, server, err := savedReader(cmd)
	if err != nil {
		return err
	}
	format, _ := ctx.Value(indexFormatKey{}).(string)
	terminal := ui.IsTerminal()
	markdown := cmd.Name() == "scope" && (format == "markdown" || terminal && !jsonOutput)
	pair, err := readDiscovery(ctx, conn.Client, nil)
	var headers http.Header
	if err == nil {
		values, _ := ctx.Value(metadataKey{}).(rc8read.RequestMetadata)
		headers, err = pair.policy.Headers(values)
		if err != nil {
			return HandleError("%v", err)
		}
		if (len(headers) > 0 || markdown) && cmd.Name() == "scope" {
			bootstrap := pair.caps
			pair, err = readDiscoveryPair(ctx, conn.Client, headers, markdown, pair.root)
			if err == nil && !rc8read.SameMetadataPolicy(bootstrap, pair.caps) {
				return bdpLocalError("service metadata changed during discovery")
			}
		}
	}
	if err == nil && cmd.Name() != "scope" {
		if format == "" {
			format = "json"
		}
		body, reply, indexErr := conn.Client.Inventory(ctx, rc8read.CurrentVersion, cmd.Name(), headers, format)
		if indexErr == nil {
			data := body
			if format == "markdown" {
				var ok bool
				data, ok = rc8read.IndexFrontMatter(body)
				if !ok {
					return bdpLocalError("invalid BDP Markdown front matter")
				}
			}
			if pair.policy.CheckReply(reply) != nil || !rc8read.ValidInventoryFormat(conn.Client.BaseURL().JoinPath("/").String(), cmd.Name(), pair.caps, data, reply.Values("Link"), format == "jsonl") {
				return bdpLocalError("invalid or incomplete BDP %s inventory", cmd.Name())
			}
			if format == "markdown" && ui.IsTerminal() {
				return renderIndex(os.Stdout, data)
			}
			if format != "json" {
				_, err = os.Stdout.Write(body)
				return err
			}
			_, err = fmt.Fprintf(os.Stdout, "%s\n", body)
			return err
		}
		err = indexErr
		pair.problem = body
	}
	if err != nil {
		var p *wire.ProblemError
		if errors.As(err, &p) && rc8read.ValidDiscoveryProblem(pair.problem, p.Status) {
			return bdpReportProblem(os.Stdout, "raw", cmd.Name(), server, p.Status, pair.problem)
		}
		return bdpLocalError("reading BDP discovery: %v", err)
	}
	if markdown {
		return writeScopeMarkdown(os.Stdout, pair.documents, terminal)
	}
	_, err = fmt.Fprintf(os.Stdout, "{\"service\":%s,\"capabilities\":%s}\n", pair.root, pair.caps)
	return err
}

func writeScopeMarkdown(w io.Writer, documents [2][]byte, terminal bool) error {
	var out strings.Builder
	for i, doc := range documents {
		if !terminal {
			out.Write(doc)
			continue
		}
		if i == 0 {
			out.WriteString("== Service ==\n")
		} else {
			out.WriteString("== Capabilities ==\n")
		}
		for _, r := range string(doc) {
			if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029') {
				fmt.Fprintf(&out, "\\u%04x", r)
			} else {
				out.WriteRune(r)
			}
		}
		if len(doc) == 0 || doc[len(doc)-1] != '\n' {
			out.WriteByte('\n')
		}
	}
	_, err := io.WriteString(w, out.String())
	return err
}

type discoveryPair struct {
	documents           [2][]byte
	root, caps, problem []byte
	policy              rc8read.DiscoveryFields
}

func readDiscovery(ctx context.Context, conn *wire.Client, fields http.Header) (discoveryPair, error) {
	return readDiscoveryPair(ctx, conn, fields, false, nil)
}

func readDiscoveryPair(ctx context.Context, conn *wire.Client, fields http.Header, markdown bool, bootstrap []byte) (discoveryPair, error) {
	get := conn.DiscoveryFields
	var docs [2][]byte
	if markdown {
		get = conn.DiscoveryMarkdown
	}
	root, rh, err := get(ctx, rc8read.CurrentVersion, false, fields)
	if err != nil {
		return discoveryPair{problem: root}, err
	}
	if markdown {
		docs[0] = root
		var ok bool
		root, ok = rc8read.DiscoveryFrontMatter(root, true)
		if !ok {
			return discoveryPair{}, errors.New("invalid service Markdown")
		}
	}
	_, err = rc8read.CheckService(root)
	if err != nil {
		return discoveryPair{}, err
	}
	// Compare the validated identity before requesting the second document.
	// Presentation fields such as about may differ across representations.
	if bootstrap != nil {
		var previous, current struct {
			Scope string `json:"scope"`
		}
		if json.Unmarshal(bootstrap, &previous) != nil || json.Unmarshal(root, &current) != nil || previous.Scope != current.Scope {
			return discoveryPair{}, errors.New("BDP scope changed during discovery")
		}
	}
	caps, ch, err := get(ctx, rc8read.CurrentVersion, true, fields)
	if err != nil {
		return discoveryPair{problem: caps}, err
	}
	if markdown {
		docs[1] = caps
		var ok bool
		caps, ok = rc8read.DiscoveryFrontMatter(caps, false)
		if !ok {
			return discoveryPair{}, errors.New("invalid capabilities Markdown")
		}
	}
	if !rc8read.ValidCapabilities(caps) {
		return discoveryPair{}, errors.New("invalid BDP capabilities")
	}
	policy, err := rc8read.DiscoveryPolicy(caps)
	if err != nil {
		return discoveryPair{}, err
	}
	// Capabilities must verify against its own declarations before the pending root.
	if err = policy.CheckReply(ch); err != nil {
		return discoveryPair{}, err
	}
	if err = policy.CheckReply(rh); err != nil {
		return discoveryPair{}, err
	}
	return discoveryPair{root: root, caps: caps, policy: policy, documents: docs}, nil
}

type metadataKey struct{}

func parseGlobalMetadata(cmd *cobra.Command) error {
	flags := cmd.Root().PersistentFlags()
	if !flags.Changed("request-metadata") {
		return nil
	}
	values, err := flags.GetStringArray("request-metadata")
	if err != nil || len(values) != 1 {
		return HandleError("expected one --request-metadata object")
	}
	m, err := rc8read.ParseRequestMetadata(values[0])
	if err != nil {
		return HandleError("%v", err)
	}
	if len(m) == 0 {
		return nil
	}
	if cmd.Annotations["installed-call"] == "1" {
		cmd.SetContext(context.WithValue(cmd.Context(), metadataKey{}, m))
		return nil
	}
	switch commandRegistryPath(cmd) {
	case "scope", "types", "operations", "changes":
		cmd.SetContext(context.WithValue(cmd.Context(), metadataKey{}, m))
	default:
		return HandleError("request metadata requires a supported BDP read")
	}
	return nil
}

// Render only validated fields. Summary prose cannot add rows or links.
func renderIndex(w io.Writer, data []byte) error {
	var rows []json.RawMessage
	if err := json.Unmarshal(data, &rows); err != nil {
		return err
	}
	var out strings.Builder
	if len(rows) == 0 {
		out.WriteString("No results.\n")
	}
	for _, row := range rows {
		var item map[string]json.RawMessage
		if err := json.Unmarshal(row, &item); err != nil {
			return err
		}
		var id map[string]json.RawMessage
		if err := json.Unmarshal(item["id"], &id); err != nil {
			return err
		}
		var name, kind string
		if err := json.Unmarshal(id["id"], &name); err != nil {
			return err
		}
		if err := json.Unmarshal(item["type"], &kind); err != nil {
			return err
		}
		fmt.Fprintf(&out, "%q  %q  ", name, kind)
		delete(item, "type")
		delete(id, "id")
		if len(id) == 0 {
			delete(item, "id")
		} else {
			rest, err := json.Marshal(id)
			if err != nil {
				return err
			}
			item["id"] = rest
		}
		detail, err := json.Marshal(item)
		if err != nil {
			return err
		}
		for _, r := range string(detail) {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
				fmt.Fprintf(&out, "\\u%04x", r)
			} else {
				out.WriteRune(r)
			}
		}
		out.WriteByte('\n')
	}
	_, err := io.WriteString(w, out.String())
	return err
}
