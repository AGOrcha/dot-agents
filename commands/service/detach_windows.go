//go:build windows

package service

import "syscall"

// detachedProcess is Windows' DETACHED_PROCESS creation flag: the child runs
// with no console of its own and does not inherit the caller's, so closing
// the starting console window does not deliver a control event to the
// service. It is the Windows counterpart of Setsid.
const detachedProcess = 0x00000008

// detachSysProcAttr creates the detached service without a console, so it
// outlives the console session that started it.
func detachSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: detachedProcess}
}
