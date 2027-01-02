package service

import (
	"fmt"
	"os"
	"os/exec"
)

// osExecutable locates this binary. It is the seam the detach tests replace
// to drive the "cannot find the binary" leg, which a healthy process cannot
// reach.
var osExecutable = os.Executable

// spawnDetachedProcess re-executes this da binary with args as a background
// child and returns its pid, implementing `da service run -d` (spec D1).
//
// Re-exec rather than an in-process goroutine is what makes the mode a
// daemon: the child must outlive this command's process, and it must not
// inherit the terminal's session or process group, or a Ctrl-C in the
// starting shell would take the service down with it. The per-OS detach
// attributes are the only platform-specific part; everything else — argv
// construction, the pidfile, the banner — is shared.
//
// Standard streams are left nil (exec wires /dev/null, NUL on Windows) so
// the child holds no handle on the caller's terminal. The process handle is
// then released because nothing will ever Wait for it: this command returns
// immediately, and on POSIX the child is reparented to init.
func spawnDetachedProcess(args []string) (int, error) {
	exe, err := osExecutable()
	if err != nil {
		return 0, fmt.Errorf("locate the da binary: %w", err)
	}
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = detachSysProcAttr()
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	// Read the pid before releasing: Release invalidates the handle (it
	// leaves Pid as -1). The release itself is best-effort — the child is
	// already running, so failing the command now would report a failure for
	// a service that is up, and the handle dies with this process anyway.
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	return pid, nil
}
