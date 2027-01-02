package service

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	svc "github.com/AGOrcha/dot-agents/internal/service"
	"github.com/AGOrcha/dot-agents/internal/service/scheduler"
	"github.com/spf13/cobra"
)

// fakeClient stands in for a running service's control plane so the command
// tests can drive every rendering and failure leg without a live socket.
type fakeClient struct {
	states    []scheduler.TaskState
	statusErr error
	stopErr   error
	stopCalls int
}

func (f *fakeClient) Status(context.Context) ([]scheduler.TaskState, error) {
	return f.states, f.statusErr
}

func (f *fakeClient) Stop(context.Context) error {
	f.stopCalls++
	return f.stopErr
}

// withClient returns deps wired to answer every control exchange with client.
func (d Deps) withClient(client controlClient) Deps {
	d.newClient = func(string) controlClient { return client }
	return d
}

// execute builds the `da service` tree from deps and runs args against it,
// returning everything the command printed.
func execute(t *testing.T, deps Deps, args ...string) (string, error) {
	t.Helper()
	cmd := NewCmd(deps)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

// repoDeps points the command tree at dir as the repo root, so the default
// socket and pidfile land inside the test's own temp directory.
func repoDeps(dir string) Deps {
	return Deps{getwd: func() (string, error) { return dir, nil }}
}

func TestNewCmd_Subcommands(t *testing.T) {
	cmd := NewCmd(Deps{})
	for _, name := range []string{"run", "status", "stop"} {
		sub, _, err := cmd.Find([]string{name})
		if err != nil || sub.Name() != name {
			t.Fatalf("Find(%q) = %v, %v", name, sub, err)
		}
		if strings.TrimSpace(sub.Long) == "" || strings.TrimSpace(sub.Example) == "" {
			t.Errorf("%q must document Long and Example", name)
		}
	}
}

func TestNewCmd_RunFlagSurface(t *testing.T) {
	run, _, err := NewCmd(Deps{}).Find([]string{"run"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"addr", controlSocketFlag, "iter-log-dir", repoDirFlag, "rescore-interval", "task", "detach", pidFileFlag} {
		if run.Flags().Lookup(name) == nil {
			t.Errorf("run is missing --%s", name)
		}
	}
	if short := run.Flags().ShorthandLookup("d"); short == nil || short.Name != "detach" {
		t.Errorf("-d must be the detach shorthand, got %v", short)
	}
	if got := run.Flags().Lookup("addr").DefValue; got != svc.DefaultHTTPAddr {
		t.Errorf("--addr default = %q, want the loopback default %q", got, svc.DefaultHTTPAddr)
	}
}

// TestNewCmd_TaskFlagListsItsVocabulary pins the CLI help convention: the
// repeatable --task flag advertises exactly the tasks the runtime can build,
// from the same declaration that validates the value.
func TestNewCmd_TaskFlagListsItsVocabulary(t *testing.T) {
	run, _, err := NewCmd(Deps{}).Find([]string{"run"})
	if err != nil {
		t.Fatal(err)
	}
	usage := run.Flags().Lookup("task").Usage
	if !strings.Contains(usage, "one of:") {
		t.Errorf("--task usage does not render the value listing: %q", usage)
	}
	for _, v := range taskEnum.Values {
		if !strings.Contains(usage, v) {
			t.Errorf("--task usage omits %q: %q", v, usage)
		}
	}
}

// TestNewCmd_TaskFlagCompletesItsVocabulary checks the other consumer of the
// same declaration: shell completion offers exactly the tasks --task accepts.
func TestNewCmd_TaskFlagCompletesItsVocabulary(t *testing.T) {
	out, err := execute(t, Deps{}, cobra.ShellCompRequestCmd, "run", "--task", "")
	if err != nil {
		t.Fatalf("completion request failed: %v\n%s", err, out)
	}
	for _, v := range taskEnum.Values {
		if !strings.Contains(out, v) {
			t.Errorf("completion omits %q:\n%s", v, out)
		}
	}
}

func TestResolvePaths_DefaultsUnderRepoActiveDir(t *testing.T) {
	dir := t.TempDir()
	p, err := repoDeps(dir).withDefaults().resolvePaths(commonFlags{})
	if err != nil {
		t.Fatal(err)
	}
	active := filepath.Join(dir, ".agents", "active")
	want := paths{
		repoDir:       dir,
		controlSocket: filepath.Join(active, svc.ControlSocketName),
		pidFile:       filepath.Join(active, pidFileName),
		iterLogDir:    filepath.Join(active, iterLogDirName),
	}
	if p != want {
		t.Errorf("resolvePaths() = %+v, want %+v", p, want)
	}
}

func TestResolvePaths_ExplicitFlagsWin(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	f := commonFlags{
		controlSocket: filepath.Join(dir, "s.sock"),
		repoDir:       repo,
		pidFile:       filepath.Join(dir, "s.pid"),
	}
	p, err := Deps{}.withDefaults().resolvePaths(f)
	if err != nil {
		t.Fatal(err)
	}
	if p.repoDir != repo || p.controlSocket != f.controlSocket || p.pidFile != f.pidFile {
		t.Errorf("explicit flags not honoured: %+v", p)
	}
	if want := filepath.Join(repo, ".agents", "active", iterLogDirName); p.iterLogDir != want {
		t.Errorf("iterLogDir = %q, want %q", p.iterLogDir, want)
	}
}

func TestResolvePaths_WorkingDirectoryFailure(t *testing.T) {
	boom := errors.New("no cwd")
	d := Deps{getwd: func() (string, error) { return "", boom }}.withDefaults()
	if _, err := d.resolvePaths(commonFlags{}); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want it to wrap %v", err, boom)
	}
}

func TestDefaultErrorWithHints(t *testing.T) {
	if got := defaultErrorWithHints("failed").Error(); got != "failed" {
		t.Errorf("no-hint error = %q", got)
	}
	got := defaultErrorWithHints("failed", "do this", "or that").Error()
	for _, want := range []string{"failed", "do this", "or that"} {
		if !strings.Contains(got, want) {
			t.Errorf("error %q omits %q", got, want)
		}
	}
}

func TestDefaultExampleBlockJoinsLines(t *testing.T) {
	if got := defaultExampleBlock("a", "b"); got != "a\nb" {
		t.Errorf("ExampleBlock = %q", got)
	}
}

func TestCommandContext_FallsBackToBackground(t *testing.T) {
	if ctx := commandContext(&cobra.Command{}); ctx == nil {
		t.Fatal("commandContext returned nil for a command with no context")
	}
	ctx := context.WithValue(context.Background(), struct{ k string }{"k"}, 1)
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	if got := commandContext(cmd); got != ctx {
		t.Errorf("commandContext = %v, want the command's own context", got)
	}
}

func TestNotifyShutdownContext_CancelsWithParent(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, stop := notifyShutdownContext(parent)
	defer stop()
	cancelParent()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("signal context did not follow its parent's cancellation")
	}
}
