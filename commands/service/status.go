package service

import (
	"context"
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	servicehttp "github.com/AGOrcha/dot-agents/internal/service/http"
	"github.com/AGOrcha/dot-agents/internal/service/scheduler"
	"github.com/spf13/cobra"
)

// controlTimeout bounds a status/stop exchange so a wedged service cannot
// hang the CLI invocation.
const controlTimeout = 5 * time.Second

// emptyCell is what the table prints for a timestamp or error that has no
// value yet — a blank column would read as a rendering bug.
const emptyCell = "-"

func newStatusCmd(deps Deps) *cobra.Command {
	var f commonFlags
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show the running service's task health",
		Long: "Queries the running service over its local control endpoint and renders\n" +
			"one row per background task: run count, dropped triggers, consecutive\n" +
			"failures, last and next run, and the last error.\n\n" +
			"It reaches the same endpoint da service run created, so pass the\n" +
			"--control-socket (or --repo-dir) the service was started with. When no\n" +
			"service answers, the command fails rather than reporting an empty table.",
		Args: cobra.NoArgs,
		Example: deps.ExampleBlock(
			"  da service status",
			"  da --json service status --control-socket /tmp/da/service.sock",
		),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return deps.runStatus(cmd, f)
		},
	}
	bindCommonFlags(cmd, &f)
	return cmd
}

// runStatus fetches the task snapshot from the running service and renders
// it as a table, or as JSON under the global --json.
func (d Deps) runStatus(cmd *cobra.Command, f commonFlags) error {
	p, err := d.resolvePaths(f)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(commandContext(cmd), controlTimeout)
	defer cancel()

	states, err := d.newClient(p.controlSocket).Status(ctx)
	if err != nil {
		return d.notAnsweringError("status", p, err)
	}
	out := cmd.OutOrStdout()
	if d.jsonOutput() {
		return writeJSON(out, statusReport{ControlSocket: controlEndpoint(p), Tasks: states})
	}
	renderStatus(out, controlEndpoint(p), states)
	return nil
}

// statusReport is the `da service status --json` envelope: the task states
// plus the control endpoint they were read from, so a machine consumer can
// tell two instances apart.
type statusReport struct {
	ControlSocket string                `json:"control_socket"`
	Tasks         []scheduler.TaskState `json:"tasks"`
}

// renderStatus prints the task-health table. The column set mirrors
// scheduler.TaskState so an operator reading the table and a consumer reading
// /api/tasks see the same facts.
func renderStatus(out io.Writer, endpoint string, states []scheduler.TaskState) {
	fmt.Fprintf(out, "da service running (%s %s)\n\n", servicehttp.ControlEndpointNoun, endpoint)
	if len(states) == 0 {
		fmt.Fprintln(out, "No tasks are registered.")
		return
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TASK\tSTATE\tRUNS\tDROPPED\tFAILURES\tLAST RUN\tNEXT RUN\tLAST ERROR")
	for _, s := range states {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%s\t%s\t%s\n",
			s.Name, taskState(s), s.Runs, s.Dropped, s.ConsecutiveFailures,
			formatTime(s.LastRunAt), formatTime(s.NextRunAt), orDefault(s.LastError, emptyCell))
	}
	_ = tw.Flush()
}

// taskState collapses the per-task booleans into one word: what the task is
// doing right now, and whether its last attempt failed.
func taskState(s scheduler.TaskState) string {
	switch {
	case s.Running:
		return "running"
	case s.LastError != "":
		return "failing"
	default:
		return "idle"
	}
}

// formatTime renders a scheduler timestamp in UTC RFC3339, or the empty cell
// when the task has not reached that point yet.
func formatTime(t *time.Time) string {
	if t == nil {
		return emptyCell
	}
	return t.UTC().Format(time.RFC3339)
}
