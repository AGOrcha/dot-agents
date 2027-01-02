//go:build unix

package service

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// What is left here is POSIX-only by nature, not by transport: signal
// delivery and directory permissions. The operator loop over a real control
// endpoint lives in endpoint_test.go and runs on every platform.

// TestService_ShutsDownOnSIGINT pins the foreground contract systemd and
// launchd rely on: a terminal interrupt brings the service down cleanly.
// (On Windows the equivalent interrupt is a console control event, which a
// process cannot deliver to itself without taking the test runner down with
// it; the same shutdown path is covered there by `da service stop`.)
func TestService_ShutsDownOnSIGINT(t *testing.T) {
	inst := startInstance(t)

	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatalf("signal: %v", err)
	}
	waitForExit(t, inst)

	if _, ok := readPIDFile(inst.pidFile); ok {
		t.Error("the service must release its pidfile after a signal shutdown")
	}
}

// TestStop_ReportsAPidfileItCannotClear covers the unhappy half of the stale
// pidfile path: the file is there, nothing answers, and the removal itself
// fails. The read-only parent directory that forces it is POSIX-specific.
func TestStop_ReportsAPidfileItCannotClear(t *testing.T) {
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(locked, pidFileName)
	if err := writePIDFile(pidFile, 4242); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	_, err := execute(t, repoDeps(dir), "stop",
		"--"+controlSocketFlag, filepath.Join(dir, "ctl.sock"), "--"+pidFileFlag, pidFile)
	if err == nil {
		t.Fatal("expected stop to report the pidfile it could not remove")
	}
	if !strings.Contains(err.Error(), pidFile) {
		t.Errorf("error %q should name the pidfile", err)
	}
}
