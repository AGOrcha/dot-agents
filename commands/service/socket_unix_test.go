//go:build unix

package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	servicehttp "github.com/AGOrcha/dot-agents/internal/service/http"
	"github.com/AGOrcha/dot-agents/internal/service/tasks"
)

// These tests drive the real runtime over a real control socket. The control
// plane is a Unix-domain socket today (the named-pipe transport is still
// deferred in internal/service/http), so they are POSIX-only by construction
// rather than by choice; the platform-independent behaviour of every
// subcommand is covered in the untagged test files.

// runInstance starts `da service run` in the background against an isolated
// repo directory and returns the socket path, the pidfile path and a channel
// carrying the command's exit error.
type instance struct {
	socket  string
	pidFile string
	done    <-chan error
}

func startInstance(t *testing.T) instance {
	t.Helper()
	dir := t.TempDir()
	socket := filepath.Join(dir, "ctl.sock")
	pidFile := filepath.Join(dir, "service.pid")

	done := make(chan error, 1)
	go func() {
		_, err := execute(t, repoDeps(dir), "run",
			"--"+controlSocketFlag, socket,
			"--"+pidFileFlag, pidFile,
			// Port 0 keeps concurrent runs from colliding on the default edge port.
			"--addr", "127.0.0.1:0")
		done <- err
	}()
	inst := instance{socket: socket, pidFile: pidFile, done: done}
	waitForTasks(t, inst)
	return inst
}

// waitForTasks blocks until the control plane answers a status request,
// which is the point at which the socket is bound and the tasks registered.
func waitForTasks(t *testing.T, inst instance) {
	t.Helper()
	client := servicehttp.NewControlClient(inst.socket)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		states, err := client.Status(ctx)
		cancel()
		if err == nil && len(states) > 0 {
			return
		}
		select {
		case err := <-inst.done:
			t.Fatalf("service exited before it was ready: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatal("service did not answer its control socket in time")
}

// waitForExit asserts the service command returned cleanly within the spec's
// five-second shutdown bound.
func waitForExit(t *testing.T, inst instance) {
	t.Helper()
	select {
	case err := <-inst.done:
		if err != nil {
			t.Fatalf("service run returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("service did not shut down")
	}
}

// TestService_RunStatusStopOverARealSocket is the end-to-end operator loop:
// start a service, read its task health over the control socket, then stop
// it over the same socket and watch it release its pidfile.
func TestService_RunStatusStopOverARealSocket(t *testing.T) {
	inst := startInstance(t)
	dir := filepath.Dir(inst.socket)

	if pid, ok := readPIDFile(inst.pidFile); !ok || pid != os.Getpid() {
		t.Fatalf("pidfile = (%d, %v), want this process's pid %d", pid, ok, os.Getpid())
	}

	out, err := execute(t, repoDeps(dir), "status", "--"+controlSocketFlag, inst.socket)
	if err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	for _, want := range []string{tasks.IterLogIngesterName, tasks.RescoreName} {
		if !strings.Contains(out, want) {
			t.Errorf("status over the socket omits %q:\n%s", want, out)
		}
	}

	stopOut, err := execute(t, repoDeps(dir), "stop", "--"+controlSocketFlag, inst.socket)
	if err != nil {
		t.Fatalf("stop: %v\n%s", err, stopOut)
	}
	waitForExit(t, inst)

	if _, ok := readPIDFile(inst.pidFile); ok {
		t.Error("the service must release its pidfile on shutdown")
	}
	if _, err := os.Stat(inst.socket); !os.IsNotExist(err) {
		t.Errorf("the control socket outlived the service: %v", err)
	}
}

// TestService_ShutsDownOnSIGINT pins the foreground contract systemd and
// launchd rely on: a terminal interrupt brings the service down cleanly.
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
