package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	svc "github.com/AGOrcha/dot-agents/internal/service"
	servicehttp "github.com/AGOrcha/dot-agents/internal/service/http"
	"github.com/AGOrcha/dot-agents/internal/service/scheduler"
	"github.com/AGOrcha/dot-agents/internal/service/tasks"
)

// stubService stands in for both halves of a service: the runtime the run
// command starts, and the control plane the startup wait dials. It answers
// the control socket only once the runtime is serving, which is the ordering
// every assertion about the pidfile and the banner depends on.
type stubService struct {
	mu      sync.Mutex
	serving bool
	calls   int
	cfg     svc.Config

	// runErr is what the runtime returns when it stops.
	runErr error
	// neverServes models a runtime that dies (or hangs) before it binds.
	neverServes bool
	// block holds the runtime open until its context is cancelled.
	block bool
}

func (s *stubService) run(ctx context.Context, cfg svc.Config) error {
	s.mu.Lock()
	s.calls++
	s.cfg = cfg
	s.serving = !s.neverServes
	s.mu.Unlock()
	// A runtime that never binds never reports ready — exactly what
	// internal/service does when a listener fails.
	if !s.neverServes && cfg.OnReady != nil {
		cfg.OnReady()
	}
	if s.block {
		<-ctx.Done()
	}
	return s.runErr
}

func (s *stubService) markServing() {
	s.mu.Lock()
	s.serving = true
	s.mu.Unlock()
}

func (s *stubService) Status(context.Context) ([]scheduler.TaskState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.serving {
		return nil, fmt.Errorf("%w: stub", servicehttp.ErrControlUnavailable)
	}
	return nil, nil
}

func (s *stubService) Stop(context.Context) error { return nil }

func (s *stubService) runCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *stubService) runConfig() svc.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

// foregroundDeps wires a command tree whose runtime and control plane are s,
// and whose shutdown signal never fires on its own.
func foregroundDeps(dir string, s *stubService) Deps {
	d := repoDeps(dir).withClient(s)
	d.runService = s.run
	d.signalContext = func(ctx context.Context) (context.Context, context.CancelFunc) {
		return context.WithCancel(ctx)
	}
	d.readyTimeout = time.Second
	return d
}

// waitFor polls cond until it holds or the test's patience runs out.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// listenError builds the error a listener that cannot bind produces, which is
// what the runtime hands back when a port or socket path is unusable.
func listenError(network, addr string, cause error) error {
	return fmt.Errorf("service/http: listen %q: %w", addr,
		&net.OpError{Op: "listen", Net: network, Err: cause})
}

// controlListenError is what a runtime hands back when THIS instance could
// not take the local control endpoint — the classification the CLI renders
// endpoint-specific recovery steps for, on every platform.
func controlListenError(endpoint string, cause error) error {
	return &servicehttp.ControlListenError{Endpoint: endpoint, Err: cause}
}

func TestRun_ForegroundBannerReportsResolvedEndpoints(t *testing.T) {
	dir := t.TempDir()
	s := &stubService{}
	sock := filepath.Join(dir, "ctl.sock")

	out, err := execute(t, foregroundDeps(dir, s), "run",
		"--"+controlSocketFlag, sock, "--addr", "127.0.0.1:7999")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	for _, want := range []string{"da service running", servicehttp.ControlEndpoint(sock), "127.0.0.1:7999", dir,
		tasks.IterLogIngesterName, tasks.RescoreName} {
		if !strings.Contains(out, want) {
			t.Errorf("banner omits %q:\n%s", want, out)
		}
	}
	cfg := s.runConfig()
	if cfg.ControlSocket != sock || cfg.HTTPAddr != "127.0.0.1:7999" {
		t.Errorf("runtime config = %+v, want the flag values", cfg)
	}
	if want := filepath.Join(dir, ".agents", "active", iterLogDirName); cfg.IterLogDir != want {
		t.Errorf("IterLogDir = %q, want %q", cfg.IterLogDir, want)
	}
}

func TestRun_ForegroundJSONBanner(t *testing.T) {
	dir := t.TempDir()
	s := &stubService{}
	deps := foregroundDeps(dir, s)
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
	if b.LogFile != "" {
		t.Errorf("a foreground run has no log file, got %q", b.LogFile)
	}
	if len(b.Tasks) != 1 || b.Tasks[0] != tasks.RescoreName {
		t.Errorf("banner tasks = %v, want only the selected task", b.Tasks)
	}
	if s.runConfig().RescoreInterval != 30*time.Second {
		t.Errorf("RescoreInterval = %s, want 30s", s.runConfig().RescoreInterval)
	}
}

// TestRun_ForegroundTakesOverAStalePidfileOnceItIsServing pins the claim
// order: a pidfile left by a crashed instance is overwritten only after this
// runtime answers its socket, and released again when it stops.
func TestRun_ForegroundTakesOverAStalePidfileOnceItIsServing(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "service.pid")
	if err := writePIDFile(pidFile, 4242); err != nil {
		t.Fatal(err)
	}
	s := &stubService{block: true}
	deps := foregroundDeps(dir, s)
	fired := make(chan context.CancelFunc, 1)
	deps.signalContext = func(parent context.Context) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(parent)
		fired <- cancel
		return ctx, cancel
	}

	done := make(chan error, 1)
	go func() {
		_, err := execute(t, deps, "run", "--"+pidFileFlag, pidFile)
		done <- err
	}()

	shutdown := <-fired
	waitFor(t, "the stale pidfile to be taken over", func() bool {
		pid, ok := readPIDFile(pidFile)
		return ok && pid == os.Getpid()
	})
	shutdown()
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
	if _, ok := readPIDFile(pidFile); ok {
		t.Error("the pidfile survived shutdown")
	}
}

// TestRun_ForegroundRefusesWhenAServiceIsAlreadyRunning is the bug that cost
// a running instance its pidfile: a second start used to claim the file and
// then die. It must now refuse, name the running pid, and leave the file be.
func TestRun_ForegroundRefusesWhenAServiceIsAlreadyRunning(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "service.pid")
	if err := writePIDFile(pidFile, 4242); err != nil {
		t.Fatal(err)
	}
	s := &stubService{serving: true}

	_, err := execute(t, foregroundDeps(dir, s), "run", "--"+pidFileFlag, pidFile)
	if err == nil {
		t.Fatal("expected the second start to be refused")
	}
	for _, want := range []string{"already running", "4242", "da service stop"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q omits %q", err, want)
		}
	}
	if s.runCalls() != 0 {
		t.Error("the runtime must not start when one is already serving")
	}
	if pid, ok := readPIDFile(pidFile); !ok || pid != 4242 {
		t.Errorf("pidfile = (%d, %v), want the running instance's 4242 untouched", pid, ok)
	}
}

// lateAnswerClient answers only after the first probe: it models the
// instance that wins the socket a moment after this one checked and started.
type lateAnswerClient struct {
	mu    sync.Mutex
	calls int
}

func (c *lateAnswerClient) Status(context.Context) ([]scheduler.TaskState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.calls == 1 {
		return nil, fmt.Errorf("%w: stub", servicehttp.ErrControlUnavailable)
	}
	return nil, nil
}

func (c *lateAnswerClient) Stop(context.Context) error { return nil }

// TestRun_ForegroundReportsLosingTheRaceToAnotherInstance covers the
// concurrent start from the loser's side: nothing was running when it
// checked, its own runtime then failed to bind, and by the time it explains
// itself the socket belongs to the winner. The refusal — not the bind error
// under it — is what the caller needs, and the winner's pidfile is untouched.
func TestRun_ForegroundReportsLosingTheRaceToAnotherInstance(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "service.pid")
	if err := writePIDFile(pidFile, 4242); err != nil {
		t.Fatal(err)
	}
	s := &stubService{neverServes: true,
		runErr: controlListenError(filepath.Join(dir, "ctl.sock"), errors.New("already served by a running service"))}
	deps := foregroundDeps(dir, s)
	client := &lateAnswerClient{}
	deps.newClient = func(string) controlClient { return client }

	_, err := execute(t, deps, "run", "--"+pidFileFlag, pidFile)
	if err == nil {
		t.Fatal("expected the loser to fail")
	}
	for _, want := range []string{"already running", "4242"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q omits %q", err, want)
		}
	}
	if pid, ok := readPIDFile(pidFile); !ok || pid != 4242 {
		t.Errorf("pidfile = (%d, %v), want the winner's 4242 untouched", pid, ok)
	}
}

// TestRun_ForegroundReportsAPortClash covers the second-repo case: the HTTP
// edge port is shared by every repo, so the clash must name the address and
// the flag that moves it.
func TestRun_ForegroundReportsAPortClash(t *testing.T) {
	dir := t.TempDir()
	s := &stubService{neverServes: true,
		runErr: listenError("tcp", "127.0.0.1:7878", errors.New("bind: address already in use"))}

	_, err := execute(t, foregroundDeps(dir, s), "run", "--addr", "127.0.0.1:7878")
	if err == nil {
		t.Fatal("expected the bind failure to fail the command")
	}
	for _, want := range []string{"could not bind the HTTP edge to 127.0.0.1:7878", "address already in use", "--addr"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q omits %q", err, want)
		}
	}
	if _, ok := readPIDFile(filepath.Join(dir, ".agents", "active", pidFileName)); ok {
		t.Error("a failed start must not leave a pidfile")
	}
}

// TestRun_ForegroundReportsAnUnusableControlEndpoint covers the endpoint the
// runtime could not take for a reason of its own (a socket path the OS
// rejects, a pipe name it will not hold): the message names the endpoint in
// the platform's own words and the hints name the flag that changes it.
func TestRun_ForegroundReportsAnUnusableControlEndpoint(t *testing.T) {
	dir := t.TempDir()
	endpoint := servicehttp.ControlEndpoint(filepath.Join(dir, "ctl.sock"))
	s := &stubService{neverServes: true,
		runErr: controlListenError(endpoint, errors.New("invalid argument"))}

	_, err := execute(t, foregroundDeps(dir, s), "run")
	if err == nil {
		t.Fatal("expected the bind failure to fail the command")
	}
	for _, want := range []string{
		"could not bind the " + servicehttp.ControlEndpointNoun, endpoint, "invalid argument", "--control-socket",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q omits %q", err, want)
		}
	}
}

func TestRun_ForegroundReportsARuntimeThatStopsWithoutServing(t *testing.T) {
	dir := t.TempDir()
	s := &stubService{neverServes: true}

	_, err := execute(t, foregroundDeps(dir, s), "run")
	if err == nil || !strings.Contains(err.Error(), "before it began serving") {
		t.Fatalf("err = %v, want a failed-start error", err)
	}
}

func TestRun_ForegroundReportsARuntimeThatNeverAnswers(t *testing.T) {
	dir := t.TempDir()
	s := &stubService{neverServes: true, block: true}
	deps := foregroundDeps(dir, s)
	deps.readyTimeout = 50 * time.Millisecond

	_, err := execute(t, deps, "run", "--"+controlSocketFlag, filepath.Join(dir, "ctl.sock"))
	if err == nil {
		t.Fatal("expected a readiness timeout")
	}
	if !strings.Contains(err.Error(), "did not report both listeners ready") {
		t.Errorf("error %q should say the runtime never reported ready", err)
	}
}

func TestRun_ForegroundPropagatesARuntimeFailureAfterStartup(t *testing.T) {
	dir := t.TempDir()
	boom := errors.New("task registry collapsed")
	s := &stubService{runErr: boom}

	if _, err := execute(t, foregroundDeps(dir, s), "run"); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want it to wrap %v", err, boom)
	}
}

func TestRun_RejectsUnknownTask(t *testing.T) {
	dir := t.TempDir()
	s := &stubService{}
	_, err := execute(t, foregroundDeps(dir, s), "run", "--task", "not-a-task")
	if err == nil {
		t.Fatal("an unknown --task must be rejected")
	}
	for _, want := range []string{"not-a-task", tasks.IterLogIngesterName, tasks.RescoreName} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("rejection %q omits %q", err, want)
		}
	}
	if s.runCalls() != 0 {
		t.Error("the runtime must not start with an invalid task list")
	}
}

func TestRun_ForegroundReportsAnUnwritablePidfile(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &stubService{}
	_, err := execute(t, foregroundDeps(dir, s), "run", "--"+pidFileFlag, filepath.Join(blocker, "service.pid"))
	if err == nil {
		t.Fatal("expected a pidfile error")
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
	deps := foregroundDeps(dir, &stubService{})
	deps.JSON = func() bool { return true }

	if err := executeTo(t, deps, failingWriter{}, "run"); err == nil {
		t.Fatal("expected the banner write failure to surface")
	}
}

func TestRun_DetachFailsWhenTheBannerCannotBeWritten(t *testing.T) {
	dir := t.TempDir()
	s := &stubService{}
	deps := foregroundDeps(dir, s)
	deps.spawn = (&spawnRecorder{pid: 9, serves: s, claims: true}).spawn
	deps.JSON = func() bool { return true }

	if err := executeTo(t, deps, failingWriter{}, "run", "-d"); err == nil {
		t.Fatal("expected the banner write failure to surface")
	}
}

// ── detached mode ────────────────────────────────────────────────────────────

// spawnRecorder captures the argv and log path a detach would have used, and
// models what the child does next: claim the pidfile (what a child that
// reached readiness does), exit, or neither.
type spawnRecorder struct {
	args    []string
	logPath string
	pid     int
	err     error
	// serves is marked as serving the moment the child starts.
	serves *stubService
	// claims models a child that reached readiness and wrote its pidfile,
	// after claimDelay.
	claims     bool
	claimDelay time.Duration
	// exitErr, when exits is set, is the child's exit status.
	exits   bool
	exitErr error
}

func (s *spawnRecorder) spawn(args []string, logPath string) (*detachedChild, error) {
	s.args, s.logPath = args, logPath
	if s.err != nil {
		return nil, s.err
	}
	child := &detachedChild{pid: s.pid, exited: make(chan error, 1)}
	if s.serves != nil {
		s.serves.markServing()
	}
	if s.claims {
		go s.claimPIDFile(args)
	}
	if s.exits {
		child.exited <- s.exitErr
	}
	return child, nil
}

// claimPIDFile writes the pidfile the way a child that finished starting
// does: from the argv it was handed, after its own runtime reported ready.
func (s *spawnRecorder) claimPIDFile(args []string) {
	time.Sleep(s.claimDelay)
	for i, arg := range args {
		if arg == "--"+pidFileFlag && i+1 < len(args) {
			_ = writePIDFile(args[i+1], s.pid)
			return
		}
	}
}

// TestRun_DetachSucceedsOnlyAfterTheChildAnswers is the contract `-d` now
// carries: success means a service is serving, and the pidfile stays the
// child's to write.
func TestRun_DetachSucceedsOnlyAfterTheChildAnswers(t *testing.T) {
	dir := t.TempDir()
	s := &stubService{}
	sp := &spawnRecorder{pid: 4242, serves: s, claims: true}
	deps := foregroundDeps(dir, s)
	deps.spawn = sp.spawn

	out, err := execute(t, deps, "run", "-d")
	if err != nil {
		t.Fatalf("run -d: %v\n%s", err, out)
	}
	if s.runCalls() != 0 {
		t.Error("run -d must not run the service in this process")
	}
	logPath := filepath.Join(dir, ".agents", "active", logFileName)
	if sp.logPath != logPath {
		t.Errorf("child log = %q, want %q", sp.logPath, logPath)
	}
	if !strings.Contains(out, "da service detached (pid 4242)") || !strings.Contains(out, logPath) {
		t.Errorf("banner must report the child and its log:\n%s", out)
	}
	pid, ok := readPIDFile(filepath.Join(dir, ".agents", "active", pidFileName))
	if !ok || pid != 4242 {
		t.Errorf("pidfile = (%d, %v), want the child's 4242 readable the moment run -d returns", pid, ok)
	}
}

// TestRun_DetachWaitsForTheChildToClaimThePidfile is the read-straight-after
// contract: a caller that runs `da service run -d` and immediately reads the
// pidfile must find it, even when the child takes a moment to write it.
func TestRun_DetachWaitsForTheChildToClaimThePidfile(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "service.pid")
	s := &stubService{}
	sp := &spawnRecorder{pid: 4343, serves: s, claims: true, claimDelay: 150 * time.Millisecond}
	deps := foregroundDeps(dir, s)
	deps.spawn = sp.spawn

	if _, err := execute(t, deps, "run", "-d", "--"+pidFileFlag, pidFile); err != nil {
		t.Fatalf("run -d: %v", err)
	}
	if pid, ok := readPIDFile(pidFile); !ok || pid != 4343 {
		t.Errorf("pidfile = (%d, %v), want the child's 4343 already on disk", pid, ok)
	}
}

// TestRun_DetachReportsAChildThatDies is the false-success bug: the child
// could not bind, exited, and `-d` still printed a pid and exited 0.
func TestRun_DetachReportsAChildThatDies(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "service.log")
	if err := os.WriteFile(logPath, []byte("✗ Error: could not bind the HTTP edge to 127.0.0.1:7878\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sp := &spawnRecorder{pid: 77, exits: true, exitErr: errors.New("exit status 1")}
	deps := foregroundDeps(dir, &stubService{neverServes: true})
	deps.spawn = sp.spawn

	_, err := execute(t, deps, "run", "-d", "--log-file", logPath)
	if err == nil {
		t.Fatal("a child that died must fail the command")
	}
	for _, want := range []string{"pid 77", "before it began serving",
		"could not bind the HTTP edge", "exit status 1", logPath} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q omits %q", err, want)
		}
	}
	if _, ok := readPIDFile(filepath.Join(dir, ".agents", "active", pidFileName)); ok {
		t.Error("a failed detach must not leave a pidfile")
	}
}

// TestRun_DetachReportsLosingTheRaceToAnotherInstance covers the concurrent
// start from the parent's side: by the time this child died, another
// instance owned the socket, so the refusal — not a generic startup failure
// — is what the caller needs to read.
func TestRun_DetachReportsLosingTheRaceToAnotherInstance(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "service.pid")
	winner := &stubService{}
	sp := &spawnRecorder{pid: 79, serves: winner, exits: true, exitErr: errors.New("exit status 1")}
	deps := foregroundDeps(dir, winner)
	deps.spawn = sp.spawn

	_, err := execute(t, deps, "run", "-d", "--"+pidFileFlag, pidFile)
	if err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("err = %v, want the already-running refusal", err)
	}
	if _, ok := readPIDFile(pidFile); ok {
		t.Error("the loser must not write a pidfile")
	}
}

func TestRun_DetachReportsAChildThatNeverAnswers(t *testing.T) {
	dir := t.TempDir()
	sp := &spawnRecorder{pid: 78}
	deps := foregroundDeps(dir, &stubService{neverServes: true})
	deps.spawn = sp.spawn
	deps.readyTimeout = 50 * time.Millisecond

	_, err := execute(t, deps, "run", "-d")
	if err == nil {
		t.Fatal("a child that never answers must fail the command")
	}
	for _, want := range []string{"pid 78", "did not finish starting", logFileName} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q omits %q", err, want)
		}
	}
}

// TestRun_DetachStopsWaitingWhenTheCallerCancels keeps a Ctrl-C during the
// readiness wait from being reported as a startup failure of its own.
func TestRun_DetachStopsWaitingWhenTheCallerCancels(t *testing.T) {
	dir := t.TempDir()
	deps := foregroundDeps(dir, &stubService{neverServes: true})
	deps.spawn = (&spawnRecorder{pid: 5}).spawn

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cmd := NewCmd(deps)
	cmd.SetContext(ctx)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"run", "-d"})
	if err := cmd.Execute(); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestRun_DetachRefusesWhenAServiceIsAlreadyRunning(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "service.pid")
	if err := writePIDFile(pidFile, 4242); err != nil {
		t.Fatal(err)
	}
	sp := &spawnRecorder{pid: 9}
	deps := foregroundDeps(dir, &stubService{serving: true})
	deps.spawn = sp.spawn

	_, err := execute(t, deps, "run", "-d", "--"+pidFileFlag, pidFile)
	if err == nil {
		t.Fatal("expected the second detach to be refused")
	}
	if !strings.Contains(err.Error(), "already running") || !strings.Contains(err.Error(), "4242") {
		t.Errorf("error %q should name the running instance", err)
	}
	if sp.args != nil {
		t.Error("no child may be started when a service is already serving")
	}
	if pid, ok := readPIDFile(pidFile); !ok || pid != 4242 {
		t.Errorf("pidfile = (%d, %v), want the running instance's 4242 untouched", pid, ok)
	}
}

func TestRun_DetachPassesResolvedValuesToTheChild(t *testing.T) {
	dir := t.TempDir()
	s := &stubService{}
	sp := &spawnRecorder{pid: 11, serves: s, claims: true}
	deps := foregroundDeps(dir, s)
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
	deps := foregroundDeps(dir, &stubService{})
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
}

func TestRun_DetachReportsAnUnusableLogDirectory(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("not a dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	sp := &spawnRecorder{pid: 7}
	deps := foregroundDeps(dir, &stubService{})
	deps.spawn = sp.spawn

	_, err := execute(t, deps, "run", "-d", "--log-file", filepath.Join(blocker, logFileName))
	if err == nil {
		t.Fatal("expected a log-directory error")
	}
	if sp.args != nil {
		t.Error("the child must not be spawned when its log cannot be created")
	}
}
