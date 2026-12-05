package cmd

// undo.go exposes the small journal in internal/undo: every mutation of
// config.json or the secret store saves the previous copy first, and this
// command puts one back.

import (
	"fmt"
	"time"

	"ceraa/internal/paths"
	"ceraa/internal/undo"

	"github.com/spf13/cobra"
)

var (
	undoMutation mutationFlags
	undoListFlag bool
)

var undoCmd = &cobra.Command{
	Use:   "undo [snapshot-id]",
	Short: "Restore config.json and the secret store to their state before a change",
	Long: "Commands that rewrite config.json or the secret store save the previous copy first.\n" +
		"`ceraa undo` restores the newest one; `ceraa undo --list` shows what is available.",
	RunE: func(cmd *cobra.Command, args []string) error {
		out := cmd.OutOrStdout()
		if undoListFlag {
			list, err := undo.List(paths.DataDir())
			if err != nil {
				return err
			}
			if len(list) == 0 {
				fmt.Fprintln(out, "no undo snapshots")
				return nil
			}
			for _, snap := range list {
				fmt.Fprintf(out, "%s  %s  %s\n", snap.ID, snap.CreatedAt.Format(time.RFC3339), snap.Label)
			}
			return nil
		}
		id := ""
		if len(args) > 0 {
			id = args[0]
		}
		if err := undoMutation.confirm(cmd, "restore the saved config and secrets"); err != nil {
			return err
		}
		if undoMutation.dryRun {
			fmt.Fprintln(out, "would restore the newest saved state")
			return nil
		}
		snap, err := undo.Restore(paths.DataDir(), id)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "restored %s (%s)\n", snap.Label, snap.CreatedAt.Format(time.RFC3339))
		for _, file := range snap.Files {
			fmt.Fprintf(out, "  %s\n", file.Path)
		}
		fmt.Fprintln(out, "restart the service so the daemon reloads the restored config")
		return nil
	},
}

func init() {
	undoCmd.Flags().BoolVar(&undoListFlag, "list", false, "show the saved snapshots instead of restoring")
	undoMutation.add(undoCmd)
}
