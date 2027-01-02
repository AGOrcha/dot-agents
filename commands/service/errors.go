package service

import (
	"errors"
	"fmt"

	servicehttp "github.com/AGOrcha/dot-agents/internal/service/http"
)

// Recovery hints shared by the status and stop failure paths, so both point
// at the same next steps.
const (
	startHint  = "Start one with `da service run`, or `da service run -d` to run it in the background."
	socketHint = "Pass the --control-socket (or --repo-dir) the service was started with if it is not the default."
)

// controlEndpoint is what the user-facing text names: the control socket
// path on POSIX, the derived pipe name on Windows. Both round-trip through
// --control-socket, so an operator can copy what they are shown.
func controlEndpoint(p paths) string { return servicehttp.ControlEndpoint(p.controlSocket) }

// notAnsweringError turns a control-plane failure into the CLI error shape:
// an actionable primary message, with recovery steps and the underlying
// cause as hints (docs/ERROR_MESSAGE_CONTRACT.md). verb names the subcommand
// that failed so the hints can repeat the exact invocation.
func (d Deps) notAnsweringError(verb string, p paths, cause error) error {
	switch {
	case errors.Is(cause, servicehttp.ErrStopNotAuthorized):
		return d.ErrorWithHints(
			"the running da service refused the stop request",
			"Only the user account that started the service may stop it; run `da service "+verb+"` as that user.",
			detailHint(cause))
	case errors.Is(cause, servicehttp.ErrControlUnavailable):
		return d.ErrorWithHints(
			fmt.Sprintf("no da service is answering on %s", controlEndpoint(p)),
			d.unavailableHints(p, cause)...)
	default:
		return fmt.Errorf("da service %s: %w", verb, cause)
	}
}

// unavailableHints are the recovery steps for "nothing is listening": how to
// start a service, how to point at a non-default socket, whether a pidfile
// suggests a crashed instance, and the dial error itself.
func (d Deps) unavailableHints(p paths, cause error) []string {
	hints := []string{startHint, socketHint}
	if pid, ok := readPIDFile(p.pidFile); ok {
		hints = append(hints, fmt.Sprintf(
			"A pidfile at %s still records pid %d: that instance is gone. `da service stop` clears it.",
			p.pidFile, pid))
	}
	return append(hints, detailHint(cause))
}

// detailHint carries the underlying transport error so a platform-specific
// cause (an unimplemented transport, a permission denial) is visible rather
// than flattened into "not running".
func detailHint(cause error) string {
	return "Detail: " + cause.Error()
}
