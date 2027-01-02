//go:build windows

package http

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// The Windows arm of the §2A local control plane (spec §2A cross-platform
// note): a named pipe standing in for the POSIX Unix-domain socket, behind
// the same listenControl / dialControl / defaultPeerIdentity seam.
//
// Transport: github.com/Microsoft/go-winio, the library the spec's note
// names and the de-facto standard Go named-pipe implementation. It is
// already in this module's dependency graph (Docker/testcontainers pull it
// in), so wiring it adds no new third-party tree.
//
// The POSIX gate — socket file mode 0600, then a kernel-attested peer uid —
// maps onto two Windows fences:
//
//  1. the pipe's security descriptor, which names the owning account as the
//     only principal with access, enforced by the OS at connect time; and
//  2. the client's token user SID, read under impersonation and compared
//     against this process's own SID in authorizeStop.
//
// Local-only: winio creates every pipe with FILE_PIPE_REJECT_REMOTE_CLIENTS,
// so a connection arriving through the network redirector (\\host\pipe\...)
// is refused by the kernel before it ever reaches Accept.
//
// First-instance ownership: winio's ListenPipe creates the first instance
// with an NT FILE_CREATE disposition, so a second start for the same project
// cannot share or squat the name — it fails, and the running service keeps
// serving.

const (
	// ControlEndpointNoun names the local control endpoint in user-facing
	// text. On Windows the endpoint is a named pipe, not a file.
	ControlEndpointNoun = "control pipe"
	// pipeNamespace is the local named-pipe namespace. "." is the local
	// machine; a remote host in this position is what REJECT_REMOTE_CLIENTS
	// refuses.
	pipeNamespace = `\\.\pipe\`
	// pipeNamePrefix keeps every da pipe recognisable in a pipe listing.
	pipeNamePrefix = "da-service-"
	// pipeKeyBytes is how much of the project digest goes into the pipe
	// name. Eight bytes is far past collision risk for the handful of
	// projects one machine serves, and keeps the name short enough to read.
	pipeKeyBytes = 8
)

// ControlEndpoint returns the named pipe the control plane binds for the
// configured control-socket path: one pipe per project, derived from that
// path, so two projects never collide and `run`, `status` and `stop` resolve
// the same name from the same flags. A value that already names a pipe is
// used as given, which is how an operator can pin an explicit name.
//
// The derivation is case-insensitive, matching both Windows paths and
// Windows pipe names; it is deliberately pure (no working-directory lookup),
// so a relative --control-socket behaves exactly as it does on POSIX: the
// same value resolves to the same endpoint, a different one does not.
func ControlEndpoint(path string) string {
	if isPipeName(path) {
		return path
	}
	digest := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(path))))
	return pipeNamespace + pipeNamePrefix + hex.EncodeToString(digest[:pipeKeyBytes])
}

// isPipeName reports whether path already names a pipe (\\.\pipe\x and the
// forward-slash spelling Windows also accepts).
func isPipeName(path string) bool {
	p := strings.ToLower(filepath.ToSlash(path))
	return strings.HasPrefix(p, "//") && strings.Contains(p, "/pipe/")
}

// ControlEndpointHints are the platform recovery steps offered when the
// control endpoint cannot be bound.
func ControlEndpointHints() []string {
	return []string{
		"The pipe name is derived from the --control-socket path, so two starts for the same project compete for one pipe.",
		`A --control-socket value that already names a pipe (\\.\pipe\...) is used as given.`,
	}
}

// listenControl binds the project's control pipe, restricted to the account
// this process runs as. Unlike the POSIX arm there is no stale-endpoint
// recovery to do: a pipe exists only while its server holds it, so a crashed
// service leaves nothing behind for the next start to clean up.
func listenControl(path string) (net.Listener, error) {
	owner, err := currentUserSID()
	if err != nil {
		return nil, err
	}
	name := ControlEndpoint(path)
	ln, err := winio.ListenPipe(name, &winio.PipeConfig{SecurityDescriptor: ownerOnlySDDL(owner)})
	if err != nil {
		return nil, pipeListenError(name, err)
	}
	return ln, nil
}

// pipeListenError names the two bind failures an operator can act on: the
// name is already held by a running service, or it is held by another
// account. The "already served" wording matches the POSIX arm so the CLI and
// its tests read one contract on both platforms.
func pipeListenError(name string, err error) error {
	switch {
	case errors.Is(err, windows.ERROR_ALREADY_EXISTS), errors.Is(err, windows.ERROR_PIPE_BUSY):
		return fmt.Errorf("service/http: control pipe %q already served by a running service: %w", name, err)
	case errors.Is(err, windows.ERROR_ACCESS_DENIED):
		return fmt.Errorf("service/http: control pipe %q is held by another user account: %w", name, err)
	default:
		return fmt.Errorf("service/http: bind control pipe %q: %w", name, err)
	}
}

// ownerOnlySDDL is the pipe's security descriptor: the owning account owns
// the object and is the sole entry in a protected DACL (P — no inherited
// ACEs are merged in), so no other account can open the pipe at all. It is
// the Windows equivalent of the POSIX socket file's 0600 mode, and the first
// of the two fences in front of `da service stop`.
func ownerOnlySDDL(sid string) string {
	return "O:" + sid + "G:" + sid + "D:P(A;;GA;;;" + sid + ")"
}

// currentUserSID is the SID of the account this process runs as — the owner
// identity both the pipe's security descriptor and the stop gate use.
func currentUserSID() (string, error) {
	return tokenUserSID(windows.GetCurrentProcessToken())
}

// tokenUserSID renders the user SID an access token belongs to.
func tokenUserSID(token windows.Token) (string, error) {
	user, err := token.GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("service/http: read the token user: %w", err)
	}
	return user.User.Sid.String(), nil
}

// defaultOwnerIdentity is the identity a stop peer must match on Windows:
// this process's own token user SID.
func defaultOwnerIdentity() (string, error) { return identityOf(currentUserSID()) }

// identityOf renders a resolved SID as the identity string the stop gate
// compares, passing a resolution failure through untouched.
func identityOf(sid string, err error) (string, error) {
	if err != nil {
		return "", err
	}
	return formatSID(sid), nil
}

// defaultPeerIdentity resolves the connected pipe client's identity. The OS
// attests it: the server impersonates the client on this thread and reads
// the resulting token's user SID — the Windows counterpart of SO_PEERCRED,
// and equally unforgeable by the client.
func defaultPeerIdentity(conn net.Conn) (string, error) {
	handle, err := pipeHandle(conn)
	if err != nil {
		return "", err
	}
	sid, err := pipeClientSID(handle)
	if err != nil {
		return "", fmt.Errorf("service/http: peer credential: %w", err)
	}
	return formatSID(sid), nil
}

// formatSID renders a SID as the identity string the stop gate compares and
// reports.
func formatSID(sid string) string { return "sid " + sid }

// pipeHandle extracts the server-side pipe handle from an accepted
// connection. Every winio pipe connection exposes it through Fd(); anything
// else did not come from this listener and cannot be authorized.
func pipeHandle(conn net.Conn) (windows.Handle, error) {
	pipe, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return 0, fmt.Errorf("service/http: peer credential requires a named-pipe connection, got %T", conn)
	}
	return windows.Handle(pipe.Fd()), nil
}

// Seams for the impersonation legs a healthy same-user exchange never takes.
// Windows offers no way to make a live token read fail on demand, so the
// fail-closed branches are driven through these in tests.
var (
	impersonatePipeClient = impersonateNamedPipeClient
	revertImpersonation   = windows.RevertToSelf
	impersonatedSID       = currentThreadUserSID
)

// pipeClientSID returns the user SID of the client connected to the server
// pipe handle h.
//
// Impersonation is a property of the OS thread, so the goroutine pins itself
// for the whole read. If the revert fails the thread still carries the
// client's token: it is then deliberately left locked, so the Go runtime
// destroys it together with this goroutine instead of handing a contaminated
// thread back to the scheduler.
func pipeClientSID(h windows.Handle) (string, error) {
	runtime.LockOSThread()
	if err := impersonatePipeClient(h); err != nil {
		runtime.UnlockOSThread()
		return "", fmt.Errorf("impersonate the pipe client: %w", err)
	}
	sid, sidErr := impersonatedSID()
	if err := revertImpersonation(); err != nil {
		return "", fmt.Errorf("revert pipe-client impersonation: %w", err)
	}
	runtime.UnlockOSThread()
	return sid, sidErr
}

// currentThreadUserSID reads the user SID of the token currently on this
// thread — under impersonation, the pipe client's.
func currentThreadUserSID() (string, error) {
	var token windows.Token
	if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &token); err != nil {
		return "", fmt.Errorf("open the impersonation token: %w", err)
	}
	defer token.Close()
	return tokenUserSID(token)
}

// procImpersonateNamedPipeClient is the Win32 entry point that makes the
// calling thread run as the pipe's client. golang.org/x/sys/windows does not
// wrap it, so it is resolved here; advapi32 is always present.
var procImpersonateNamedPipeClient = windows.NewLazySystemDLL("advapi32.dll").
	NewProc("ImpersonateNamedPipeClient")

// impersonateNamedPipeClient wraps that entry point. It is called only after
// the request has been read off the pipe, which is what the API requires to
// see the client's data — and therefore its identity.
func impersonateNamedPipeClient(h windows.Handle) error {
	ok, _, err := procImpersonateNamedPipeClient.Call(uintptr(h))
	if ok == 0 {
		return err
	}
	return nil
}

// dialControl connects to the project's control pipe. The client opens it at
// SECURITY_IDENTIFICATION: enough for the server to read who is calling,
// never enough for it to act as the caller. The dial is bounded by the same
// budget as the exchange, so a pipe whose instances are all busy cannot
// wedge a CLI invocation.
func dialControl(ctx context.Context, path string) (net.Conn, error) {
	dialCtx, cancel := context.WithDeadline(ctx, exchangeDeadline(ctx))
	defer cancel()
	return winio.DialPipeAccessImpLevel(dialCtx, ControlEndpoint(path),
		uint32(windows.GENERIC_READ|windows.GENERIC_WRITE), winio.PipeImpLevelIdentification)
}
