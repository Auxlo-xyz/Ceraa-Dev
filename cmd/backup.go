package cmd

// backup.go is the owner's whole-install safety net in plain language:
// one encrypted file with everything Ceraa needs to be itself on a new
// machine. It is an operator command; the agent-shell guard refuses it
// like secret and config, so a model cannot take a copy of the install
// (secret store included) or restore over it.

import (
	"bufio"
	"ceraa/internal/envs"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"

	"ceraa/internal/auditlog"
	"ceraa/internal/backup"
)

const backupLong = `Save everything Ceraa needs to be itself again on a new machine, in
one encrypted file: settings, conversations, memory, saved secrets,
the audit log, schedules, group settings and skills.

Left out on purpose, because a new install rebuilds them: logs,
downloaded tools, caches, and the tunnel identity (the new machine
gets a fresh tunnel address instead of sharing this one's).

The file is locked with a passphrase you choose. Keep it somewhere
safe: without it, nobody can open the backup, including Ceraa.`

var backupCmd = &cobra.Command{
	Use:   "backup",
	Short: "Back up or restore this whole Ceraa install (one encrypted file)",
	Long:  backupLong,
	RunE: func(cmd *cobra.Command, args []string) error {
		return cmd.Help()
	},
}

var backupCreateForce bool
var backupCreateOutput outputFlags

var backupCreateCmd = &cobra.Command{
	Use:   "create [file]",
	Short: "Create an encrypted backup of this install",
	Long: backupLong + `

With no file name, the backup lands in the backups folder with
today's date in its name. You will be asked for a passphrase twice.
For scripts, set CERAA_BACKUP_PASSPHRASE instead.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		dest := ""
		if len(args) == 1 {
			dest = args[0]
		} else {
			dest = filepath.Join(backup.BackupDir(), backup.DefaultName(time.Now()))
		}
		if _, running, err := liveDaemon(); err == nil && running {
			fmt.Fprintln(cmd.OutOrStdout(), "Note: Ceraa is running. The backup is still safe to make; for a perfectly still copy, run ceraa stop first.")
		}
		passphrase, err := backupPassphrase(cmd, true)
		if err != nil {
			return err
		}
		result, err := backup.Create(dest, backup.CreateOptions{Passphrase: passphrase, Force: backupCreateForce})
		if err != nil {
			return err
		}
		auditlog.RecordBestEffort(auditlog.Event{
			Type: "backup.created", Actor: auditlog.Actor{Role: "owner", Source: "cli"},
			Outcome: "ok", Detail: map[string]string{"files": fmt.Sprint(result.Files)},
		})
		text := fmt.Sprintf("Backup saved to %s (%d files, %s). Keep the passphrase safe: it cannot be recovered.",
			result.Path, result.Files, humanBytes(result.TotalBytes))
		if len(result.Skipped) > 0 {
			text += fmt.Sprintf("\nSkipped %d linked or special files (first: %s).", len(result.Skipped), result.Skipped[0])
		}
		return emitResult(cmd, &backupCreateOutput, text, result)
	},
}

var backupListOutput outputFlags

var backupListCmd = &cobra.Command{
	Use:   "list [folder]",
	Short: "List backups in the backups folder",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		dir := backup.BackupDir()
		if len(args) == 1 {
			dir = args[0]
		}
		listed, err := backup.List(dir)
		if err != nil {
			return err
		}
		if backupListOutput.json {
			return writeJSON(cmd.OutOrStdout(), listed)
		}
		out := cmd.OutOrStdout()
		if len(listed) == 0 {
			fmt.Fprintf(out, "No backups in %s yet. Make one with: ceraa backup create\n", dir)
			return nil
		}
		for _, item := range listed {
			if item.Error != "" {
				fmt.Fprintf(out, "%s  (%s)  %s\n", item.Name, humanBytes(item.Size), item.Error)
				continue
			}
			fmt.Fprintf(out, "%s  %s  %s  Ceraa %s\n", item.Name,
				item.Header.CreatedAt.Format("2006-01-02 15:04"), humanBytes(item.Size), item.Header.AppVersion)
		}
		return nil
	},
}

var backupVerifyOutput outputFlags

var backupVerifyCmd = &cobra.Command{
	Use:   "verify <file>",
	Short: "Check a backup opens and every file inside is intact",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		passphrase, err := backupPassphrase(cmd, false)
		if err != nil {
			return err
		}
		manifest, err := backup.Verify(args[0], passphrase)
		if err != nil {
			return err
		}
		text := fmt.Sprintf("This backup is good: %d files, %s, made %s by Ceraa %s. Nothing was changed.",
			len(manifest.Files), humanBytes(manifest.TotalBytes),
			manifest.CreatedAt.Format("2006-01-02 15:04"), manifest.AppVersion)
		return emitResult(cmd, &backupVerifyOutput, text, manifest)
	},
}

var backupRestoreMode string
var backupRestoreMutation mutationFlags
var backupRestoreOutput outputFlags

var backupRestoreCmd = &cobra.Command{
	Use:   "restore <file>",
	Short: "Restore this install from a backup (moving to a new machine)",
	Long: `Bring back everything in a backup file. Ceraa must be stopped first
(ceraa stop), so nothing is writing while files land.

Before anything changes you see a plain plan: what is new, what will
be replaced, and what extra files this install has. The current
install is backed up automatically first, so you can always go back.
If anything fails partway, the restore undoes itself.

Modes: replace (default) overwrites what the backup carries and
keeps your other files. mirror makes this install match the backup
exactly. fail refuses if anything would be replaced.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if _, running, err := liveDaemon(); err != nil {
			return err
		} else if running {
			return fmt.Errorf("Ceraa is running. Stop it first with: ceraa stop, then restore, then ceraa start")
		}
		passphrase, err := backupPassphrase(cmd, false)
		if err != nil {
			return err
		}
		mode := backup.Mode(backupRestoreMode)
		plan, err := backup.RestorePlan(args[0], passphrase, nil, modeOrDefault(mode))
		if err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		fmt.Fprintf(out, "Backup from %s (Ceraa %s): %d files, %s.\n",
			plan.Manifest.CreatedAt.Format("2006-01-02 15:04"), plan.Manifest.AppVersion,
			len(plan.Manifest.Files), humanBytes(plan.Manifest.TotalBytes))
		fmt.Fprintf(out, "Plan: %d new, %d replaced, %d already the same, %d extra files here.\n",
			len(plan.New), len(plan.Replace), len(plan.Identical), len(plan.Extra))
		if len(plan.Blocked) > 0 {
			return fmt.Errorf("cannot restore: %s. Move those aside and try again; nothing was changed", strings.Join(plan.Blocked, ", "))
		}
		if backupRestoreMutation.dryRun {
			fmt.Fprintln(out, "Dry run: nothing was changed.")
			if backupRestoreOutput.json {
				return writeJSON(out, plan)
			}
			return nil
		}
		if mode == "" && len(plan.Replace) > 0 && isatty.IsTerminal(os.Stdin.Fd()) && !backupRestoreMutation.yes {
			fmt.Fprint(out, "Some files here will be replaced. Type replace to keep your extra files, mirror to match the backup exactly, or anything else to cancel: ")
			line, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
			switch strings.ToLower(strings.TrimSpace(line)) {
			case "replace":
				mode = backup.ModeReplace
			case "mirror":
				mode = backup.ModeMirror
			default:
				return fmt.Errorf("Cancelled. Nothing was changed.")
			}
		}
		if err := backupRestoreMutation.confirm(cmd, "Restore this backup now? Your current install is backed up first"); err != nil {
			return err
		}
		result, err := backup.Restore(args[0], backup.RestoreOptions{Passphrase: passphrase, Mode: modeOrDefault(mode)})
		if err != nil {
			return err
		}
		auditlog.RecordBestEffort(auditlog.Event{
			Type: "backup.restored", Actor: auditlog.Actor{Role: "owner", Source: "cli"},
			Outcome: string(modeOrDefault(mode)),
			Detail:  map[string]string{"files": fmt.Sprint(result.Restored)},
		})
		text := fmt.Sprintf("Restored %d files. Start Ceraa with: ceraa start", result.Restored)
		if result.SnapshotPath != "" {
			text += fmt.Sprintf("\nYour previous install was saved to %s, in case you want it back.", result.SnapshotPath)
		}
		if result.RemovedExtra > 0 {
			text += fmt.Sprintf("\nRemoved %d extra files to match the backup.", result.RemovedExtra)
		}
		return emitResult(cmd, &backupRestoreOutput, text, result)
	},
}

func modeOrDefault(mode backup.Mode) backup.Mode {
	if mode == "" {
		return backup.ModeReplace
	}
	return mode
}

// backupPassphrase takes the passphrase from CERAA_BACKUP_PASSPHRASE or
// asks on the terminal without echo. It is never a flag: flags land in
// shell history and process listings.
func backupPassphrase(cmd *cobra.Command, confirm bool) (string, error) {
	if passphrase := envs.Raw("CERAA_BACKUP_PASSPHRASE"); passphrase != "" {
		return passphrase, nil
	}
	if !isatty.IsTerminal(os.Stdin.Fd()) {
		return "", fmt.Errorf("set CERAA_BACKUP_PASSPHRASE, or run this in a terminal so Ceraa can ask for the passphrase")
	}
	out := cmd.OutOrStdout()
	fmt.Fprint(out, "Backup passphrase: ")
	passphrase, err := readPasswordNoEcho(os.Stdin)
	fmt.Fprintln(out)
	if err != nil {
		return "", err
	}
	if confirm {
		fmt.Fprint(out, "Same passphrase again: ")
		again, err := readPasswordNoEcho(os.Stdin)
		fmt.Fprintln(out)
		if err != nil {
			return "", err
		}
		if again != passphrase {
			return "", fmt.Errorf("those passphrases did not match; nothing was written")
		}
		if len(passphrase) < 12 {
			fmt.Fprintln(out, "Tip: a longer passphrase (12+ characters, like a short sentence) protects this backup much better.")
		}
	}
	return passphrase, nil
}

func humanBytes(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	case n < 1024*1024*1024:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1024*1024))
	default:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1024*1024*1024))
	}
}

func init() {
	backupCreateCmd.Flags().BoolVar(&backupCreateForce, "force", false, "overwrite the destination file if it exists")
	addOutputFlags(backupCreateCmd, &backupCreateOutput)
	addOutputFlags(backupListCmd, &backupListOutput)
	addOutputFlags(backupVerifyCmd, &backupVerifyOutput)
	backupRestoreCmd.Flags().StringVar(&backupRestoreMode, "mode", "", "replace (default), mirror, or fail")
	backupRestoreMutation.add(backupRestoreCmd)
	addOutputFlags(backupRestoreCmd, &backupRestoreOutput)
	backupCmd.AddCommand(backupCreateCmd, backupListCmd, backupVerifyCmd, backupRestoreCmd)
}
