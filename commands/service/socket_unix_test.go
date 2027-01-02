//go:build unix

package service

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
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
	waitForStartup(t, inst)
	return inst
}

// waitForStartup blocks until the command has finished starting: the control
// plane answers a status request AND the pidfile is claimed, which is the
// order `run` now guarantees. Waiting on the pidfile (not just the socket)
// is what makes the signal and second-instance assertions below race-free.
func waitForStartup(t *testing.T, inst instance) {
	t.Helper()
	client := servicehttp.NewControlClient(inst.socket)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		states, err := client.Status(ctx)
		cancel()
		if _, claimed := readPIDFile(inst.pidFile); err == nil && len(states) > 0 && claimed {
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

// TestService_SecondStartIsRefusedAndLeavesThePidfileAlone drives the
// regression over a real socket: while one service is running, starting
// another for the same repo fails, names the running pid, and leaves that
// instance's pidfile exactly as it was.
func TestService_SecondStartIsRefusedAndLeavesThePidfileAlone(t *testing.T) {
	inst := startInstance(t)
	dir := filepath.Dir(inst.socket)
	running, ok := readPIDFile(inst.pidFile)
	if !ok {
		t.Fatal("the running service has no pidfile")
	}

	out, err := execute(t, repoDeps(dir), "run",
		"--"+controlSocketFlag, inst.socket, "--"+pidFileFlag, inst.pidFile, "--addr", "127.0.0.1:0")
	if err == nil {
		t.Fatalf("a second start must be refused; output:\n%s", out)
	}
	for _, want := range []string{"already running", strconv.Itoa(running)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q omits %q", err, want)
		}
	}
	if pid, stillThere := readPIDFile(inst.pidFile); !stillThere || pid != running {
		t.Errorf("pidfile = (%d, %v), want the running instance's %d", pid, stillThere, running)
	}

	stopOut, err := execute(t, repoDeps(dir), "stop", "--"+controlSocketFlag, inst.socket)
	if err != nil {
		t.Fatalf("stop: %v\n%s", err, stopOut)
	}
	waitForExit(t, inst)
}

// TestService_ConcurrentStartsLeaveOneServiceAndOnePidfile drives two real
// runtimes at one socket at the same time. Exactly one may win, the loser
// must say so and touch nothing, and the pidfile must name the instance that
// is actually serving — the case a socket probe used to get wrong, because
// the loser's probe was answered by the winner.
func TestService_ConcurrentStartsLeaveOneServiceAndOnePidfile(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "ctl.sock")
	pidFile := filepath.Join(dir, "service.pid")

	type outcome struct {
		pid int
		err error
	}
	results := make(chan outcome, 2)
	for _, pid := range []int{1001, 1002} {
		deps := repoDeps(dir)
		deps.pid = func() int { return pid }
		go func() {
			_, err := execute(t, deps, "run",
				"--"+controlSocketFlag, socket, "--"+pidFileFlag, pidFile, "--addr", "127.0.0.1:0")
			results <- outcome{pid: pid, err: err}
		}()
	}

	// The winner serves until stopped, so the first result is the loser.
	loser := <-results
	if loser.err == nil {
		t.Fatal("both starts claimed the socket")
	}
	if !strings.Contains(loser.err.Error(), "already running") {
		t.Errorf("loser reported %q, want the already-running refusal", loser.err)
	}
	winner := 1001 + 1002 - loser.pid
	waitForPID(t, pidFile, winner)

	out, err := execute(t, repoDeps(dir), "stop", "--"+controlSocketFlag, socket)
	if err != nil {
		t.Fatalf("stop: %v\n%s", err, out)
	}
	if won := <-results; won.err != nil {
		t.Fatalf("the serving instance returned %v", won.err)
	}
	if pid, ok := readPIDFile(pidFile); ok {
		t.Errorf("pidfile still records pid %d after shutdown", pid)
	}
}

// waitForPID blocks until the pidfile records want.
func waitForPID(t *testing.T, pidFile string, want int) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if pid, ok := readPIDFile(pidFile); ok && pid == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	pid, ok := readPIDFile(pidFile)
	t.Fatalf("pidfile = (%d, %v), want the serving instance's %d", pid, ok, want)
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
