package cmd

import (
	"ceraa/internal/envs"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"ceraa/harness/sessionbundle"
	"ceraa/harness/sessioncontrol"
	"ceraa/harness/sessionstore"
	"ceraa/internal/config"
	"ceraa/internal/paths"
	"ceraa/internal/sessiondelete"

	"github.com/spf13/cobra"
)

var sessionsOutput outputFlags

var sessionsCmd = &cobra.Command{
	Use:     "sessions [session-id]",
	Aliases: []string{"s"},
	Short:   "Inspect saved sessions and runs without changing them",
	Args:    cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		var sessionID string
		if len(args) == 1 {
			sessionID = args[0]
		}
		return runSessions(cmd.OutOrStdout(), sessionID, sessionsOutput)
	},
}

// sessionRow is one listing entry in --json output.
type sessionRow struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Updated  string `json:"updated"`
	Messages int    `json:"messages,omitempty"`
	Runs     int    `json:"runs,omitempty"`
}

// sessionRunRow is one run in a single session's status.
type sessionRunRow struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	Steps    int    `json:"steps"`
	Requests int    `json:"requests"`
}

// sessionStatusRow is one session in --json output.
type sessionStatusRow struct {
	ID     string          `json:"id"`
	Status string          `json:"status"`
	Title  string          `json:"title"`
	Runs   []sessionRunRow `json:"runs"`
}

// runSessions uses the control facade so the CLI reports the same run state as
// other control surfaces without creating a second view of session data.
func runSessions(out io.Writer, sessionID string, o outputFlags) error {
	if sessionID != "" {
		if filepath.Base(sessionID) != sessionID || sessionID == "." || sessionID == ".." {
			return fmt.Errorf("invalid session id %q", sessionID)
		}
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if _, err := os.Stat(cfg.SessionFile); err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("session store %q does not exist", cfg.SessionFile)
		}
		return fmt.Errorf("inspect session store %q: %w", cfg.SessionFile, err)
	}
	store, err := sessionstore.New(cfg.SessionFile)
	if err != nil {
		return fmt.Errorf("open session store: %w", err)
	}
	control, err := sessioncontrol.New(sessioncontrol.Dependencies{Store: store})
	if err != nil {
		return fmt.Errorf("open session control: %w", err)
	}

	if sessionID != "" {
		status, statusErr := control.Status(context.Background(), sessioncontrol.StatusRequest{SessionID: sessioncontrol.SessionID(sessionID)})
		if statusErr != nil {
			return fmt.Errorf("inspect session %q: %w", sessionID, statusErr)
		}
		if o.json {
			return writeJSON(out, sessionStatusOf(status))
		}
		if o.quiet {
			fmt.Fprintf(out, "%s %s\n", singleLine(string(status.SessionID)), singleLine(string(status.Status)))
			return nil
		}
		if o.verbose {
			fmt.Fprintf(out, "Store: %s\n", cfg.SessionFile)
		}
		printSessionStatus(out, status)
		return nil
	}

	// The listing reads the summary index instead of loading every session in
	// full: a full-session load per id is the difference between a fast peek
	// and a store-wide read on large stores. Single-session status above still
	// loads one session, where the detail is wanted.
	summaries, err := store.Memories()
	if err != nil {
		return fmt.Errorf("list sessions: %w", err)
	}
	sort.Slice(summaries, func(i, j int) bool { return summaries[i].ID < summaries[j].ID })
	if o.json {
		rows := make([]sessionRow, 0, len(summaries))
		for _, rec := range summaries {
			rows = append(rows, sessionRowOf(rec))
		}
		return writeJSON(out, rows)
	}
	if o.quiet {
		for _, rec := range summaries {
			fmt.Fprintln(out, singleLine(rec.ID))
		}
		return nil
	}
	if o.verbose {
		fmt.Fprintf(out, "Store: %s\n", cfg.SessionFile)
	}
	if len(summaries) == 0 {
		fmt.Fprintln(out, "No saved sessions.")
		return nil
	}
	for _, rec := range summaries {
		printSessionSummary(out, rec)
	}
	return nil
}

// sessionRowOf flattens one index entry for --json.
func sessionRowOf(rec sessionstore.SessionMetaRecord) sessionRow {
	row := sessionRow{ID: singleLine(rec.ID), Updated: rec.UpdatedAt.Format(time.RFC3339)}
	row.Title = "Untitled session"
	if rec.Meta != nil {
		if t := singleLine(rec.Meta.Title); t != "" {
			row.Title = t
		}
		row.Messages = rec.Meta.Messages
		row.Runs = rec.Meta.Runs
	}
	return row
}

// sessionStatusOf flattens one session's status for --json.
func sessionStatusOf(status sessioncontrol.SessionStatus) sessionStatusRow {
	row := sessionStatusRow{
		ID:     singleLine(string(status.SessionID)),
		Status: singleLine(string(status.Status)),
		Title:  singleLine(status.Title),
		Runs:   make([]sessionRunRow, 0, len(status.Runs)),
	}
	if row.Title == "" {
		row.Title = "Untitled session"
	}
	for _, run := range status.Runs {
		row.Runs = append(row.Runs, sessionRunRow{
			ID:       singleLine(string(run.ID)),
			Status:   singleLine(string(run.Status)),
			Steps:    run.Step,
			Requests: run.Requests,
		})
	}
	return row
}

// printSessionSummary writes one session's index entry, the record the store
// keeps beside the transcript. Run detail lives one load away: `ceraa
// sessions <id>`.
func printSessionSummary(out io.Writer, rec sessionstore.SessionMetaRecord) {
	title := "Untitled session"
	if rec.Meta != nil {
		if t := singleLine(rec.Meta.Title); t != "" {
			title = t
		}
	}
	fmt.Fprintf(out, "Session: %s\nTitle: %s\nUpdated: %s\n", singleLine(rec.ID), title, rec.UpdatedAt.Local().Format("2006-01-02 15:04"))
	if rec.Meta != nil {
		fmt.Fprintf(out, "Messages: %d\nRuns: %d\n", rec.Meta.Messages, rec.Meta.Runs)
	}
}

func printSessionStatus(out io.Writer, status sessioncontrol.SessionStatus) {
	title := singleLine(status.Title)
	if title == "" {
		title = "Untitled session"
	}
	fmt.Fprintf(out, "Session: %s\nStatus: %s\nTitle: %s\n", singleLine(string(status.SessionID)), singleLine(string(status.Status)), title)
	if len(status.Runs) == 0 {
		fmt.Fprintln(out, "Runs: none")
		return
	}
	for _, run := range status.Runs {
		fmt.Fprintf(out, "Run: %s  Status: %s  Steps: %d  Requests: %d\n", singleLine(string(run.ID)), singleLine(string(run.Status)), run.Step, run.Requests)
	}
}

// singleLine keeps model- or file-provided values from breaking the record layout.
func singleLine(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

var sessionsExportOutput outputFlags

var sessionsExportCmd = &cobra.Command{
	Use:   "export [session-id]",
	Short: "Export a session and the files it touched as a bundle",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		out, _ := cmd.Flags().GetString("out")
		noFiles, _ := cmd.Flags().GetBool("no-files")
		includeSensitive, _ := cmd.Flags().GetBool("include-sensitive")
		current, _ := cmd.Flags().GetBool("current")
		id := ""
		if len(args) == 1 {
			id = args[0]
		}
		if current {
			if id != "" {
				return fmt.Errorf("give a session id or --current, not both")
			}
			// The agent shell carries its session id in the environment
			// the harness stamps, so a run can back itself up without
			// knowing or inventing its own id.
			id = envs.Raw("CERAA_SESSION_ID")
			if id == "" {
				return fmt.Errorf("--current needs CERAA_SESSION_ID set (the harness stamps it in agent shells)")
			}
		}
		if id == "" {
			return fmt.Errorf("name a session id or pass --current")
		}
		return runSessionExport(cmd.OutOrStdout(), cmd.ErrOrStderr(), id, out, !noFiles, includeSensitive, sessionsExportOutput)
	},
}

var sessionsDeleteMutation mutationFlags
var sessionsDeleteOutput outputFlags

var sessionsDeleteCmd = &cobra.Command{
	Use:   "delete <session-id>",
	Short: "Delete a session and everything derived from it",
	Long: "Delete a session and everything derived from it: compaction memory, " +
		"claims and notes learned from it, its goal, child sessions and subagents, " +
		"scheduled jobs, snapshots it captured, spooled tool output, and shell state. " +
		"Facts another session also contributed are kept. This cannot be undone.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runSessionDelete(cmd, args[0])
	},
}

func runSessionDelete(cmd *cobra.Command, id string) error {
	if filepath.Base(id) != id || id == "." || id == ".." {
		return fmt.Errorf("invalid session id %q", id)
	}
	cfg, store, err := openSessionsStore()
	if err != nil {
		return err
	}
	planned, err := sessiondelete.Plan(store, id)
	if err != nil {
		return err
	}
	if !store.Exists(id) {
		return fmt.Errorf("session %q not found", id)
	}
	if sessionsDeleteMutation.dryRun {
		return emitResult(cmd, &sessionsDeleteOutput,
			fmt.Sprintf("would delete %d session(s): %s", len(planned), strings.Join(planned, ", ")),
			map[string]any{"dry_run": true, "sessions": planned})
	}
	if err := sessionsDeleteMutation.confirm(cmd, fmt.Sprintf("delete session %s and everything derived from it (%d session(s) total)", id, len(planned))); err != nil {
		return err
	}
	// A running daemon owns bridge state and caches, so it performs the
	// cascade; direct deletion is the no-daemon path. Either way the
	// same sessiondelete code runs.
	deleted, handled, err := sessionstore.CascadeDeleteRemote(id)
	if err != nil {
		return err
	}
	if !handled {
		deleted, err = sessiondelete.Delete(sessiondelete.Options{
			Store:         store,
			SchedulerFile: cfg.SchedulerFile,
		}, id)
		if err != nil {
			return err
		}
	}
	return emitResult(cmd, &sessionsDeleteOutput,
		fmt.Sprintf("deleted %d session(s): %s", len(deleted), strings.Join(deleted, ", ")),
		map[string]any{"deleted": deleted})
}

var sessionsImportMutation mutationFlags
var sessionsImportOutput outputFlags

var sessionsImportCmd = &cobra.Command{
	Use:   "import <bundle>",
	Short: "Import a session bundle",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		force, _ := cmd.Flags().GetBool("force")
		if force {
			if err := sessionsImportMutation.confirm(cmd, fmt.Sprintf("overwrite existing sessions, sidecars and files from %s", args[0])); err != nil {
				return err
			}
		}
		if sessionsImportMutation.dryRun {
			return runSessionImportDryRun(cmd.OutOrStdout(), args[0], force, sessionsImportOutput)
		}
		return runSessionImport(cmd.OutOrStdout(), args[0], force, sessionsImportOutput)
	},
}

func init() {
	addOutputFlags(sessionsCmd, &sessionsOutput)
	sessionsCmd.AddCommand(sessionsExportCmd, sessionsImportCmd, sessionsDeleteCmd)
	sessionsExportCmd.Flags().StringP("out", "o", "", "write the bundle here (default <session-id>.session.tar.gz, - for stdout)")
	sessionsExportCmd.Flags().Bool("no-files", false, "leave the associated file contents out of the bundle")
	sessionsExportCmd.Flags().Bool("include-sensitive", false, "include credential files such as .env among the touched files (excluded by default)")
	sessionsExportCmd.Flags().Bool("current", false, "export the session named by CERAA_SESSION_ID")
	sessionsImportCmd.Flags().Bool("force", false, "overwrite sessions, sidecars and files that already exist")
	sessionsImportMutation.add(sessionsImportCmd)
	sessionsDeleteMutation.add(sessionsDeleteCmd)
	addOutputFlags(sessionsDeleteCmd, &sessionsDeleteOutput)
	addOutputFlags(sessionsExportCmd, &sessionsExportOutput)
	addOutputFlags(sessionsImportCmd, &sessionsImportOutput)
}

func openSessionsStore() (*config.Config, *sessionstore.Store, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, err
	}
	store, err := sessionstore.New(cfg.SessionFile)
	if err != nil {
		return nil, nil, fmt.Errorf("open session store: %w", err)
	}
	return cfg, store, nil
}

// sessionBundleRoots are the only trees a bundle may read from or restore
// into: the workspace the session worked in and the files Telegram saved.
func sessionBundleRoots(cfg *config.Config) []sessionbundle.Root {
	return []sessionbundle.Root{
		{Name: "workspace", Path: cfg.WorkspaceRootPath()},
		{Name: "files", Path: paths.FilesDir()},
	}
}

func runSessionExport(stdout, stderr io.Writer, id, outPath string, withFiles, includeSensitive bool, o outputFlags) error {
	if filepath.Base(id) != id || id == "." || id == ".." {
		return fmt.Errorf("invalid session id %q", id)
	}
	cfg, store, err := openSessionsStore()
	if err != nil {
		return err
	}
	if !store.Exists(id) {
		return fmt.Errorf("session %q not found", id)
	}
	if outPath == "" {
		outPath = id + ".session.tar.gz"
	}
	opts := sessionbundle.Options{WithFiles: withFiles, Roots: sessionBundleRoots(cfg), IncludeSensitive: includeSensitive}
	if outPath == "-" {
		if o.json {
			return fmt.Errorf("cannot print JSON while the bundle goes to stdout; use --out a file")
		}
		manifest, err := sessionbundle.Export(store, id, stdout, opts)
		if err != nil {
			return err
		}
		if !o.quiet {
			printBundleSummary(stderr, manifest, "stdout")
		}
		return nil
	}
	// The bundle is unencrypted and carries the whole transcript: it
	// lands at 0600, and an existing wider file is tightened rather
	// than keeping its mode through a truncate.
	file, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_ = file.Chmod(0o600)
	manifest, exportErr := sessionbundle.Export(store, id, file, opts)
	closeErr := file.Close()
	if exportErr != nil {
		_ = os.Remove(outPath)
		return exportErr
	}
	if closeErr != nil {
		return closeErr
	}
	if o.json {
		return writeJSON(stdout, summarizeBundle(manifest, outPath))
	}
	if !o.quiet {
		printBundleSummary(stdout, manifest, outPath)
	}
	return nil
}

// sessionExportSummary is the machine-readable form of printBundleSummary.
type sessionExportSummary struct {
	Session         string `json:"session"`
	Bundle          string `json:"bundle"`
	FilesReferenced int    `json:"files_referenced"`
	FilesIncluded   int    `json:"files_included"`
	Bytes           int64  `json:"bytes"`
	Sidecars        int    `json:"sidecars"`
}

func summarizeBundle(manifest *sessionbundle.Manifest, destination string) sessionExportSummary {
	summary := sessionExportSummary{Session: manifest.Session, Bundle: destination, FilesReferenced: len(manifest.Files), Sidecars: len(manifest.Sidecars)}
	for _, file := range manifest.Files {
		if file.Included {
			summary.FilesIncluded++
			summary.Bytes += file.Size
		}
	}
	return summary
}

func printBundleSummary(out io.Writer, manifest *sessionbundle.Manifest, destination string) {
	included, referenced := 0, len(manifest.Files)
	var bytes int64
	for _, file := range manifest.Files {
		if file.Included {
			included++
			bytes += file.Size
		}
	}
	fmt.Fprintf(out, "Exported session %s to %s\nFiles: %d referenced, %d included (%d bytes)\nSidecars: %d\n", manifest.Session, destination, referenced, included, bytes, len(manifest.Sidecars))
}

// runSessionImportDryRun inspects a bundle and reports what an import
// would restore, skip, or collide with. It writes nothing, so an agent
// can run it unprompted and show the user before asking to overwrite.
func runSessionImportDryRun(out io.Writer, bundlePath string, force bool, o outputFlags) error {
	cfg, store, err := openSessionsStore()
	if err != nil {
		return err
	}
	var reader io.Reader
	if bundlePath == "-" {
		reader = os.Stdin
	} else {
		file, err := os.Open(bundlePath)
		if err != nil {
			return err
		}
		defer file.Close()
		reader = file
	}
	inspection, err := sessionbundle.Inspect(store, reader, sessionbundle.ImportOptions{
		Roots:   sessionBundleRoots(cfg),
		Force:   force,
		TempDir: filepath.Dir(cfg.SessionFile),
	})
	if err != nil {
		return err
	}
	if o.json {
		return writeJSON(out, inspection)
	}
	manifest := inspection.Manifest
	fmt.Fprintf(out, "Dry run: bundle of session %s carries %d session(s), %d sidecar(s), %d file(s)\n", manifest.Session, len(manifest.Sessions), len(manifest.Sidecars), len(manifest.Files))
	fmt.Fprintf(out, "Files: %d would restore, %d would skip\n", len(inspection.FilesRestore), len(inspection.FilesSkip))
	if len(inspection.Existing) > 0 {
		fmt.Fprintf(out, "Existing session(s) would collide: %s (import needs --force --yes after the user agrees)\n", strings.Join(inspection.Existing, ", "))
	}
	return nil
}

func runSessionImport(out io.Writer, bundlePath string, force bool, o outputFlags) error {
	cfg, store, err := openSessionsStore()
	if err != nil {
		return err
	}
	var reader io.Reader
	if bundlePath == "-" {
		reader = os.Stdin
	} else {
		file, err := os.Open(bundlePath)
		if err != nil {
			return err
		}
		defer file.Close()
		reader = file
	}
	result, err := sessionbundle.Import(store, reader, sessionbundle.ImportOptions{
		Roots:   sessionBundleRoots(cfg),
		Force:   force,
		TempDir: filepath.Dir(cfg.SessionFile),
	})
	if err != nil {
		return err
	}
	sessiondelete.ClearTombstones(sessiondelete.Options{
		Store: store, SchedulerFile: cfg.SchedulerFile,
	}, result.Sessions)
	if o.json {
		return writeJSON(out, struct {
			Sessions      []string `json:"sessions"`
			FilesRestored []string `json:"files_restored,omitempty"`
			FilesSkipped  []string `json:"files_skipped,omitempty"`
		}{result.Sessions, result.FilesRestored, result.FilesSkipped})
	}
	if o.quiet {
		return nil
	}
	fmt.Fprintf(out, "Imported %d session(s): %s\n", len(result.Sessions), strings.Join(result.Sessions, ", "))
	if len(result.FilesRestored) > 0 {
		fmt.Fprintf(out, "Files restored: %d\n", len(result.FilesRestored))
	}
	if len(result.FilesSkipped) > 0 {
		fmt.Fprintf(out, "Files skipped (already present or unknown root): %d\n", len(result.FilesSkipped))
	}
	return nil
}
