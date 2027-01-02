// Package service implements the `da service` command tree: the operator
// surface over the background worker runtime that lives in
// internal/service (scheduler + event bus + iter-log ingester + rescorer +
// the two transport listeners).
//
// The split between this package and internal/service is deliberate:
// internal/service owns composition and lifecycle and never calls os.Exit,
// while this package owns flag parsing, path resolution, process shape
// (foreground vs detached + pidfile) and rendering. `status` and `stop` never
// speak HTTP — they ride the Unix-domain-socket / named-pipe control plane
// (spec §2A "local control plane" row), so stop is authorized by the
// endpoint's owner-only access rule plus a peer-identity check rather than a
// network ACL.
package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	svc "github.com/AGOrcha/dot-agents/internal/service"
	servicehttp "github.com/AGOrcha/dot-agents/internal/service/http"
	"github.com/AGOrcha/dot-agents/internal/service/scheduler"
	"github.com/spf13/cobra"
)

// activeDirParts is the repo-relative live-state directory that holds the
// control socket, the pidfile and the iteration log. Kept as path parts so
// the join is correct on every platform.
var activeDirParts = []string{".agents", "active"}

// iterLogDirName is the iteration-log directory name under the active dir —
// the same location `da score` defaults to, so the service watches the log
// the rest of the CLI writes. It always follows --repo-dir: scoring one
// project's iterations against another's git history is never meaningful.
const iterLogDirName = "iteration-log"

// pidFileName is the default pidfile name, placed beside the control socket
// so one directory holds every live-service artifact.
const pidFileName = "service.pid"

// logFileName is the default name of the detached child's output file,
// written beside the pidfile. A detached service has nowhere else to report
// a startup failure, so its stdout and stderr land here.
const logFileName = "service.log"

// controlClient is the control-plane half the CLI talks to. Depending on the
// interface rather than *servicehttp.ControlClient lets the command tests
// drive the status/stop rendering and the not-running error legs without a
// live service, while the socket round-trip keeps its own integration test.
type controlClient interface {
	Status(ctx context.Context) ([]scheduler.TaskState, error)
	Stop(ctx context.Context) error
}

// Deps carries the global output flags and UX helpers from package commands,
// plus the runtime seams the same-package tests replace. Every seam has a
// production default applied by withDefaults, so the zero Deps is usable.
type Deps struct {
	// JSON reports the global --json flag.
	JSON func() bool
	// ErrorWithHints builds the shared CLI error shape (message + recovery
	// hints) documented in docs/ERROR_MESSAGE_CONTRACT.md.
	ErrorWithHints func(message string, hints ...string) error
	// ExampleBlock joins example lines into a cobra Example block.
	ExampleBlock func(lines ...string) string

	getwd         func() (string, error)
	runService    func(context.Context, svc.Config) error
	newClient     func(socketPath string) controlClient
	signalContext func(context.Context) (context.Context, context.CancelFunc)
	spawn         func(args []string, logPath string) (*detachedChild, error)
	pid           func() int
	// readyTimeout bounds how long `run` waits for the runtime to answer its
	// control socket before reporting a failed startup.
	readyTimeout time.Duration
}

func (d Deps) withDefaults() Deps {
	if d.ErrorWithHints == nil {
		d.ErrorWithHints = defaultErrorWithHints
	}
	if d.ExampleBlock == nil {
		d.ExampleBlock = defaultExampleBlock
	}
	if d.getwd == nil {
		d.getwd = os.Getwd
	}
	if d.runService == nil {
		d.runService = svc.Run
	}
	if d.newClient == nil {
		d.newClient = func(socketPath string) controlClient {
			return servicehttp.NewControlClient(socketPath)
		}
	}
	if d.signalContext == nil {
		d.signalContext = notifyShutdownContext
	}
	if d.spawn == nil {
		d.spawn = spawnDetachedProcess
	}
	if d.pid == nil {
		d.pid = os.Getpid
	}
	if d.readyTimeout <= 0 {
		d.readyTimeout = defaultReadyTimeout
	}
	return d
}

// jsonOutput reports whether the global --json flag selected machine output.
func (d Deps) jsonOutput() bool { return d.JSON != nil && d.JSON() }

// defaultErrorWithHints is the fallback error builder used when the root
// command did not inject its own: it keeps the primary message first and the
// recovery steps on their own lines, matching the rendered shape.
func defaultErrorWithHints(message string, hints ...string) error {
	if len(hints) == 0 {
		return fmt.Errorf("%s", message)
	}
	return fmt.Errorf("%s\n  %s", message, strings.Join(hints, "\n  "))
}

// defaultExampleBlock is the fallback Example joiner used when the root
// command did not inject its own.
func defaultExampleBlock(lines ...string) string { return strings.Join(lines, "\n") }

// NewCmd builds the `da service` command group.
func NewCmd(deps Deps) *cobra.Command {
	deps = deps.withDefaults()
	cmd := &cobra.Command{
		Use:   "service",
		Short: "Run and control the background worker service",
		Long: "Runs the background worker service: the iteration-log ingester and the\n" +
			"rubric-bump rescorer, plus a loopback HTTP edge serving /healthz and\n" +
			"/api/tasks.\n\n" +
			"run starts the service in the foreground and exits cleanly on an\n" +
			"interrupt; run -d backgrounds it and writes a pidfile instead. status and\n" +
			"stop talk to a running instance over its local control endpoint — a\n" +
			"Unix-domain socket, or a per-project named pipe on Windows — so both need\n" +
			"the same --control-socket (or the same --repo-dir) the service was\n" +
			"started with. stop is authorized by the endpoint's owner-only access rule\n" +
			"plus a peer-identity check, so only the user that started the service can\n" +
			"stop it.",
		Example: deps.ExampleBlock(
			"  # foreground, default loopback edge and per-repo control socket",
			"  da service run",
			"  # background it, then inspect and stop it",
			"  da service run -d && da service status --json && da service stop",
		),
	}
	cmd.AddCommand(newRunCmd(deps), newStatusCmd(deps), newStopCmd(deps))
	return cmd
}

// commonFlags are the endpoint flags every subcommand needs to find the same
// service instance.
type commonFlags struct {
	controlSocket string
	repoDir       string
	pidFile       string
}

const (
	controlSocketFlag = "control-socket"
	repoDirFlag       = "repo-dir"
	pidFileFlag       = "pidfile"
)

// bindCommonFlags registers the endpoint flags on cmd. The wording is shared
// so `run`, `status` and `stop` describe the same path resolution identically.
func bindCommonFlags(cmd *cobra.Command, f *commonFlags) {
	cmd.Flags().StringVar(&f.controlSocket, controlSocketFlag, "",
		"Control endpoint; a path on POSIX, the key the per-project pipe name is derived from on Windows"+
			" (default: <repo-dir>/.agents/active/"+svc.ControlSocketName+")")
	cmd.Flags().StringVar(&f.repoDir, repoDirFlag, "",
		"Repository root the service reads state from (default: current directory)")
	cmd.Flags().StringVar(&f.pidFile, pidFileFlag, "",
		"Pidfile path (default: <repo-dir>/.agents/active/"+pidFileName+")")
}

// paths are the resolved endpoint locations: every subcommand resolves them
// the same way so `status` and `stop` reach the instance `run` started.
type paths struct {
	repoDir       string
	controlSocket string
	pidFile       string
	iterLogDir    string
	// logFile is where a detached child's output goes. It is empty for the
	// foreground and control subcommands, which write to the caller's
	// terminal and never redirect anything.
	logFile string
}

// resolvePaths turns the endpoint flags into absolute locations, defaulting
// the repo root to the working directory and the socket/pidfile to the
// per-repo active directory.
func (d Deps) resolvePaths(f commonFlags) (paths, error) {
	repoDir := f.repoDir
	if repoDir == "" {
		wd, err := d.getwd()
		if err != nil {
			return paths{}, fmt.Errorf("resolve repo dir: %w", err)
		}
		repoDir = wd
	}
	activeDir := filepath.Join(append([]string{repoDir}, activeDirParts...)...)
	return paths{
		repoDir:       repoDir,
		controlSocket: orDefault(f.controlSocket, filepath.Join(activeDir, svc.ControlSocketName)),
		pidFile:       orDefault(f.pidFile, filepath.Join(activeDir, pidFileName)),
		iterLogDir:    filepath.Join(activeDir, iterLogDirName),
	}, nil
}

// orDefault returns explicit when set, otherwise fallback.
func orDefault(explicit, fallback string) string {
	if explicit != "" {
		return explicit
	}
	return fallback
}
