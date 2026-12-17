package tool

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"ceraa/harness/operation"
	"ceraa/harness/sessionbundle"
)

// SessionBundleTool lets the agent move a whole session between installs:
// export bundles the transcript, sidecars and touched files and delivers
// the archive to the owner as a Telegram document; import restores a
// bundle the user sent, dry-run first.
//
// Store, roots and sender are bound when the registry is built for a run,
// like send_media: the model names an action and at most a session id or a
// bundle path, never a destination. The secret store is never in a bundle:
// roots are the workspace and the files tree only, and sidecars are the
// session documents. The transcript and touched files can still carry
// sensitive material, so export is permission-gated and owner-delivered.
type SessionBundleTool struct {
	Store   sessionbundle.Store
	Roots   []sessionbundle.Root
	Sender  MediaSender
	TempDir string
	// Blocked, when set, is why this run may not use the tool at all: a
	// group run, where a bundle would carry one member's session to a
	// chat full of other people. The tool stays in the catalogue so the
	// model can explain, and every call refuses with this reason.
	Blocked string
}

func (t *SessionBundleTool) Name() string { return "session_bundle" }

func (t *SessionBundleTool) Description() string {
	return "Back up or move a session: export bundles this session (or a named one) with its files and sends the archive to the user; import restores a bundle file the user sent. Always import with dry_run first and report what would change."
}

func (t *SessionBundleTool) Schema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":        map[string]any{"type": "string", "enum": []string{"export", "import"}, "description": "What to do."},
			"session_id":    map[string]any{"type": "string", "description": "Export only: session to bundle. Omit for the current session."},
			"include_files": map[string]any{"type": "boolean", "description": "Export only: include touched file contents. Defaults to true."},
			"path":          map[string]any{"type": "string", "description": "Import only: path of the bundle file, as saved when the user sent it."},
			"dry_run":       map[string]any{"type": "boolean", "description": "Import only: report what would be restored, skipped or overwritten, writing nothing."},
			"force":         map[string]any{"type": "boolean", "description": "Import only: overwrite existing sessions and files. Only after a dry run showed the collisions."},
		},
		"required": []string{"action"},
	}
}

func (t *SessionBundleTool) Translate(args map[string]any) (operation.Spec, error) {
	action := strings.TrimSpace(stringArg(args, "action"))
	specArgs := map[string]any{"action": action}
	switch action {
	case "export":
		if id := strings.TrimSpace(stringArg(args, "session_id")); id != "" {
			if filepath.Base(id) != id || id == "." || id == ".." {
				return operation.Spec{}, fmt.Errorf("invalid session id %q", id)
			}
			specArgs["target_session_id"] = id
		}
		include := true
		if v, ok := args["include_files"].(bool); ok {
			include = v
		}
		specArgs["include_files"] = include
	case "import":
		path := strings.TrimSpace(stringArg(args, "path"))
		if path == "" {
			return operation.Spec{}, fmt.Errorf("path is required when importing")
		}
		if len(path) > 4096 || strings.ContainsRune(path, 0) {
			return operation.Spec{}, fmt.Errorf("path is not a usable file path")
		}
		specArgs["path"] = path
		specArgs["dry_run"], _ = args["dry_run"].(bool)
		specArgs["force"], _ = args["force"].(bool)
	default:
		return operation.Spec{}, fmt.Errorf("unknown action %q", action)
	}
	return operation.Spec{Type: "session_bundle", Args: specArgs}, nil
}

func (t *SessionBundleTool) TranslateResult(op operation.Operation) string {
	if op.Output == "" && op.Error != "" {
		return "Error: " + op.Error
	}
	return op.Output
}

// Sequential keeps a bundle move from racing edits to the files it carries.
func (t *SessionBundleTool) Sequential() bool { return true }

func (t *SessionBundleTool) Run(spec operation.Spec) (string, error) {
	return t.RunContext(context.Background(), spec)
}

func (t *SessionBundleTool) RunContext(ctx context.Context, spec operation.Spec) (string, error) {
	if t.Blocked != "" {
		return "", fmt.Errorf("session_bundle is not available here: %s", t.Blocked)
	}
	if t.Store == nil {
		return "", fmt.Errorf("session_bundle is not available in this context")
	}
	switch stringArg(spec.Args, "action") {
	case "export":
		return t.export(ctx, spec)
	case "import":
		return t.importBundle(spec)
	}
	return "", fmt.Errorf("unknown action %q", stringArg(spec.Args, "action"))
}

func (t *SessionBundleTool) export(ctx context.Context, spec operation.Spec) (string, error) {
	if t.Sender == nil {
		return "", fmt.Errorf("no delivery channel is configured for the bundle")
	}
	id := strings.TrimSpace(stringArg(spec.Args, "target_session_id"))
	if id == "" {
		id = strings.TrimSpace(stringArg(spec.Args, "session_id"))
	}
	if id == "" {
		return "", fmt.Errorf("no current session to export; name a session_id")
	}
	if !t.Store.Exists(id) {
		return "", fmt.Errorf("session %q not found", id)
	}
	include, _ := spec.Args["include_files"].(bool)
	dir := t.TempDir
	file, err := os.CreateTemp(dir, id+"-*.session.tar.gz")
	if err != nil {
		return "", err
	}
	path := file.Name()
	defer os.Remove(path)
	manifest, exportErr := sessionbundle.Export(t.Store, id, file, sessionbundle.Options{WithFiles: include, Roots: t.Roots})
	closeErr := file.Close()
	if exportErr != nil {
		return "", exportErr
	}
	if closeErr != nil {
		return "", closeErr
	}
	// The delivered name should read as the bundle it is, not the temp
	// name with its random infix.
	named := filepath.Join(filepath.Dir(path), id+".session.tar.gz")
	if renameErr := os.Rename(path, named); renameErr == nil {
		path = named
		defer os.Remove(path)
	}
	caption := fmt.Sprintf("Session bundle: %s. Contains the transcript and touched files; keep it private. The secret store is not included.", id)
	if _, err := t.Sender.SendMedia(ctx, path, caption, MediaDocument); err != nil {
		return "", fmt.Errorf("deliver bundle: %w", err)
	}
	included := 0
	for _, f := range manifest.Files {
		if f.Included {
			included++
		}
	}
	return fmt.Sprintf("Exported session %s and sent %s to the user. Files: %d referenced, %d included. Sidecars: %d. Warn the user the bundle holds the full transcript and touched files, which may contain sensitive material; the secret store is not included.",
		id, filepath.Base(path), len(manifest.Files), included, len(manifest.Sidecars)), nil
}

func (t *SessionBundleTool) importBundle(spec operation.Spec) (string, error) {
	base, _ := spec.Args["workdir"].(string)
	raw := stringArg(spec.Args, "path")
	path, err := ResolvePathFrom(base, raw)
	if err != nil {
		return "", fmt.Errorf("session_bundle: %w", err)
	}
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open bundle: %w", err)
	}
	defer file.Close()
	force, _ := spec.Args["force"].(bool)
	opts := sessionbundle.ImportOptions{Roots: t.Roots, Force: force, TempDir: t.TempDir}
	if dry, _ := spec.Args["dry_run"].(bool); dry {
		inspection, err := sessionbundle.Inspect(t.Store, file, opts)
		if err != nil {
			return "", err
		}
		return describeInspection(inspection, force), nil
	}
	result, err := sessionbundle.Import(t.Store, file, opts)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Imported %d session(s): %s. Files restored: %d. Files skipped: %d.",
		len(result.Sessions), strings.Join(result.Sessions, ", "), len(result.FilesRestored), len(result.FilesSkipped)), nil
}

func describeInspection(inspection *sessionbundle.Inspection, force bool) string {
	manifest := inspection.Manifest
	var b strings.Builder
	fmt.Fprintf(&b, "Dry run, nothing written. Bundle of session %s carries %d session(s), %d sidecar(s), %d file(s): %d would restore, %d would skip.",
		manifest.Session, len(manifest.Sessions), len(manifest.Sidecars), len(manifest.Files), len(inspection.FilesRestore), len(inspection.FilesSkip))
	if len(inspection.Existing) > 0 {
		if force {
			fmt.Fprintf(&b, " Existing session(s) %s would be overwritten because force is set.", strings.Join(inspection.Existing, ", "))
		} else {
			fmt.Fprintf(&b, " Existing session(s) %s collide: import refuses until force is set after the user agrees.", strings.Join(inspection.Existing, ", "))
		}
	}
	return b.String()
}
