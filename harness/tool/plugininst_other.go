//go:build !linux

package tool

import "os/exec"

// sandboxProfile is a no-op off Linux: the platform has no portable rlimit
// story, so the profile degrades to the environment whitelist and the
// directory confinement, which do carry.
func sandboxProfile(cmd *exec.Cmd) error { return nil }
