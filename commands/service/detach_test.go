package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDetachSpawnSentinel is the process the detach test starts as a child.
// It prints a marker so the parent can prove the child's output reached the
// log file rather than /dev/null, which is how a failed detached start
// explains itself.
func TestDetachSpawnSentinel(t *testing.T) {
	fmt.Println("detached-child-sentinel")
}

// TestSpawnDetachedProcess_StartsAChildAndCapturesItsOutput drives the real
// re-exec: this test binary is started again, filtered down to the sentinel
// above, with the platform's detach attributes applied and its output
// redirected to the log file.
func TestSpawnDetachedProcess_StartsAChildAndCapturesItsOutput(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), logFileName)
	child, err := spawnDetachedProcess([]string{"-test.run=^TestDetachSpawnSentinel$", "-test.count=1"}, logPath)
	if err != nil {
		t.Fatalf("spawnDetachedProcess: %v", err)
	}
	if child.pid <= 0 {
		t.Errorf("pid = %d, want a real child pid", child.pid)
	}
	select {
	case err := <-child.exited:
		if err != nil {
			t.Fatalf("sentinel child exited with %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("sentinel child did not exit")
	}
	if tail := readLogTail(logPath); !strings.Contains(tail, "detached-child-sentinel") {
		t.Errorf("child output did not reach %s: %q", logPath, tail)
	}
}

func TestSpawnDetachedProcess_ReportsAnUnlocatableBinary(t *testing.T) {
	boom := errors.New("no executable")
	swapExecutable(t, func() (string, error) { return "", boom })

	if _, err := spawnDetachedProcess(nil, filepath.Join(t.TempDir(), logFileName)); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want it to wrap %v", err, boom)
	}
}

func TestSpawnDetachedProcess_ReportsAnUnusableLogFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, logFileName), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := spawnDetachedProcess(nil, filepath.Join(dir, logFileName))
	if err == nil || !strings.Contains(err.Error(), logFileName) {
		t.Fatalf("err = %v, want it to name the unusable log file", err)
	}
}

func TestSpawnDetachedProcess_ReportsAStartFailure(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "not-installed")
	swapExecutable(t, func() (string, error) { return missing, nil })

	_, err := spawnDetachedProcess(nil, filepath.Join(dir, logFileName))
	if err == nil {
		t.Fatal("expected starting a missing binary to fail")
	}
	if !strings.Contains(err.Error(), "not-installed") {
		t.Errorf("error %q should name the binary it tried to start", err)
	}
}

// TestDetachedChild_ExitedNowCachesTheResult pins the startup watch: the exit
// is read once from the channel and every later look reports the same thing.
func TestDetachedChild_ExitedNowCachesTheResult(t *testing.T) {
	boom := errors.New("exit status 1")
	child := &detachedChild{pid: 1, exited: make(chan error, 1)}
	if _, exited := child.exitedNow(); exited {
		t.Fatal("a running child must not report an exit")
	}
	child.exited <- boom
	for i := range 2 {
		err, exited := child.exitedNow()
		if !exited || !errors.Is(err, boom) {
			t.Fatalf("look %d = (%v, %v), want the cached exit", i+1, err, exited)
		}
	}
}

// swapExecutable replaces the binary-location seam for the duration of the
// test, so a failure leg can be driven without touching os.Executable.
func swapExecutable(t *testing.T, fn func() (string, error)) {
	t.Helper()
	prev := osExecutable
	osExecutable = fn
	t.Cleanup(func() { osExecutable = prev })
}
