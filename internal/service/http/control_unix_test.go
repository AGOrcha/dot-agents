//go:build unix

package http

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/AGOrcha/dot-agents/internal/agentslock"
	"github.com/AGOrcha/dot-agents/internal/fsops"
)

// The POSIX arm of the control transport: socket-file permissions and the
// stale-socket takeover protocol. Neither has a Windows counterpart — a
// named pipe has no file mode and cannot outlive its server — so these stay
// build-tagged while the protocol tests in control_test.go run on both.

// TestCtlSocketFileIsOwnerOnly pins the first fence of the §2A stop gate on
// POSIX: the socket file is restricted to the owning user, and it is
// unlinked when the service goes down.
func TestCtlSocketFileIsOwnerOnly(t *testing.T) {
	c := NewControl(sockPath(t), fakeState{}, func() {})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Serve(ctx) }()
	waitForEndpoint(t, c.SocketPath())

	info, err := os.Stat(c.SocketPath())
	if err != nil {
		t.Fatalf("stat socket: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("socket mode = %v, want 0600 (owner-only, §2A stop gate fence 1)", perm)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Serve returned %v, want nil", err)
	}
	if _, err := os.Stat(c.SocketPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("control socket still on disk after shutdown: %v", err)
	}
}

// makeStaleSocket leaves a dead socket file at path — exactly what a crashed
// service leaves behind (a listener closed without unlinking).
func makeStaleSocket(t *testing.T, path string) {
	t.Helper()
	ln, err := net.Listen(unixNetwork, path)
	if err != nil {
		t.Fatalf("prep listen: %v", err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()
}

// stageStaleBindFailure creates a stale socket at path and returns the bare
// bind failure a starter observes on it — the precondition of every takeover.
func stageStaleBindFailure(t *testing.T, path string) error {
	t.Helper()
	makeStaleSocket(t, path)
	_, err := net.Listen(unixNetwork, path)
	if err == nil {
		t.Fatal("bare listen on a stale socket file succeeded; cannot stage the race")
	}
	return err
}

// TestCtlStaleSocket proves crash recovery: a leftover socket file with no
// listener behind it is detected by the under-lock dial probe, removed via
// fsops, and the bind retried successfully.
func TestCtlStaleSocket(t *testing.T) {
	path := sockPath(t)
	makeStaleSocket(t, path)

	c := NewControl(path, fakeState{}, func() {})
	startCtl(t, c)
	if _, err := NewControlClient(path).Status(context.Background()); err != nil {
		t.Fatalf("Status after stale-socket recovery: %v", err)
	}
}

// TestCtlTakeoverRace replays the probe→remove→rebind TOCTOU deterministically:
// starter A fails its bare bind on a stale socket file (its "the socket is
// dead" observation), then starter B completes the full locked takeover and
// is live; when A proceeds into its own takeover it must re-probe under the
// lock, see B alive, and back off — B's live socket is never deleted.
func TestCtlTakeoverRace(t *testing.T) {
	path := sockPath(t)
	// A, step 1: bare bind fails on the stale file. A now believes the
	// socket needs recovering.
	listenErr := stageStaleBindFailure(t, path)

	// B: full takeover completes first (lock → probe dead → remove → bind).
	lnB, err := listenControl(path)
	if err != nil {
		t.Fatalf("B listenControl: %v", err)
	}
	defer lnB.Close()

	// A, step 2: its takeover re-probes under the lock, sees B live, and
	// must refuse rather than remove B's socket.
	_, err = takeOverStaleSocket(path, listenErr)
	if err == nil || !strings.Contains(err.Error(), alreadyServedMsg) {
		t.Fatalf("A takeOverStaleSocket = %v, want already-served refusal", err)
	}

	// B's live socket survived A's takeover attempt: on disk and connectable.
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("B's live socket was deleted by A's takeover: %v", err)
	}
	conn, err := net.Dial(unixNetwork, path)
	if err != nil {
		t.Fatalf("B's socket no longer accepts after A's takeover attempt: %v", err)
	}
	conn.Close()
}

// TestCtlTakeoverBlocks proves the serialization itself: while another
// starter holds the takeover lock, takeOverStaleSocket parks instead of
// touching the path; once the holder has bound a live socket and released,
// the parked starter re-probes, sees it live, and backs off.
func TestCtlTakeoverBlocks(t *testing.T) {
	path := sockPath(t)
	listenErr := stageStaleBindFailure(t, path)

	// B holds the takeover lock.
	release, err := agentslock.AcquireFileLock(path)
	if err != nil {
		t.Fatalf("acquire takeover lock: %v", err)
	}

	aErr := make(chan error, 1)
	go func() {
		ln, err := takeOverStaleSocket(path, listenErr)
		if ln != nil {
			ln.Close()
		}
		aErr <- err
	}()

	// A must be parked on the lock — the stale file untouched meanwhile.
	select {
	case err := <-aErr:
		t.Fatalf("takeover returned (%v) while the lock was held", err)
	case <-time.After(150 * time.Millisecond):
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("A touched the socket file while parked on the lock: %v", err)
	}

	// B, still under the lock, completes its takeover: remove stale, bind
	// live. Then release.
	if err := fsops.Remove(path); err != nil {
		t.Fatalf("B remove stale: %v", err)
	}
	lnB, err := net.Listen(unixNetwork, path)
	if err != nil {
		t.Fatalf("B bind: %v", err)
	}
	defer lnB.Close()
	if err := release(); err != nil {
		t.Fatalf("release takeover lock: %v", err)
	}

	// A unblocks, re-probes under the lock, sees B live, and refuses.
	select {
	case err := <-aErr:
		if err == nil || !strings.Contains(err.Error(), alreadyServedMsg) {
			t.Fatalf("A takeover = %v, want already-served refusal", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("A never returned after the lock was released")
	}
	if conn, err := net.Dial(unixNetwork, path); err != nil {
		t.Fatalf("B's socket no longer accepts after A's takeover attempt: %v", err)
	} else {
		conn.Close()
	}
}

// TestCtlTakeoverLockTimeout covers the lock-acquisition failure arm: a
// holder that never releases makes the takeover fail with the lock error
// after the acquire budget, leaving the path alone.
func TestCtlTakeoverLockTimeout(t *testing.T) {
	path := sockPath(t)
	listenErr := stageStaleBindFailure(t, path)

	release, err := agentslock.AcquireFileLock(path)
	if err != nil {
		t.Fatalf("acquire takeover lock: %v", err)
	}
	defer func() { _ = release() }()

	if _, err := takeOverStaleSocket(path, listenErr); err == nil ||
		!strings.Contains(err.Error(), "takeover lock") {
		t.Fatalf("takeover under a never-released lock = %v, want takeover-lock failure", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("socket file touched despite failed lock acquisition: %v", err)
	}
}

// TestCtlBadDir covers the unrecoverable bind failure: the socket's parent
// directory does not exist, so listen, the stale probe, and the fsops removal
// all fail, and Serve reports it.
func TestCtlBadDir(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "ctl.sock")
	err := NewControl(path, fakeState{}, func() {}).Serve(context.Background())
	// A missing parent is NOT EADDRINUSE: the raw bind error must propagate
	// untouched, never routed through takeover (see listenControl guard).
	if err == nil || strings.Contains(err.Error(), "stale-file removal") ||
		strings.Contains(err.Error(), "refusing takeover") {
		t.Fatalf("Serve = %v, want raw bind failure without takeover", err)
	}
}

// TestCtlChmodFail covers secureControlSocket's failure arm directly: if the
// socket file cannot be restricted to owner-only, the listener is closed and
// the bind fails rather than serving with lax permissions.
func TestCtlChmodFail(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen(unixNetwork, filepath.Join(dir, "real.sock"))
	if err != nil {
		t.Fatalf("prep listen: %v", err)
	}
	got, err := secureControlSocket(ln, filepath.Join(dir, "no-such.sock"))
	if err == nil || got != nil {
		t.Fatalf("secureControlSocket = (%v, %v), want chmod error", got, err)
	}
	if _, err := ln.Accept(); err == nil {
		t.Fatal("listener still accepting after failed securing; want closed")
	}
}

// TestListenControlNonAddrInUseErrorPropagates pins the takeover trigger
// classification: a bind failure that is NOT EADDRINUSE (here: missing parent
// directory) must propagate untouched — takeover would otherwise run its
// remove path against an arbitrary listen error.
func TestListenControlNonAddrInUseErrorPropagates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "no-such-parent", "ctl.sock")
	if _, err := listenControl(path); err == nil {
		t.Fatal("listenControl on a missing parent should fail")
	} else if strings.Contains(err.Error(), "refusing takeover") ||
		strings.Contains(err.Error(), "already served") {
		t.Fatalf("non-EADDRINUSE bind error entered takeover: %v", err)
	}
}

// TestCtlTakeoverRefusesNonSocket pins the occupant check: when the path
// holds a REGULAR FILE (not a socket), takeover must refuse rather than
// delete it — even though a dial probe fails just like a stale socket.
func TestCtlTakeoverRefusesNonSocket(t *testing.T) {
	path := sockPath(t)
	if err := os.WriteFile(path, []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := takeOverStaleSocket(path, syscall.EADDRINUSE); err == nil {
		t.Fatal("takeover over a regular file must refuse")
	} else if !strings.Contains(err.Error(), "refusing takeover") {
		t.Fatalf("expected refusing-takeover error, got: %v", err)
	}
	// The imposter file must be untouched.
	if b, err := os.ReadFile(path); err != nil || string(b) != "not a socket" {
		t.Fatalf("non-socket occupant was modified/removed: %v %q", err, b)
	}
}

// TestCtlEndpointIsThePathOnPosix pins the POSIX arm of the endpoint
// derivation: the socket path is the endpoint, unchanged.
func TestCtlEndpointIsThePathOnPosix(t *testing.T) {
	path := sockPath(t)
	if got := ControlEndpoint(path); got != path {
		t.Fatalf("ControlEndpoint(%q) = %q, want the path itself", path, got)
	}
	if ControlEndpointNoun != "control socket" {
		t.Fatalf("ControlEndpointNoun = %q, want the POSIX wording", ControlEndpointNoun)
	}
	if len(ControlEndpointHints()) == 0 {
		t.Fatal("ControlEndpointHints returned no recovery steps")
	}
}
