package service

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	servicehttp "github.com/AGOrcha/dot-agents/internal/service/http"
	"github.com/AGOrcha/dot-agents/internal/service/scheduler"
	"github.com/AGOrcha/dot-agents/internal/service/tasks"
)

// taskStates is a snapshot covering all three rendered task states: one
// idle-with-history, one currently running, one failing.
func taskStates() []scheduler.TaskState {
	last := time.Date(2027, 1, 2, 10, 30, 0, 0, time.UTC)
	next := last.Add(time.Minute)
	return []scheduler.TaskState{
		{Name: tasks.IterLogIngesterName, Runs: 3, Dropped: 1, LastRunAt: &last},
		{Name: "busy", Runs: 1, Running: true, LastRunAt: &last, NextRunAt: &next},
		{Name: tasks.RescoreName, Runs: 2, ConsecutiveFailures: 2, LastError: "rubric read failed"},
	}
}

func TestStatus_RendersTheTaskTable(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "ctl.sock")
	deps := repoDeps(dir).withClient(&fakeClient{states: taskStates()})

	out, err := execute(t, deps, "status", "--"+controlSocketFlag, sock)
	if err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	for _, want := range []string{
		servicehttp.ControlEndpoint(sock), "TASK", "LAST ERROR",
		tasks.IterLogIngesterName, "idle", "2027-01-02T10:30:00Z",
		"busy", "running",
		tasks.RescoreName, "failing", "rubric read failed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status output omits %q:\n%s", want, out)
		}
	}
}

func TestStatus_RendersEmptyCellsForTasksThatNeverRan(t *testing.T) {
	dir := t.TempDir()
	deps := repoDeps(dir).withClient(&fakeClient{
		states: []scheduler.TaskState{{Name: tasks.RescoreName}},
	})

	out, err := execute(t, deps, "status")
	if err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	row := lineContaining(t, out, tasks.RescoreName)
	if strings.Count(row, emptyCell) != 3 {
		t.Errorf("a never-run task must render last-run, next-run and last-error as %q: %q", emptyCell, row)
	}
}

func TestStatus_ReportsNoRegisteredTasks(t *testing.T) {
	dir := t.TempDir()
	out, err := execute(t, repoDeps(dir).withClient(&fakeClient{}), "status")
	if err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	if !strings.Contains(out, "No tasks are registered.") {
		t.Errorf("empty task list should say so:\n%s", out)
	}
}

func TestStatus_JSONCarriesSocketAndTasks(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "ctl.sock")
	deps := repoDeps(dir).withClient(&fakeClient{states: taskStates()})
	deps.JSON = func() bool { return true }

	out, err := execute(t, deps, "status", "--"+controlSocketFlag, sock)
	if err != nil {
		t.Fatalf("status: %v\n%s", err, out)
	}
	var report statusReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("status --json is not JSON: %v\n%s", err, out)
	}
	if report.ControlSocket != servicehttp.ControlEndpoint(sock) || len(report.Tasks) != 3 {
		t.Fatalf("report = %+v, want the control endpoint and three tasks", report)
	}
	if report.Tasks[2].LastError != "rubric read failed" {
		t.Errorf("task errors must survive the JSON envelope: %+v", report.Tasks[2])
	}
}

// TestStatus_NoServiceRunning drives the real control client against a socket
// path nothing is listening on: the user-visible contract is an actionable
// failure naming the socket and how to start a service, never an empty table.
func TestStatus_NoServiceRunning(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "ctl.sock")

	out, err := execute(t, repoDeps(dir), "status", "--"+controlSocketFlag, sock)
	if err == nil {
		t.Fatalf("expected status to fail with no service running; output:\n%s", out)
	}
	for _, want := range []string{
		"no da service is answering", servicehttp.ControlEndpoint(sock), "da service run", "Detail:",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q omits %q", err, want)
		}
	}
}

func TestStatus_NoServiceRunningMentionsLeftoverPidfile(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "service.pid")
	if err := writePIDFile(pidFile, 31337); err != nil {
		t.Fatal(err)
	}

	_, err := execute(t, repoDeps(dir), "status",
		"--"+controlSocketFlag, filepath.Join(dir, "ctl.sock"), "--"+pidFileFlag, pidFile)
	if err == nil {
		t.Fatal("expected status to fail with no service running")
	}
	for _, want := range []string{pidFile, "31337", "da service stop"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q omits %q", err, want)
		}
	}
}

func TestStatus_SurfacesAnUnexpectedControlFailure(t *testing.T) {
	dir := t.TempDir()
	boom := errors.New("control status: malformed response")
	deps := repoDeps(dir).withClient(&fakeClient{statusErr: boom})

	_, err := execute(t, deps, "status")
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want it to wrap %v", err, boom)
	}
	if !strings.Contains(err.Error(), "da service status") {
		t.Errorf("error %q should name the failing command", err)
	}
}

func TestStatus_WorkingDirectoryFailure(t *testing.T) {
	d := Deps{getwd: func() (string, error) { return "", errors.New("no cwd") }}
	if _, err := execute(t, d, "status"); err == nil {
		t.Fatal("expected status to fail when the repo dir cannot be resolved")
	}
}

// lineContaining returns the single output line holding want.
func lineContaining(t *testing.T, out, want string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, want) {
			return line
		}
	}
	t.Fatalf("no line contains %q:\n%s", want, out)
	return ""
}
