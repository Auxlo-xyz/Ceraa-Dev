// Package memtrim periodically returns unused Go heap to the OS.
//
// The Go runtime only scavenges eagerly under GC pressure. A long-lived
// daemon with a generous GOMEMLIMIT therefore keeps the peak of every boot
// wave resident, and the resident set follows the high-water mark instead of
// the live heap. This is the Go-heap counterpart of internal/native.TrimLoop,
// which does the same for the glibc heap behind the cgo engine.
package memtrim

import (
	"ceraa/internal/envs"
	"runtime/debug"
	"strconv"
	"time"
)

// Loop starts the periodic Go-heap trimmer and returns immediately. The
// first trim fires after bootSettle so it catches the whole boot transient
// wave; later trims run every interval. CERAA_GO_TRIM_SECS overrides the
// interval; 0 disables the loop entirely.
func Loop(bootSettle time.Duration) {
	interval, on := interval()
	if !on {
		return
	}
	go func() {
		time.Sleep(bootSettle)
		debug.FreeOSMemory()
		for range time.Tick(interval) {
			debug.FreeOSMemory()
		}
	}()
}

// interval resolves the trim interval from the environment: ten minutes by
// default, a positive CERAA_GO_TRIM_SECS wins, and a zero or negative value
// turns the loop off.
func interval() (time.Duration, bool) {
	const def = 10 * time.Minute
	v := envs.Raw("CERAA_GO_TRIM_SECS")
	if v == "" {
		return def, true
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def, true
	}
	if n <= 0 {
		return 0, false
	}
	return time.Duration(n) * time.Second, true
}
