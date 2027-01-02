package service

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// TestDetachSpawnSentinel is the process the detach test starts as a child.
// It exists so the spawn path can be exercised against a real executable on
// every platform without launching a service; it asserts nothing.
func TestDetachSpawnSentinel(t *testing.T) {}

// TestSpawnDetachedProcess_StartsAChild drives the real re-exec: this test
// binary is started again, filtered down to the sentinel test above, with
// the platform's detach attributes applied. A returned pid with no error is
// the contract `da service run -d` depends on — the child outlives the call.
func TestSpawnDetachedProcess_StartsAChild(t *testing.T) {
	pid, err := spawnDetachedProcess([]string{"-test.run=^TestDetachSpawnSentinel$", "-test.count=1"})
	if err != nil {
		t.Fatalf("spawnDetachedProcess: %v", err)
	}
	if pid <= 0 {
		t.Errorf("pid = %d, want a real child pid", pid)
	}
}

func TestSpawnDetachedProcess_ReportsAnUnlocatableBinary(t *testing.T) {
	boom := errors.New("no executable")
	swapExecutable(t, func() (string, error) { return "", boom })

	if _, err := spawnDetachedProcess(nil); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want it to wrap %v", err, boom)
	}
}

func TestSpawnDetachedProcess_ReportsAStartFailure(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "not-installed")
	swapExecutable(t, func() (string, error) { return missing, nil })

	_, err := spawnDetachedProcess(nil)
	if err == nil {
		t.Fatal("expected starting a missing binary to fail")
	}
	if !strings.Contains(err.Error(), "not-installed") {
		t.Errorf("error %q should name the binary it tried to start", err)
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
