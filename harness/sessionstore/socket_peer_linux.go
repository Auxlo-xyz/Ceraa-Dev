//go:build linux

package sessionstore

// socket_peer_linux.go identifies who is on the other end of the session
// socket. Same uid is not identity: an auto-installed mcp, an agent
// shell, and the operator's CLI all run as the same account. What
// separates them is ancestry. The operator's CLI is started from their
// terminal, outside the daemon's process tree. Everything the daemon
// spawned, mcp children and agent shells included, is a descendant, and
// descendants get capability-scoped ops only.

import (
	"net"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// peerPID reads the connecting process id from SO_PEERCRED.
func peerPID(conn net.Conn) int {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return 0
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0
	}
	pid := 0
	_ = raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err == nil && cred != nil {
			pid = int(cred.Pid)
		}
	})
	return pid
}

// peerIsDescendant reports whether pid sits in this process's tree.
// The daemon itself (in-process tests, a self-dial) is not a descendant.
// A child that double-forks and reparents escapes this check; that is
// the same-uid limit stated plainly, not a silent claim.
func peerIsDescendant(pid int) bool {
	self := os.Getpid()
	if pid <= 0 || pid == self {
		return false
	}
	for depth := 0; depth < 64 && pid > 1; depth++ {
		ppid := parentPID(pid)
		if ppid == self {
			return true
		}
		if ppid <= 0 || ppid == pid {
			return false
		}
		pid = ppid
	}
	return false
}

func parentPID(pid int) int {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	// comm may carry spaces and parens; fields after the last ')' are
	// state, ppid, ...
	s := string(raw)
	i := strings.LastIndex(s, ")")
	if i < 0 {
		return 0
	}
	fields := strings.Fields(s[i+1:])
	if len(fields) < 2 {
		return 0
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0
	}
	return ppid
}
