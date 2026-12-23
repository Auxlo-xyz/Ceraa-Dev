package memrie

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ceraa/internal/config"
	"ceraa/internal/logger"
	"ceraa/internal/pathguard"
)

// Media memory (Memrie 0.7.0, additive in protocol 1). A file the
// user sends is remembered as a descriptor claim: the descriptor
// text is what match and recall search, and the media reference
// riding the hit is what lets the model reattach the original
// file with send_media. The file bytes never enter context.
//
// Mode behaviour matches the rest of the engine client: off never
// spawns the sidecar and captures nothing, shadow and memrie both
// write the engine database (shadow writes only there, so the old
// stores keep sole ownership of their files), and every failure
// degrades to a log line. Capture runs in the background: hashing
// a large video must never block the turn the file arrived on.

// MediaRef is the media object a match or recall hit gains when
// the hit is a media descriptor claim.
type MediaRef struct {
	ClaimID     string `json:"claim_id"`
	MediaKind   string `json:"media_kind"`
	ContentHash string `json:"content_hash"`
	Descriptor  string `json:"descriptor"`
	Caption     string `json:"caption,omitempty"`
	Filename    string `json:"filename,omitempty"`
	MimeType    string `json:"mime_type,omitempty"`
	Path        string `json:"path,omitempty"`
	FileID      string `json:"file_id,omitempty"`
	AlbumID     string `json:"album_id,omitempty"`
	Scope       string `json:"scope"`
	AuthorID    string `json:"author_id,omitempty"`
	Width       int64  `json:"width,omitempty"`
	Height      int64  `json:"height,omitempty"`
	DurationMs  int64  `json:"duration_ms,omitempty"`
	SizeBytes   int64  `json:"size_bytes,omitempty"`
	SeenCount   int64  `json:"seen_count,omitempty"`
}

// MediaCapture is one arriving file, as the surface that received
// it knows it. Descriptor carries whatever text already describes
// the file (a transcription, OCR output, or a session model
// description) when the surface has one; Caption and Filename are
// the sender's own words. ContentHash may be left empty when Path
// names a readable local file: capture hashes it. Scope is the
// privacy scope verbatim and is required, because the engine
// defaults a missing scope to owner and a group file must never
// land there by omission.
type MediaCapture struct {
	MediaKind   string
	ContentHash string
	Descriptor  string
	Caption     string
	Filename    string
	MimeType    string
	Path        string
	FileID      string
	AlbumID     string
	Scope       string
	AuthorID    string
	Session     string
	Source      string
	Width       int64
	Height      int64
	DurationMs  int64
	SizeBytes   int64
}

// MediaPut sends one media_put. The engine requires a content
// hash (or a readable path it can hash itself) and some
// descriptor text; both are settled here so a caller mistake
// fails locally instead of as a protocol error.
func (c *Client) MediaPut(ctx context.Context, capture MediaCapture) (map[string]any, error) {
	params, err := mediaPutParams(capture)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = c.CallLong(ctx, 30*time.Second, "media_put", params, &out)
	return out, err
}

func mediaPutParams(capture MediaCapture) (map[string]any, error) {
	if strings.TrimSpace(capture.Scope) == "" {
		return nil, fmt.Errorf("media capture: scope is required")
	}
	if strings.TrimSpace(capture.ContentHash) == "" && strings.TrimSpace(capture.Path) == "" {
		return nil, fmt.Errorf("media capture: content_hash is required (or a readable local path)")
	}
	descriptor := mediaDescriptor(capture)
	if descriptor == "" {
		return nil, fmt.Errorf("media capture: descriptor, caption, or filename is required")
	}
	kind := strings.TrimSpace(capture.MediaKind)
	if kind == "" {
		kind = "other"
	}
	source := strings.TrimSpace(capture.Source)
	if source == "" {
		source = "media"
	}
	params := map[string]any{
		"media_kind": kind,
		"descriptor": descriptor,
		"scope":      capture.Scope,
		"source":     source,
	}
	put := func(key, value string) {
		if strings.TrimSpace(value) != "" {
			params[key] = value
		}
	}
	put("content_hash", capture.ContentHash)
	put("caption", capture.Caption)
	put("filename", capture.Filename)
	put("mime_type", capture.MimeType)
	put("path", capture.Path)
	put("file_id", capture.FileID)
	put("album_id", capture.AlbumID)
	put("author_id", capture.AuthorID)
	put("session", capture.Session)
	putNum := func(key string, value int64) {
		if value > 0 {
			params[key] = value
		}
	}
	putNum("width", capture.Width)
	putNum("height", capture.Height)
	putNum("duration_ms", capture.DurationMs)
	putNum("size_bytes", capture.SizeBytes)
	return params, nil
}

// mediaDescriptor builds the searchable text from what the
// surface already knows, strongest signal first: an existing
// description or transcription, then the sender's caption, then
// the filename with its separators opened into words. A bare
// photo with none of those still gets a kind line, so it is
// findable as a photo even before any model describes it; a
// later capture of the same bytes merges richer text in.
func mediaDescriptor(capture MediaCapture) string {
	var parts []string
	for _, part := range []string{capture.Descriptor, capture.Caption} {
		if part = strings.TrimSpace(part); part != "" {
			parts = append(parts, part)
		}
	}
	if name := strings.TrimSpace(capture.Filename); name != "" {
		stem := strings.TrimSuffix(name, filepath.Ext(name))
		words := strings.FieldsFunc(stem, func(r rune) bool {
			return r == '_' || r == '-' || r == '.' || r == ' '
		})
		if len(words) > 0 {
			parts = append(parts, strings.Join(words, " "))
		}
		parts = append(parts, name)
	}
	if len(parts) == 0 {
		kind := strings.TrimSpace(capture.MediaKind)
		if kind == "" {
			kind = "file"
		}
		parts = append(parts, kind+" sent by the user")
	}
	return strings.Join(parts, ". ")
}

// CaptureMedia records one arriving file in the background and
// reports whether capture was accepted. It never blocks the
// caller past a mode check: hashing and the protocol call run in
// a goroutine, and an absent sidecar, an unreadable file, or an
// engine error only logs. Off mode captures nothing, matching
// the rollback contract that the engine is never spawned.
func CaptureMedia(bin string, capture MediaCapture) bool {
	if ModeFromEnv() == ModeOff {
		return false
	}
	if strings.TrimSpace(capture.Scope) == "" {
		logger.Get().Info("memrie media capture skipped (no scope); file not remembered")
		return false
	}
	if bin == "" {
		logger.Get().Info("memrie media capture degraded (binary unresolved); file not remembered")
		return false
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := captureMediaSync(ctx, Shared(bin), capture); err != nil {
			logger.Get().Info(fmt.Sprintf("memrie media capture degraded (%v); file not remembered", err))
		}
	}()
	return true
}

// captureMediaSync hashes the local file when no hash was
// supplied, fills size and mime type from disk, and sends the
// media_put. Split from CaptureMedia so tests can drive it
// without waiting on the goroutine.
func captureMediaSync(ctx context.Context, client *Client, capture MediaCapture) error {
	if capture.Path != "" {
		if info, err := os.Stat(capture.Path); err == nil && info.Mode().IsRegular() {
			if capture.SizeBytes <= 0 {
				capture.SizeBytes = info.Size()
			}
			if capture.Filename == "" {
				capture.Filename = filepath.Base(capture.Path)
			}
		}
		if capture.MimeType == "" {
			capture.MimeType = mime.TypeByExtension(strings.ToLower(filepath.Ext(capture.Path)))
		}
		if strings.TrimSpace(capture.ContentHash) == "" {
			hash, err := hashFile(capture.Path)
			if err != nil {
				return err
			}
			capture.ContentHash = hash
		}
	}
	_, err := client.MediaPut(ctx, capture)
	return err
}

func hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("hash %s: %w", filepath.Base(path), err)
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", fmt.Errorf("hash %s: %w", filepath.Base(path), err)
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// StripMediaForScope is the reattach guard. The engine filters
// hits by scope before ranking, and this checks the media
// reference again on the way into context: a reference stamped
// with a scope the run may not see is dropped whole, and a path
// the file tools would refuse (outside the allowed roots, or
// credential material) is dropped while a provider file_id, when
// present, still rides. The hit text itself is untouched; only
// the ability to resend the file is scope-bound.
func StripMediaForScope(hits []Hit, runScope string) []Hit {
	for i := range hits {
		media := hits[i].Media
		if media == nil {
			continue
		}
		scope := media.Scope
		if scope == "" {
			scope = hits[i].Scope
		}
		if !config.PrivacyVisible(runScope, scope) {
			hits[i].Media = nil
			continue
		}
		if media.Path != "" {
			if _, err := pathguard.Resolve(media.Path, ""); err != nil {
				media.Path = ""
			}
		}
		if media.Path == "" && media.FileID == "" {
			hits[i].Media = nil
		}
	}
	return hits
}

// renderMediaRef names the reattach handle for one hit, after the
// sentence it belongs to: the original file is available to resend,
// and the handle (path, or file_id with its kind) comes last. The
// old form was tool syntax inside memory ("[media photo \"x.jpg\"
// album a1: resend the original with send_media path=\"...\"]");
// send_media's own description already says it takes a path or a
// file_id, so the memory only has to say the original is there and
// where. Empty when the hit carries no usable reference.
func renderMediaRef(h Hit) string {
	media := h.Media
	if media == nil {
		return ""
	}
	kind := media.MediaKind
	if kind == "" {
		kind = "file"
	}
	var b strings.Builder
	b.WriteString(" (original " + kind)
	if media.Filename != "" {
		fmt.Fprintf(&b, " %q", media.Filename)
	}
	if media.AlbumID != "" {
		fmt.Fprintf(&b, ", from album %s,", media.AlbumID)
	}
	switch {
	case media.Path != "":
		fmt.Fprintf(&b, " available to resend: %s", media.Path)
	case media.FileID != "":
		fmt.Fprintf(&b, " available to resend with send_media using file_id %q and kind %q", media.FileID, sendMediaKind(kind))
	default:
		return ""
	}
	b.WriteString(")")
	return b.String()
}

// sendMediaKind maps a stored media kind onto the kind argument
// send_media accepts. A voice note resends as voice; anything
// unrecognised rides as a document, which Telegram always takes.
func sendMediaKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "photo", "video", "audio", "voice", "animation":
		return strings.ToLower(strings.TrimSpace(kind))
	default:
		return "document"
	}
}
