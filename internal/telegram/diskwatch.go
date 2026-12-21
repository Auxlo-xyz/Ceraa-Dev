package telegram

import (
	"ceraa/internal/envs"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"ceraa/internal/agentnote"
	"ceraa/internal/logger"
	"ceraa/internal/paths"
)

// The disk guard answers one question: is the device Ceraa lives on about to
// stop being able to write? Sessions, stores and downloads all land on it, so
// a full device does not degrade the bot, it ends it. At the warning threshold
// the guard queues a note the agent reads on its next run, so the reminder
// arrives through the agent's own voice rather than as a second system.
//
// It is a reminder system, not a one-shot alarm: after the first note the
// guard goes quiet while usage stays below the re-arm band, but a device that
// stays above the threshold gets one note every gap so the reminder cannot be
// forgotten by simply ignoring it.

const (
	diskWarnThresholdDefault = 90.0
	diskCheckIntervalDefault = 15 * time.Minute
	// Re-arm band: after a warning, usage must drop this far below the
	// threshold before the next crossing warns again.
	diskRearmDelta = 5.0
	// Even while usage stays above the threshold, never re-remind faster
	// than this.
	diskRemindGap = 6 * time.Hour
)

// diskWatchState persists across restarts so a boot while the device is
// already above the threshold does not greet with a duplicate.
type diskWatchState struct {
	Armed          bool      `json:"armed"`
	LastPct        float64   `json:"last_pct"`
	LastRemindedAt time.Time `json:"last_reminded_at,omitempty"`
}

// diskUsageSource answers used-percent for the device holding dir. Overridden
// in tests; the real one reads the filesystem.
var diskUsageSource = func(dir string) (float64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	total := float64(st.Blocks) * float64(st.Bsize)
	free := float64(st.Bavail) * float64(st.Bsize)
	if total <= 0 {
		return 0, fmt.Errorf("statfs: zero capacity for %s", dir)
	}
	return 100 * (total - free) / total, nil
}

func diskWatchEnvDuration(name string, fallback time.Duration) time.Duration {
	raw := envs.Raw(name)
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < time.Minute {
		return fallback
	}
	return d
}

func diskWatchEnvFloat(name string, fallback float64) float64 {
	raw := envs.Raw(name)
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v <= 0 || v >= 100 {
		return fallback
	}
	return v
}

// startDiskWatch runs the guard until ctx ends. Env-tunable so a box with a
// different layout can tune it without a rebuild: CERAA_DISK_CHECK_INTERVAL
// (a duration, 15m default, 1m floor) and CERAA_DISK_WARN_PCT (90 default).
func startDiskWatch(ctx context.Context) {
	interval := diskWatchEnvDuration("CERAA_DISK_CHECK_INTERVAL", diskCheckIntervalDefault)
	threshold := diskWatchEnvFloat("CERAA_DISK_WARN_PCT", diskWarnThresholdDefault)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		// One check at start too: a boot onto an already-full device should
		// not wait a full interval to notice.
		checkDiskThreshold(threshold)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				checkDiskThreshold(threshold)
			}
		}
	}()
}

func diskWatchStatePath() string {
	return filepath.Join(paths.DataDir(), "diskwatch-state.json")
}

func loadDiskWatchState() diskWatchState {
	seeded := latestDiskNoteTime()
	raw, err := os.ReadFile(diskWatchStatePath())
	var s diskWatchState
	if err != nil || json.Unmarshal(raw, &s) != nil {
		if seeded.IsZero() {
			// Genuinely fresh: nothing on file, nothing queued. A boot onto
			// an already-full device greets once.
			return diskWatchState{Armed: true}
		}
		return diskWatchState{Armed: false, LastRemindedAt: seeded}
	}
	return s
}

// latestDiskNoteTime seeds a fresh state with the newest queued disk note's
// timestamp. The state file carries the last reminder, but a state loss is a
// restart-shaped event, and the queued notes survive it: if a disk note was
// written inside the gap, the fresh state inherits that reminder instead of
// greeting the boot with a duplicate.
func latestDiskNoteTime() time.Time {
	entries, err := os.ReadDir(agentnote.Dir())
	if err != nil {
		return time.Time{}
	}
	var latest time.Time
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" || !strings.HasSuffix(e.Name(), "-disk.json") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().After(latest) {
			latest = info.ModTime()
		}
	}
	return latest
}

func saveDiskWatchState(s diskWatchState) {
	b, err := json.Marshal(s)
	if err != nil {
		return
	}
	path := diskWatchStatePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".diskwatch-*.tmp")
	if err != nil {
		return
	}
	name := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return
	}
	_ = tmp.Close()
	_ = os.Rename(name, path)
}

// checkDiskThreshold is one pass of the guard: read usage, decide whether the
// reminder is due, queue the note when it is. Best effort end to end: a guard
// that cannot read the filesystem or write its state must never take the bot
// down with it.
func checkDiskThreshold(threshold float64) {
	pct, err := diskUsageSource(paths.DataDir())
	if err != nil {
		logger.Warn("disk watch: " + err.Error())
		return
	}
	state := loadDiskWatchState()
	state.LastPct = pct
	due := false
	switch {
	case pct < threshold-diskRearmDelta:
		// Safely below the band: the next crossing warns again. A note still
		// waiting to drain is stale by now, so drop it instead of letting the
		// next turn spend its tokens on a problem that is already gone.
		state.Armed = true
		agentnote.Remove("disk")
	case pct < threshold:
		// Inside the band: hold whatever state we had, no flapping.
	default:
		if state.Armed || time.Since(state.LastRemindedAt) >= diskRemindGap {
			due = true
			state.Armed = false
			state.LastRemindedAt = time.Now()
		}
	}
	if due {
		body := fmt.Sprintf(
			"Disk usage on %s is at %.0f%% (warning threshold %.0f%%). "+
				"Check what is consuming space on this device, clean up anything that is clearly stale, "+
				"and tell the user what you found and what, if anything, you need from them.",
			paths.DataDir(), pct, threshold)
		if err := agentnote.Write("disk", body); err != nil {
			logger.Warn("disk watch: queue note: " + err.Error())
		} else {
			logger.Info(fmt.Sprintf("disk watch: %.0f%% at or above %.0f%% threshold; queued agent note", pct, threshold))
		}
	}
	saveDiskWatchState(state)
}
