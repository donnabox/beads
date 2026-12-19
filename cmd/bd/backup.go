package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/metrics"
)

var backupCmd = &cobra.Command{
	Use:   "backup",
	Short: "Back up your beads database",
	Long: `Back up your beads database for off-machine recovery.

This is a Dolt-native database backup. It preserves the database state,
including tables, branches, commit history, and working-set data. This is
different from 'bd export', which writes issue records to JSONL for migration
and interoperability.

Commands:
  bd backup init <path>    Set up a backup destination (filesystem or DoltHub)
  bd backup sync           Push to configured backup destination
  bd backup restore [path] Restore from a backup directory
  bd backup remove         Remove backup destination
  bd backup status         Show backup status

DoltHub is recommended for cloud backup:
  bd backup init https://doltremoteapi.dolthub.com/<user>/<repo>
  Set DOLT_REMOTE_USER and DOLT_REMOTE_PASSWORD for authentication.

Auto-backup default:
  When backup.enabled is unset, auto-backup turns ON in embedded mode if a
  git remote exists, and stays OFF in sql-server / shared-server mode. In
  server mode many bd clients share one Dolt server, and each would register
  a server-side backup remote under the same name pointing at its own local
  dir and full-sync the whole database — a self-amplifying storm. To back up
  a shared server, run 'bd backup' explicitly (or set backup.enabled=true and
  coordinate destinations). 'bd config get backup.enabled' shows the effective
  value and its source.

  A proxied-server workspace is server mode too: auto-backup is OFF by
  default and backup.enabled=true opts in. Both the opt-in and the five
  backup verbs above are honored only on a managed-local proxied server —
  one bd started itself; on a Dolt server bd does not own they are refused.`,
	GroupID: "sync",
}

type backupSizeFunc func(context.Context) (bytes int64, available bool, err error)

var backupStatusCmd = newBackupStatusCommand(doltBackupSize)

func newBackupStatusCommand(sizeDatabase backupSizeFunc) *cobra.Command {
	return &cobra.Command{
		Use:           "status",
		Short:         "Show last backup status",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if target, ok := ossDetailTarget(); ok {
				report, err := ossRead[serviceBackupReport](rootCtx, target, "backup/status", nil)
				if err != nil {
					return HandleErrorRespectJSON("%v", err)
				}
				if report.SizeCap == nil || report.Dolt == nil || report.Backup == nil {
					return HandleErrorRespectJSON("invalid backup status")
				}
				if jsonOutput {
					return outputJSONRaw(report)
				}
				if report.Backup.LastDoltCommit != "" {
					fmt.Printf("Last backup: %s (%s)\n", report.Backup.Timestamp.Format(time.RFC3339), report.Backup.LastDoltCommit)
				} else {
					fmt.Println("No backup has been performed yet.")
				}
				fmt.Printf("Dolt backup configured: %v\n", report.Dolt["configured"])
				if stamp, ok := report.Dolt["last_sync"].(string); ok {
					fmt.Printf("Last sync: %s\n", stamp)
				}
				if report.SizeCap["enabled"] == true {
					fmt.Printf("Size cap: %v MB, current bytes: %v, exceeded: %v\n", report.SizeCap["cap_mb"], report.SizeCap["current_bytes"], report.SizeCap["exceeded"])
				}
				return nil
			}
			if usesProxiedServer() {
				if err := requireLocalProxiedBackup("backup status"); err != nil {
					return err
				}
			}
			evt := metrics.NewCommandEvent("backup-status")
			defer func() {
				if c := metrics.Global(); c != nil {
					c.CloseEventAndAdd(evt)
				}
			}()

			dir, err := backupDir()
			if err != nil {
				return err
			}

			state, err := loadBackupState(dir)
			if err != nil {
				return err
			}
			databaseSize, sizeAvailable, err := sizeDatabase(cmd.Context())
			if err != nil {
				return HandleErrorRespectJSON("measure database size: %v", err)
			}

			if jsonOutput {
				result := map[string]interface{}{
					"backup":   state,
					"dolt":     showDoltBackupStatusJSON(),
					"size_cap": showSizeCapStatusJSON(dir),
				}
				if sizeAvailable {
					result["database_size"] = showDBSizeJSON(databaseSize)
				}
				data, err := json.MarshalIndent(result, "", "  ")
				if err != nil {
					return err
				}
				fmt.Println(string(data))
				return nil
			}

			hasBackup := state.LastDoltCommit != ""
			hasDolt := false
			if cfg, _ := loadDoltBackupConfig(); cfg != nil {
				hasDolt = true
			}

			if !hasBackup && !hasDolt {
				fmt.Println("No backup has been performed yet.")
				fmt.Println()
				fmt.Println("Setup:")
				fmt.Println("  bd backup init <path>    Set up a backup destination")
				fmt.Println("  bd backup sync           Push to backup destination")
				if sizeAvailable {
					showDBSize(databaseSize)
				}
				return nil
			}

			if hasBackup {
				fmt.Println("Backup:")
				fmt.Printf("  Last backup: %s (%s ago)\n",
					state.Timestamp.Format(time.RFC3339),
					time.Since(state.Timestamp).Round(time.Second))
				fmt.Printf("  Dolt commit: %s\n", state.LastDoltCommit)
			}

			// Show config (effective values with source)
			enabled := isBackupAutoEnabled()
			interval := config.GetDuration("backup.interval")
			enabledNote := ""
			if note := backupAutoStatusNote(enabled); note != "" {
				enabledNote = " (" + note + ")"
			}
			fmt.Printf("\nConfig: enabled=%v%s interval=%s\n",
				enabled, enabledNote, interval)
			showSizeCapStatus(dir)

			// Show Dolt backup info
			showDoltBackupStatus()

			// Show database size when the active backend can measure it locally.
			if sizeAvailable {
				showDBSize(databaseSize)
			}

			return nil
		},
	}
}

func init() {
	backupCmd.AddCommand(backupStatusCmd)
	rootCmd.AddCommand(backupCmd)
}

type serviceBackupReport struct {
	Backup  *backupState   `json:"backup"`
	Dolt    map[string]any `json:"dolt"`
	SizeCap map[string]any `json:"size_cap"`
}

var publicBackupCommit = regexp.MustCompile(`^[0-9a-v]{32}$`)

// serviceBackupStatus never creates a directory, invokes Dolt, dereferences
// a configured destination or sends its URL, name or file errors to clients.
func serviceBackupStatus(ctx context.Context, root *os.Root, capMB int) (serviceBackupReport, error) {
	var zero serviceBackupReport
	unavailable := fmt.Errorf("backup status unavailable")
	read := func(name string, dst any) (bool, error) {
		const limit = 64 << 10
		info, err := root.Lstat(name)
		if os.IsNotExist(err) {
			return false, nil
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
			return false, unavailable
		}
		f, err := root.Open(name)
		if err != nil {
			return false, unavailable
		}
		defer func() { _ = f.Close() }()
		data, err := io.ReadAll(io.LimitReader(f, limit+1))
		if err != nil || len(data) > limit || json.Unmarshal(data, dst) != nil {
			return false, unavailable
		}
		return true, nil
	}
	report := serviceBackupReport{Backup: &backupState{}, Dolt: map[string]any{"configured": false}, SizeCap: map[string]any{"enabled": false}}
	var dest struct {
		CreatedAt time.Time `json:"created_at"`
	}
	configured, err := read("dolt-backup.json", &dest)
	if err != nil {
		return zero, err
	}
	if configured {
		if dest.CreatedAt.IsZero() {
			return zero, unavailable
		}
		report.Dolt["configured"] = true
		report.Dolt["created_at"] = dest.CreatedAt.Format(time.RFC3339)
		var state doltBackupState
		exists, err := read("dolt-backup-state.json", &state)
		if err != nil {
			return zero, err
		}
		if exists {
			duration, err := time.ParseDuration(state.Duration)
			if err != nil || duration < 0 || state.LastSync.IsZero() {
				return zero, unavailable
			}
			report.Dolt["last_sync"] = state.LastSync.Format(time.RFC3339)
			report.Dolt["sync_duration"] = duration.String()
		}
	}
	var size int64
	info, err := root.Lstat("backup")
	if !os.IsNotExist(err) {
		if err != nil || !info.IsDir() {
			return zero, unavailable
		}
		if _, err := read("backup/backup_state.json", report.Backup); err != nil {
			return zero, err
		}
		if hash := report.Backup.LastDoltCommit; hash != "" && !publicBackupCommit.MatchString(hash) {
			return zero, unavailable
		}
		if capMB > 0 {
			size, err = serviceBackupBytes(ctx, root)
			if err != nil {
				return zero, unavailable
			}
		}
	}
	if capMB > 0 {
		report.SizeCap = map[string]any{"enabled": true, "cap_mb": capMB, "current_bytes": size, "exceeded": size/(1024*1024) >= int64(capMB)}
	}
	return report, nil
}

// Bound work per request and refuse incomplete totals instead of reporting
// a false all-clear. Root confines all reads to the service workspace.
func serviceBackupBytes(ctx context.Context, root *os.Root) (int64, error) {
	var total int64
	pending := []string{"backup"}
	remaining := 10000
	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		dir := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		f, err := root.Open(dir)
		if err != nil {
			return 0, err
		}
		entries, err := f.ReadDir(remaining + 1)
		_ = f.Close()
		if err != nil && err != io.EOF {
			return 0, err
		}
		remaining -= len(entries)
		if remaining < 0 {
			return 0, fmt.Errorf("backup directory limit exceeded")
		}
		for _, entry := range entries {
			name := filepath.Join(dir, entry.Name())
			info, err := root.Lstat(name)
			if err != nil {
				return 0, err
			}
			if info.IsDir() {
				pending = append(pending, name)
				continue
			}
			if !info.Mode().IsRegular() {
				return 0, fmt.Errorf("unsupported backup file")
			}
			total += info.Size()
		}
	}
	return total, nil
}
