//go:build !cgo

// Package native holds small process-level helpers. This is the no-cgo
// fallback: without cgo there is no glibc heap of our own to trim.
package native

import "time"

// TrimLoop is a no-op in non-cgo builds.
func TrimLoop(bootSettle time.Duration) {}
