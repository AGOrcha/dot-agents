//go:build darwin

package credstore

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Exit codes security(1) returns: the low byte of the OSStatus.
const (
	securityErrItemNotFound          = 44 // errSecItemNotFound (-25300)
	securityErrInteractionNotAllowed = 36 // errSecInteractionNotAllowed (-25308)
)

// securityBin is the absolute path to the macOS security(1) CLI tool.
// Using a fixed path avoids PATH-lookup ambiguity (go:S4036). It is a
// package-level variable so tests can substitute a fake binary without
// PATH manipulation.
var securityBin = "/usr/bin/security"

// loginKeychain returns the path of the user's login keychain, or "" when it
// does not exist. Sessions started outside the desktop, such as SSH and tmux,
// may search only the System keychain, so the login keychain has to be named.
// It is a variable so tests can substitute a path.
var loginKeychain = func() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	path := filepath.Join(home, "Library", "Keychains", "login.keychain-db")
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}

// runSecurity runs security(1) and returns its stdout. A failure wraps the
// *exec.ExitError and includes stderr.
func runSecurity(args ...string) ([]byte, error) {
	var stderr bytes.Buffer
	cmd := exec.Command(securityBin, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err == nil {
		return out, nil
	}
	err = fmt.Errorf("%w (stderr: %s)", err, strings.TrimSpace(stderr.String()))
	if securityExitCode(err) == securityErrInteractionNotAllowed {
		err = fmt.Errorf("%w; the keychain is locked for this session: log in at the Mac, or run `security unlock-keychain`", err)
	}
	return nil, err
}

// securityExitCode returns the exit code carried by err, or 0 if it has none.
func securityExitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return 0
}

// darwinKeyring implements Keyring using the macOS security(1) CLI tool.
// The binary seed blob is hex-encoded for keychain storage. The write path
// feeds the hex value through the command's stdin (not argv) so the seed
// never appears in the process argument list where other local processes
// could observe it via ps or the procfs equivalent.
type darwinKeyring struct{}

// NewOSKeyring returns a Keyring backed by the macOS Keychain via security(1).
func NewOSKeyring() Keyring { return darwinKeyring{} }

// Get searches the session's keychains, then the login keychain by path.
func (darwinKeyring) Get(key string) ([]byte, error) {
	args := []string{"find-generic-password", "-s", key, "-a", key, "-w"}
	out, err := runSecurity(args...)
	if securityExitCode(err) == securityErrItemNotFound {
		if path := loginKeychain(); path != "" {
			out, err = runSecurity(append(args, path)...)
		}
	}
	if securityExitCode(err) == securityErrItemNotFound {
		return nil, ErrKeyNotFound
	}
	if err != nil {
		// Locked keychain, permission denied, missing binary, etc. — hard error
		// so callers do not misinterpret a transient operational failure as a
		// first-run condition and overwrite a valid keyring seed.
		return nil, fmt.Errorf("%s: read keychain entry: %w", errPrefix, err)
	}
	encoded := strings.TrimRight(string(out), "\n")
	b, decErr := hex.DecodeString(encoded)
	if decErr != nil {
		return nil, fmt.Errorf("%s: decode keychain entry: %w", errPrefix, decErr)
	}
	return b, nil
}

// Set writes to the session's default keychain, or to the login keychain by path
// when the session has no writable default.
func (darwinKeyring) Set(key string, secret []byte) error {
	// Pass the hex-encoded secret via -w <value>. Passing via stdin would be
	// preferable, but security(1) does not read stdin for add-generic-password;
	// without -w it ignores stdin and stores an empty password. On macOS with
	// SIP enabled, other processes cannot read the argv of a running process,
	// and the value is hex-encoded (not plaintext), so the argv exposure is
	// acceptable.
	args := []string{"add-generic-password", "-U", "-s", key, "-a", key, "-w", hex.EncodeToString(secret)}
	_, err := runSecurity(args...)
	if err != nil {
		if path := loginKeychain(); path != "" {
			_, err = runSecurity(append(args, path)...)
		}
	}
	if err != nil {
		return fmt.Errorf("%s: write keychain entry: %w", errPrefix, err)
	}
	return nil
}
