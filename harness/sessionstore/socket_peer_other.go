//go:build !linux

package sessionstore

import "net"

// Off Linux there is no portable peer-ancestry check wired here, so the
// socket keeps its same-account posture and capability scoping does not
// engage. Stated plainly rather than implied: descendant confinement is
// a Linux property today.
func peerPID(conn net.Conn) int { return 0 }

func peerIsDescendant(pid int) bool { return false }
