package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	svc "github.com/AGOrcha/dot-agents/internal/service"
	"github.com/AGOrcha/dot-agents/internal/service/tasks"
)

// recordingRuntime captures the config the command hands to the runtime and
// lets a test observe the on-disk state while the service is "running".
type recordingRuntime struct {
	cfg     svc.Config
	calls   int
	err     error
	observe func()
}

func (r *recordingRuntime) run(_ context.Context, cfg svc.Config) error {
	r.cfg = cfg
	r.calls++
	if r.observe != nil {
		r.observe()
	}
	return r.err
}

// foregroundDeps wires a command tree whose runtime is rt and whose shutdown
// signal never fires, so the runtime decides when the command returns.
func foregroundDeps(dir string, rt *recordingRuntime) Deps {
	d := repoDeps(dir)
	d.runService = rt.run
	d.signalContext = func(ctx context.Context) (context.Context, context.CancelFunc) {
		return context.WithCancel(ctx)
	}
	return d
}

func TestRun_ForegroundHoldsPidfileWhileRunningAndClearsItAfter(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "service.pid")
	var pidDuringRun int
	rt := &recordingRuntime{observe: func() {
		pid, ok := readPIDFile(pidFile)
		if !ok {
			t.Errorf("pidfile %s is absent while the service is running", pidFile)
		}
		pidDuringRun = pid
	}}

	out, err := execute(t, foregroundDeps(dir, rt), "run", "--"+pidFileFlag, pidFile)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if pidDuringRun != os.Getpid() {
		t.Errorf("pidfile recorded pid %d, want this process's %d", pidDuringRun, os.Getpid())
	}
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Errorf("pidfile survived shutdown: %v", err)
	}
	if rt.calls != 1 {
		t.Errorf("runtime ran %d times, want 1", rt.calls)
	}
}

func TestRun_ForegroundBannerReportsResolvedEndpoints(t *testing.T) {
	dir := t.TempDir()
	rt := &recordingRuntime{}
	sock := filepath.Join(dir, "ctl.sock")

	out, err := execute(t, foregroundDeps(dir, rt), "run",
		"--"+controlSocketFlag, sock, "--addr", "127.0.0.1:7999")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	for _, want := range []string{"da service running", sock, "127.0.0.1:7999", dir,
		tasks.IterLogIngesterName, tasks.RescoreName} {
		if !strings.Contains(out, want) {
			t.Errorf("banner omits %q:\n%s", want, out)
		}
	}
	if rt.cfg.ControlSocket != sock || rt.cfg.HTTPAddr != "127.0.0.1:7999" {
		t.Errorf("runtime config = %+v, want the flag values", rt.cfg)
	}
	if want := filepath.Join(dir, ".agents", "active", iterLogDirName); rt.cfg.IterLogDir != want {
		t.Errorf("IterLogDir = %q, want %q", rt.cfg.IterLogDir, want)
	}
}

func TestRun_ForegroundJSONBanner(t *testing.T) {
	dir := t.TempDir()
	rt := &recordingRuntime{}
	deps := foregroundDeps(dir, rt)
	deps.JSON = func() bool { return true }

	out, err := execute(t, deps, "run", "--task", tasks.RescoreName, "--rescore-interval", "30s")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	var b banner
	if err := json.Unmarshal([]byte(out), &b); err != nil {
		t.Fatalf("banner is not JSON: %v\n%s", err, out)
	}
	if b.Status != bannerRunning || b.PID != os.Getpid() {
		t.Errorf("banner = %+v, want a running banner for this process", b)
	}
	if len(b.Tasks) != 1 || b.Tasks[0] != tasks.RescoreName {
		t.Errorf("banner tasks = %v, want only the selected task", b.Tasks)
	}
	if rt.cfg.RescoreInterval != 30*time.Second {
		t.Errorf("RescoreInterval = %s, want 30s", rt.cfg.RescoreInterval)
	}
}

func TestRun_ForegroundPropagatesRuntimeFailure(t *testing.T) {
	dir := t.TempDir()
	boom := errors.New("listener bind failed")
	rt := &recordingRuntime{err: boom}

	if _, err := execute(t, foregroundDeps(dir, rt), "run"); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want it to wrap %v", err, boom)
	}
}

func TestRun_RejectsUnknownTask(t *testing.T) {
	dir := t.TempDir()
	rt := &recordingRuntime{}
	_, err := execute(t, foregroundDeps(dir, rt), "run", "--task", "not-a-task")
	if err == nil {
		t.Fatal("an unknown --task must be rejected")
	}
	for _, want := range []string{"not-a-task", tasks.IterLogIngesterName, tasks.RescoreName} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("rejection %q omits %q", err, want)
		}
	}
	if rt.calls != 0 {
		t.Error("the runtime must not start with an invalid task list")
	}
}

func TestRun_UnwritablePidfileFailsBeforeStarting(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	rt := &recordingRuntime{}
	_, err := execute(t, foregroundDeps(dir, rt), "run", "--"+pidFileFlag, filepath.Join(blocker, "service.pid"))
	if err == nil {
		t.Fatal("expected a pidfile error when its parent cannot be created")
	}
	if rt.calls != 0 {
		t.Error("the runtime must not start when the pidfile cannot be claimed")
	}
}

func TestRun_WorkingDirectoryFailure(t *testing.T) {
	d := Deps{getwd: func() (string, error) { return "", errors.New("no cwd") }}
	if _, err := execute(t, d, "run"); err == nil {
		t.Fatal("expected run to fail when the repo dir cannot be resolved")
	}
}

// failingWriter stands in for an output stream that is gone — a closed pipe
// on the other end of `da service run --json | head`, say.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("stdout closed") }

// executeTo runs args against a tree whose output goes to out.
func executeTo(t *testing.T, deps Deps, out io.Writer, args ...string) error {
	t.Helper()
	cmd := NewCmd(deps)
	cmd.SetOut(out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	return cmd.Execute()
}

func TestRun_ForegroundFailsWhenTheBannerCannotBeWritten(t *testing.T) {
	dir := t.TempDir()
	rt := &recordingRuntime{}
	deps := foregroundDeps(dir, rt)
	deps.JSON = func() bool { return true }

	if err := executeTo(t, deps, failingWriter{}, "run"); err == nil {
		t.Fatal("expected the banner write failure to surface")
	}
	if rt.calls != 0 {
		t.Error("the runtime must not start when its banner could not be written")
	}
}

func TestRun_DetachFailsWhenTheBannerCannotBeWritten(t *testing.T) {
	dir := t.TempDir()
	deps := foregroundDeps(dir, &recordingRuntime{})
	deps.spawn = (&spawnRecorder{pid: 9}).spawn
	deps.JSON = func() bool { return true }

	if err := executeTo(t, deps, failingWriter{}, "run", "-d"); err == nil {
		t.Fatal("expected the banner write failure to surface")
	}
}

// ── detached mode ────────────────────────────────────────────────────────────

// spawnRecorder captures the argv a detach would have executed.
type spawnRecorder struct {
	args []string
	pid  int
	err  error
}

func (s *spawnRecorder) spawn(args []string) (int, error) {
	s.args = args
	return s.pid, s.err
}

func TestRun_DetachWritesPidfileAndReturnsWithoutRunningInProcess(t *testing.T) {
	dir := t.TempDir()
	rt := &recordingRuntime{}
	sp := &spawnRecorder{pid: 4242}
	deps := foregroundDeps(dir, rt)
	deps.spawn = sp.spawn

	out, err := execute(t, deps, "run", "-d")
	if err != nil {
		t.Fatalf("run -d: %v\n%s", err, out)
	}
	if rt.calls != 0 {
		t.Error("run -d must not run the service in this process")
	}
	pidFile := filepath.Join(dir, ".agents", "active", pidFileName)
	pid, ok := readPIDFile(pidFile)
	if !ok || pid != 4242 {
		t.Errorf("pidfile %s = (%d, %v), want the child pid 4242", pidFile, pid, ok)
	}
	if !strings.Contains(out, "da service detached (pid 4242)") {
		t.Errorf("banner does not report the detached child:\n%s", out)
	}
}

func TestRun_DetachPassesResolvedValuesToTheChild(t *testing.T) {
	dir := t.TempDir()
	sp := &spawnRecorder{pid: 11}
	deps := foregroundDeps(dir, &recordingRuntime{})
	deps.spawn = sp.spawn

	_, err := execute(t, deps, "run", "-d",
		"--rescore-interval", "2m", "--task", tasks.RescoreName, "--addr", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	argv := strings.Join(sp.args, " ")
	active := filepath.Join(dir, ".agents", "active")
	for _, want := range []string{
		"service run",
		"--" + controlSocketFlag + " " + filepath.Join(active, svc.ControlSocketName),
		"--addr 127.0.0.1:0",
		"--iter-log-dir " + filepath.Join(active, iterLogDirName),
		"--" + repoDirFlag + " " + dir,
		"--" + pidFileFlag + " " + filepath.Join(active, pidFileName),
		"--rescore-interval 2m0s",
		"--task " + tasks.RescoreName,
	} {
		if !strings.Contains(argv, want) {
			t.Errorf("child argv omits %q:\n%s", want, argv)
		}
	}
	for _, arg := range sp.args {
		if arg == "-d" || arg == "--detach" {
			t.Errorf("the child must not detach again: %s", argv)
		}
	}
}

func TestRun_DetachReportsSpawnFailure(t *testing.T) {
	dir := t.TempDir()
	sp := &spawnRecorder{err: errors.New("fork failed")}
	deps := foregroundDeps(dir, &recordingRuntime{})
	deps.spawn = sp.spawn

	_, err := execute(t, deps, "run", "-d")
	if err == nil {
		t.Fatal("expected a detach failure")
	}
	for _, want := range []string{"fork failed", "da service run"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q omits %q", err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".agents", "active", pidFileName)); !os.IsNotExist(err) {
		t.Errorf("a failed detach must not leave a pidfile: %v", err)
	}
}

func TestRun_DetachReportsAnUnwritablePidfile(t *testing.T) {
	dir := t.TempDir()
	// A directory where the pidfile belongs: the parent exists, so the
	// failure lands on the write itself, after the child is already up.
	pidPath := filepath.Join(dir, pidFileName)
	if err := os.Mkdir(pidPath, 0o755); err != nil {
		t.Fatal(err)
	}
	deps := foregroundDeps(dir, &recordingRuntime{})
	deps.spawn = (&spawnRecorder{pid: 8}).spawn

	_, err := execute(t, deps, "run", "-d", "--"+pidFileFlag, pidPath)
	if err == nil {
		t.Fatal("expected the pidfile write failure to surface")
	}
	if !strings.Contains(err.Error(), pidPath) {
		t.Errorf("error %q should name the pidfile", err)
	}
}

func TestRun_DetachUnwritablePidfileDir(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	sp := &spawnRecorder{pid: 7}
	deps := foregroundDeps(dir, &recordingRuntime{})
	deps.spawn = sp.spawn

	_, err := execute(t, deps, "run", "-d", "--"+pidFileFlag, filepath.Join(blocker, "service.pid"))
	if err == nil {
		t.Fatal("expected a pidfile-directory error")
	}
	if sp.args != nil {
		t.Error("the child must not be spawned when the pidfile dir cannot be created")
	}
}
