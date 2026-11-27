//go:build linux

package tool

// plugininst_linux.go: the resource half of the auto lane's containment.
// Go gives no pre-start rlimit hook on Linux, so the caps land with
// prlimit64 on the fresh pid, milliseconds after spawn; the small window
// before they land is the price of enforcing them in-process. A cap that
// fails to land fails the spawn outright.

import (
	"fmt"
	"os/exec"
	"syscall"
	"unsafe"
)

const (
	autoLimitCPU    = 600 // seconds of CPU
	autoLimitNoFile = 256 // open file descriptors
)

// sandboxProfile caps a started child's CPU time and file descriptors.
// Deliberately no RLIMIT_AS: Go, node and other runtimes reserve large
// ranges of virtual address space that never become resident, so an AS cap
// kills honest servers while capping nothing a real runaway cares about.
// The environment whitelist and the directory confinement are the real
// gates; this profile only keeps a runaway from burning the box.
func sandboxProfile(cmd *exec.Cmd) error {
	if cmd.Process == nil || cmd.Process.Pid <= 0 {
		return fmt.Errorf("no child process to cap")
	}
	caps := []struct {
		resource int
		cur, max uint64
	}{
		{syscall.RLIMIT_CPU, autoLimitCPU, autoLimitCPU},
		{syscall.RLIMIT_NOFILE, autoLimitNoFile, autoLimitNoFile},
	}
	for _, cap := range caps {
		lim := syscall.Rlimit{Cur: cap.cur, Max: cap.max}
		_, _, errno := syscall.Syscall6(syscall.SYS_PRLIMIT64,
			uintptr(cmd.Process.Pid), uintptr(cap.resource),
			uintptr(unsafe.Pointer(&lim)), 0, 0, 0)
		if errno != 0 {
			if errno == syscall.ESRCH {
				return fmt.Errorf("the child exited before its cap landed")
			}
			return fmt.Errorf("prlimit64 for resource %d failed: %w", cap.resource, errno)
		}
	}
	return nil
}
