package sessionstore

// storage.go abstracts where session records live. Two backends share one
// Store: the file layout this package started with, and faze, the shared
// session database (internal/sessiondb). The session record and the runtime
// documents that used to sit beside it as files (the dedup journal,
// instruction caches, goals, archives) live in faze; their legacy files
// survive only as one-time import sources.
//
// The faze backend itself lives in msglog.go: the record carries everything
// but the messages, and each message sits under its own key in the message
// log, so a save appends a turn instead of rewriting the transcript.

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ceraa/harness/llm"
	"ceraa/harness/redact"
	"ceraa/internal/logger"
	"ceraa/internal/textutil"
)

// storage is the record-level backend a Store is built over.
type storage interface {
	// Load returns the record bytes, or os.ErrNotExist when there is none.
	Load(id string) ([]byte, error)
	Save(id string, data []byte) error
	Delete(id string) error
	Exists(id string) bool
	Modified(id string) (time.Time, error)
	List() ([]string, error)
}

// SessionMeta is the memory a save records beside the session, so a list
// surface can show it without decoding the conversation. It lives under the
// smt\x00 namespace; before memories existed that key held only the write
// time, eight bytes big-endian, which Modified still accepts.
type SessionMeta struct {
	Title    string `json:"title"`
	Messages int    `json:"messages"`
	Runs     int    `json:"runs"`
	MtimeNS  int64  `json:"mtime_ns"`
	// The recent-sessions digest, folded at save time beside the title so
	// building a <recent-sessions> block reads this index instead of
	// decoding every transcript. Scope and Kind gate who may see the
	// excerpts; LastUser and LastAssistant are already stripped of
	// injected blocks, redacted, collapsed and truncated, so the digest
	// never carries more of a conversation than the block would print.
	Scope         string `json:"scope,omitempty"`
	Kind          string `json:"kind,omitempty"`
	ParentID      string `json:"parent_id,omitempty"`
	WorkDir       string `json:"work_dir,omitempty"`
	LastUser      string `json:"last_user,omitempty"`
	LastAssistant string `json:"last_assistant,omitempty"`
}

// memoryWriter is a backend that can store the memory beside the record in
// one write. Backends without it keep the plain save.
type memoryWriter interface {
	SaveWithMemory(id string, data, memory []byte) error
}

// memoryLister is a backend that can return every stored memory without
// loading the sessions themselves.
type memoryLister interface {
	ListMemories() (map[string][]byte, error)
}

// SessionMetaRecord is one entry of the memory index: the session id, its
// write time, and the memory when the backend holds one. A record that
// predates the index carries no memory, and its caller loads the session.
type SessionMetaRecord struct {
	ID        string
	UpdatedAt time.Time
	Meta      *SessionMeta
}

// sessionMetaOf folds a session at save time, when the whole
// conversation is in hand anyway.
func sessionMetaOf(sess *Session) []byte {
	meta := SessionMeta{
		Title:    sess.DisplayTitle(),
		Messages: len(sess.Messages),
		Runs:     len(sess.Runs),
		MtimeNS:  time.Now().UnixNano(),
		Scope:    sess.Scope,
		Kind:     sess.Kind,
		ParentID: sess.ParentID,
		WorkDir:  sess.WorkDir,
	}
	meta.LastUser, meta.LastAssistant = LastExcerpts(sess)
	raw, err := json.Marshal(meta)
	if err != nil {
		return nil
	}
	return raw
}

// LastExcerpts returns the last user and assistant texts of a session,
// cleaned for digest display: injected blocks stripped, secrets redacted,
// whitespace collapsed, truncated to 240 and 320 runes. Tool results,
// system notes and goal continuations never qualify. It is the one
// excerpt rule, shared by the save-time digest and the recall tail, so
// the two surfaces cannot drift on what a session's last words were.
func LastExcerpts(sess *Session) (user, assistant string) {
	for i := len(sess.Messages) - 1; i >= 0 && (user == "" || assistant == ""); i-- {
		m := sess.Messages[i]
		switch m.Role {
		case llm.RoleUser:
			if user == "" {
				user = cleanExcerpt(m.Content, 240)
			}
		case llm.RoleAssistant:
			if assistant == "" {
				assistant = cleanExcerpt(m.Content, 320)
			}
		}
	}
	return user, assistant
}

// cleanExcerpt is LastExcerpts' per-message rule. Empty means the message
// carried nothing a person said: only an injected block, a system note,
// or a goal continuation.
func cleanExcerpt(content string, limit int) string {
	text := strings.TrimSpace(textutil.StripInjectedBlocks(content))
	if text == "" || strings.HasPrefix(text, "[system note]") || strings.HasPrefix(text, "[goal continuation]") {
		return ""
	}
	text = strings.Join(strings.Fields(redact.SecretsInText(text)), " ")
	return textutil.TruncateRunes(text, limit, "...")
}

// metaTime reads the write time out of a session metadata record: the
// eight-byte big-endian nanoseconds the store wrote before memories existed,
// or the memory JSON that carries it now.
func metaTime(raw []byte, id string) (time.Time, error) {
	if len(raw) == 8 {
		return time.Unix(0, int64(binary.BigEndian.Uint64(raw))), nil
	}
	var meta SessionMeta
	if err := json.Unmarshal(raw, &meta); err == nil && meta.MtimeNS != 0 {
		return time.Unix(0, meta.MtimeNS), nil
	}
	return time.Time{}, fmt.Errorf("stat session %s: corrupt write time", id)
}

// mtimeSetter is faze's ability to record the write time a record carried in
// from the filesystem, so an imported session keeps its original activity
// date for the idle sweeper.
type mtimeSetter interface {
	saveWithMtime(id string, data []byte, mtime time.Time) error
}

// isSidecarID reports whether id is the record part of a sidecar file name
// (<id>.compacted.json and friends), which stay files beside the sessions.
func isSidecarID(id string) bool {
	for _, suffix := range []string{".compacted", ".todos", ".goal"} {
		if strings.HasSuffix(id, suffix) {
			return true
		}
	}
	return false
}

func importSessionFiles(dir string, st storage) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		logger.Get().Warn("sessionstore: read session dir: " + err.Error())
		return
	}
	imported := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") || name == "inbox.json" {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if isSidecarID(id) {
			continue
		}
		path := filepath.Join(dir, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			logger.Get().Warn("sessionstore: read " + name + ": " + err.Error())
			continue
		}
		// A session record is a JSON object carrying its id; anything else in
		// this directory is not ours to move.
		var probe struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &probe) != nil || probe.ID == "" {
			continue
		}
		if st.Exists(id) {
			// faze already holds this id. Carry the file over only when it
			// is strictly newer than the faze record; otherwise park the
			// copy untouched, so a stale file can never clobber fresher
			// history (the amnesia shape: park beats import).
			info, ierr := entry.Info()
			fzTime, merr := st.Modified(id)
			if ierr != nil || merr != nil || !info.ModTime().After(fzTime) {
				_ = os.Rename(path, path+".pre-faze")
				continue
			}
		}
		var saveErr error
		saved := false
		if ms, ok := st.(mtimeSetter); ok {
			if info, ierr := entry.Info(); ierr == nil {
				saveErr = ms.saveWithMtime(id, raw, info.ModTime())
				saved = saveErr == nil
			}
		}
		if !saved {
			saveErr = st.Save(id, raw)
		}
		if saveErr != nil {
			logger.Get().Warn("sessionstore: import " + name + ": " + saveErr.Error())
			continue
		}
		if rerr := os.Rename(path, path+".pre-faze"); rerr != nil {
			// The record is in faze; a failed rename only leaves the file for
			// the next pass to park.
			logger.Get().Warn("sessionstore: park " + name + ": " + rerr.Error())
			continue
		}
		imported++
	}
	if imported > 0 {
		logger.Get().Info(fmt.Sprintf("sessionstore: imported %d session file(s) into faze", imported))
	}
}
