package service

import (
	"context"
	"errors"
	"fmt"

	servicehttp "github.com/AGOrcha/dot-agents/internal/service/http"
	"github.com/spf13/cobra"
)

func newStopCmd(deps Deps) *cobra.Command {
	var f commonFlags
	cmd := &cobra.Command{
		Use:   "stop",
		Short: "Stop the running service",
		Long: "Asks the running service to shut down over its local control endpoint and\n" +
			"returns once the request is acknowledged; the service then drains its\n" +
			"in-flight work and exits.\n\n" +
			"The request is authorized by the endpoint's owner-only access rule plus a\n" +
			"peer-identity check, so it succeeds only for the user that started the\n" +
			"service. When nothing answers but a pidfile is left over, stop clears the\n" +
			"stale pidfile and reports that no service was running.",
		Args: cobra.NoArgs,
		Example: deps.ExampleBlock(
			"  da service stop",
			"  da --json service stop --control-socket /tmp/da/service.sock",
		),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return deps.runStop(cmd, f)
		},
	}
	bindCommonFlags(cmd, &f)
	return cmd
}

// stopReport is the `da service stop --json` envelope.
type stopReport struct {
	Stopped       bool   `json:"stopped"`
	ControlSocket string `json:"control_socket"`
}

// runStop sends the stop request and reports the acknowledgement. The
// service removes its own pidfile as it exits; stop only clears one that is
// provably stale (see stopUnavailable).
func (d Deps) runStop(cmd *cobra.Command, f commonFlags) error {
	p, err := d.resolvePaths(f)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(commandContext(cmd), controlTimeout)
	defer cancel()

	if err := d.newClient(p.controlSocket).Stop(ctx); err != nil {
		if errors.Is(err, servicehttp.ErrControlUnavailable) {
			return d.stopUnavailable(p, err)
		}
		return d.notAnsweringError("stop", p, err)
	}
	out := cmd.OutOrStdout()
	if d.jsonOutput() {
		return writeJSON(out, stopReport{Stopped: true, ControlSocket: controlEndpoint(p)})
	}
	fmt.Fprintf(out, "da service stopping (%s %s)\n", servicehttp.ControlEndpointNoun, controlEndpoint(p))
	return nil
}

// stopUnavailable handles "nothing answered the stop request". A pidfile
// left behind by a crashed instance is provably stale at this point — its
// socket is gone — so stop clears it and says so, which is what keeps a
// later `da service run` from inheriting a misleading pid.
func (d Deps) stopUnavailable(p paths, cause error) error {
	pid, ok := readPIDFile(p.pidFile)
	if !ok {
		return d.notAnsweringError("stop", p, cause)
	}
	if err := removePIDFile(p.pidFile); err != nil {
		return err
	}
	return d.ErrorWithHints(
		fmt.Sprintf("no da service is answering on %s; removed the stale pidfile %s (pid %d)",
			controlEndpoint(p), p.pidFile, pid),
		startHint, socketHint, detailHint(cause))
}
