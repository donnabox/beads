package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/ui"
)

// mergeSlotCmd is the parent command for merge-slot operations
var mergeSlotCmd = &cobra.Command{
	Use:     "merge-slot",
	GroupID: "issues",
	Short:   "Manage merge-slot gates for serialized conflict resolution",
	Long: `Merge-slot gates serialize conflict resolution in the merge queue.

A merge slot is an exclusive access primitive: only one agent can hold it at a time.
This prevents "monkey knife fights" where multiple polecats race to resolve conflicts
and create cascading conflicts.

Each rig has one merge slot bead: <prefix>-merge-slot (labeled gt:slot).
The slot uses:
  - status=open: slot is available
  - status=in_progress: slot is held
  - metadata.holder: who currently holds the slot
  - metadata.waiters: priority-ordered queue of waiters

Examples:
  bd merge-slot create              # Create merge slot for current rig
  bd merge-slot check               # Check if slot is available
  bd merge-slot acquire             # Try to acquire the slot
  bd merge-slot release             # Release the slot`,
}

var mergeSlotCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a merge slot bead for the current rig",
	Long: `Create a merge slot bead for serialized conflict resolution.

The slot ID is automatically generated based on the beads prefix (e.g., gt-merge-slot).
The slot is created with status=open (available).`,
	Args:          cobra.NoArgs,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          runMergeSlotCreate,
}

var mergeSlotCheckCmd = &cobra.Command{
	Use:   "check",
	Short: "Check merge slot availability",
	Long: `Check if the merge slot is available or held.

Returns:
  - available: slot can be acquired
  - held by <holder>: slot is currently held
  - not found: no merge slot exists for this rig`,
	Args:          cobra.NoArgs,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          runMergeSlotCheck,
}

var mergeSlotAcquireCmd = &cobra.Command{
	Use:   "acquire",
	Short: "Acquire the merge slot",
	Long: `Attempt to acquire the merge slot for exclusive access.

If the slot is available (status=open), it will be acquired:
  - status set to in_progress
  - holder set to the requester

If the slot is held (status=in_progress), the command fails unless
--wait is passed, which adds the requester to the waiters queue.

Use --holder to specify who is acquiring (default: BEADS_ACTOR env var).`,
	Args:          cobra.NoArgs,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          runMergeSlotAcquire,
}

var mergeSlotReleaseCmd = &cobra.Command{
	Use:   "release",
	Short: "Release the merge slot",
	Long: `Release the merge slot after conflict resolution is complete.

Sets status back to open and clears the holder field.
If there are waiters, the highest-priority waiter should then acquire.`,
	Args:          cobra.NoArgs,
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE:          runMergeSlotRelease,
}

var (
	mergeSlotHolder    string
	mergeSlotAddWaiter bool
)

func init() {
	mergeSlotAcquireCmd.Flags().StringVar(&mergeSlotHolder, "holder", "", "Who is acquiring the slot (default: BEADS_ACTOR)")
	mergeSlotAcquireCmd.Flags().BoolVar(&mergeSlotAddWaiter, "wait", false, "Add to waiters list if slot is held")
	mergeSlotReleaseCmd.Flags().StringVar(&mergeSlotHolder, "holder", "", "Who is releasing the slot (for verification)")

	mergeSlotCmd.AddCommand(mergeSlotCreateCmd)
	mergeSlotCmd.AddCommand(mergeSlotCheckCmd)
	mergeSlotCmd.AddCommand(mergeSlotAcquireCmd)
	mergeSlotCmd.AddCommand(mergeSlotReleaseCmd)
	rootCmd.AddCommand(mergeSlotCmd)
}

func runMergeSlotCreate(cmd *cobra.Command, args []string) error {
	if target, ok := packageTarget(); ok {
		CheckReadonly("merge-slot create")

		result, err := ossWriteWorkflow[struct{ ID, Status string }](target, "mergeSlot/create")
		if err != nil {
			return ossCallFailure(err)
		}
		if result.ID == "" || result.Status == "" {
			return HandleErrorRespectJSON("invalid merge slot receipt")
		}
		commandDidWrite.Store(true)
		if jsonOutput {
			return json.NewEncoder(os.Stdout).Encode(map[string]string{"id": result.ID, "status": result.Status})
		}
		fmt.Printf("%s Created merge slot: %s\n", ui.RenderPass("✓"), result.ID)
		return nil

	}
	if usesProxiedServer() {
		return HandleErrorRespectJSON("merge-slot create is not supported in proxied-server mode")
	}
	CheckReadonly("merge-slot create")

	evt := metrics.NewCommandEvent("merge-slot-create")
	defer func() {
		if c := metrics.Global(); c != nil {
			c.CloseEventAndAdd(evt)
		}
	}()

	issue, err := store.MergeSlotCreate(rootCtx, currentActor())
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	commandDidWrite.Store(true)

	if jsonOutput {
		result := map[string]interface{}{
			"id":     issue.ID,
			"status": string(issue.Status),
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(result)
	}

	fmt.Printf("%s Created merge slot: %s\n", ui.RenderPass("✓"), issue.ID)
	return nil
}

func runMergeSlotCheck(cmd *cobra.Command, args []string) error {

	if target, ok := ossDetailTarget(); ok {
		result, err := ossRead[struct {
			ID        string
			Available *bool
			Holder    string
			Waiters   []string
			Error     string
		}](rootCtx, target, "mergeSlot/check", nil)
		if err != nil {
			return HandleErrorRespectJSON("%v", err)
		}
		if result.ID == "" || result.Available == nil {
			return HandleErrorRespectJSON("invalid merge slot result")
		}
		if result.Error == "not found" && !*result.Available {
			return renderMissingSlot(result.ID)
		}
		if result.Error != "" {
			return HandleErrorRespectJSON("%s", result.Error)
		}
		return renderSlotCheck(&storage.MergeSlotStatus{SlotID: result.ID, Available: *result.Available, Holder: result.Holder, Waiters: result.Waiters})
	}
	if usesProxiedServer() {
		return HandleErrorRespectJSON("merge-slot check is not supported in proxied-server mode")
	}
	evt := metrics.NewCommandEvent("merge-slot-check")
	defer func() {
		if c := metrics.Global(); c != nil {
			c.CloseEventAndAdd(evt)
		}
	}()

	status, err := store.MergeSlotCheck(rootCtx)
	if err != nil {
		if isNotFoundErr(err) {
			slotID := storage.MergeSlotID(rootCtx, store)
			return renderMissingSlot(slotID)
		}
		return HandleErrorRespectJSON("%v", err)
	}
	return renderSlotCheck(status)
}
func renderMissingSlot(slotID string) error {
	if jsonOutput {
		result := map[string]interface{}{
			"id":        slotID,
			"available": false,
			"error":     "not found",
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(result)
	}
	fmt.Printf("Merge slot not found: %s\n", slotID)
	fmt.Printf("Run 'bd merge-slot create' to create one.\n")
	return nil
}
func renderSlotCheck(status *storage.MergeSlotStatus) error {
	if jsonOutput {
		result := map[string]interface{}{
			"id":        status.SlotID,
			"available": status.Available,
			"holder":    nilIfEmpty(status.Holder),
			"waiters":   status.Waiters,
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(result)
	}

	if status.Available {
		fmt.Printf("%s Merge slot available: %s\n", ui.RenderPass("✓"), status.SlotID)
	} else {
		fmt.Printf("%s Merge slot held: %s\n", ui.RenderAccent("○"), status.SlotID)
		fmt.Printf("  Holder: %s\n", status.Holder)
		if len(status.Waiters) > 0 {
			fmt.Printf("  Waiters: %d\n", len(status.Waiters))
			for i, w := range status.Waiters {
				fmt.Printf("    %d. %s\n", i+1, w)
			}
		}
	}

	return nil
}

func runMergeSlotAcquire(cmd *cobra.Command, args []string) error {
	if target, ok := packageTarget(); ok {
		CheckReadonly("merge-slot acquire")

		result, err := ossWriteWorkflow[struct {
			ID, Holder string
			Acquired   *bool
			Waiting    bool
			Position   int
		}](target, "mergeSlot/acquire", ossArg("holder", mergeSlotHolder), ossArg("wait", mergeSlotAddWaiter))
		if err != nil {
			return ossCallFailure(err)
		}
		if result.ID == "" || result.Holder == "" || result.Acquired == nil || result.Waiting && (*result.Acquired || result.Position < 1) {
			return HandleErrorRespectJSON("invalid slot acquisition")
		}
		return renderSlotAcquisition(&storage.MergeSlotResult{SlotID: result.ID, Acquired: *result.Acquired, Holder: result.Holder, Waiting: result.Waiting, Position: result.Position})

	}
	if usesProxiedServer() {
		return HandleErrorRespectJSON("merge-slot acquire is not supported in proxied-server mode")
	}
	CheckReadonly("merge-slot acquire")

	evt := metrics.NewCommandEvent("merge-slot-acquire")
	defer func() {
		if c := metrics.Global(); c != nil {
			c.CloseEventAndAdd(evt)
		}
	}()

	holder := mergeSlotHolder
	if holder == "" {
		holder = currentActor()
	}
	if holder == "" {
		return HandleError("no holder specified; use --holder or set BEADS_ACTOR env var")
	}

	result, err := store.MergeSlotAcquire(rootCtx, holder, currentActor(), mergeSlotAddWaiter)
	if err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	return renderSlotAcquisition(result)
}
func renderSlotAcquisition(result *storage.MergeSlotResult) error {
	holder := result.Holder
	if !result.Acquired && !result.Waiting {
		if jsonOutput {
			out := map[string]interface{}{
				"id":       result.SlotID,
				"acquired": false,
				"holder":   result.Holder,
			}
			encoder := json.NewEncoder(os.Stdout)
			encoder.SetIndent("", "  ")
			if eerr := encoder.Encode(out); eerr != nil {
				return eerr
			}
			return SilentExit()
		}
		return HandleErrorWithHint(
			fmt.Sprintf("slot held by: %s", result.Holder),
			"Use --wait to add yourself to the waiters queue.")
	}

	if result.Waiting {
		if jsonOutput {
			out := map[string]interface{}{
				"id":       result.SlotID,
				"acquired": false,
				"waiting":  true,
				"holder":   result.Holder,
				"position": result.Position,
			}
			encoder := json.NewEncoder(os.Stdout)
			encoder.SetIndent("", "  ")
			if eerr := encoder.Encode(out); eerr != nil {
				return eerr
			}
			return SilentExit()
		}
		fmt.Printf("%s Slot held by %s, added to waiters queue (position %d)\n",
			ui.RenderAccent("○"), result.Holder, result.Position)
		return SilentExit()
	}

	// Successfully acquired.
	commandDidWrite.Store(true)

	if jsonOutput {
		out := map[string]interface{}{
			"id":       result.SlotID,
			"acquired": true,
			"holder":   holder,
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(out)
	}

	fmt.Printf("%s Acquired merge slot: %s\n", ui.RenderPass("✓"), result.SlotID)
	fmt.Printf("  Holder: %s\n", holder)
	return nil
}

func runMergeSlotRelease(cmd *cobra.Command, args []string) error {
	if target, ok := packageTarget(); ok {
		CheckReadonly("merge-slot release")

		result, err := ossWriteWorkflow[struct {
			ID       string
			Released bool
		}](target, "mergeSlot/release", ossArg("holder", mergeSlotHolder))
		if err != nil {
			return ossCallFailure(err)
		}
		if result.ID == "" || !result.Released {
			return HandleErrorRespectJSON("invalid slot release")
		}
		commandDidWrite.Store(true)
		if jsonOutput {
			return json.NewEncoder(os.Stdout).Encode(map[string]any{"id": result.ID, "released": true})
		}
		fmt.Printf("%s Released merge slot: %s\n", ui.RenderPass("✓"), result.ID)
		return nil

	}
	if usesProxiedServer() {
		return HandleErrorRespectJSON("merge-slot release is not supported in proxied-server mode")
	}
	CheckReadonly("merge-slot release")

	evt := metrics.NewCommandEvent("merge-slot-release")
	defer func() {
		if c := metrics.Global(); c != nil {
			c.CloseEventAndAdd(evt)
		}
	}()

	if err := store.MergeSlotRelease(rootCtx, mergeSlotHolder, currentActor()); err != nil {
		return HandleErrorRespectJSON("%v", err)
	}

	commandDidWrite.Store(true)

	if jsonOutput {
		slotID := storage.MergeSlotID(rootCtx, store)
		out := map[string]interface{}{
			"id":       slotID,
			"released": true,
		}
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		return encoder.Encode(out)
	}

	slotID := storage.MergeSlotID(rootCtx, store)
	fmt.Printf("%s Released merge slot: %s\n", ui.RenderPass("✓"), slotID)
	return nil
}

// nilIfEmpty returns nil if s is empty, otherwise returns s.
// Used for JSON output where empty strings should be null.
func nilIfEmpty(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

func ossSlotStatus(ctx context.Context, r molReader) (any, error) {
	prefix, err := r.GetConfig(ctx, "issue_prefix")
	if err != nil {
		return nil, err
	}
	if prefix == "" {
		prefix = "bd"
	}
	id := strings.TrimSuffix(prefix, "-") + "-merge-slot"
	rows, err := r.GetIssuesByIDs(ctx, []string{id})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return map[string]any{"id": id, "available": false, "error": "not found"}, nil
	}
	if len(rows) != 1 || rows[0] == nil || rows[0].ID != id {
		return nil, fmt.Errorf("unexpected merge slot result")
	}
	slot := rows[0]
	var meta struct {
		Holder  string
		Waiters []string
	}
	if len(slot.Metadata) > 0 {
		if err := json.Unmarshal(slot.Metadata, &meta); err != nil {
			return nil, err
		}
	}
	return map[string]any{"id": id, "available": slot.Status == "open", "holder": nilIfEmpty(meta.Holder), "waiters": meta.Waiters}, nil
}
