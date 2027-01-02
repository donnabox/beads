package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/httpclient/bdpreflect"
	"github.com/steveyegge/beads/internal/httpclient/wire"
)

// projectConnectedHelp is staged alongside projectReadCommands. It handles
// a trailing help flag under bd bdp before Cobra rejects an unfamiliar
// first word. False leaves the original argv entirely to Cobra.
func projectConnectedHelp(ctx context.Context, root *cobra.Command, args []string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	last := args[len(args)-1]
	if last != "--help" && last != "-h" {
		return false, nil
	}
	words := args[:len(args)-1]
	for _, word := range words {
		if word == "" || strings.HasPrefix(word, "-") {
			return false, nil
		}
	}
	reserved := []string{"help"}
	for _, child := range root.Commands() {
		reserved = append(reserved, child.Name())
		reserved = append(reserved, child.Aliases...)
	}
	for _, name := range reserved {
		if len(words) > 0 && words[0] == name {
			return false, nil
		}
	}
	dir := resolveInitBeadsDir()
	if dir == "" {
		return false, nil
	}
	target, err := httpclient.LoadTarget(dir)
	if errors.Is(err, httpclient.ErrNotConnected) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if target.Protocol != string(wire.ProtocolBDP) {
		return false, nil
	}
	conn, _, err := dialBDPTarget(target)
	if err != nil {
		return true, err
	}
	bindings, err := bdpreflect.ReadBindings(ctx, conn.Client)
	if err != nil {
		return true, err
	}
	tree := bdpreflect.NewCommandTree(bindings, reserved...)
	entries := tree.Listings(words...)
	cmd, found := tree.Lookup(words...)
	var out strings.Builder
	if len(words) == 0 {
		if err := root.Help(); err != nil {
			return true, err
		}
	} else {
		if !found && len(entries) == 0 {
			return true, fmt.Errorf("unknown reflected command")
		}
		var help bdpreflect.OperationHelp
		if found {
			help = cmd.Help()
			short, rest := help.Description()
			fmt.Fprintln(&out, short)
			if rest != "" {
				fmt.Fprintln(&out, rest)
			}
			if help.LongHelp != "" {
				fmt.Fprintln(&out, help.LongHelp)
			}
		}
		fmt.Fprintf(&out, "\nUsage: %s", root.CommandPath())
		for _, word := range words {
			fmt.Fprintf(&out, " %s", projectDisplayWord(word))
		}
		if !found {
			out.WriteString(" <command>\n")
		} else {
			usage, params := projectInputHelp(root, cmd, help)
			fmt.Fprintln(&out, usage)
			out.WriteString(params)
		}
	}
	if len(entries) > 0 {
		out.WriteString("\nInstalled commands:\n")
		for _, entry := range entries {
			fmt.Fprintf(&out, "  %s  %s\n", projectDisplayWord(entry.Word), entry.Summary)
		}
	}
	_, err = fmt.Fprint(root.OutOrStdout(), out.String())
	return true, err
}

// Keep lookup keys intact. Escape nonprinting characters only at display.
func projectDisplayWord(word string) string {
	if strings.IndexFunc(word, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return strconv.Quote(word)
	}
	return word
}

// projectInputHelp renders ordinary operation inputs only. If the plan is
// ambiguous, retain the checked descriptions without suggesting flags.
func projectInputHelp(root *cobra.Command, cmd bdpreflect.Command, help bdpreflect.OperationHelp) (string, string) {
	reserved := []string{"--scope", "--select"}
	collect := func(f *pflag.Flag) {
		reserved = append(reserved, "--"+f.Name)
		if f.Shorthand != "" {
			reserved = append(reserved, "-"+f.Shorthand)
		}
	}
	root.PersistentFlags().VisitAll(collect)
	root.InheritedFlags().VisitAll(collect)
	root.Flags().VisitAll(collect)
	plan, err := cmd.Parameters(reserved...)
	if err != nil {
		return "", projectParameterText(help)
	}
	// Stop positional usage at the first hidden slot. Later parameters
	// can still advertise their flags, but cannot move up a slot.
	limit := len(plan)
	for _, p := range plan {
		if p.Hidden && p.Position >= 0 && p.Position < limit {
			limit = p.Position
		}
	}
	slots := make([]string, limit)
	var flags bool
	var rows strings.Builder
	for _, p := range plan {
		if p.Hidden {
			continue
		}
		var options []string
		if p.Short != "" {
			options = append(options, "-"+p.Short)
		}
		for _, flag := range p.Flags {
			options = append(options, "--"+flag)
		}
		if p.File != "" {
			options = append(options, "--"+p.File+" <file>")
		}
		if len(options) > 0 {
			flags = true
		}
		if p.Stdin {
			options = append(options, "stdin")
		}
		label := strings.Join(options, ", ")
		if p.Position >= 0 && p.Position < limit {
			operand := "<" + projectDisplayWord(p.Name) + ">"
			if p.Rest {
				operand += "..."
			}
			if label != "" {
				label = operand + " or " + label
			} else {
				label = operand
			}
			if !p.Required || len(options) > 0 {
				operand = "[" + operand + "]"
			}
			slots[p.Position] = operand
		}
		if label == "" {
			label = projectDisplayWord(p.Name)
		}
		projectParameterRow(&rows, label, p.About, p.Required)
	}
	var usage strings.Builder
	for _, slot := range slots {
		if slot != "" {
			usage.WriteByte(' ')
			usage.WriteString(slot)
		}
	}
	if flags {
		usage.WriteString(" [flags]")
	}
	return usage.String(), rows.String()
}

func projectParameterText(help bdpreflect.OperationHelp) string {
	var rows strings.Builder
	for _, p := range help.Parameters {
		projectParameterRow(&rows, p.Name, p.About, p.Required)
	}
	return rows.String()
}

func projectParameterRow(rows *strings.Builder, label, about string, required bool) {
	if rows.Len() == 0 {
		rows.WriteString("\nParameters:\n")
	}
	fmt.Fprintf(rows, "  %s", label)
	if required {
		rows.WriteString(" (required)")
	}
	if about != "" {
		fmt.Fprintf(rows, "  %s", about)
	}
	rows.WriteByte('\n')
}
