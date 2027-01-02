package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/AGOrcha/dot-agents/commands/internal/cmdutil"
	svc "github.com/AGOrcha/dot-agents/internal/service"
	"github.com/AGOrcha/dot-agents/internal/service/tasks"
	"github.com/spf13/cobra"
)

// taskEnum is the single declaration of the --task vocabulary: it drives the
// help text, the shell completion candidates and the rejection message, so
// none of the three can advertise a task the others do not know
// (docs/CLI_HELP_CONVENTIONS.md rule 1).
var taskEnum = cmdutil.EnumSpec{
	Name:   "task",
	Usage:  "Background task to enable; repeat to enable several (default: all)",
	Values: []string{tasks.IterLogIngesterName, tasks.RescoreName},
}

// runFlags is the parsed `da service run` flag set.
type runFlags struct {
	common          commonFlags
	addr            string
	iterLogDir      string
	rescoreInterval time.Duration
	enabledTasks    []string
	detach          bool
}

func newRunCmd(deps Deps) *cobra.Command {
	var f runFlags
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Start the background worker service",
		Long: "Starts the scheduler, the background tasks and both listeners: the local\n" +
			"control socket that status and stop use, and the HTTP edge serving\n" +
			"/healthz and /api/tasks.\n\n" +
			"Without -d the service runs in the foreground and exits cleanly on SIGINT\n" +
			"or SIGTERM — that is the mode systemd or launchd should supervise. With -d\n" +
			"the command starts a detached child, writes its pid to the pidfile and\n" +
			"returns immediately; stop that instance with da service stop.\n\n" +
			"--addr binds loopback only by default; passing a non-loopback address is a\n" +
			"deliberate decision to expose the edge beyond this machine.",
		Args: cobra.NoArgs,
		Example: deps.ExampleBlock(
			"  da service run --addr 127.0.0.1:7878",
			"  da service run -d --control-socket /tmp/da/service.sock",
			"  da service run --task "+tasks.IterLogIngesterName+" --rescore-interval 5m",
		),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return deps.runRun(cmd, f)
		},
	}
	bindCommonFlags(cmd, &f.common)
	cmd.Flags().StringVar(&f.addr, "addr", svc.DefaultHTTPAddr,
		"Bind address of the HTTP edge; non-loopback exposes it beyond this machine")
	cmd.Flags().StringVar(&f.iterLogDir, "iter-log-dir", "",
		"Iteration-log directory the ingester watches (default: <repo-dir>/.agents/active/"+iterLogDirName+")")
	cmd.Flags().DurationVar(&f.rescoreInterval, "rescore-interval", 0,
		"How often the rescorer checks for a rubric-version bump (default: the task's own interval)")
	cmd.Flags().StringArrayVar(&f.enabledTasks, taskEnum.Name, nil, taskEnum.UsageString())
	cmd.Flags().BoolVarP(&f.detach, "detach", "d", false,
		"Start a detached background instance, write the pidfile and return immediately")
	registerTaskCompletion(cmd)
	return cmd
}

// registerTaskCompletion offers the --task vocabulary as completion
// candidates from the same EnumSpec that writes the usage string.
func registerTaskCompletion(cmd *cobra.Command) {
	values := append([]string(nil), taskEnum.Values...)
	_ = cmd.RegisterFlagCompletionFunc(taskEnum.Name, func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		return values, cobra.ShellCompDirectiveNoFileComp
	})
}

// runRun validates the flags, resolves the endpoint paths and dispatches to
// the foreground or the detached path.
func (d Deps) runRun(cmd *cobra.Command, f runFlags) error {
	for _, name := range f.enabledTasks {
		if err := taskEnum.Validate(name); err != nil {
			return err
		}
	}
	p, err := d.resolvePaths(f.common)
	if err != nil {
		return err
	}
	cfg := svc.Config{
		ControlSocket:   p.controlSocket,
		HTTPAddr:        f.addr,
		IterLogDir:      orDefault(f.iterLogDir, p.iterLogDir),
		RepoDir:         p.repoDir,
		RescoreInterval: f.rescoreInterval,
		EnabledTasks:    f.enabledTasks,
	}
	if f.detach {
		return d.runDetached(cmd.OutOrStdout(), cfg, p)
	}
	return d.runForeground(cmd, cfg, p)
}

// runForeground claims the pidfile, prints the startup banner and blocks in
// the runtime until SIGINT/SIGTERM or an authorized control-plane stop brings
// it down. The pidfile is released on the way out, but only while it still
// holds this process's pid, so a restart that already claimed it is not
// clobbered by a slow predecessor.
func (d Deps) runForeground(cmd *cobra.Command, cfg svc.Config, p paths) error {
	pid := d.pid()
	if err := writePIDFile(p.pidFile, pid); err != nil {
		return err
	}
	defer removePIDFileFor(p.pidFile, pid)

	if err := d.emitBanner(cmd.OutOrStdout(), bannerRunning, pid, cfg, p); err != nil {
		return err
	}
	ctx, stop := d.signalContext(commandContext(cmd))
	defer stop()
	return d.runService(ctx, cfg)
}

// runDetached starts a background instance of this binary, records its pid
// and returns immediately (spec D1). The pidfile is written here rather than
// left to the child so the file is guaranteed present the moment the command
// returns — the child rewrites the same pid and owns removing it at exit.
func (d Deps) runDetached(out io.Writer, cfg svc.Config, p paths) error {
	if err := ensurePIDFileDir(p.pidFile); err != nil {
		return err
	}
	pid, err := d.spawn(childArgs(cfg, p))
	if err != nil {
		return d.ErrorWithHints(
			fmt.Sprintf("could not start a detached da service: %v", err),
			"Run `da service run` without -d to start it in the foreground and see why.")
	}
	if err := writePIDFile(p.pidFile, pid); err != nil {
		return err
	}
	return d.emitBanner(out, bannerDetached, pid, cfg, p)
}

// childArgs is the argv of the detached child: every resolved value is passed
// explicitly so the child cannot re-resolve a default differently (a
// different working directory would otherwise move its socket and pidfile).
func childArgs(cfg svc.Config, p paths) []string {
	args := []string{
		"service", "run",
		"--" + controlSocketFlag, cfg.ControlSocket,
		"--addr", cfg.HTTPAddr,
		"--iter-log-dir", cfg.IterLogDir,
		"--" + repoDirFlag, cfg.RepoDir,
		"--" + pidFileFlag, p.pidFile,
	}
	if cfg.RescoreInterval > 0 {
		args = append(args, "--rescore-interval", cfg.RescoreInterval.String())
	}
	for _, name := range cfg.EnabledTasks {
		args = append(args, "--"+taskEnum.Name, name)
	}
	return args
}

// banner states.
const (
	bannerRunning  = "running"
	bannerDetached = "detached"
)

// banner is the `da service run` startup record, rendered as text or, under
// --json, as the machine-readable envelope.
type banner struct {
	Status        string   `json:"status"`
	PID           int      `json:"pid"`
	ControlSocket string   `json:"control_socket"`
	HTTPAddr      string   `json:"http_addr"`
	IterLogDir    string   `json:"iter_log_dir"`
	RepoDir       string   `json:"repo_dir"`
	PIDFile       string   `json:"pidfile"`
	Tasks         []string `json:"tasks"`
}

// emitBanner renders the startup record for the given state.
func (d Deps) emitBanner(out io.Writer, status string, pid int, cfg svc.Config, p paths) error {
	b := banner{
		Status:        status,
		PID:           pid,
		ControlSocket: cfg.ControlSocket,
		HTTPAddr:      cfg.HTTPAddr,
		IterLogDir:    cfg.IterLogDir,
		RepoDir:       cfg.RepoDir,
		PIDFile:       p.pidFile,
		Tasks:         enabledTaskNames(cfg.EnabledTasks),
	}
	if d.jsonOutput() {
		return writeJSON(out, b)
	}
	renderBanner(out, b)
	return nil
}

// enabledTaskNames resolves an empty allow-list to the builtin task set so
// the banner always names what will actually run.
func enabledTaskNames(enabled []string) []string {
	if len(enabled) == 0 {
		return append([]string(nil), taskEnum.Values...)
	}
	return enabled
}

func renderBanner(out io.Writer, b banner) {
	fmt.Fprintf(out, "da service %s (pid %d)\n", b.Status, b.PID)
	fmt.Fprintf(out, "  control socket  %s\n", b.ControlSocket)
	fmt.Fprintf(out, "  http edge       %s\n", b.HTTPAddr)
	fmt.Fprintf(out, "  iteration log   %s\n", b.IterLogDir)
	fmt.Fprintf(out, "  repo            %s\n", b.RepoDir)
	fmt.Fprintf(out, "  pidfile         %s\n", b.PIDFile)
	fmt.Fprintf(out, "  tasks           %s\n", strings.Join(b.Tasks, ", "))
}

// writeJSON emits v as indented JSON with a trailing newline.
func writeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// commandContext returns the command's context, falling back to
// context.Background when the command was invoked without one (cobra only
// attaches a context in Execute).
func commandContext(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

// notifyShutdownContext is the production signal seam: SIGINT or SIGTERM
// cancels the returned context, which the runtime turns into a graceful
// shutdown bounded by its own exit budget.
func notifyShutdownContext(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
}
