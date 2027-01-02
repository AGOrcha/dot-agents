package commands

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AGOrcha/dot-agents/internal/eval"
	"github.com/AGOrcha/dot-agents/internal/eval/scoringbridge"
	"github.com/AGOrcha/dot-agents/internal/eval/store"
	"github.com/AGOrcha/dot-agents/internal/scoring"
	"github.com/go-git/go-git/v6"
)

// scoreTempRoot returns a symlink-resolved temp dir. macOS's TempDir lives
// under /var -> /private/var, and os.Getwd reports the resolved form, so a
// test that chdirs into an unresolved path cannot compare the discovered
// project root against it.
func scoreTempRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	return root
}

// newScoreProjectRepo returns a symlink-resolved temp dir initialised as a git
// repository with one commit: the shape `da score` discovers a project root
// from, and a repo dir the git-topology extractors accept.
func newScoreProjectRepo(t *testing.T) string {
	t.Helper()
	root := scoreTempRoot(t)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_DATE=2026-07-01T00:00:00Z", "GIT_COMMITTER_DATE=2026-07-01T00:00:00Z")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	run("config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("fixture"), 0o644); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	run("add", ".")
	run("commit", "-q", "-m", "initial")
	return root
}

// evalRunFixture is a minimal passing eval run for runID, rooted at runDir.
func evalRunFixture(runID, runDir, sessionID string) scoringbridge.EvalRun {
	return scoringbridge.EvalRun{
		RunID:      runID,
		RunDir:     runDir,
		BaseCommit: "0123456789abcdef0123456789abcdef01234567",
		Spec: &eval.TaskSpec{
			TaskSpecVersion:   eval.CurrentTaskSpecVersion,
			TaskID:            runID,
			Language:          eval.LanguageGo,
			Difficulty:        eval.DifficultyMedium,
			DifficultySignals: map[string]int{"edge_count": 3},
			GeneratedFrom: eval.GeneratedFrom{
				Kind:       eval.KindKGTemplate,
				TemplateID: "impl-pure-fn",
			},
			Prompt: "Implement the function Bar.",
			Verification: eval.Verification{
				BuildCmd:       []string{"go", "build", "./..."},
				TestCmd:        []string{"go", "test", "./..."},
				TimeoutSeconds: 120,
			},
		},
		Agent: scoringbridge.AgentTelemetry{SessionID: sessionID, Harness: "claude-code"},
		Verify: scoringbridge.VerifyResult{
			BuildRan: true, BuildPassed: true,
			TestRan: true, TestPassed: true,
		},
		FinishedAt: time.Date(2026, 7, 2, 10, 30, 0, 0, time.UTC),
	}
}

// writeActiveIteration seeds the active orchestration log with one iteration
// carrying the given session id.
func writeActiveIteration(t *testing.T, root, sessionID string) string {
	t.Helper()
	dir := activeIterLogDir(root)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir active log: %v", err)
	}
	body := "schema_version: 2\niteration: 4\ndate: \"2026-07-01\"\ntask_id: t-active\n" +
		"agent:\n  session_id: " + sessionID + "\nimpl:\n  item: active work\n  scope_note: on-target\n"
	if err := os.WriteFile(filepath.Join(dir, "iter-4.yaml"), []byte(body), 0o644); err != nil {
		t.Fatalf("write iter-4: %v", err)
	}
	return dir
}

// writeEvalRun seeds one eval run through the production bridge, so the run
// dir holds exactly what `da eval run` would have left behind.
func writeEvalRun(t *testing.T, root, runID, sessionID string) string {
	t.Helper()
	runDir := store.RunDir(root, runID)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatalf("mkdir run dir: %v", err)
	}
	if _, err := scoringbridge.ScoreRun(evalRunFixture(runID, runDir, sessionID)); err != nil {
		t.Fatalf("seed eval run %s: %v", runID, err)
	}
	return scoringbridge.IterationLogDir(runDir)
}

// damagedEvalRun creates a run dir whose iteration-log exists but holds no
// iter-1 record — the half-written state `da score run` must report without
// giving up on the other runs.
func damagedEvalRun(t *testing.T, root, runID string) string {
	t.Helper()
	dir := scoringbridge.IterationLogDir(store.RunDir(root, runID))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir damaged run: %v", err)
	}
	return dir
}

// The active log and every eval run are discovered from the project root
// alone — no path argument anywhere.
func TestDiscoverEvalRunLogsFindsEveryRun(t *testing.T) {
	root := scoreTempRoot(t)
	writeEvalRun(t, root, "run-b", "")
	writeEvalRun(t, root, "run-a", "")
	// An in-flight run (dir created, score stage not reached) is skipped.
	if err := os.MkdirAll(store.RunDir(root, "run-inflight"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A stray file in the runs root is not a run.
	if err := os.WriteFile(filepath.Join(store.RunsRoot(root), "notes.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	runs := discoverEvalRunLogs(root)
	var ids []string
	for _, r := range runs {
		ids = append(ids, r.runID)
	}
	if want := []string{"run-a", "run-b"}; !slices.Equal(ids, want) {
		t.Errorf("discovered %v, want %v", ids, want)
	}
}

// A project with no eval runs at all discovers none (and does not error).
func TestDiscoverEvalRunLogsNoRunsRoot(t *testing.T) {
	if runs := discoverEvalRunLogs(scoreTempRoot(t)); len(runs) != 0 {
		t.Errorf("discovered %v, want none", runs)
	}
}

// A damaged run (iteration-log present, record missing) IS discovered — it is
// reported at scoring time rather than silently dropped.
func TestDiscoverEvalRunLogsIncludesDamagedRun(t *testing.T) {
	root := scoreTempRoot(t)
	damagedEvalRun(t, root, "run-damaged")
	runs := discoverEvalRunLogs(root)
	if len(runs) != 1 || runs[0].runID != "run-damaged" {
		t.Fatalf("discovered %v, want the damaged run", runs)
	}
}

// Run IDs that are not plain directory names inside the runs root are
// rejected before any path is built from them.
func TestResolveEvalRunDirRejectsTraversal(t *testing.T) {
	root := scoreTempRoot(t)
	writeEvalRun(t, root, "run-ok", "")
	for _, runID := range []string{"", "..", "../..", "a/b", "../run-ok", ".", `a\b`} {
		if _, err := resolveEvalRunDir(root, runID); err == nil {
			t.Errorf("run id %q was accepted", runID)
		}
	}
}

// A symlinked run dir that points outside the runs root is refused even
// though its name is a plain directory name.
func TestResolveEvalRunDirRejectsEscapingSymlink(t *testing.T) {
	root := scoreTempRoot(t)
	writeEvalRun(t, root, "run-ok", "")
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(store.RunsRoot(root), "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, err := resolveEvalRunDir(root, "escape")
	if err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("escaping symlink error = %v, want an outside-the-runs-root refusal", err)
	}
	// The same link must not be enumerated by a bare `score run` either.
	for _, r := range discoverEvalRunLogs(root) {
		if r.runID == "escape" {
			t.Error("escaping symlink was enumerated as a run")
		}
	}
}

// A run ID that does not exist names the runs root it was looked for in.
func TestResolveEvalRunDirUnknownRun(t *testing.T) {
	root := scoreTempRoot(t)
	writeEvalRun(t, root, "run-ok", "")
	_, err := resolveEvalRunDir(root, "run-missing")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown run error = %v, want a not-found error", err)
	}
}

// With no runs root at all the error says so rather than reporting a
// per-run miss.
func TestResolveEvalRunDirNoRunsRoot(t *testing.T) {
	_, err := resolveEvalRunDir(scoreTempRoot(t), "run-x")
	if err == nil || !strings.Contains(err.Error(), "no eval runs under") {
		t.Fatalf("error = %v, want a no-runs-root error", err)
	}
}

// An existing run resolves to its run dir inside the runs root.
func TestResolveEvalRunDirResolvesRun(t *testing.T) {
	root := scoreTempRoot(t)
	writeEvalRun(t, root, "run-ok", "")
	dir, err := resolveEvalRunDir(root, "run-ok")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if want := store.RunDir(root, "run-ok"); dir != want {
		t.Errorf("run dir = %q, want %q", dir, want)
	}
}

// The project root is the enclosing git worktree root, so `da score` finds
// the project's logs when invoked from a subdirectory — the defaulting bug
// the repo-relative path had.
func TestProjectRootDirFromSubdirectory(t *testing.T) {
	root := scoreTempRoot(t)
	if _, err := git.PlainInit(root, false); err != nil {
		t.Fatalf("git init: %v", err)
	}
	sub := filepath.Join(root, "internal", "deep")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	if got := projectRootDir(); got != root {
		t.Errorf("projectRootDir from subdir = %q, want %q", got, root)
	}
}

// Outside a git repository there is no project root to find: the working
// directory stands in, preserving the pre-existing relative-path behaviour.
func TestProjectRootDirOutsideRepo(t *testing.T) {
	root := scoreTempRoot(t)
	t.Chdir(root)
	if got := projectRootDir(); got != root {
		t.Errorf("projectRootDir outside a repo = %q, want the cwd %q", got, root)
	}
}

// A bare repository has no working tree to hold .agents; the cwd stands in.
func TestWorktreeRootOrCwdBareRepo(t *testing.T) {
	bare := scoreTempRoot(t)
	repo, err := git.PlainInit(bare, true)
	if err != nil {
		t.Fatalf("git init --bare: %v", err)
	}
	if got := worktreeRootOrCwd(repo, "/fallback"); got != "/fallback" {
		t.Errorf("bare repo root = %q, want the cwd fallback", got)
	}
}

// withinDir is the containment predicate behind the symlink check.
func TestWithinDir(t *testing.T) {
	base := filepath.Join("a", "b")
	if !withinDir(base, base) {
		t.Error("a dir must contain itself")
	}
	if !withinDir(base, filepath.Join(base, "c")) {
		t.Error("a child must be contained")
	}
	if withinDir(base, filepath.Join("a", "bc")) {
		t.Error("a sibling with a shared prefix must not be contained")
	}
}

// --- `da score run` over the project's folders ----------------------------

// Both kinds of log present: the active log and every eval run are scored
// and reported as separate groups, and the eval sidecars land in their own
// run dirs — never in the active log.
func TestScoreRunCoversActiveAndEvalRuns(t *testing.T) {
	root := newScoreProjectRepo(t)
	activeDir := writeActiveIteration(t, root, "sess-active")
	evalDir := writeEvalRun(t, root, "run-one", "sess-eval")
	t.Chdir(root)

	var buf bytes.Buffer
	if err := runScoreRun(&buf, scoreRunOpts{repoDir: root}); err != nil {
		t.Fatalf("runScoreRun: %v", err)
	}
	out := buf.String()
	for _, want := range []string{activeDir, "--- eval run run-one ---", evalDir} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if _, err := os.Stat(filepath.Join(activeDir, "iter-4.score.yaml")); err != nil {
		t.Errorf("active sidecar not written: %v", err)
	}
	if _, err := os.Stat(filepath.Join(evalDir, "iter-1.score.yaml")); err != nil {
		t.Errorf("eval sidecar not written: %v", err)
	}
	// D4.6: the eval iteration never lands in the active log.
	if _, err := os.Stat(filepath.Join(activeDir, "iter-1.score.yaml")); !os.IsNotExist(err) {
		t.Errorf("eval iteration leaked into the active log: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(activeDir, "session-sess-eval.score.yaml")); !os.IsNotExist(err) {
		t.Errorf("eval session leaked into the active log: err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(evalDir, "session-sess-eval.score.yaml")); err != nil {
		t.Errorf("eval session sidecar not written in its own run dir: %v", err)
	}
}

// Evals only (no active log): the eval groups are still scored, and the
// missing active log is reported as an empty group rather than ending the
// run.
func TestScoreRunEvalRunsOnly(t *testing.T) {
	root := newScoreProjectRepo(t)
	evalDir := writeEvalRun(t, root, "run-solo", "")
	t.Chdir(root)

	var buf bytes.Buffer
	if err := runScoreRun(&buf, scoreRunOpts{repoDir: root}); err != nil {
		t.Fatalf("runScoreRun: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "no iterations found in "+activeIterLogDir(root)) {
		t.Errorf("missing active-log notice in:\n%s", out)
	}
	if !strings.Contains(out, "--- eval run run-solo ---") {
		t.Errorf("missing eval group in:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(evalDir, "iter-1.score.yaml")); err != nil {
		t.Errorf("eval sidecar not written: %v", err)
	}
}

// Neither log present: the released empty-log notice, unchanged.
func TestScoreRunNoLogsAtAll(t *testing.T) {
	root := newScoreProjectRepo(t)
	t.Chdir(root)
	var buf bytes.Buffer
	if err := runScoreRun(&buf, scoreRunOpts{repoDir: root}); err != nil {
		t.Fatalf("runScoreRun: %v", err)
	}
	if !strings.Contains(buf.String(), "no iterations found in "+activeIterLogDir(root)) {
		t.Errorf("expected the empty-log notice, got:\n%s", buf.String())
	}
}

// A damaged run is reported and the good runs beside it are still scored.
func TestScoreRunReportsDamagedRunAndScoresTheRest(t *testing.T) {
	root := newScoreProjectRepo(t)
	damaged := damagedEvalRun(t, root, "run-damaged")
	goodDir := writeEvalRun(t, root, "run-good", "")
	t.Chdir(root)

	var buf bytes.Buffer
	if err := runScoreRun(&buf, scoreRunOpts{repoDir: root}); err != nil {
		t.Fatalf("runScoreRun: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "--- eval run run-damaged ---") || !strings.Contains(out, damaged) {
		t.Errorf("damaged run not reported in:\n%s", out)
	}
	if !strings.Contains(out, "no iter-1 record") {
		t.Errorf("damage cause not reported in:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(goodDir, "iter-1.score.yaml")); err != nil {
		t.Errorf("good run beside the damaged one was not scored: %v", err)
	}
}

// --no-write writes nothing, in either group.
func TestScoreRunNoWriteWritesNothing(t *testing.T) {
	root := newScoreProjectRepo(t)
	activeDir := writeActiveIteration(t, root, "sess-active")
	evalDir := writeEvalRun(t, root, "run-one", "")
	// Drop the sidecar the bridge wrote so the only writer under test is
	// `score run` itself.
	if err := os.Remove(filepath.Join(evalDir, "iter-1.score.yaml")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)

	var buf bytes.Buffer
	if err := runScoreRun(&buf, scoreRunOpts{repoDir: root, noWrite: true}); err != nil {
		t.Fatalf("runScoreRun: %v", err)
	}
	for _, path := range []string{
		filepath.Join(activeDir, "iter-4.score.yaml"),
		filepath.Join(activeDir, "session-sess-active.score.yaml"),
		filepath.Join(evalDir, "iter-1.score.yaml"),
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("--no-write wrote %s (err=%v)", path, err)
		}
	}
	if strings.Contains(buf.String(), "Wrote ") {
		t.Errorf("--no-write must not log a Wrote line:\n%s", buf.String())
	}
}

// The grouped JSON keeps the released top-level keys describing the ACTIVE
// log only, and carries eval runs in their own array.
func TestScoreRunJSONKeepsActiveAtTopLevel(t *testing.T) {
	prior := Flags.JSON
	Flags.JSON = true
	t.Cleanup(func() { Flags.JSON = prior })

	root := newScoreProjectRepo(t)
	writeActiveIteration(t, root, "sess-active")
	writeEvalRun(t, root, "run-one", "sess-eval")
	damagedEvalRun(t, root, "run-damaged")
	t.Chdir(root)

	var buf bytes.Buffer
	if err := runScoreRun(&buf, scoreRunOpts{repoDir: root, noWrite: true}); err != nil {
		t.Fatalf("runScoreRun: %v", err)
	}
	var payload struct {
		RubricVersion string `json:"rubric_version"`
		Iterations    []struct {
			Iteration int `json:"iteration"`
		} `json:"iterations"`
		Sessions []scoring.SessionScore `json:"sessions"`
		EvalRuns []struct {
			RunID      string `json:"run_id"`
			IterLogDir string `json:"iter_log_dir"`
			Iterations []struct {
				Iteration int `json:"iteration"`
			} `json:"iterations"`
			Sessions []scoring.SessionScore `json:"sessions"`
			Error    string                 `json:"error"`
		} `json:"eval_runs"`
	}
	if err := json.Unmarshal(buf.Bytes(), &payload); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, buf.String())
	}
	if payload.RubricVersion != scoring.RubricVersion {
		t.Errorf("rubric_version = %q, want %q", payload.RubricVersion, scoring.RubricVersion)
	}
	if len(payload.Iterations) != 1 || payload.Iterations[0].Iteration != 4 {
		t.Errorf("top-level iterations = %+v, want the active iter-4 alone", payload.Iterations)
	}
	if len(payload.Sessions) != 1 || payload.Sessions[0].SessionID != "sess-active" {
		t.Errorf("top-level sessions = %+v, want the active session alone", payload.Sessions)
	}
	if len(payload.EvalRuns) != 2 {
		t.Fatalf("eval_runs = %+v, want two groups", payload.EvalRuns)
	}
	good, damaged := payload.EvalRuns[1], payload.EvalRuns[0]
	if good.RunID != "run-one" || len(good.Iterations) != 1 || good.Iterations[0].Iteration != 1 {
		t.Errorf("eval group = %+v, want run-one's iter-1", good)
	}
	if len(good.Sessions) != 1 || good.Sessions[0].SessionID != "sess-eval" {
		t.Errorf("eval sessions = %+v, want sess-eval inside the run group", good.Sessions)
	}
	if damaged.RunID != "run-damaged" || damaged.Error == "" || len(damaged.Iterations) != 0 {
		t.Errorf("damaged group = %+v, want an error and no scores", damaged)
	}
}

// A single-log JSON payload (explicit --iter-log-dir) carries no eval_runs
// key at all: existing consumers parse exactly what they parsed before.
func TestScoreRunJSONSingleLogHasNoEvalRunsKey(t *testing.T) {
	prior := Flags.JSON
	Flags.JSON = true
	t.Cleanup(func() { Flags.JSON = prior })

	repo, iterLogDir := newScoreTestRepo(t)
	var buf bytes.Buffer
	if err := runScoreRun(&buf, scoreRunOpts{iterLogDir: iterLogDir, repoDir: repo, noWrite: true}); err != nil {
		t.Fatalf("runScoreRun: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(buf.Bytes(), &raw); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if _, ok := raw["eval_runs"]; ok {
		t.Errorf("single-log payload must not carry eval_runs:\n%s", buf.String())
	}
	for _, key := range []string{"rubric_version", "iterations", "sessions"} {
		if _, ok := raw[key]; !ok {
			t.Errorf("released key %q missing from:\n%s", key, buf.String())
		}
	}
}

// An explicit --iter-log-dir still scores that folder alone, even when the
// project has eval runs that a bare invocation would sweep.
func TestScoreRunExplicitIterLogDirIgnoresProjectFolders(t *testing.T) {
	root := newScoreProjectRepo(t)
	activeDir := writeActiveIteration(t, root, "sess-active")
	evalDir := writeEvalRun(t, root, "run-one", "")
	if err := os.Remove(filepath.Join(evalDir, "iter-1.score.yaml")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)

	var buf bytes.Buffer
	if err := runScoreRun(&buf, scoreRunOpts{iterLogDir: activeDir, repoDir: root}); err != nil {
		t.Fatalf("runScoreRun: %v", err)
	}
	if strings.Contains(buf.String(), "eval run") {
		t.Errorf("--iter-log-dir must not sweep eval runs:\n%s", buf.String())
	}
	if _, err := os.Stat(filepath.Join(evalDir, "iter-1.score.yaml")); !os.IsNotExist(err) {
		t.Errorf("eval run was scored despite --iter-log-dir: err=%v", err)
	}
}

// A single-log run whose sidecar cannot be written reports the failure under
// the released "score run:" prefix.
func TestScoreRunSingleLogPersistFailure(t *testing.T) {
	repo, iterLogDir := newScoreTestRepo(t)
	if err := os.MkdirAll(filepath.Join(iterLogDir, "iter-1.score.yaml"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := runScoreRun(&bytes.Buffer{}, scoreRunOpts{iterLogDir: iterLogDir, repoDir: repo})
	if err == nil || !strings.Contains(err.Error(), "score run: persist iter-1") {
		t.Fatalf("error = %v, want the released persist-failure wording", err)
	}
}

// Naming an eval run's folder with --iter-log-dir still scores it through
// the eval bridge: the same folder must not score differently depending on
// how it was addressed. The released single-log output shape is kept.
func TestScoreRunExplicitEvalDirUsesBridge(t *testing.T) {
	root := newScoreProjectRepo(t)
	evalDir := writeEvalRun(t, root, "run-one", "")
	before, err := os.ReadFile(filepath.Join(evalDir, "iter-1.score.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)

	var buf bytes.Buffer
	if err := runScoreRun(&buf, scoreRunOpts{iterLogDir: evalDir, repoDir: root}); err != nil {
		t.Fatalf("runScoreRun: %v", err)
	}
	after, err := os.ReadFile(filepath.Join(evalDir, "iter-1.score.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Errorf("explicit --iter-log-dir rewrote the stored eval score:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if strings.Contains(buf.String(), "--- eval run") {
		t.Errorf("single-log output must stay ungrouped:\n%s", buf.String())
	}
}

// The same holds for `score iteration --recompute --iter-log-dir <eval run>`:
// the released invocation the docs used to prescribe keeps the stored score.
func TestScoreIterationExplicitEvalDirRecomputeUsesBridge(t *testing.T) {
	root := newScoreProjectRepo(t)
	evalDir := writeEvalRun(t, root, "run-one", "")
	sidecar := filepath.Join(evalDir, "iter-1.score.yaml")
	before, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)

	err = runScoreIterationTarget(&bytes.Buffer{}, "1", scoreIterationOpts{
		iterLogDir: evalDir, recompute: true, repoDir: root,
	})
	if err != nil {
		t.Fatalf("recompute: %v", err)
	}
	after, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Errorf("recompute through --iter-log-dir degraded the stored score:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// An eval run holds only iter-1; asking to recompute another iteration of
// its folder says so instead of failing deep in the loader.
func TestScoreIterationExplicitEvalDirRejectsOtherIteration(t *testing.T) {
	root := newScoreProjectRepo(t)
	evalDir := writeEvalRun(t, root, "run-one", "")
	t.Chdir(root)
	err := runScoreIterationTarget(&bytes.Buffer{}, "2", scoreIterationOpts{
		iterLogDir: evalDir, recompute: true, repoDir: root,
	})
	if err == nil || !strings.Contains(err.Error(), "has only iteration 1") {
		t.Fatalf("error = %v, want the 1-shot explanation", err)
	}
}

// A folder outside the project's runs root is not an eval run, whatever it
// is named.
func TestEvalRunIDForLogDirRejectsForeignFolders(t *testing.T) {
	root := newScoreProjectRepo(t)
	evalDir := writeEvalRun(t, root, "run-one", "")
	if id, ok := evalRunIDForLogDir(root, evalDir); !ok || id != "run-one" {
		t.Errorf("own run = (%q, %v), want (run-one, true)", id, ok)
	}
	if _, ok := evalRunIDForLogDir(root, activeIterLogDir(root)); ok {
		t.Error("the active log was taken for an eval run")
	}
	if _, ok := evalRunIDForLogDir(root, filepath.Dir(evalDir)); ok {
		t.Error("a run dir was taken for its iteration-log")
	}
	// A look-alike nested one level too deep inside the runs root.
	nested := filepath.Join(store.RunsRoot(root), "run-one", "extra", "iteration-log")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := evalRunIDForLogDir(root, nested); ok {
		t.Error("a nested look-alike was taken for an eval run")
	}
	// A project with no runs root at all.
	if _, ok := evalRunIDForLogDir(scoreTempRoot(t), evalDir); ok {
		t.Error("a foreign project's folder was taken for an eval run")
	}
	if _, ok := evalRunIDForLogDir(root, filepath.Join(root, "gone")); ok {
		t.Error("a missing folder was taken for an eval run")
	}
}

// Running from a subdirectory scores the project's folders — the defaulting
// fix, end to end.
func TestScoreRunFromSubdirectory(t *testing.T) {
	root := newScoreProjectRepo(t)
	activeDir := writeActiveIteration(t, root, "sess-active")
	sub := filepath.Join(root, "internal", "deep")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)

	var buf bytes.Buffer
	if err := runScoreRun(&buf, scoreRunOpts{repoDir: root}); err != nil {
		t.Fatalf("runScoreRun: %v", err)
	}
	if !strings.Contains(buf.String(), activeDir) {
		t.Errorf("subdirectory invocation did not find the active log:\n%s", buf.String())
	}
	if _, err := os.Stat(filepath.Join(activeDir, "iter-4.score.yaml")); err != nil {
		t.Errorf("sidecar not written from a subdirectory: %v", err)
	}
}

// A group whose sidecars cannot be written reports the failure instead of
// aborting the sweep.
func TestPersistScoredLogsRecordsWriteFailure(t *testing.T) {
	root := scoreTempRoot(t)
	blocked := filepath.Join(root, "blocked")
	if err := os.WriteFile(blocked, []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	groups := []scoredLog{
		{iterLogDir: blocked,
			records: []scoring.IterationRecord{{Iteration: 1}},
			scores:  []scoring.Score{{Iteration: 1}}},
		{iterLogDir: root, err: errors.New("already failed")},
		{iterLogDir: root},
	}
	persistScoredLogs(groups)
	if groups[0].err == nil || !strings.Contains(groups[0].err.Error(), "persist iter-1") {
		t.Errorf("write failure not recorded: %v", groups[0].err)
	}
	if groups[1].err == nil || groups[1].err.Error() != "already failed" {
		t.Errorf("pre-existing group error was overwritten: %v", groups[1].err)
	}
}

// A session-sidecar write failure is reported on the group too.
func TestPersistScoredLogReportsSessionFailure(t *testing.T) {
	root := scoreTempRoot(t)
	group := scoredLog{
		iterLogDir: root,
		records:    []scoring.IterationRecord{{Iteration: 1}},
		scores:     []scoring.Score{{Iteration: 1}},
		sessions:   []scoring.SessionScore{{SessionID: ""}},
	}
	if err := persistScoredLog(group); err == nil || !strings.Contains(err.Error(), "persist sessions") {
		t.Errorf("session write failure = %v, want a persist-sessions error", err)
	}
}

// A load failure in the active log is reported as that group's error rather
// than aborting the eval groups.
func TestScoreActiveGroupReportsLoadFailure(t *testing.T) {
	root := scoreTempRoot(t)
	dir := activeIterLogDir(root)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "iter-1.yaml"), []byte("::not yaml::"), 0o644); err != nil {
		t.Fatal(err)
	}
	group := scoreActiveGroup(scoreRunOpts{repoDir: root}, dir)
	if group.err == nil || !strings.Contains(group.err.Error(), "load iteration log") {
		t.Errorf("group error = %v, want a load failure", group.err)
	}
}

// A non-git repo dir makes BuildSignalSets fail; the active group records it.
func TestScoreActiveGroupReportsSignalFailure(t *testing.T) {
	root := scoreTempRoot(t)
	dir := writeActiveIteration(t, root, "sess-active")
	group := scoreActiveGroup(scoreRunOpts{repoDir: root}, dir)
	if group.err == nil || !strings.Contains(group.err.Error(), "build signals") {
		t.Errorf("group error = %v, want a build-signals failure", group.err)
	}
}

// --- `da score iteration` -------------------------------------------------

// A bare integer addresses the ACTIVE log even when eval runs exist — every
// eval run holds an iter-1, and one must never be picked silently.
func TestScoreIterationIntegerStaysOnActiveLog(t *testing.T) {
	root := newScoreProjectRepo(t)
	writeActiveIteration(t, root, "sess-active")
	writeEvalRun(t, root, "run-one", "")
	t.Chdir(root)
	if err := runScoreRun(&bytes.Buffer{}, scoreRunOpts{repoDir: root}); err != nil {
		t.Fatalf("seed scores: %v", err)
	}

	var buf bytes.Buffer
	if err := runScoreIterationTarget(&buf, "1", scoreIterationOpts{}); err == nil {
		t.Fatalf("iteration 1 resolved somewhere: %s", buf.String())
	} else if !strings.Contains(err.Error(), activeIterLogDir(root)) {
		t.Errorf("error must name the active log, got: %v", err)
	}
	buf.Reset()
	if err := runScoreIterationTarget(&buf, "4", scoreIterationOpts{}); err != nil {
		t.Fatalf("active iteration 4: %v", err)
	}
	if !strings.Contains(buf.String(), "Iteration 4") {
		t.Errorf("missing active iteration render:\n%s", buf.String())
	}
}

// An eval run is addressed by run ID alone and renders its persisted iter-1.
func TestScoreIterationByRunID(t *testing.T) {
	root := newScoreProjectRepo(t)
	evalDir := writeEvalRun(t, root, "run-one", "")
	t.Chdir(root)

	var buf bytes.Buffer
	if err := runScoreIterationTarget(&buf, "run-one", scoreIterationOpts{}); err != nil {
		t.Fatalf("score iteration run-one: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "Iteration 1") || !strings.Contains(out, evalDir) {
		t.Errorf("eval readback missing iteration or source:\n%s", out)
	}
}

// --recompute on an eval run rewrites its sidecar through the bridge.
func TestScoreIterationRunIDRecompute(t *testing.T) {
	root := newScoreProjectRepo(t)
	evalDir := writeEvalRun(t, root, "run-one", "")
	sidecar := filepath.Join(evalDir, "iter-1.score.yaml")
	before, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(sidecar); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)

	var buf bytes.Buffer
	if err := runScoreIterationTarget(&buf, "run-one", scoreIterationOpts{recompute: true}); err != nil {
		t.Fatalf("recompute: %v", err)
	}
	after, err := os.ReadFile(sidecar)
	if err != nil {
		t.Fatalf("sidecar not rewritten: %v", err)
	}
	if string(after) != string(before) {
		t.Errorf("recomputed sidecar differs from the stored one:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// --recompute in JSON mode emits the same envelope the active path does.
func TestScoreIterationRunIDRecomputeJSON(t *testing.T) {
	prior := Flags.JSON
	Flags.JSON = true
	t.Cleanup(func() { Flags.JSON = prior })

	root := newScoreProjectRepo(t)
	writeEvalRun(t, root, "run-one", "")
	t.Chdir(root)

	var buf bytes.Buffer
	if err := runScoreIterationTarget(&buf, "run-one", scoreIterationOpts{recompute: true}); err != nil {
		t.Fatalf("recompute: %v", err)
	}
	var ps scoring.PersistedScore
	if err := json.Unmarshal(buf.Bytes(), &ps); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, buf.String())
	}
	if ps.Iteration != scoringbridge.EvalIteration {
		t.Errorf("iteration = %d, want %d", ps.Iteration, scoringbridge.EvalIteration)
	}
}

// --recompute against a damaged run surfaces the bridge's error.
func TestScoreIterationRunIDRecomputeDamaged(t *testing.T) {
	root := newScoreProjectRepo(t)
	damagedEvalRun(t, root, "run-damaged")
	t.Chdir(root)
	err := runScoreIterationTarget(&bytes.Buffer{}, "run-damaged", scoreIterationOpts{recompute: true})
	if err == nil || !strings.Contains(err.Error(), "no iter-1 record") {
		t.Fatalf("error = %v, want the missing-record cause", err)
	}
}

// An unknown run ID is an error that names what was searched.
func TestScoreIterationUnknownRunID(t *testing.T) {
	root := newScoreProjectRepo(t)
	t.Chdir(root)
	err := runScoreIterationTarget(&bytes.Buffer{}, "run-nope", scoreIterationOpts{})
	if err == nil || !strings.Contains(err.Error(), "run-nope") {
		t.Fatalf("error = %v, want a message naming the run", err)
	}
}

// With --iter-log-dir the argument keeps its released meaning: an integer.
func TestScoreIterationExplicitDirRequiresInteger(t *testing.T) {
	err := runScoreIterationTarget(&bytes.Buffer{}, "run-one", scoreIterationOpts{iterLogDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "must be an integer") {
		t.Fatalf("error = %v, want the integer-required error", err)
	}
}

// --iter-log-dir + --recompute behaves exactly as before: the generic
// recompute path against the named folder.
func TestScoreIterationExplicitDirRecompute(t *testing.T) {
	repo, iterLogDir := newScoreTestRepo(t)
	var buf bytes.Buffer
	err := runScoreIterationTarget(&buf, "1", scoreIterationOpts{
		iterLogDir: iterLogDir, recompute: true, repoDir: repo,
	})
	if err != nil {
		t.Fatalf("recompute: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(iterLogDir, "iter-1.score.yaml")); statErr != nil {
		t.Errorf("sidecar not written: %v", statErr)
	}
}

// --- `da score session` ---------------------------------------------------

// The same session id in both logs resolves to the real work, and the eval
// log that also holds it is named rather than silently shadowed.
func TestScoreSessionPrefersActiveLogAndNamesOthers(t *testing.T) {
	root := newScoreProjectRepo(t)
	activeDir := writeActiveIteration(t, root, "shared-session")
	evalDir := writeEvalRun(t, root, "run-one", "shared-session")
	t.Chdir(root)
	if err := runScoreRun(&bytes.Buffer{}, scoreRunOpts{repoDir: root}); err != nil {
		t.Fatalf("seed scores: %v", err)
	}

	var buf bytes.Buffer
	if err := runScoreSessionInProject(&buf, root, "shared-session"); err != nil {
		t.Fatalf("score session: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, filepath.Join(activeDir, "session-shared-session.score.yaml")) {
		t.Errorf("active log must win:\n%s", out)
	}
	if !strings.Contains(out, "Also present in:") || !strings.Contains(out, evalDir) {
		t.Errorf("duplicate session not reported:\n%s", out)
	}
}

// The session subcommand with no --iter-log-dir searches the project it was
// invoked in — driven through cobra so the RunE branch is covered end to end.
func TestScoreSessionSubcommandSearchesProject(t *testing.T) {
	root := newScoreProjectRepo(t)
	writeActiveIteration(t, root, "cli-session")
	t.Chdir(root)
	if err := runScoreRun(&bytes.Buffer{}, scoreRunOpts{repoDir: root}); err != nil {
		t.Fatalf("seed scores: %v", err)
	}

	cmd := newScoreSessionCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"cli-session"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(buf.String(), "Session cli-session") {
		t.Errorf("missing session render:\n%s", buf.String())
	}
}

// A re-scored eval run whose sidecar cannot be written reports the failure
// rather than rendering a score that was never stored.
func TestScoreIterationRunIDRecomputeUnwritableSidecar(t *testing.T) {
	root := newScoreProjectRepo(t)
	evalDir := writeEvalRun(t, root, "run-one", "")
	// Block the sidecar path with a directory: the record still loads, so
	// the failure lands on persistence rather than on scoring.
	sidecar := filepath.Join(evalDir, "iter-1.score.yaml")
	if err := os.Remove(sidecar); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sidecar, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)

	err := runScoreIterationTarget(&bytes.Buffer{}, "run-one", scoreIterationOpts{recompute: true})
	if err == nil || !strings.Contains(err.Error(), "persist sidecar") {
		t.Fatalf("error = %v, want a persist-sidecar failure", err)
	}
}

// A session that only exists in an eval run is found there.
func TestScoreSessionFoundInEvalRun(t *testing.T) {
	root := newScoreProjectRepo(t)
	writeEvalRun(t, root, "run-one", "eval-only-session")
	t.Chdir(root)
	if err := runScoreRun(&bytes.Buffer{}, scoreRunOpts{repoDir: root}); err != nil {
		t.Fatalf("seed scores: %v", err)
	}

	var buf bytes.Buffer
	if err := runScoreSessionInProject(&buf, root, "eval-only-session"); err != nil {
		t.Fatalf("score session: %v", err)
	}
	if !strings.Contains(buf.String(), "Session eval-only-session") {
		t.Errorf("eval session not rendered:\n%s", buf.String())
	}
	if strings.Contains(buf.String(), "Also present in:") {
		t.Errorf("single match must not report duplicates:\n%s", buf.String())
	}
}

// A session nobody has is an error naming where it was searched.
func TestScoreSessionNotFoundAnywhere(t *testing.T) {
	root := newScoreProjectRepo(t)
	writeEvalRun(t, root, "run-one", "")
	err := runScoreSessionInProject(&bytes.Buffer{}, root, "ghost")
	if err == nil || !strings.Contains(err.Error(), "1 eval run(s)") {
		t.Fatalf("error = %v, want a message naming the searched logs", err)
	}
}

// An empty session id keeps the released "not addressable" error.
func TestScoreSessionEmptyIDInProject(t *testing.T) {
	err := runScoreSessionInProject(&bytes.Buffer{}, scoreTempRoot(t), "")
	if err == nil || !strings.Contains(err.Error(), "empty session_id") {
		t.Fatalf("error = %v, want the empty-session_id error", err)
	}
}

// A corrupt sidecar in the winning log surfaces its parse error.
func TestScoreSessionSurfacesParseError(t *testing.T) {
	root := newScoreProjectRepo(t)
	dir := activeIterLogDir(root)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "session-broken.score.yaml"), []byte("session_id: [unclosed"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := runScoreSessionInProject(&bytes.Buffer{}, root, "broken")
	if err == nil || !strings.Contains(err.Error(), "parse") {
		t.Fatalf("error = %v, want a parse error", err)
	}
}

// JSON mode renders the bare SessionScore — the duplicate-log note is
// text-only so the released payload shape is untouched.
func TestScoreSessionJSONOmitsDuplicateNote(t *testing.T) {
	prior := Flags.JSON
	Flags.JSON = true
	t.Cleanup(func() { Flags.JSON = prior })

	root := newScoreProjectRepo(t)
	writeActiveIteration(t, root, "shared-session")
	writeEvalRun(t, root, "run-one", "shared-session")
	t.Chdir(root)
	if err := runScoreRun(&bytes.Buffer{}, scoreRunOpts{repoDir: root}); err != nil {
		t.Fatalf("seed scores: %v", err)
	}

	var buf bytes.Buffer
	if err := runScoreSessionInProject(&buf, root, "shared-session"); err != nil {
		t.Fatalf("score session: %v", err)
	}
	var ss scoring.SessionScore
	if err := json.Unmarshal(buf.Bytes(), &ss); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, buf.String())
	}
	if ss.SessionID != "shared-session" {
		t.Errorf("session id = %q", ss.SessionID)
	}
}
