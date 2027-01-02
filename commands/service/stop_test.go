package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	servicehttp "github.com/AGOrcha/dot-agents/internal/service/http"
)

func TestStop_AcknowledgesTheRequest(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "ctl.sock")
	client := &fakeClient{}

	out, err := execute(t, repoDeps(dir).withClient(client), "stop", "--"+controlSocketFlag, sock)
	if err != nil {
		t.Fatalf("stop: %v\n%s", err, out)
	}
	if client.stopCalls != 1 {
		t.Errorf("stop sent %d requests, want 1", client.stopCalls)
	}
	if !strings.Contains(out, "da service stopping") ||
		!strings.Contains(out, servicehttp.ControlEndpoint(sock)) {
		t.Errorf("stop output should name what it stopped:\n%s", out)
	}
}

func TestStop_JSONReportsTheStoppedInstance(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "ctl.sock")
	deps := repoDeps(dir).withClient(&fakeClient{})
	deps.JSON = func() bool { return true }

	out, err := execute(t, deps, "stop", "--"+controlSocketFlag, sock)
	if err != nil {
		t.Fatalf("stop: %v\n%s", err, out)
	}
	var report stopReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("stop --json is not JSON: %v\n%s", err, out)
	}
	if !report.Stopped || report.ControlSocket != servicehttp.ControlEndpoint(sock) {
		t.Errorf("report = %+v, want stopped=true for %s", report, servicehttp.ControlEndpoint(sock))
	}
}

// TestStop_NoServiceRunning uses the real control client: stopping nothing is
// a failure with recovery steps, not a silent success.
func TestStop_NoServiceRunning(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "ctl.sock")

	out, err := execute(t, repoDeps(dir), "stop", "--"+controlSocketFlag, sock)
	if err == nil {
		t.Fatalf("expected stop to fail with no service running; output:\n%s", out)
	}
	for _, want := range []string{"no da service is answering", servicehttp.ControlEndpoint(sock), "da service run"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q omits %q", err, want)
		}
	}
}

// TestStop_ClearsAStalePidfile covers the crashed-service case: the pidfile
// outlived its socket, so stop reports that nothing was running AND clears
// the file, which is what keeps the next status from blaming a dead pid.
func TestStop_ClearsAStalePidfile(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "service.pid")
	if err := writePIDFile(pidFile, 4242); err != nil {
		t.Fatal(err)
	}

	_, err := execute(t, repoDeps(dir), "stop",
		"--"+controlSocketFlag, filepath.Join(dir, "ctl.sock"), "--"+pidFileFlag, pidFile)
	if err == nil {
		t.Fatal("expected stop to fail with no service running")
	}
	for _, want := range []string{"stale pidfile", pidFile, "4242"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q omits %q", err, want)
		}
	}
	if _, statErr := os.Stat(pidFile); !os.IsNotExist(statErr) {
		t.Errorf("the stale pidfile was not removed: %v", statErr)
	}
}

func TestStop_RefusedForANonOwnerPeer(t *testing.T) {
	dir := t.TempDir()
	cause := fmt.Errorf("control stop: %w (peer uid 501, owner uid 502)", servicehttp.ErrStopNotAuthorized)
	deps := repoDeps(dir).withClient(&fakeClient{stopErr: cause})

	_, err := execute(t, deps, "stop")
	if err == nil {
		t.Fatal("expected the refusal to surface as a command failure")
	}
	for _, want := range []string{"refused the stop request", "user account that started the service", "peer uid 501"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q omits %q", err, want)
		}
	}
}

func TestStop_SurfacesAnUnexpectedControlFailure(t *testing.T) {
	dir := t.TempDir()
	boom := errors.New("control stop: malformed response")
	deps := repoDeps(dir).withClient(&fakeClient{stopErr: boom})

	_, err := execute(t, deps, "stop")
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want it to wrap %v", err, boom)
	}
}

func TestStop_WorkingDirectoryFailure(t *testing.T) {
	d := Deps{getwd: func() (string, error) { return "", errors.New("no cwd") }}
	if _, err := execute(t, d, "stop"); err == nil {
		t.Fatal("expected stop to fail when the repo dir cannot be resolved")
	}
}
