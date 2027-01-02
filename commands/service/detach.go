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

// detachedChild is a started background instance: its pid, and a one-shot
// channel carrying the process's exit result. The starting command watches
// both that channel and the control socket, so a child that dies during
// startup is reported instead of being announced as running.
type detachedChild struct {
	pid    int
	exited chan error
	err    error
	done   bool
}

// exitedNow reports whether the child has already exited, without blocking.
func (c *detachedChild) exitedNow() (error, bool) {
	if c.done {
		return c.err, true
	}
	select {
	case err := <-c.exited:
		c.err, c.done = err, true
		return c.err, true
	default:
		return nil, false
	}
}

// spawnDetachedProcess re-executes this da binary with args as a background
// child whose output is appended to logPath, implementing `da service run -d`
// (spec D1).
//
// Re-exec rather than an in-process goroutine is what makes the mode a
// daemon: the child must outlive this command's process, and it must not
// inherit the terminal's session or process group, or a Ctrl-C in the
// starting shell would take the service down with it. The per-OS detach
// attributes are the only platform-specific part.
//
// The child's stdout and stderr go to the log file rather than /dev/null: a
// detached process has no other way to say why it could not start, and the
// starting command quotes that file back when the child dies. The process is
// reaped by a background goroutine so its exit is observable during startup;
// once this command returns the child is reparented to init.
func spawnDetachedProcess(args []string, logPath string) (*detachedChild, error) {
	exe, err := osExecutable()
	if err != nil {
		return nil, fmt.Errorf("locate the da binary: %w", err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, logFilePerm)
	if err != nil {
		return nil, fmt.Errorf("open the service log %s: %w", logPath, err)
	}
	defer logFile.Close()

	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = detachSysProcAttr()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	child := &detachedChild{pid: cmd.Process.Pid, exited: make(chan error, 1)}
	go func() { child.exited <- cmd.Wait() }()
	return child, nil
}
