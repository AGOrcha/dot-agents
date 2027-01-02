package http

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	nethttp "net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AGOrcha/dot-agents/internal/service/events"
	"github.com/AGOrcha/dot-agents/internal/service/scheduler"
)

// These tests drive the control plane over the platform's REAL local
// transport — a Unix-domain socket on POSIX, a named pipe on Windows — by
// going through listenControl/dialControl rather than net.Listen/net.Dial.
// The transport-specific behaviour of each arm (socket file mode and stale-
// socket takeover; pipe naming and security descriptor) lives in
// control_unix_test.go and control_windows_test.go.
//
// Test names are kept short: t.TempDir feeds the endpoint path, and
// Unix-domain socket paths are limited to ~104 bytes on macOS.

// sockPath returns a per-test control endpoint path inside a fresh temp dir.
func sockPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "ctl.sock")
}

// startCtl runs c.Serve on a fresh context, waits for the endpoint to
// answer, and registers cleanup that cancels and waits for Serve to return.
func startCtl(t *testing.T, c *Control) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Serve(ctx) }()
	waitForEndpoint(t, c.SocketPath())
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("control Serve returned %v, want nil", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("control Serve did not return after cancel")
		}
	})
}

// dialEndpoint opens one control connection, failing the test if the
// endpoint does not accept.
func dialEndpoint(t *testing.T, path string) net.Conn {
	t.Helper()
	conn, err := dialControl(context.Background(), path)
	if err != nil {
		t.Fatalf("dial %s: %v", ControlEndpoint(path), err)
	}
	return conn
}

// waitForEndpoint polls until the control endpoint accepts a connection.
func waitForEndpoint(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := dialControl(context.Background(), path)
		if err == nil {
			conn.Close()
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("control endpoint %q never came up", ControlEndpoint(path))
}

// TestCtlStatus proves the status op is answered over the local transport
// (the §2A verifier-chain note: integration against the real endpoint, not
// TCP) and that the JSON shape is scheduler.State().
func TestCtlStatus(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	want := []scheduler.TaskState{
		{Name: "ingest", LastRunAt: &now, Runs: 3},
		{Name: "rescore", LastError: "boom", ConsecutiveFailures: 2, Runs: 1},
	}
	c := NewControl(sockPath(t), fakeState{states: want}, func() {})
	startCtl(t, c)

	// A ctx deadline shorter than controlIOTimeout also exercises the
	// caller-deadline arm of exchangeDeadline.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := NewControlClient(c.SocketPath()).Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Status = %+v, want %+v", got, want)
	}
}

// TestCtlStop proves an owner peer may stop the service: the client hears OK,
// the stop callback fires, and Serve unwinds cleanly once the callback
// cancels the run context (the wiring the service runtime will use). The
// peer identity is the real OS-attested one — the connecting process is this
// test, which runs as the owner.
func TestCtlStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{})
	c := NewControl(sockPath(t), fakeState{}, func() {
		close(stopped)
		cancel() // the runtime wiring: stop cancels the service ctx
	})
	done := make(chan error, 1)
	go func() { done <- c.Serve(ctx) }()
	waitForEndpoint(t, c.SocketPath())

	if err := NewControlClient(c.SocketPath()).Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("stop callback never fired")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned %v after stop, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not unwind after an authorized stop")
	}
}

// TestCtlStopDenied is the peer-identity gate: a peer whose identity does not
// match the owner is refused, the refusal names both identities, and the stop
// callback never fires.
func TestCtlStopDenied(t *testing.T) {
	stopped := make(chan struct{}, 1)
	c := NewControl(sockPath(t), fakeState{}, func() { stopped <- struct{}{} })
	// No real peer can match: the owner is an identity the OS never reports.
	c.ownerIdentity = func() (string, error) { return "somebody else", nil }
	startCtl(t, c)

	err := NewControlClient(c.SocketPath()).Stop(context.Background())
	if err == nil || !strings.Contains(err.Error(), "peer not authorized") {
		t.Fatalf("Stop = %v, want peer-not-authorized refusal", err)
	}
	if !strings.Contains(err.Error(), "somebody else") {
		t.Errorf("refusal %q should name the owner identity it compared against", err)
	}
	select {
	case <-stopped:
		t.Fatal("stop callback fired for an unauthorized peer")
	default:
	}
}

// TestCtlStopCredErr refuses stop when the peer identity cannot be read at
// all — the gate fails closed.
func TestCtlStopCredErr(t *testing.T) {
	c := NewControl(sockPath(t), fakeState{}, func() { t.Error("stop fired") })
	c.peerIdentity = func(net.Conn) (string, error) { return "", errors.New("no cred") }
	startCtl(t, c)

	err := NewControlClient(c.SocketPath()).Stop(context.Background())
	if err == nil || !strings.Contains(err.Error(), "peer credential unavailable") {
		t.Fatalf("Stop = %v, want credential-unavailable refusal", err)
	}
}

// TestCtlStopOwnerErr refuses stop when the service cannot establish its OWN
// identity (the Windows token read is a syscall that can fail): with nothing
// to compare against, the gate refuses rather than waving the peer through.
func TestCtlStopOwnerErr(t *testing.T) {
	c := NewControl(sockPath(t), fakeState{}, func() { t.Error("stop fired") })
	c.ownerIdentity = func() (string, error) { return "", errors.New("no token") }
	startCtl(t, c)

	err := NewControlClient(c.SocketPath()).Stop(context.Background())
	if err == nil || !strings.Contains(err.Error(), "service identity unavailable") {
		t.Fatalf("Stop = %v, want service-identity-unavailable refusal", err)
	}
}

// TestCtlOwnerIsThisProcess pins the identity both halves of the gate use:
// the owner identity a service resolves for itself is exactly what the OS
// reports for a connection this same process makes, which is why a real stop
// from the owning user is authorized.
func TestCtlOwnerIsThisProcess(t *testing.T) {
	owner, err := defaultOwnerIdentity()
	if err != nil {
		t.Fatalf("defaultOwnerIdentity: %v", err)
	}
	if owner == "" {
		t.Fatal("defaultOwnerIdentity returned an empty identity")
	}

	c := NewControl(sockPath(t), fakeState{}, func() {})
	seen := make(chan string, 1)
	c.peerIdentity = func(conn net.Conn) (string, error) {
		id, err := defaultPeerIdentity(conn)
		seen <- id
		return id, err
	}
	startCtl(t, c)
	// Stop is the only op that reads the peer identity; the callback is a
	// no-op here, so the control plane keeps serving for the cleanup.
	if err := NewControlClient(c.SocketPath()).Stop(context.Background()); err != nil {
		t.Fatalf("Stop as the owning user: %v", err)
	}
	select {
	case peer := <-seen:
		if peer != owner {
			t.Fatalf("peer identity = %q, want this process's own %q", peer, owner)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the stop gate never read a peer identity")
	}
}

// rawExchange writes raw bytes on a fresh control connection and decodes the
// single JSON response.
func rawExchange(t *testing.T, path, payload string) controlResponse {
	t.Helper()
	conn := dialEndpoint(t, path)
	defer conn.Close()
	if _, err := conn.Write([]byte(payload)); err != nil {
		t.Fatalf("write: %v", err)
	}
	var resp controlResponse
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return resp
}

// TestCtlBadRequests covers the protocol error answers: an unknown op and a
// payload that is not JSON both get a structured refusal, not a hangup.
func TestCtlBadRequests(t *testing.T) {
	c := NewControl(sockPath(t), fakeState{}, func() {})
	startCtl(t, c)

	cases := []struct {
		name, payload, wantErr string
	}{
		{"unknown op", `{"op":"bogus"}`, `unknown control op "bogus"`},
		{"malformed", "not-json\n", "malformed control request"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := rawExchange(t, c.SocketPath(), tc.payload)
			if resp.OK || !strings.Contains(resp.Error, tc.wantErr) {
				t.Fatalf("resp = %+v, want error containing %q", resp, tc.wantErr)
			}
		})
	}
}

// TestCtlUnavailable is the §D6 routes-when-present signal: with no service
// listening, the client reports ErrControlUnavailable so the CLI can fall
// back to cold-file operation.
func TestCtlUnavailable(t *testing.T) {
	_, err := NewControlClient(sockPath(t)).Status(context.Background())
	if !errors.Is(err, ErrControlUnavailable) {
		t.Fatalf("Status with no service = %v, want ErrControlUnavailable", err)
	}
}

// TestCtlHangupResp pins the client's response-decode error path
// DETERMINISTICALLY: the fake server reads the full request line before
// closing, so the client's request write always succeeds and the failure
// always lands on the response decode. (An accept-then-immediate-close
// server races the client's write — see TestCtlHangupAnyPoint.)
func TestCtlHangupResp(t *testing.T) {
	path := sockPath(t)
	ln, err := listenControl(path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		// Consume the one-line request so the client's write is fully
		// acknowledged, then hang up without answering.
		buf := make([]byte, maxControlRequestBytes)
		for {
			n, rdErr := conn.Read(buf)
			if rdErr != nil || (n > 0 && buf[n-1] == '\n') {
				break
			}
		}
		conn.Close()
	}()

	_, err = NewControlClient(path).Status(context.Background())
	if err == nil || errors.Is(err, ErrControlUnavailable) || !strings.Contains(err.Error(), "response") {
		t.Fatalf("Status against hanging-up server = %v, want response decode error", err)
	}
}

// TestCtlHangupAnyPoint covers the nondeterministic hangup: a server that
// accepts and closes immediately races the client's request write, so the
// exchange legitimately fails EITHER at the request write (a reset when the
// close lands first) OR at the response decode (EOF when the write was
// buffered first). The contract pinned here is what holds on every
// interleaving: a non-nil exchange error that is NOT ErrControlUnavailable
// (the dial succeeded — a service was present, it just hung up).
func TestCtlHangupAnyPoint(t *testing.T) {
	path := sockPath(t)
	ln, err := listenControl(path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			conn.Close()
		}
	}()

	_, err = NewControlClient(path).Status(context.Background())
	if err == nil || errors.Is(err, ErrControlUnavailable) ||
		!strings.Contains(err.Error(), "service/http: control status") {
		t.Fatalf("Status against hanging-up server = %v, want a control-status exchange error", err)
	}
}

// TestCtlServerSurvivesHangup is the server side of the hangup contract: a
// client that connects and hangs up — before sending anything, or mid-request
// — must not panic the control plane or leak its handler; the very next
// well-formed exchange succeeds and shutdown stays clean (startCtl's cleanup
// fails the test if Serve cannot unwind, which is what a leaked handler
// blocking wg.Wait would cause).
func TestCtlServerSurvivesHangup(t *testing.T) {
	c := NewControl(sockPath(t), fakeState{}, func() { t.Error("stop fired") })
	startCtl(t, c)

	for _, payload := range []string{"", `{"op":"sta`} {
		conn := dialEndpoint(t, c.SocketPath())
		if payload != "" {
			if _, err := conn.Write([]byte(payload)); err != nil {
				t.Fatalf("partial write: %v", err)
			}
		}
		conn.Close()
	}

	if _, err := NewControlClient(c.SocketPath()).Status(context.Background()); err != nil {
		t.Fatalf("Status after client hangups = %v, want success (server must survive)", err)
	}
}

// alreadyServedMsg is the refusal a bind returns when the endpoint is
// already held by a live service. Both transports use this wording.
const alreadyServedMsg = "already served by a running service"

// TestCtlSecondBind proves one-service-per-endpoint: a second control plane
// on the same endpoint refuses to steal a live listener, and reports the
// failure as a ControlListenError naming the endpoint.
func TestCtlSecondBind(t *testing.T) {
	c := NewControl(sockPath(t), fakeState{}, func() {})
	startCtl(t, c)

	second := NewControl(c.SocketPath(), fakeState{}, func() {})
	err := second.Serve(context.Background())
	if err == nil || !strings.Contains(err.Error(), alreadyServedMsg) {
		t.Fatalf("second Serve = %v, want already-served error", err)
	}
	var listenErr *ControlListenError
	if !errors.As(err, &listenErr) {
		t.Fatalf("second Serve error %T, want a *ControlListenError the CLI can classify", err)
	}
	if listenErr.Endpoint != ControlEndpoint(c.SocketPath()) {
		t.Errorf("listen error endpoint = %q, want %q", listenErr.Endpoint, ControlEndpoint(c.SocketPath()))
	}
	if listenErr.Error() != listenErr.Unwrap().Error() {
		t.Errorf("ControlListenError must report its cause verbatim, got %q", listenErr)
	}

	// The first instance is untouched by the refused second bind.
	if _, err := NewControlClient(c.SocketPath()).Status(context.Background()); err != nil {
		t.Errorf("the running service stopped answering after a refused second bind: %v", err)
	}
}

// TestCtlEndpointPerProject pins the naming contract every subcommand relies
// on: one endpoint per control path, identical for run/status/stop, distinct
// for two projects.
func TestCtlEndpointPerProject(t *testing.T) {
	projectA := filepath.Join(t.TempDir(), "a", ".agents", "active", "service.sock")
	projectB := filepath.Join(t.TempDir(), "b", ".agents", "active", "service.sock")

	if ControlEndpoint(projectA) != ControlEndpoint(projectA) {
		t.Fatal("the endpoint derivation is not stable for one path")
	}
	if ControlEndpoint(projectA) == ControlEndpoint(projectB) {
		t.Fatalf("two projects share the endpoint %q", ControlEndpoint(projectA))
	}
	if ControlEndpoint(projectA) == "" {
		t.Fatal("the endpoint derivation produced an empty name")
	}
}

// TestBothListenersShutdown is the transport-layer graceful-shutdown
// contract: the HTTP/SSE edge and the local control plane serve under one run
// context, and cancelling it unwinds both within the deadline — after which
// the control endpoint no longer answers.
func TestBothListenersShutdown(t *testing.T) {
	srv := New("127.0.0.1:0", fakeState{}, events.NewInProcBus())
	ctl := NewControl(sockPath(t), fakeState{}, func() {})

	ctx, cancel := context.WithCancel(context.Background())
	edgeDone := make(chan error, 1)
	ctlDone := make(chan error, 1)
	go func() { edgeDone <- srv.Serve(ctx) }()
	go func() { ctlDone <- ctl.Serve(ctx) }()

	// Both listeners answer while running.
	addr := waitForAddr(t, srv)
	resp, err := nethttp.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz on live edge: %v", err)
	}
	resp.Body.Close()
	waitForEndpoint(t, ctl.SocketPath())
	if _, err := NewControlClient(ctl.SocketPath()).Status(ctx); err != nil {
		t.Fatalf("Status on live control plane: %v", err)
	}

	cancel()
	for name, done := range map[string]chan error{"edge": edgeDone, "control": ctlDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s Serve returned %v, want nil", name, err)
			}
		case <-time.After(defaultShutdownTimeout + 2*time.Second):
			t.Fatalf("%s Serve did not return within the shutdown deadline", name)
		}
	}
	if _, err := NewControlClient(ctl.SocketPath()).Status(context.Background()); !errors.Is(err, ErrControlUnavailable) {
		t.Fatalf("the control endpoint still answers after shutdown: %v", err)
	}
}

// TestControlOnListenFiresWhenTheEndpointIsBound pins the half of the
// readiness signal that proves THIS process owns the control endpoint: it is
// raised by the bind, never by a dial that the instance which won a
// concurrent start would answer.
func TestControlOnListenFiresWhenTheEndpointIsBound(t *testing.T) {
	c := NewControl(sockPath(t), fakeState{}, func() {})
	bound := make(chan struct{}, 1)
	c.OnListen(func() { bound <- struct{}{} })
	startCtl(t, c)

	select {
	case <-bound:
	case <-time.After(2 * time.Second):
		t.Fatal("OnListen never fired")
	}
}

// TestControlOnListenStaysSilentWhenTheBindFails keeps a caller from acting
// on a control plane that lost the endpoint to someone else.
func TestControlOnListenStaysSilentWhenTheBindFails(t *testing.T) {
	socket := sockPath(t)
	owner := NewControl(socket, fakeState{}, func() {})
	startCtl(t, owner)

	loser := NewControl(socket, fakeState{}, func() {})
	fired := make(chan struct{}, 1)
	loser.OnListen(func() { fired <- struct{}{} })
	if err := loser.Serve(context.Background()); err == nil {
		t.Fatal("Serve = nil, want the busy-endpoint failure")
	}
	select {
	case <-fired:
		t.Error("OnListen fired although the endpoint belongs to another instance")
	default:
	}
}
