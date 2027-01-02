package service

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/AGOrcha/dot-agents/internal/fsops"
)

// pidFilePerm keeps the pidfile readable by tooling that reports on the
// service while staying owner-writable.
const pidFilePerm = 0o644

// pidDirPerm matches the permission the runtime creates the active directory
// with, so a pidfile written before the service starts does not leave a
// differently-moded directory behind.
const pidDirPerm = 0o755

// logFilePerm keeps the detached child's output readable by the user who
// started it and by tooling that reports on the service.
const logFilePerm = 0o644

// ensureParentDir creates the parent directory of a service artifact (the
// pidfile, the detached child's log). On a fresh repo the active directory
// may not exist before the runtime builds it.
func ensureParentDir(path string) error {
	if err := fsops.MkdirAll(filepath.Dir(path), pidDirPerm); err != nil {
		return fmt.Errorf("create %s dir: %w", filepath.Base(path), err)
	}
	return nil
}

// writePIDFile records pid at path, creating the parent directory if needed.
func writePIDFile(path string, pid int) error {
	if err := ensureParentDir(path); err != nil {
		return err
	}
	if err := fsops.WriteFile(path, []byte(strconv.Itoa(pid)+"\n"), pidFilePerm); err != nil {
		return fmt.Errorf("write pidfile %s: %w", path, err)
	}
	return nil
}

// readPIDFile returns the pid recorded at path. A missing, unreadable or
// malformed pidfile reports ok=false: every caller treats all three the same
// way — there is no usable pid on record.
func readPIDFile(path string) (int, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// removePIDFile deletes the pidfile, ignoring an already-absent file.
func removePIDFile(path string) error {
	if err := fsops.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove pidfile %s: %w", path, err)
	}
	return nil
}

// removePIDFileFor deletes the pidfile only while it still records pid. A
// restart that already claimed the file therefore survives a slow
// predecessor's exit. The removal is best-effort: the process is on its way
// out and a surviving file reads as stale to the next status/stop.
func removePIDFileFor(path string, pid int) {
	if recorded, ok := readPIDFile(path); ok && recorded == pid {
		_ = removePIDFile(path)
	}
}
