package main

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/rc8read"
)

// Built-ins and named remotes never require a discovery probe here.
func registerReflected(argv []string) {
	if len(argv) == 0 {
		return
	}
	args := argv
	for len(args) > 0 {
		a := args[0]
		if (a == "--actor" || a == "--actor-id" || a == "--request-metadata" || a == "--provenance" || a == "--output-format") && len(args) > 1 {
			args = args[2:]
			continue
		}
		if a == "--json" || strings.HasPrefix(a, "--output-format=") {
			args = args[1:]
			continue
		}
		break
	}
	if len(args) == 0 {
		return
	}
	rootHelp := args[0] == "--help" || args[0] == "-h"
	if !rootHelp && strings.HasPrefix(args[0], "-") {
		return
	}
	for _, a := range args {
		if a == "--remote" || strings.HasPrefix(a, "--remote=") || strings.HasPrefix(a, "-R") {
			return
		}
	}
	hint := savedApplicationHint()
	if hint == nil || hint.ExpectProjectID != "" {
		return
	}
	builtins := map[string]bool{"help": true, "completion": true, "revisions": true, "changes": true}
	for _, cmd := range rootCmd.Commands() {
		builtins[cmd.Name()] = true
		for _, alias := range cmd.Aliases {
			builtins[alias] = true
		}
	}
	if builtins[args[0]] && args[0] != "call" {
		return
	}
	current, err := activeTarget(rootCmd)
	if err != nil || !reflect.DeepEqual(current, hint) {
		return
	}
	probe := &cobra.Command{Use: "operations"}
	probe.SetContext(context.WithValue(context.Background(), inventoryTargetKey{}, *hint))
	conn, _, err := savedReader(probe)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pair, err := readDiscoveryPair(ctx, conn.Client, nil, false, nil)
	if err != nil {
		return
	}
	client, err := conn.Client.AnonymousBDPHTTP()
	if err != nil {
		return
	}
	ops, err := rc8read.Reflect(ctx, client, conn.Client.BaseURL().JoinPath("/").String(), pair.caps)
	if err != nil {
		return
	}
	if args[0] == "call" {
		callCmd.Flags().StringArray("arg-json", nil, "Supply one name=JSON argument")
		callCmd.Flags().String("actor-id", "", "Caller URI")
		callCmd.Flags().String("provenance", "", "Caller provenance JSON")
		callCmd.Annotations["installed-call"] = "1"
		callCmd.RunE = func(cmd *cobra.Command, argv []string) error {
			selected, e := activeTarget(cmd)
			if e != nil || !reflect.DeepEqual(selected, hint) {
				return bdpLocalError("saved BDP target changed")
			}
			if e := bdpReadonlyRefusal("call"); e != nil {
				return e
			}
			f := cmd.Flags()
			if f.Changed("arguments") || f.Changed("named-arguments") || f.Changed("output-mode") {
				return HandleError("use --arg or --arg-json for installed Calls")
			}
			fields := map[string]any{}
			if m, ok := cmd.Context().Value(metadataKey{}).(rc8read.RequestMetadata); ok {
				fields["metadata"] = map[string]any(m)
			}
			principal := map[string]any{}
			if f.Changed("actor") {
				principal["displayName"], _ = f.GetString("actor")
			}
			if f.Changed("actor-id") {
				principal["id"], _ = f.GetString("actor-id")
			}
			if f.Changed("provenance") {
				raw, _ := f.GetString("provenance")
				m, e := rc8read.ParseRequestMetadata(raw)
				if e != nil || len(principal) > 0 {
					return HandleError("invalid or conflicting provenance")
				}
				fields["provenance"] = map[string]any(m)
			} else if len(principal) > 0 {
				fields["provenance"] = map[string]any{"principals": []any{principal}}
			}
			plain, _ := f.GetStringArray("arg")
			typed, _ := f.GetStringArray("arg-json")
			for _, op := range ops {
				if op.ID() != argv[0] {
					continue
				}
				code, e := op.Literal(cmd.Context(), plain, typed, fields, os.Stdout)
				if e != nil {
					fmt.Fprintln(os.Stderr, e)
				}
				if code != 0 {
					return &exitError{Code: code}
				}
				return nil
			}
			if len(fields) > 0 {
				return HandleError("unsupported Call fields")
			}
			code, err := rc8read.LiteralRead(cmd.Context(), client, conn.Client.BaseURL().JoinPath("/").String(), pair.caps, argv[0], plain, typed, os.Stdout)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
			}
			if code != 0 {
				return &exitError{Code: code}
			}
			return nil
		}
		return
	}
	// The native dependency graph is unavailable on a current BDP connection.
	// Limit this presentation change to live root help.
	if rootHelp {
		for _, cmd := range rootCmd.Commands() {
			if cmd.GroupID == "deps" {
				cmd.Hidden = true
			}
		}
	}
	branches := map[string]*cobra.Command{}
	for _, op := range ops {
		if builtins[op.Words[0]] || !rootHelp && op.Words[0] != args[0] {
			continue
		}
		collision := false
		for _, param := range op.Parameters {
			for _, key := range param.Flags {
				if rootCmd.PersistentFlags().Lookup(key) != nil {
					collision = true
				}
			}
		}
		if collision {
			continue
		}
		for key, mode := range op.Modes {
			if rootCmd.PersistentFlags().Lookup(key) != nil {
				delete(op.Modes, key)
				continue
			}
			for _, p := range mode.Parameters {
				for _, flag := range p.Flags {
					if rootCmd.PersistentFlags().Lookup(flag) != nil {
						delete(op.Modes, key)
					}
				}
			}
		}
		parent := rootCmd
		for i, word := range op.Words {
			path := strings.Join(op.Words[:i+1], " ")
			node := branches[path]
			if node == nil {
				node = &cobra.Command{Use: word, Short: "Installed BDP commands", Hidden: true, Annotations: map[string]string{skipStoreAnnotation: "1"}}
				if parent == rootCmd {
					node.GroupID = "setup"
				}
				parent.AddCommand(node)
				branches[path] = node
			}
			if !op.Hidden {
				node.Hidden = false
			}
			parent = node
		}
		leaf := parent
		leaf.Short = op.About
		leaf.Long = strings.TrimSpace(op.About + "\n\n" + op.Long)
		leaf.Args = cobra.NoArgs
		if len(op.Parameters) == 1 && op.Parameters[0].Positional {
			leaf.Args = cobra.ArbitraryArgs
		}
		for _, param := range op.Parameters {
			for _, key := range param.Flags {
				leaf.Flags().StringArray(key, nil, param.About)
				leaf.Flags().Lookup(key).Hidden = param.Hidden
			}
		}
		for key, mode := range op.Modes {
			leaf.Flags().StringArray(key, nil, mode.About)
			f := leaf.Flags().Lookup(key)
			f.NoOptDefVal = "true"
			f.Hidden = mode.Hidden
			for _, p := range mode.Parameters {
				for _, flag := range p.Flags {
					if leaf.Flags().Lookup(flag) == nil {
						leaf.Flags().StringArray(flag, nil, p.About)
						leaf.Flags().Lookup(flag).Hidden = mode.Hidden || p.Hidden
					}
				}
			}
		}
		leaf.RunE = func(cmd *cobra.Command, operands []string) error {
			selected, e := activeTarget(cmd)
			if e != nil || !reflect.DeepEqual(selected, hint) {
				return bdpLocalError("saved BDP target changed")
			}
			if err := bdpReadonlyRefusal("call"); err != nil {
				return err
			}
			chosen := op
			selectedMode := ""
			for key, mode := range op.Modes {
				if !cmd.Flags().Changed(key) {
					continue
				}
				v, err := cmd.Flags().GetStringArray(key)
				if err != nil || len(v) != 1 || v[0] != "true" || selectedMode != "" {
					return HandleError("invalid or conflicting mode --%s", key)
				}
				chosen = mode
				selectedMode = key
			}
			values := map[string][]string{}
			if len(operands) > 0 {
				if len(chosen.Parameters) != 1 || !chosen.Parameters[0].Positional {
					return HandleError("unexpected operands")
				}
				values[chosen.Parameters[0].Name] = operands
			}
			consumed := map[string]bool{selectedMode: true}
			for _, param := range chosen.Parameters {
				for _, key := range param.Flags {
					if !cmd.Flags().Changed(key) {
						continue
					}
					v := cmd.Flags().Lookup(key).Value.(interface{ GetSlice() []string }).GetSlice()
					if _, exists := values[param.Name]; len(v) != 1 && !param.CSV() || exists {
						return HandleError("duplicate --%s", key)
					}
					for _, value := range v {
						if strings.HasPrefix(value, "--") && !slices.Contains(argv, "--"+key+"="+value) {
							return HandleError("missing value for --%s", key)
						}
					}
					values[param.Name] = v
					consumed[key] = true
				}
			}
			checkUnused := func(params []rc8read.Parameter) bool {
				for _, p := range params {
					for _, k := range p.Flags {
						if cmd.Flags().Changed(k) && !consumed[k] {
							return true
						}
					}
				}
				return false
			}
			if checkUnused(op.Parameters) {
				return HandleError("argument outside selected mode")
			}
			for _, m := range op.Modes {
				if checkUnused(m.Parameters) {
					return HandleError("argument outside selected mode")
				}
			}
			code, e := chosen.InvokeFlags(cmd.Context(), values, nil, os.Stdout)
			if e != nil {
				fmt.Fprintln(os.Stderr, e)
			}
			if code != 0 {
				return &exitError{Code: code}
			}
			return nil
		}
	}
}
