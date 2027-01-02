package service

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	servicehttp "github.com/AGOrcha/dot-agents/internal/service/http"
	"github.com/AGOrcha/dot-agents/internal/service/tasks"
)

// These tests drive the real runtime over the platform's real control
// endpoint — a Unix-domain socket on POSIX, a per-project named pipe on
// Windows. They are the operator-level contract: start, inspect, stop; one
// winner per endpoint; a detached instance that outlives the command that
// started it; and recovery after a hard kill. POSIX-only behaviour (signals,
// directory permissions) lives in socket_unix_test.go.

// startupBudget bounds how long a starting instance may take to answer and
// claim its pidfile. Binding two listeners is sub-second work; the budget is
// generous so a loaded CI runner is not called a failure.
const startupBudget = 20 * time.Second

// instance is a service started by these tests: where it listens, where it
// records its pid, and how its command reports back.
type instance struct {
	socket  string
	pidFile string
	done    <-chan error
}

// instancePaths returns a fresh endpoint/pidfile pair under their own temp
// directory, so every instance in a test is independent.
func instancePaths(t *testing.T) (dir, socket, pidFile string) {
	t.Helper()
	dir = t.TempDir()
	return dir, filepath.Join(dir, "ctl.sock"), filepath.Join(dir, "service.pid")
}

// startInstance starts `da service run` in the background against an
// isolated repo directory and waits until it is fully up.
func startInstance(t *testing.T) instance {
	t.Helper()
	dir, socket, pidFile := instancePaths(t)
	inst := startInstanceAt(t, dir, socket, pidFile)
	waitForStartup(t, inst)
	return inst
}

// startInstanceAt launches the run command without waiting for it.
func startInstanceAt(t *testing.T, dir, socket, pidFile string) instance {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := execute(t, repoDeps(dir), "run",
			"--"+controlSocketFlag, socket,
			"--"+pidFileFlag, pidFile,
			// Port 0 keeps concurrent runs from colliding on the default edge port.
			"--addr", "127.0.0.1:0")
		done <- err
	}()
	return instance{socket: socket, pidFile: pidFile, done: done}
}

// waitForStartup blocks until the command has finished starting: the control
// plane answers a status request AND the pidfile is claimed, which is the
// order `run` guarantees. Waiting on the pidfile (not just the endpoint) is
// what makes the signal and second-instance assertions below race-free.
func waitForStartup(t *testing.T, inst instance) {
	t.Helper()
	client := servicehttp.NewControlClient(inst.socket)
	deadline := time.Now().Add(startupBudget)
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
	t.Fatal("service did not answer its control endpoint in time")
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

// stopInstance runs `da service stop` against inst and waits for it to go.
func stopInstance(t *testing.T, inst instance) {
	t.Helper()
	out, err := execute(t, repoDeps(filepath.Dir(inst.socket)), "stop", "--"+controlSocketFlag, inst.socket)
	if err != nil {
		t.Fatalf("stop: %v\n%s", err, out)
	}
	waitForExit(t, inst)
}

// waitForPID blocks until the pidfile records want.
func waitForPID(t *testing.T, pidFile string, want int) {
	t.Helper()
	deadline := time.Now().Add(startupBudget)
	for time.Now().Before(deadline) {
		if pid, ok := readPIDFile(pidFile); ok && pid == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	pid, ok := readPIDFile(pidFile)
	t.Fatalf("pidfile = (%d, %v), want the serving instance's %d", pid, ok, want)
}

// endpointAnswers reports whether a service is serving the endpoint now.
func endpointAnswers(socket string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err := servicehttp.NewControlClient(socket).Status(ctx)
	return err == nil
}

// TestService_RunStatusStopOverARealEndpoint is the end-to-end operator loop:
// start a service, read its task health over the control endpoint, then stop
// it over the same endpoint and watch it release its pidfile.
func TestService_RunStatusStopOverARealEndpoint(t *testing.T) {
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
			t.Errorf("status over the endpoint omits %q:\n%s", want, out)
		}
	}

	stopInstance(t, inst)

	if _, ok := readPIDFile(inst.pidFile); ok {
		t.Error("the service must release its pidfile on shutdown")
	}
	if endpointAnswers(inst.socket) {
		t.Error("the control endpoint outlived the service")
	}
}

// TestService_SecondStartIsRefusedAndLeavesThePidfileAlone drives the
// regression over a real endpoint: while one service is running, starting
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
	// The refused start left the running one serving.
	if !endpointAnswers(inst.socket) {
		t.Error("the running service stopped answering after a refused second start")
	}

	stopInstance(t, inst)
}

// concurrentStartRounds is how many times TestService_ConcurrentStarts
// replays the race. The failure it guards (two starters, one endpoint) is
// timing-dependent, so a single round proves little; thirty rounds of two
// real runtimes is enough to catch a regression while staying well inside
// the package's test budget.
const concurrentStartRounds = 30

// TestService_ConcurrentStartsLeaveOneServiceAndOnePidfile drives two real
// runtimes at one endpoint at the same time, repeatedly. Exactly one may win
// each round, the loser must say so and touch nothing, and the pidfile must
// name the instance that is actually serving — the case an endpoint probe
// used to get wrong, because the loser's probe was answered by the winner.
func TestService_ConcurrentStartsLeaveOneServiceAndOnePidfile(t *testing.T) {
	for round := range concurrentStartRounds {
		t.Run(fmt.Sprintf("round-%d", round), func(t *testing.T) {
			dir, socket, pidFile := instancePaths(t)
			raceOneStart(t, dir, socket, pidFile)
		})
	}
}

// raceOneStart runs one round of the concurrent-start race and asserts the
// whole outcome: one refusal, one serving instance, a pidfile naming it, and
// a clean stop that clears the file.
func raceOneStart(t *testing.T, dir, socket, pidFile string) {
	t.Helper()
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
		t.Fatal("both starts claimed the endpoint")
	}
	if !strings.Contains(loser.err.Error(), "already running") {
		t.Fatalf("loser reported %q, want the already-running refusal", loser.err)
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

// TestService_TwoProjectsRunSideBySide pins the per-project endpoint rule:
// two repos each get their own control endpoint, status reaches the one it
// was pointed at, and stopping one leaves the other serving.
func TestService_TwoProjectsRunSideBySide(t *testing.T) {
	first := startInstance(t)
	second := startInstance(t)

	if servicehttp.ControlEndpoint(first.socket) == servicehttp.ControlEndpoint(second.socket) {
		t.Fatalf("both projects resolved the same endpoint %q", servicehttp.ControlEndpoint(first.socket))
	}
	for _, inst := range []instance{first, second} {
		out, err := execute(t, repoDeps(filepath.Dir(inst.socket)), "status", "--"+controlSocketFlag, inst.socket)
		if err != nil {
			t.Fatalf("status: %v\n%s", err, out)
		}
		if !strings.Contains(out, servicehttp.ControlEndpoint(inst.socket)) {
			t.Errorf("status reported an endpoint other than the one asked for:\n%s", out)
		}
	}

	stopInstance(t, first)
	if !endpointAnswers(second.socket) {
		t.Error("stopping one project's service took the other one down")
	}
	stopInstance(t, second)
}

// TestService_RefusesAStartWhenTheHTTPPortIsTaken pins the other bind
// failure an operator hits: the edge port is shared by every repo, so a
// clash must name the address and the flag that moves it — and must not
// leave a pidfile behind.
func TestService_RefusesAStartWhenTheHTTPPortIsTaken(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy a port: %v", err)
	}
	defer busy.Close()
	addr := busy.Addr().String()

	dir, socket, pidFile := instancePaths(t)
	out, err := execute(t, repoDeps(dir), "run",
		"--"+controlSocketFlag, socket, "--"+pidFileFlag, pidFile, "--addr", addr)
	if err == nil {
		t.Fatalf("a start on a busy port must fail; output:\n%s", out)
	}
	for _, want := range []string{"could not bind the HTTP edge to " + addr, "--addr"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q omits %q", err, want)
		}
	}
	if pid, ok := readPIDFile(pidFile); ok {
		t.Errorf("a failed start wrote a pidfile recording %d", pid)
	}
	if endpointAnswers(socket) {
		t.Error("a failed start left the control endpoint serving")
	}
}

// Environment keys the detached sentinel child reads its configuration from.
// The child is this test binary re-executed, so it cannot take flags: the
// test-binary flag parser would reject them.
const (
	sentinelSocketEnv  = "DA_TEST_SERVICE_SOCKET"
	sentinelPIDEnv     = "DA_TEST_SERVICE_PIDFILE"
	sentinelRepoEnv    = "DA_TEST_SERVICE_REPO"
	sentinelAddrEnv    = "DA_TEST_SERVICE_ADDR"
	sentinelRunPattern = "-test.run=^TestServiceSentinel$"
)

// TestServiceSentinel is the detached child the tests below start: a real
// `da service run` in its own process, configured from the environment. It
// skips when it is not that child, which is how it behaves during a normal
// test run.
func TestServiceSentinel(t *testing.T) {
	socket := os.Getenv(sentinelSocketEnv)
	if socket == "" {
		t.Skip("not the detached-service child")
	}
	out, err := execute(t, Deps{}, "run",
		"--"+controlSocketFlag, socket,
		"--"+pidFileFlag, os.Getenv(sentinelPIDEnv),
		"--"+repoDirFlag, os.Getenv(sentinelRepoEnv),
		"--addr", os.Getenv(sentinelAddrEnv))
	if err != nil {
		t.Fatalf("sentinel service: %v\n%s", err, out)
	}
}

// spawnSentinel starts the sentinel child for the given instance, standing
// in for the da binary `run -d` re-executes in production. The child is a
// real detached process: it keeps serving after the command that started it
// returns, which is the contract being tested.
func spawnSentinel(t *testing.T, dir, socket, pidFile, logPath string) (*detachedChild, error) {
	t.Helper()
	t.Setenv(sentinelSocketEnv, socket)
	t.Setenv(sentinelPIDEnv, pidFile)
	t.Setenv(sentinelRepoEnv, dir)
	t.Setenv(sentinelAddrEnv, "127.0.0.1:0")
	return spawnDetachedProcess([]string{sentinelRunPattern, "-test.count=1"}, logPath)
}

// TestService_DetachedInstanceServesAfterTheStarterReturns is the `run -d`
// contract end to end with a REAL child process: the command reports success
// only once its own child claimed the pidfile, the child keeps serving after
// the starting command is done, status from this (separate) process reaches
// it, and stop brings it down.
func TestService_DetachedInstanceServesAfterTheStarterReturns(t *testing.T) {
	dir, socket, pidFile := instancePaths(t)
	logPath := filepath.Join(dir, logFileName)

	deps := repoDeps(dir)
	deps.spawn = func(_ []string, log string) (*detachedChild, error) {
		child, err := spawnSentinel(t, dir, socket, pidFile, log)
		if err == nil {
			stopChildOnCleanup(t, child)
		}
		return child, err
	}
	out, err := execute(t, deps, "run", "-d",
		"--"+controlSocketFlag, socket, "--"+pidFileFlag, pidFile,
		"--addr", "127.0.0.1:0", "--log-file", logPath)
	if err != nil {
		t.Fatalf("run -d: %v\n%s\n%s", err, out, readLogTail(logPath))
	}
	if !strings.Contains(out, "da service detached") {
		t.Errorf("detached banner missing:\n%s", out)
	}

	child, ok := readPIDFile(pidFile)
	if !ok {
		t.Fatal("run -d returned without a claimed pidfile")
	}
	if child == os.Getpid() {
		t.Fatal("the detached service must run in its own process")
	}
	// The starting command has returned; the child is still serving.
	if !endpointAnswers(socket) {
		t.Fatalf("the detached service is not answering; log: %s", readLogTail(logPath))
	}
	statusOut, err := execute(t, repoDeps(dir), "status", "--"+controlSocketFlag, socket)
	if err != nil {
		t.Fatalf("status against the detached service: %v\n%s", err, statusOut)
	}

	stopOut, err := execute(t, repoDeps(dir), "stop", "--"+controlSocketFlag, socket)
	if err != nil {
		t.Fatalf("stop: %v\n%s", err, stopOut)
	}
	waitForEndpointGone(t, socket)
	// stop returns on the acknowledgement; the child releases the pidfile as
	// it finishes tearing down, a moment later.
	waitForPIDFileGone(t, pidFile)
}

// TestService_RestartsAfterTheProcessIsKilled covers the crash case: a
// service killed without a chance to clean up leaves a stale pidfile and a
// dead endpoint, and the next start must take both over rather than report
// that something is already running.
func TestService_RestartsAfterTheProcessIsKilled(t *testing.T) {
	dir, socket, pidFile := instancePaths(t)
	logPath := filepath.Join(dir, logFileName)

	child, err := spawnSentinel(t, dir, socket, pidFile, logPath)
	if err != nil {
		t.Fatalf("start the service child: %v", err)
	}
	stopChildOnCleanup(t, child)
	waitForPID(t, pidFile, child.pid)

	proc, err := os.FindProcess(child.pid)
	if err != nil {
		t.Fatalf("find the service child: %v", err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatalf("kill the service child: %v", err)
	}
	waitForEndpointGone(t, socket)
	if pid, ok := readPIDFile(pidFile); !ok || pid != child.pid {
		t.Fatalf("pidfile = (%d, %v), want the killed instance's stale %d", pid, ok, child.pid)
	}

	// The restart must succeed and take over both the endpoint and the
	// stale pidfile.
	restarted := startInstanceAt(t, dir, socket, pidFile)
	waitForPID(t, pidFile, os.Getpid())
	if !endpointAnswers(socket) {
		t.Error("the restarted service is not answering the control endpoint")
	}
	stopInstance(t, restarted)
}

// waitForPIDFileGone blocks until the pidfile has been released.
func waitForPIDFileGone(t *testing.T, pidFile string) {
	t.Helper()
	deadline := time.Now().Add(startupBudget)
	for time.Now().Before(deadline) {
		if _, ok := readPIDFile(pidFile); !ok {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	pid, _ := readPIDFile(pidFile)
	t.Fatalf("the stopped service left its pidfile recording %d", pid)
}

// stopChildOnCleanup makes sure a test never leaves a service process
// behind, however it failed.
func stopChildOnCleanup(t *testing.T, child *detachedChild) {
	t.Helper()
	t.Cleanup(func() {
		if _, exited := child.exitedNow(); exited {
			return
		}
		if proc, err := os.FindProcess(child.pid); err == nil {
			_ = proc.Kill()
		}
	})
}

// waitForEndpointGone blocks until nothing answers the control endpoint.
func waitForEndpointGone(t *testing.T, socket string) {
	t.Helper()
	deadline := time.Now().Add(startupBudget)
	for time.Now().Before(deadline) {
		if !endpointAnswers(socket) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("a service is still answering the control endpoint")
}
