//go:build unix

package service

import "syscall"

// detachSysProcAttr puts the detached service in its own session (Setsid),
// which detaches it from the starting shell's controlling terminal and
// process group: a Ctrl-C in that shell then reaches the shell's own job,
// not the service. `da service stop` (or SIGTERM to the pid) is how the
// detached instance comes down.
func detachSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}
