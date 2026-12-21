package logger

import (
	"ceraa/harness/redact"
	"ceraa/internal/envs"
	"ceraa/internal/paths"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// Logger maps to soraacode observability/logging.ts + utils/logger.js
//
// Every message is scrubbed through redact.SecretsInText before it touches
// disk. The log is where raw errors land, and raw errors quote request URLs:
// a Telegram Bot API url.Error carries the bot token whole, a provider error
// can echo its key. Callers cannot be trusted to pre-redact every error they
// log, so the sink does it, against both the credential patterns and every
// literal the process registered (bot token, provider keys, stored secrets).
type Logger struct {
	mu      sync.Mutex
	file    *os.File
	path    string
	size    int64
	maxSize int64
}

var defaultLogger *Logger
var initOnce sync.Once

// DefaultMaxBytes caps ceraa.log before rotation. Three rotated files are
// kept beside it (ceraa.log.1 .. .3), so the log's disk footprint is bounded
// at roughly four times this. CERAA_LOG_MAX_BYTES overrides; 0 disables.
const DefaultMaxBytes = 10 << 20

const rotatedFiles = 3

func maxLogBytes() int64 {
	if raw := envs.Raw("CERAA_LOG_MAX_BYTES"); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
			return n
		}
	}
	return DefaultMaxBytes
}

// Initialize creates the logger at <data dir>/logs/ceraa.log unless path
// or CERAA_LOG_FILE say otherwise.
// Maps to soraacode initializeLogger + flushLogger
//
// CERAA_LOG_FILE overrides the resolved path. The test suite points it at
// its own temp directory so test runs never write into the live log: a log
// kept as the record of what a provider actually did cannot also be the
// test suite's scratch file.
//
// The file is 0600 inside a 0700 directory, and an existing file or
// directory left wider by an older build is tightened on open: the log
// records previews, tool activity and error text, none of it other users'
// business on a shared box.
func Initialize(path string) (*Logger, error) {
	if path == "" {
		path = envs.Raw("CERAA_LOG_FILE")
	}
	if path == "" {
		path = filepath.Join(paths.DataDir(), "logs", "ceraa.log")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(dir, 0o700)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	_ = f.Chmod(0o600)
	var size int64
	if info, err := f.Stat(); err == nil {
		size = info.Size()
	}
	l := &Logger{file: f, path: path, size: size, maxSize: maxLogBytes()}
	defaultLogger = l
	return l, nil
}

func Get() *Logger {
	if defaultLogger == nil {
		// Lazy init
		Initialize("")
	}
	return defaultLogger
}

// Path reports the file this logger writes to, so a caller can assert the log
// is where it was meant to be. The suite needs that: a test that cannot see the
// path cannot prove it stayed out of the live log.
func (l *Logger) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

func (l *Logger) log(level, msg string) {
	if l == nil || l.file == nil {
		return
	}
	line := fmt.Sprintf("[%s] %s: %s\n",
		time.Now().Format("2006-01-02 15:04:05"), level, redact.SecretsInText(msg))
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.maxSize > 0 && l.size > 0 && l.size+int64(len(line)) > l.maxSize {
		l.rotateLocked()
	}
	n, _ := l.file.WriteString(line)
	l.size += int64(n)
}

// rotateLocked shifts ceraa.log.1..N up one, moves the live file to .1 and
// reopens a fresh 0600 file. Best effort: a failed rotation keeps writing to
// the current file rather than losing the log line that triggered it.
func (l *Logger) rotateLocked() {
	_ = l.file.Close()
	for i := rotatedFiles - 1; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", l.path, i), fmt.Sprintf("%s.%d", l.path, i+1))
	}
	_ = os.Rename(l.path, l.path+".1")
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		// Reopen whatever is at the path so logging continues.
		f, err = os.OpenFile(l.path+".1", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			l.file = nil
			return
		}
	}
	_ = f.Chmod(0o600)
	l.file = f
	l.size = 0
	if info, err := f.Stat(); err == nil {
		l.size = info.Size()
	}
}

func (l *Logger) Info(msg string)  { l.log("INFO", msg) }
func (l *Logger) Warn(msg string)  { l.log("WARN", msg) }
func (l *Logger) Error(msg string) { l.log("ERROR", msg) }
func (l *Logger) Debug(msg string) { l.log("DEBUG", msg) }

func (l *Logger) Flush() error {
	if l == nil || l.file == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.file.Sync()
}

func (l *Logger) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	return l.file.Close()
}

// Global helpers like soraacode logger.js
func Info(msg string)  { Get().Info(msg) }
func Warn(msg string)  { Get().Warn(msg) }
func Error(msg string) { Get().Error(msg) }
func Debug(msg string) { Get().Debug(msg) }
func Flush() error     { return Get().Flush() }

// SafeBackgroundTask runs fn in goroutine and logs panic, maps to soraacode utils/safe-background-task.js
func SafeBackgroundTask(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				Error(fmt.Sprintf("background task %s panic: %v", name, r))
			}
		}()
		fn()
	}()
}
