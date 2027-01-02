package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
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
			out.WriteString(" <command>")
		}
		out.WriteByte('\n')
		if len(help.Parameters) > 0 {
			out.WriteString("\nParameters:\n")
			for _, p := range help.Parameters {
				required := ""
				if p.Required {
					required = " (required)"
				}
				fmt.Fprintf(&out, "  %s%s  %s\n", p.Name, required, p.About)
			}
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
