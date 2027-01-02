package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	svc "github.com/AGOrcha/dot-agents/internal/service"
)

// Startup is gated on the control socket, not on the process table: a pid
// proves a process was forked, while an answer on the socket proves the
// runtime owns its listeners. Everything here follows from that — `run`
// refuses to start when the socket already answers, claims the pidfile only
// after its own runtime answers, and `run -d` reports success only once the
// child answers.
const (
	// defaultReadyTimeout bounds the wait for a starting runtime to answer.
	// Binding two listeners and registering the tasks is sub-second work; the
	// budget is generous so a loaded machine is not called a failure.
	defaultReadyTimeout = 10 * time.Second
	// readyPollInterval is how often the startup wait re-probes the socket.
	readyPollInterval = 25 * time.Millisecond
	// probeTimeout bounds a single readiness or already-running probe.
	probeTimeout = 2 * time.Second
	// logTailBytes is how much of a failed child's output is quoted back in
	// the error; the full output stays in the log file.
	logTailBytes = 1024
)

// refuseWhenRunning fails the start when a service already answers the
// control socket. Starting a second instance is never what the caller meant:
// the loser of the socket race would die seconds later, and before this check
// existed it took the running instance's pidfile with it.
func (d Deps) refuseWhenRunning(ctx context.Context, p paths) error {
	if !d.controlAnswers(ctx, d.newClient(p.controlSocket)) {
		return nil
	}
	msg := fmt.Sprintf("a da service is already running on %s", p.controlSocket)
	if pid, ok := readPIDFile(p.pidFile); ok {
		msg = fmt.Sprintf("%s (pid %d)", msg, pid)
	}
	return d.ErrorWithHints(msg,
		"Stop it with `da service stop` before starting another one.",
		"To run a second instance, give it its own --control-socket and --addr (or a different --repo-dir).")
}

// controlAnswers reports whether a service is serving the control socket now.
func (d Deps) controlAnswers(ctx context.Context, client controlClient) bool {
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	_, err := client.Status(probeCtx)
	return err == nil
}

// runtimeHandle tracks the in-process runtime goroutine. It caches the exit
// value so the startup wait can poll for an early exit and the caller can
// still block on the same result afterwards.
type runtimeHandle struct {
	exited chan error
	err    error
	done   bool
}

// startRuntime runs the service runtime in the background.
func (d Deps) startRuntime(ctx context.Context, cfg svc.Config) *runtimeHandle {
	h := &runtimeHandle{exited: make(chan error, 1)}
	go func() { h.exited <- d.runService(ctx, cfg) }()
	return h
}

// exitedNow reports whether the runtime has already returned, without
// blocking.
func (h *runtimeHandle) exitedNow() (error, bool) {
	if h.done {
		return h.err, true
	}
	select {
	case err := <-h.exited:
		h.err, h.done = err, true
		return h.err, true
	default:
		return nil, false
	}
}

// wait blocks until the runtime returns and yields its (cached) result.
func (h *runtimeHandle) wait() error {
	if !h.done {
		h.err, h.done = <-h.exited, true
	}
	return h.err
}

// awaitReady blocks until the runtime answers its control socket, returns
// early, or the readiness budget expires.
func (d Deps) awaitReady(ctx context.Context, socket string, h *runtimeHandle) error {
	client := d.newClient(socket)
	deadline := time.Now().Add(d.readyTimeout)
	for {
		if d.controlAnswers(ctx, client) {
			return nil
		}
		if err, exited := h.exitedNow(); exited {
			return exitedBeforeServing(err)
		}
		if err := sleepUntilNextProbe(ctx); err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the service did not answer %s within %s", socket, d.readyTimeout)
		}
	}
}

// sleepUntilNextProbe waits one poll interval, or reports the caller's
// cancellation (a Ctrl-C during startup).
func sleepUntilNextProbe(ctx context.Context) error {
	timer := time.NewTimer(readyPollInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// exitedBeforeServing names the failure when the runtime returned before it
// ever served the control socket. A nil error there means a clean return
// without startup, which is still a failed start from the caller's side.
func exitedBeforeServing(err error) error {
	if err != nil {
		return err
	}
	return errors.New("the service stopped before it began serving")
}

// startupError renders a failed start. A listener that could not bind is the
// common case and the one a caller can act on, so the address or socket path
// is named with the flag that changes it.
func (d Deps) startupError(err error, cfg svc.Config) error {
	var opErr *net.OpError
	if !errors.As(err, &opErr) || opErr.Op != "listen" {
		return fmt.Errorf("da service run: %w", err)
	}
	if opErr.Net == "tcp" {
		return d.ErrorWithHints(
			fmt.Sprintf("could not bind the HTTP edge to %s: %v", cfg.HTTPAddr, err),
			"That address is already taken — every repo shares the default port, so a service running for another repo holds it.",
			"Give this instance its own port with --addr, for example --addr 127.0.0.1:7879.")
	}
	return d.ErrorWithHints(
		fmt.Sprintf("could not bind the control socket %s: %v", cfg.ControlSocket, err),
		"Pass a shorter --control-socket path; the operating system caps a socket path at roughly 100 characters.",
		"The directory must exist and be writable by this user.")
}

// readLogTail returns the end of a failed child's output as a single line,
// so the reason it died travels with the error instead of only the path.
func readLogTail(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(data) > logTailBytes {
		data = data[len(data)-logTailBytes:]
	}
	fields := strings.FieldsFunc(string(data), func(r rune) bool { return r == '\n' || r == '\r' })
	var lines []string
	for _, line := range fields {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return strings.Join(lines, " / ")
}
