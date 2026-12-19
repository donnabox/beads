package main

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/ui"
)

var branchCmd = &cobra.Command{
	Use:     "branch [name]",
	GroupID: "sync",
	Short:   "List or create branches",
	Long: `List all branches or create a new branch.

This command requires the Dolt storage backend. Without arguments,
it lists all branches. With an argument, it creates a new branch.

Examples:
  bd branch                    # List all branches
  bd branch feature-xyz        # Create a new branch named feature-xyz`,
	Args:          cobra.MaximumNArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {

		if target, ok := ossDetailTarget(); ok {
			// The declaration covers both modes and is unsafe even without a name.
			CheckReadonly("branch")
			if len(args) > 0 {
				if !ossBranchName.MatchString(args[0]) {
					return fmt.Errorf("invalid branch name")
				}
				result, err := ossWriteWorkflow[map[string]string](target, "branch", ossArg("name", args[0]))
				if err != nil {
					return ossCallFailure(err)
				}
				if len(result) != 1 || result["created"] != args[0] {
					return fmt.Errorf("unexpected branch receipt")
				}
				commandDidWrite.Store(true)
				if jsonOutput {
					return outputJSON(result)
				}
				fmt.Printf("Created branch: %s\n", ui.RenderAccent(args[0]))
				return nil
			}
			type reply struct {
				Current  string   `json:"current"`
				Branches []string `json:"branches"`
			}
			result, err := ossWriteWorkflow[reply](target, "branch")
			if err != nil {
				return ossCallFailure(err)
			}
			seen := map[string]bool{}
			for _, name := range result.Branches {
				if !ossBranchName.MatchString(name) || seen[name] {
					return fmt.Errorf("unexpected branch inventory")
				}
				seen[name] = true
			}
			if !seen[result.Current] {
				return fmt.Errorf("missing current branch")
			}
			if jsonOutput {
				return outputJSON(result)
			}
			fmt.Println("Branches:")
			for _, name := range result.Branches {
				if name == result.Current {
					fmt.Printf("  * %s\n", ui.StatusInProgressStyle.Render(name))
				} else {
					fmt.Printf("    %s\n", name)
				}
			}
			return nil
		}
		if usesProxiedServer() {
			return HandleErrorRespectJSON("branch is not supported in proxied-server mode")
		}
		evt := metrics.NewCommandEvent("branch")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		ctx := rootCtx

		if len(args) == 0 {
			branches, err := store.ListBranches(ctx)
			if err != nil {
				return HandleErrorRespectJSON("failed to list branches: %v", err)
			}

			currentBranch, err := store.CurrentBranch(ctx)
			if err != nil {
				currentBranch = ""
			}

			if jsonOutput {
				return outputJSON(map[string]interface{}{
					"current":  currentBranch,
					"branches": branches,
				})
			}

			fmt.Printf("\n%s Branches:\n\n", ui.RenderAccent("🌿"))
			for _, branch := range branches {
				if branch == currentBranch {
					fmt.Printf("  * %s\n", ui.StatusInProgressStyle.Render(branch))
				} else {
					fmt.Printf("    %s\n", branch)
				}
			}
			fmt.Println()
			return nil
		}

		branchName := args[0]
		if err := store.Branch(ctx, branchName); err != nil {
			return HandleErrorRespectJSON("failed to create branch: %v", err)
		}

		if jsonOutput {
			return outputJSON(map[string]interface{}{
				"created": branchName,
			})
		}

		fmt.Printf("Created branch: %s\n", ui.RenderAccent(branchName))
		return nil
	},
}

func init() {
	rootCmd.AddCommand(branchCmd)
}

var ossBranchName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

func ossBranchPolicy(raw string) ([]string, error) {
	invalid := fmt.Errorf("expected a current branch and distinct authorized branch names")
	names := strings.Split(raw, ",")
	if len(names) < 2 || len(names) > 32 {
		return nil, invalid
	}
	seen := map[string]bool{"head": true, "dolt": true}
	for _, name := range names {
		if seen[name] || !ossBranchName.MatchString(name) {
			return nil, invalid
		}
		seen[name] = true
	}
	return names, nil
}
