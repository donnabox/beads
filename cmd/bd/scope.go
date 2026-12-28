package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/configfile"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/rc8read"
)

func init() {
	rootCmd.AddCommand(&cobra.Command{
		Use: "scope", Short: "Read the saved BDP service descriptor and capabilities", GroupID: "setup",
		Args: cobra.NoArgs, Annotations: map[string]string{skipStoreAnnotation: "1"},
		RunE: func(cmd *cobra.Command, _ []string) error { return showSavedScope(cmd) },
	})
}

// savedReader never resolves the native provider for current BDP reads.
// Preserve the target's CA and transport policy across process boundaries.
func savedReader(cmd *cobra.Command) (*httpclient.Conn, string, error) {
	dir := selectedNoDBBeadsDir(cmd)
	if dir == "" {
		return nil, "", bdpLocalError("no saved BDP target, run 'bd connect <url>'")
	}
	cfg, err := configfile.LoadForDiscovery(dir)
	if err != nil || cfg == nil || cfg.GetBackend() != httpclient.Backend {
		return nil, "", bdpLocalError("scope requires a saved BDP target, run 'bd connect <url>'")
	}
	target, err := httpclient.LoadTarget(dir)
	if errors.Is(err, httpclient.ErrNotConnected) {
		return nil, "", bdpLocalError("no saved BDP target, run 'bd connect <url>'")
	}
	if err != nil {
		return nil, "", bdpLocalError("reading %s: %v", httpclient.TargetFileName, err)
	}
	if target.Protocol != string(wire.ProtocolBDP) {
		return nil, "", bdpLocalError("scope requires a saved BDP target, this workspace uses v0")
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

func showSavedScope(cmd *cobra.Command) error {
	ctx := cmd.Context()
	conn, server, err := savedReader(cmd)
	if err != nil {
		return err
	}
	pair, err := readDiscovery(ctx, conn.Client)
	if err != nil {
		var p *wire.ProblemError
		if errors.As(err, &p) && rc8read.ValidDiscoveryProblem(pair.problem, p.Status) {
			return bdpReportProblem(os.Stdout, "raw", "scope", server, p.Status, pair.problem)
		}
		return bdpLocalError("reading BDP discovery: %v", err)
	}
	_, err = fmt.Fprintf(os.Stdout, "{\"service\":%s,\"capabilities\":%s}\n", pair.root, pair.caps)
	return err
}

type discoveryPair struct {
	root, caps, problem []byte
}

func readDiscovery(ctx context.Context, conn *wire.Client) (discoveryPair, error) {
	root, err := conn.DiscoveryJSON(ctx, rc8read.CurrentVersion, false)
	if err != nil {
		return discoveryPair{problem: root}, err
	}
	_, err = rc8read.CheckService(root)
	if err != nil {
		return discoveryPair{}, err
	}
	caps, err := conn.DiscoveryJSON(ctx, rc8read.CurrentVersion, true)
	if err != nil {
		return discoveryPair{problem: caps}, err
	}
	if !rc8read.ValidCapabilities(caps) {
		return discoveryPair{}, errors.New("invalid BDP capabilities")
	}
	return discoveryPair{root: root, caps: caps}, nil
}
