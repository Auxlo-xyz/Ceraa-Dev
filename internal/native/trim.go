//go:build cgo && linux

// Package native holds small cgo-backed process-level helpers.
//
// TrimLoop periodically returns freed glibc heap to the OS. The bot's
// native allocations (the faze cgo engine and any C-side buffers) ride
// glibc malloc, which keeps freed memory mapped, so boot-time transients
// would otherwise leave the resident set at their high-water mark forever.
package native

/*
#include <malloc.h>
*/
import "C"

import (
	"ceraa/internal/envs"
	"strconv"
	"time"
)

// trimOnce calls malloc_trim(0); it returns the number of bytes released.
func trimOnce() int64 {
	return int64(C.malloc_trim(0))
}

// TrimLoop starts the periodic trimmer and returns immediately. The first
// trim fires after bootSettle, so it catches the whole boot transient
// wave; subsequent trims run every interval seconds. CERAA_MALLOC_TRIM_SECS
// overrides the interval; 0 disables the loop entirely.
func TrimLoop(bootSettle time.Duration) {
	interval := 10 * time.Minute
	if v := envs.Raw("CERAA_MALLOC_TRIM_SECS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			if n <= 0 {
				return
			}
			interval = time.Duration(n) * time.Second
		}
	}
	go func() {
		time.Sleep(bootSettle)
		trimOnce()
		for range time.Tick(interval) {
			trimOnce()
		}
	}()
}
