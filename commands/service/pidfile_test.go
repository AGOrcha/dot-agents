package service

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPIDFile_RoundTripCreatesMissingParents(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".agents", "active", pidFileName)
	if err := writePIDFile(path, 1234); err != nil {
		t.Fatalf("writePIDFile: %v", err)
	}
	pid, ok := readPIDFile(path)
	if !ok || pid != 1234 {
		t.Fatalf("readPIDFile = (%d, %v), want (1234, true)", pid, ok)
	}
}

func TestReadPIDFile_RejectsUnusableContent(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"missing":  "",
		"garbage":  "not-a-pid",
		"zero":     "0",
		"negative": "-1",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, name+".pid")
			if content != "" {
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if pid, ok := readPIDFile(path); ok {
				t.Errorf("readPIDFile(%q) = (%d, true), want not-ok", content, pid)
			}
		})
	}
}

func TestRemovePIDFile_IsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), pidFileName)
	if err := writePIDFile(path, 99); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := removePIDFile(path); err != nil {
			t.Fatalf("removePIDFile (attempt %d): %v", i+1, err)
		}
	}
}

// TestRemovePIDFileFor_LeavesAnotherProcessesClaim is the restart guard: a
// slow predecessor exiting must not delete the pidfile its successor already
// claimed.
func TestRemovePIDFileFor_LeavesAnotherProcessesClaim(t *testing.T) {
	path := filepath.Join(t.TempDir(), pidFileName)
	if err := writePIDFile(path, 222); err != nil {
		t.Fatal(err)
	}
	removePIDFileFor(path, 111)
	if pid, ok := readPIDFile(path); !ok || pid != 222 {
		t.Fatalf("readPIDFile = (%d, %v), want the successor's 222", pid, ok)
	}
	removePIDFileFor(path, 222)
	if _, ok := readPIDFile(path); ok {
		t.Error("the owning process must remove its own pidfile")
	}
}

func TestWritePIDFile_ReportsAnUnusableParent(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := writePIDFile(filepath.Join(blocker, pidFileName), 1)
	if err == nil {
		t.Fatal("expected writePIDFile to fail when the parent is a regular file")
	}
}

func TestWritePIDFile_ReportsAnUnwritablePath(t *testing.T) {
	dir := t.TempDir()
	// A directory at the pidfile's own path cannot be replaced by a file.
	path := filepath.Join(dir, pidFileName)
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writePIDFile(path, 1); err == nil {
		t.Fatal("expected writePIDFile to fail when the path is a directory")
	}
}
