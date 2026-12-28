package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/steveyegge/beads/internal/httpclient/wire"
	"github.com/steveyegge/beads/internal/rc8read"
)

type singleOperand struct {
	pflag.Value
	used bool
	key  string
	argv []string
}

func (v *singleOperand) Set(s string) error {
	if v.used {
		return errors.New("duplicate BDP operand")
	}
	if strings.HasPrefix(s, "--") && !slices.Contains(v.argv, "--"+v.key+"="+s) {
		return errors.New("missing BDP operand")
	}
	v.used = true
	return v.Value.Set(s)
}

// Register the Core operands on the ordinary Cobra command only in a
// workspace that explicitly selected anonymous BDP. Recheck the selection
// after Cobra has resolved global options and the working directory.
func registerSavedApplication(argv []string) {
	cmd, _, err := rootCmd.Find(argv)
	if err != nil || cmd == nil || cmd.Parent() != rootCmd {
		return
	}
	switch cmd.Name() {
	case "show", "list", "create", "update":
	default:
		return
	}
	initial, err := activeTarget(cmd)
	if err != nil || initial == nil || !initial.AnonymousBDP {
		return
	}
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[skipStoreAnnotation] = "1"
	cmd.Args = cobra.ArbitraryArgs
	flags := cmd.Flags()
	if cmd.Name() == "create" {
		flags.String("authority", "", "Exact authority URI of the declared BDP type")
		flags.Lookup("body").Hidden = false
		flags.Lookup("body").Usage = "Initial BDP body as a JSON object"
	}
	if cmd.Name() == "create" || cmd.Name() == "update" {
		flags.String("properties", "", "Initialize or merge a BDP body from a JSON object")
	}
	for _, key := range []string{"authority", "properties", "body", "if-revision", "type", "id", "limit"} {
		if f := flags.Lookup(key); f != nil {
			f.Value = &singleOperand{Value: f.Value, key: key, argv: argv}
		}
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		selected, err := activeTarget(cmd)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(initial, selected) {
			return bdpLocalError("saved BDP workspace changed during command selection")
		}
		if cmd.CalledAs() != cmd.Name() {
			return HandleError("use the canonical BDP command name")
		}
		cmd.SetContext(context.WithValue(cmd.Context(), inventoryTargetKey{}, *selected))
		return runSavedApplication(cmd, args)
	}
}

func runSavedApplication(cmd *cobra.Command, args []string) error {
	name := cmd.Name()
	flags := map[string]string{}
	cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
		if f.Changed {
			flags[f.Name] = f.Value.String()
		}
	})
	op, err := rc8read.PlanApplication(name, args, flags)
	if err != nil {
		return HandleError("%v", err)
	}
	if name == "create" || name == "update" {
		if err := bdpReadonlyRefusal(name); err != nil {
			return err
		}
	}
	conn, server, err := savedReader(cmd)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	pair, err := readDiscovery(ctx, conn.Client, nil)
	if err != nil {
		var p *wire.ProblemError
		if errors.As(err, &p) && rc8read.ValidDiscoveryProblem(pair.problem, p.Status) {
			return bdpReportProblem(os.Stdout, "raw", name, server, p.Status, pair.problem)
		}
		return bdpLocalError("reading BDP discovery: %v", err)
	}
	client, err := conn.Client.AnonymousBDPHTTP()
	if err != nil {
		return bdpLocalError("%v", err)
	}
	var output bytes.Buffer
	code, err := op.Execute(ctx, client, conn.Client.BaseURL().JoinPath("/").String(), pair.caps, &output)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: BDP %s: %v\n", name, err)
	}
	if output.Len() != 0 {
		if _, e := output.WriteTo(os.Stdout); e != nil {
			return bdpLocalError("writing BDP result: %v", e)
		}
	}
	if code != 0 {
		return &exitError{Code: code}
	}
	return nil
}
