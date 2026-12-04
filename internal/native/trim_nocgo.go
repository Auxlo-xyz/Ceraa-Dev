//go:build !cgo || !linux

// Package native holds small process-level helpers. This is the fallback for
// builds without cgo or off Linux: there is no glibc heap of our own to trim.
package native

import "time"

// TrimLoop is a no-op in non-cgo builds.
func TrimLoop(bootSettle time.Duration) {}
