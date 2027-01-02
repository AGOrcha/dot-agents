package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/AGOrcha/dot-agents/commands/internal/cmdutil"
	svc "github.com/AGOrcha/dot-agents/internal/service"
	servicehttp "github.com/AGOrcha/dot-agents/internal/service/http"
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
	logFile         string
}

func newRunCmd(deps Deps) *cobra.Command {
	var f runFlags
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Start the background worker service",
		Long: "Starts the scheduler, the background tasks and both listeners: the local\n" +
			"control endpoint that status and stop use, and the HTTP edge serving\n" +
			"/healthz and /api/tasks.\n\n" +
			"Without -d the service runs in the foreground and exits cleanly on SIGINT\n" +
			"or SIGTERM — that is the mode systemd or launchd should supervise. With -d\n" +
			"the command starts a detached child, waits the moment or two it takes that\n" +
			"child to answer its control endpoint, and only then writes the pidfile and\n" +
			"returns; if the child fails to come up the command fails and quotes what\n" +
			"the child reported. Its full output is kept in the log file. Stop a\n" +
			"detached instance with da service stop.\n\n" +
			"Either mode refuses to start when a service already answers the control\n" +
			"endpoint: a second instance on the same endpoint or --addr cannot serve,\n" +
			"and the running one keeps its pidfile. Run a second instance by giving it\n" +
			"its own --control-socket and --addr.\n\n" +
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
		"Start a detached background instance and return once it answers its control socket")
	cmd.Flags().StringVar(&f.logFile, "log-file", "",
		"Where a detached instance writes its output (default: "+logFileName+" beside the pidfile)")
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
		p.logFile = orDefault(f.logFile, filepath.Join(filepath.Dir(p.pidFile), logFileName))
		return d.runDetached(cmd, cfg, p)
	}
	return d.runForeground(cmd, cfg, p)
}

// runForeground runs the service in this process until SIGINT/SIGTERM or an
// authorized control-plane stop brings it down.
//
// The order matters: nothing on disk is touched until THIS runtime reports
// both its listeners bound. A start that loses the race for the control
// socket, cannot bind the HTTP edge, or dies on a too-long socket path
// therefore leaves a running instance's pidfile exactly as it found it, and
// reports why it failed instead of pretending to have started.
func (d Deps) runForeground(cmd *cobra.Command, cfg svc.Config, p paths) error {
	ctx, stop := d.signalContext(commandContext(cmd))
	defer stop()
	if err := d.refuseWhenRunning(ctx, p); err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	ready := make(chan struct{})
	cfg.OnReady = sync.OnceFunc(func() { close(ready) })
	h := d.startRuntime(runCtx, cfg)
	if err := d.awaitReady(runCtx, ready, h); err != nil {
		cancel()
		h.wait()
		return d.startupError(commandContext(cmd), err, cfg, p)
	}
	pid := d.pid()
	if err := d.claimAndAnnounce(cmd, cfg, p, pid); err != nil {
		cancel()
		h.wait()
		return err
	}
	defer removePIDFileFor(p.pidFile, pid)
	return h.wait()
}

// claimAndAnnounce records the serving runtime's pid and prints the banner.
// It runs only after the runtime answers, so the pidfile always describes a
// service that is actually up.
func (d Deps) claimAndAnnounce(cmd *cobra.Command, cfg svc.Config, p paths, pid int) error {
	if err := writePIDFile(p.pidFile, pid); err != nil {
		return err
	}
	return d.emitBanner(cmd.OutOrStdout(), bannerRunning, pid, cfg, p)
}

// runDetached starts a background instance of this binary and returns once
// that child answers its control endpoint (spec D1's "returns immediately",
// bounded by a readiness wait: a detached start that silently died is worse
// than a start that takes a moment longer to confirm). The child writes its
// own pidfile after it is serving, so a failed start never disturbs the
// pidfile of an instance that is already running.
func (d Deps) runDetached(cmd *cobra.Command, cfg svc.Config, p paths) error {
	ctx := commandContext(cmd)
	if err := d.refuseWhenRunning(ctx, p); err != nil {
		return err
	}
	if err := ensureParentDir(p.logFile); err != nil {
		return err
	}
	child, err := d.spawn(childArgs(cfg, p), p.logFile)
	if err != nil {
		return d.ErrorWithHints(
			fmt.Sprintf("could not start a detached da service: %v", err),
			"Run `da service run` without -d to start it in the foreground and see why.")
	}
	if err := d.awaitChild(ctx, cfg, p, child); err != nil {
		return err
	}
	return d.emitBanner(cmd.OutOrStdout(), bannerDetached, child.pid, cfg, p)
}

// awaitChild waits for the detached child to claim the pidfile, which the
// child writes only once its OWN runtime reported both listeners bound. That
// is stricter than waiting for the socket to answer (during a concurrent
// start the answer comes from the other instance) and it is what makes the
// pidfile readable the moment this command returns. A child that exits
// first, or never claims the file, is a failed start.
func (d Deps) awaitChild(ctx context.Context, cfg svc.Config, p paths, child *detachedChild) error {
	deadline := time.Now().Add(d.readyTimeout)
	for {
		if pid, ok := readPIDFile(p.pidFile); ok && pid == child.pid {
			return nil
		}
		if err, exited := child.exitedNow(); exited {
			return d.childExitError(ctx, cfg, p, child.pid, err)
		}
		if err := sleepUntilNextProbe(ctx); err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return d.childTimeoutError(cfg, p, child.pid)
		}
	}
}

// childExitError reports a detached child that died during startup. A child
// that lost the race for the control socket gets the same "already running"
// refusal a foreground loser does.
func (d Deps) childExitError(ctx context.Context, cfg svc.Config, p paths, pid int, waitErr error) error {
	if d.controlAnswers(ctx, d.newClient(cfg.ControlSocket)) {
		return d.alreadyRunningError(p)
	}
	return d.childStartupError(p, pid, waitErr)
}

// childStartupError reports a detached child that died during startup.
func (d Deps) childStartupError(p paths, pid int, waitErr error) error {
	hints := []string{}
	if tail := readLogTail(p.logFile); tail != "" {
		hints = append(hints, "It reported: "+tail)
	}
	if waitErr != nil {
		hints = append(hints, "It exited with: "+waitErr.Error())
	}
	hints = append(hints, "Full output: "+p.logFile)
	return d.ErrorWithHints(
		fmt.Sprintf("the detached da service (pid %d) stopped before it began serving", pid), hints...)
}

// childTimeoutError reports a detached child that is still alive but has not
// finished starting in time.
func (d Deps) childTimeoutError(_ svc.Config, p paths, pid int) error {
	return d.ErrorWithHints(
		fmt.Sprintf("the detached da service (pid %d) did not finish starting within %s",
			pid, d.readyTimeout),
		"Its output so far is in "+p.logFile+".",
		fmt.Sprintf("It is still running: stop it with `kill %d` once you know why it is slow to start.", pid))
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
	LogFile       string   `json:"log_file,omitempty"`
	Tasks         []string `json:"tasks"`
}

// emitBanner renders the startup record for the given state.
func (d Deps) emitBanner(out io.Writer, status string, pid int, cfg svc.Config, p paths) error {
	b := banner{
		Status:        status,
		PID:           pid,
		ControlSocket: servicehttp.ControlEndpoint(cfg.ControlSocket),
		HTTPAddr:      cfg.HTTPAddr,
		IterLogDir:    cfg.IterLogDir,
		RepoDir:       cfg.RepoDir,
		PIDFile:       p.pidFile,
		LogFile:       p.logFile,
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
	field := func(label, value string) { fmt.Fprintf(out, "  %-14s  %s\n", label, value) }
	field(servicehttp.ControlEndpointNoun, b.ControlSocket)
	field("http edge", b.HTTPAddr)
	field("iteration log", b.IterLogDir)
	field("repo", b.RepoDir)
	field("pidfile", b.PIDFile)
	if b.LogFile != "" {
		field("log", b.LogFile)
	}
	field("tasks", strings.Join(b.Tasks, ", "))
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
