package miniapp

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"ceraa/internal/auditlog"
	"ceraa/internal/backup"
)

// Backup surface: the owner's window into whole-install backups from
// their phone. Create, list, download, and upload-to-verify-or-plan
// are here; restore itself is not, because the daemon serving this
// page is the process that would have to stop first. The restore
// route exists only to say so in plain language. Every handler
// re-checks the owner like the audit surface, and the passphrase is
// never logged, audited, or echoed.

const maxBackupUploadBytes = 2 << 30

func (s *Server) backupAudit(eventType, outcome string) {
	auditlog.RecordBestEffort(auditlog.Event{
		Type:    eventType,
		Actor:   auditlog.Actor{ID: strconv.FormatInt(s.cfg.AllowID, 10), Role: "owner", Source: "miniapp"},
		Outcome: outcome,
	})
}

func (s *Server) handleBackupList(w http.ResponseWriter, r *http.Request) {
	if !s.auditOwner(w, r) {
		return
	}
	listed, err := backup.List(backup.BackupDir())
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]any{"backups": listed})
}

func (s *Server) handleBackupCreate(w http.ResponseWriter, r *http.Request) {
	if !s.auditOwner(w, r) {
		return
	}
	var body struct {
		Passphrase string `json:"passphrase"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		http.Error(w, "Enter a passphrase to lock the backup with, then try again.", http.StatusBadRequest)
		return
	}
	name := backup.DefaultName(time.Now())
	result, err := backup.Create(filepath.Join(backup.BackupDir(), name), backup.CreateOptions{Passphrase: body.Passphrase})
	if err != nil {
		writePlainError(w, err, http.StatusBadRequest)
		return
	}
	s.backupAudit("backup.created", "ok")
	writeJSONAt(w, http.StatusCreated, map[string]any{
		"name": name, "files": result.Files, "total_bytes": result.TotalBytes,
		"skipped": result.Skipped,
	})
}

func (s *Server) handleBackupDownload(w http.ResponseWriter, r *http.Request) {
	if !s.auditOwner(w, r) {
		return
	}
	name := r.PathValue("name")
	if name != filepath.Base(name) || !strings.HasSuffix(name, backup.Extension) {
		http.Error(w, "I could not find that backup. Refresh and try again.", http.StatusNotFound)
		return
	}
	file, err := os.Open(filepath.Join(backup.BackupDir(), name))
	if err != nil {
		http.Error(w, "I could not find that backup. Refresh and try again.", http.StatusNotFound)
		return
	}
	defer file.Close()
	s.backupAudit("backup.downloaded", "ok")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename=\""+name+"\"")
	if info, err := file.Stat(); err == nil {
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	}
	if _, err := io.Copy(w, file); err != nil {
		warn("Mini App backup download: " + err.Error())
	}
}

// receiveBackupUpload stores an uploaded backup in a temp file for
// verification or planning. It is always removed by the caller.
func (s *Server) receiveBackupUpload(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	passphrase := r.Header.Get("X-Ceraa-Backup-Passphrase")
	if passphrase == "" {
		http.Error(w, "Send the backup passphrase in the X-Ceraa-Backup-Passphrase header, then try again.", http.StatusBadRequest)
		return "", "", false
	}
	if err := os.MkdirAll(backup.BackupDir(), 0o700); err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return "", "", false
	}
	tmp, err := os.CreateTemp(backup.BackupDir(), ".upload-*")
	if err != nil {
		writePlainError(w, err, http.StatusInternalServerError)
		return "", "", false
	}
	if _, err := io.Copy(tmp, http.MaxBytesReader(w, r.Body, maxBackupUploadBytes)); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		http.Error(w, "That upload did not arrive whole, so nothing changed. Send the file again.", http.StatusBadRequest)
		return "", "", false
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		writePlainError(w, err, http.StatusInternalServerError)
		return "", "", false
	}
	return tmp.Name(), passphrase, true
}

func backupErrorStatus(err error) int {
	if errors.Is(err, backup.ErrWrongPassphrase) {
		return http.StatusUnauthorized
	}
	return http.StatusBadRequest
}

func (s *Server) handleBackupVerify(w http.ResponseWriter, r *http.Request) {
	if !s.auditOwner(w, r) {
		return
	}
	path, passphrase, ok := s.receiveBackupUpload(w, r)
	if !ok {
		return
	}
	defer os.Remove(path)
	manifest, err := backup.Verify(path, passphrase)
	if err != nil {
		s.backupAudit("backup.verified", "failed")
		writePlainError(w, err, backupErrorStatus(err))
		return
	}
	s.backupAudit("backup.verified", "ok")
	writeJSON(w, map[string]any{
		"ok": true, "files": len(manifest.Files), "total_bytes": manifest.TotalBytes,
		"created_at": manifest.CreatedAt, "app_version": manifest.AppVersion,
		"migration_version": manifest.MigrationVersion,
	})
}

func (s *Server) handleBackupPlan(w http.ResponseWriter, r *http.Request) {
	if !s.auditOwner(w, r) {
		return
	}
	path, passphrase, ok := s.receiveBackupUpload(w, r)
	if !ok {
		return
	}
	defer os.Remove(path)
	mode := backup.Mode(r.URL.Query().Get("mode"))
	if mode == "" {
		mode = backup.ModeReplace
	}
	if mode != backup.ModeFail && mode != backup.ModeReplace && mode != backup.ModeMirror {
		http.Error(w, "Pick fail, replace, or mirror, then try again.", http.StatusBadRequest)
		return
	}
	plan, err := backup.RestorePlan(path, passphrase, nil, mode)
	if err != nil {
		s.backupAudit("backup.planned", "failed")
		writePlainError(w, err, backupErrorStatus(err))
		return
	}
	s.backupAudit("backup.planned", "ok")
	writeJSON(w, map[string]any{
		"mode": plan.Mode, "new": len(plan.New), "replace": len(plan.Replace),
		"identical": len(plan.Identical), "extra": len(plan.Extra), "blocked": plan.Blocked,
		"created_at": plan.Manifest.CreatedAt, "app_version": plan.Manifest.AppVersion,
		"next_step": "To restore: stop Ceraa (ceraa stop), run ceraa backup restore <file>, then ceraa start.",
	})
}

// handleBackupRestore refuses on purpose: restoring under the running
// daemon would swap files it holds open. The safe path is the CLI
// with the daemon stopped, and the response says exactly that.
func (s *Server) handleBackupRestore(w http.ResponseWriter, r *http.Request) {
	if !s.auditOwner(w, r) {
		return
	}
	http.Error(w, "Restore from the terminal so Ceraa can be stopped first: ceraa stop, then ceraa backup restore <file>, then ceraa start. Your current install is backed up automatically before anything changes.", http.StatusConflict)
}
