//go:build windows

package http

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// The Windows arm of the control transport: pipe naming, the owner-only
// security descriptor, local-only access, and the token-SID peer identity.
// The protocol itself is exercised over this same transport by the
// cross-platform tests in control_test.go.

// TestPipeNameIsDerivedPerProject pins the naming rule: one pipe per control
// path, in the local pipe namespace, recognisable as da's, and stable so
// run/status/stop resolve the same name. A value that already names a pipe
// is passed through untouched.
func TestPipeNameIsDerivedPerProject(t *testing.T) {
	a := ControlEndpoint(`C:\projects\alpha\.agents\active\service.sock`)
	b := ControlEndpoint(`C:\projects\beta\.agents\active\service.sock`)

	for _, name := range []string{a, b} {
		if !strings.HasPrefix(name, pipeNamespace+pipeNamePrefix) {
			t.Fatalf("pipe name %q is not a local da pipe", name)
		}
	}
	if a == b {
		t.Fatalf("two projects derive the same pipe name %q", a)
	}
	// Windows paths are case-insensitive, so two spellings of one project
	// must not end up on two pipes.
	if up := ControlEndpoint(`C:\Projects\Alpha\.agents\active\service.sock`); up != a {
		t.Fatalf("case-different spelling derived %q, want %q", up, a)
	}
	explicit := `\\.\pipe\da-service-explicit`
	if got := ControlEndpoint(explicit); got != explicit {
		t.Fatalf("ControlEndpoint(%q) = %q, want it used as given", explicit, got)
	}
	if got := ControlEndpoint("//./pipe/da-service-slashes"); got != "//./pipe/da-service-slashes" {
		t.Fatalf("forward-slash pipe name was re-derived: %q", got)
	}
}

// TestPipeVocabulary pins the user-facing wording the CLI renders on
// Windows: a pipe is not a socket file, and the recovery hints must talk
// about the pipe name.
func TestPipeVocabulary(t *testing.T) {
	if ControlEndpointNoun != "control pipe" {
		t.Fatalf("ControlEndpointNoun = %q, want the Windows wording", ControlEndpointNoun)
	}
	hints := ControlEndpointHints()
	if len(hints) == 0 {
		t.Fatal("ControlEndpointHints returned no recovery steps")
	}
	if !strings.Contains(strings.Join(hints, " "), "pipe") {
		t.Fatalf("hints %q never mention the pipe", hints)
	}
}

// TestPipeSecurityDescriptorIsOwnerOnly reads the live pipe's security
// descriptor back from the OS — the Windows equivalent of stat'ing a 0600
// socket file. The owning account must own the object and be the ONLY
// principal in a protected DACL, so no other user can open the pipe at all.
func TestPipeSecurityDescriptorIsOwnerOnly(t *testing.T) {
	path := sockPath(t)
	ln, err := listenControl(path)
	if err != nil {
		t.Fatalf("listenControl: %v", err)
	}
	defer ln.Close()

	sd, err := windows.GetNamedSecurityInfo(ControlEndpoint(path), windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("read the pipe security descriptor: %v", err)
	}
	owner, _, err := sd.Owner()
	if err != nil {
		t.Fatalf("read the pipe owner: %v", err)
	}
	want, err := currentUserSID()
	if err != nil {
		t.Fatalf("currentUserSID: %v", err)
	}
	if owner.String() != want {
		t.Fatalf("pipe owner = %s, want this account %s", owner, want)
	}

	dacl := daclOf(t, sd.String())
	if !strings.HasPrefix(dacl, "P") {
		t.Fatalf("DACL %q is not protected: inherited ACEs would widen access", dacl)
	}
	if aces := strings.Count(dacl, "("); aces != 1 {
		t.Fatalf("DACL %q has %d ACEs, want exactly the owner's", dacl, aces)
	}
	if !strings.Contains(dacl, want) {
		t.Fatalf("DACL %q does not grant this account %s", dacl, want)
	}
}

// daclOf returns the D: section of an SDDL string — everything after "D:"
// up to the next section ("S:" for SACL), which is what the access check
// above reasons about.
func daclOf(t *testing.T, sddl string) string {
	t.Helper()
	_, dacl, found := strings.Cut(sddl, "D:")
	if !found {
		t.Fatalf("security descriptor %q has no DACL: every account would have access", sddl)
	}
	if end := strings.Index(dacl, "S:"); end >= 0 {
		dacl = dacl[:end]
	}
	return dacl
}

// TestPipeRejectsRemoteClients pins the local-only guarantee: the same pipe
// addressed through the network redirector (\\<host>\pipe\...) must not
// connect, even from this machine, while the local name does.
func TestPipeRejectsRemoteClients(t *testing.T) {
	path := sockPath(t)
	ln, err := listenControl(path)
	if err != nil {
		t.Fatalf("listenControl: %v", err)
	}
	defer ln.Close()

	local, err := dialControl(context.Background(), path)
	if err != nil {
		t.Fatalf("local dial: %v", err)
	}
	local.Close()

	host, err := windows.ComputerName()
	if err != nil {
		t.Fatalf("ComputerName: %v", err)
	}
	remote := `\\` + host + `\pipe\` + strings.TrimPrefix(ControlEndpoint(path), pipeNamespace)
	conn, err := dialControl(context.Background(), remote)
	if err == nil {
		conn.Close()
		t.Fatalf("a remote-style dial of %q connected; the pipe must reject remote clients", remote)
	}
}

// TestPipeListenErrorWording maps the bind failures an operator can act on
// to the wording the CLI renders, including the "already served" phrase the
// cross-platform refusal test asserts.
func TestPipeListenErrorWording(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"already exists", windows.ERROR_ALREADY_EXISTS, alreadyServedMsg},
		{"busy", windows.ERROR_PIPE_BUSY, alreadyServedMsg},
		{"access denied", windows.ERROR_ACCESS_DENIED, "held by another user account"},
		{"other", windows.ERROR_INVALID_NAME, "bind control pipe"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := pipeListenError(`\\.\pipe\da-service-test`, tc.err)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("pipeListenError(%v) = %v, want it to mention %q", tc.err, err, tc.want)
			}
			if !errors.Is(err, tc.err) {
				t.Fatalf("pipeListenError dropped the cause %v", tc.err)
			}
		})
	}
}

// TestListenControlRejectsAnUnusableName covers the bind failure that is
// neither a conflict nor a permission problem: a name the pipe namespace
// cannot hold.
func TestListenControlRejectsAnUnusableName(t *testing.T) {
	if _, err := listenControl(`\\.\pipe\`); err == nil {
		t.Fatal("listenControl on an empty pipe name succeeded")
	}
}

// TestPeerIdentityIsTheClientToken proves the stop gate reads an OS-attested
// identity: over a real pipe the connected client's reported identity is
// this process's own, and it is the same string the owner side resolves.
func TestPeerIdentityIsTheClientToken(t *testing.T) {
	path := sockPath(t)
	ln, err := listenControl(path)
	if err != nil {
		t.Fatalf("listenControl: %v", err)
	}
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			close(accepted)
			return
		}
		accepted <- conn
	}()
	client, err := dialControl(context.Background(), path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	// ImpersonateNamedPipeClient reports the client once its data has
	// arrived, which is exactly when authorizeStop runs: after the request
	// has been read.
	if _, err := client.Write([]byte("{}\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	server, ok := <-accepted
	if !ok {
		t.Fatal("accept failed")
	}
	defer server.Close()
	buf := make([]byte, 3)
	if _, err := server.Read(buf); err != nil {
		t.Fatalf("server read: %v", err)
	}

	peer, err := defaultPeerIdentity(server)
	if err != nil {
		t.Fatalf("defaultPeerIdentity: %v", err)
	}
	owner, err := defaultOwnerIdentity()
	if err != nil {
		t.Fatalf("defaultOwnerIdentity: %v", err)
	}
	if peer != owner {
		t.Fatalf("peer identity = %q, want this account's %q", peer, owner)
	}
	if !strings.HasPrefix(peer, "sid S-1-") {
		t.Fatalf("peer identity %q is not a rendered SID", peer)
	}
}

// TestPeerIdentityOnAClientEnd fails closed on a pipe handle that has no
// client to impersonate — the dialling end of the connection. Only the
// server end can attest who is calling.
func TestPeerIdentityOnAClientEnd(t *testing.T) {
	path := sockPath(t)
	ln, err := listenControl(path)
	if err != nil {
		t.Fatalf("listenControl: %v", err)
	}
	defer ln.Close()
	client, err := dialControl(context.Background(), path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	if _, err := defaultPeerIdentity(client); err == nil ||
		!strings.Contains(err.Error(), "peer credential") {
		t.Fatalf("defaultPeerIdentity(client end) = %v, want a peer-credential failure", err)
	}
}

// TestTokenUserSIDFails covers the token read's failure leg: a handle that
// is not a token yields an error rather than an identity.
func TestTokenUserSIDFails(t *testing.T) {
	if _, err := tokenUserSID(windows.Token(windows.InvalidHandle)); err == nil ||
		!strings.Contains(err.Error(), "read the token user") {
		t.Fatalf("tokenUserSID(invalid) = %v, want a token-read failure", err)
	}
}

// TestIdentityOfPassesFailuresThrough pins the rendering adapter: a SID that
// could not be resolved never becomes an identity string.
func TestIdentityOfPassesFailuresThrough(t *testing.T) {
	boom := errors.New("no token")
	if _, err := identityOf("", boom); !errors.Is(err, boom) {
		t.Fatalf("identityOf = %v, want the resolution failure %v", err, boom)
	}
	got, err := identityOf("S-1-5-21-1-2-3-1000", nil)
	if err != nil || got != "sid S-1-5-21-1-2-3-1000" {
		t.Fatalf("identityOf = (%q, %v), want the rendered SID", got, err)
	}
}

// TestPeerIdentityNotAPipe rejects a connection that did not come from the
// pipe listener: there is no client token to read, so the gate fails closed.
func TestPeerIdentityNotAPipe(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if _, err := defaultPeerIdentity(a); err == nil ||
		!strings.Contains(err.Error(), "requires a named-pipe connection") {
		t.Fatalf("defaultPeerIdentity(net.Pipe) = %v, want the named-pipe requirement", err)
	}
}

// TestPeerIdentityImpersonationFails covers the fail-closed arm: a handle
// that cannot be impersonated (here: not a connected pipe) yields a
// credential error, never an identity.
func TestPeerIdentityImpersonationFails(t *testing.T) {
	if _, err := pipeClientSID(windows.InvalidHandle); err == nil ||
		!strings.Contains(err.Error(), "impersonate the pipe client") {
		t.Fatalf("pipeClientSID(invalid handle) = %v, want an impersonation failure", err)
	}
}

// TestPeerIdentityTokenReadFails covers the leg where impersonation succeeds
// but the token read does not: the identity is refused rather than guessed,
// and the thread is still reverted.
func TestPeerIdentityTokenReadFails(t *testing.T) {
	boom := errors.New("token boom")
	restore := swapImpersonation(t, func(windows.Handle) error { return nil },
		func() (string, error) { return "", boom }, windows.RevertToSelf)
	defer restore()

	if _, err := pipeClientSID(windows.InvalidHandle); !errors.Is(err, boom) {
		t.Fatalf("pipeClientSID = %v, want the token-read failure %v", err, boom)
	}
}

// TestPeerIdentityRevertFails covers the last fail-closed arm: if the thread
// cannot drop the client's token, no identity is reported — the caller must
// not act on a credential read on a contaminated thread.
func TestPeerIdentityRevertFails(t *testing.T) {
	boom := errors.New("revert boom")
	restore := swapImpersonation(t, func(windows.Handle) error { return nil },
		func() (string, error) { return "S-1-5-21-0-0-0-1000", nil },
		func() error { return boom })
	defer restore()

	// The goroutine under test leaves its OS thread locked on purpose, so it
	// runs on its own goroutine and is allowed to end there.
	result := make(chan error, 1)
	go func() {
		_, err := pipeClientSID(windows.InvalidHandle)
		result <- err
	}()
	if err := <-result; err == nil || !strings.Contains(err.Error(), "revert pipe-client impersonation") {
		t.Fatalf("pipeClientSID = %v, want the revert failure", err)
	}
}

// swapImpersonation replaces the three impersonation seams for one test and
// returns the restore func.
func swapImpersonation(t *testing.T, impersonate func(windows.Handle) error,
	sid func() (string, error), revert func() error) func() {
	t.Helper()
	oldImpersonate, oldSID, oldRevert := impersonatePipeClient, impersonatedSID, revertImpersonation
	impersonatePipeClient, impersonatedSID, revertImpersonation = impersonate, sid, revert
	return func() {
		impersonatePipeClient, impersonatedSID, revertImpersonation = oldImpersonate, oldSID, oldRevert
	}
}

// TestCurrentThreadUserSIDWithoutImpersonation covers the thread-token read
// on a thread that is NOT impersonating: there is no thread token, so the
// read fails instead of reporting the process identity as a peer's.
func TestCurrentThreadUserSIDWithoutImpersonation(t *testing.T) {
	if _, err := currentThreadUserSID(); err == nil {
		t.Fatal("currentThreadUserSID on a non-impersonating thread = nil error, want failure")
	}
}

// TestOwnerOnlySDDLShape pins the descriptor the pipe is created with: the
// owner owns it, and the DACL is protected with a single full-access entry.
func TestOwnerOnlySDDLShape(t *testing.T) {
	sddl := ownerOnlySDDL("S-1-5-21-1-2-3-1000")
	for _, want := range []string{"O:S-1-5-21-1-2-3-1000", "D:P(A;;GA;;;S-1-5-21-1-2-3-1000)"} {
		if !strings.Contains(sddl, want) {
			t.Fatalf("SDDL %q is missing %q", sddl, want)
		}
	}
	if _, err := windows.SecurityDescriptorFromString(sddl); err != nil {
		t.Fatalf("the descriptor the pipe is created with is not valid SDDL: %v", err)
	}
}

// TestControlEndpointHandlesRelativePaths keeps the derivation total: a
// relative control path resolves to a pipe name the same way an absolute one
// does, which is what makes `--control-socket` behave as it does on POSIX.
func TestControlEndpointHandlesRelativePaths(t *testing.T) {
	rel := filepath.Join(".agents", "active", "service.sock")
	if got := ControlEndpoint(rel); !strings.HasPrefix(got, pipeNamespace+pipeNamePrefix) {
		t.Fatalf("ControlEndpoint(%q) = %q, want a derived pipe name", rel, got)
	}
	if ControlEndpoint(rel) != ControlEndpoint(rel+"") {
		t.Fatal("the derivation is not stable for a relative path")
	}
}
