package scoringbridge

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/AGOrcha/dot-agents/internal/scoring"
)

// Re-scoring a persisted eval run reproduces its original score exactly: the
// rubric is unchanged and both paths run the same assembly, so every
// breakdown row — including the absent-by-construction ones — must match.
// This is what lets `da score run` sweep the eval runs without degrading a
// stored score.
func TestRescoreRunEqualsOriginalScore(t *testing.T) {
	run := testRun(t)
	original, err := ScoreRun(run)
	if err != nil {
		t.Fatalf("ScoreRun: %v", err)
	}

	again, err := RescoreRun(run.RunDir)
	if err != nil {
		t.Fatalf("RescoreRun: %v", err)
	}
	if !reflect.DeepEqual(again.Score, original.Score) {
		t.Errorf("re-score differs from the original:\noriginal: %+v\nrescored: %+v",
			original.Score, again.Score)
	}
	if !reflect.DeepEqual(again.Record, original.Record) {
		t.Errorf("reloaded record differs:\noriginal: %+v\nreloaded: %+v",
			original.Record, again.Record)
	}
	if again.IterLogDir != original.IterLogDir || again.RecordPath != original.RecordPath {
		t.Errorf("paths differ: %+v vs %+v", again, original)
	}
	if again.ScorePath != "" {
		t.Errorf("RescoreRun must not persist: ScorePath = %q", again.ScorePath)
	}
}

// Rewriting the sidecar from a re-score is byte-identical to the one the
// bridge wrote originally: persisting a recompute can never silently change
// the stored artifact under an unchanged rubric.
func TestRescoreRunRewritesIdenticalSidecar(t *testing.T) {
	run := testRun(t)
	original, err := ScoreRun(run)
	if err != nil {
		t.Fatalf("ScoreRun: %v", err)
	}
	before, err := os.ReadFile(original.ScorePath)
	if err != nil {
		t.Fatal(err)
	}

	again, err := RescoreRun(run.RunDir)
	if err != nil {
		t.Fatalf("RescoreRun: %v", err)
	}
	// The CLI persists a re-score through WriteIterationScoreWithRecord;
	// an eval record carries no linked traces, so the record-aware writer
	// must produce exactly what the bridge's own writer produced.
	path, err := scoring.WriteIterationScoreWithRecord(again.IterLogDir, again.Score, again.Record)
	if err != nil {
		t.Fatalf("persist re-score: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Errorf("re-persisted sidecar differs:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// The generic scoring path (scoring.ScoreIteration / BuildSignalSets) CANNOT
// stand in for the bridge: pointed at a real repository it resolves the eval
// record's `commit` — the source repo's BASE commit, which the run never
// touched — and reports a `landed` sub-score the bridge marks absent by
// construction. That is a different score for the same run, which is why the
// CLI re-scores eval runs through RescoreRun.
func TestGenericScoringPathDivergesFromBridge(t *testing.T) {
	repo := newGitFixtureRepo(t)
	run := testRun(t)
	run.RunDir = filepath.Join(repo, ".agents", "eval", "runs", run.RunID)
	run.BaseCommit = headSHA(t, repo)

	bridged, err := ScoreRun(run)
	if err != nil {
		t.Fatalf("ScoreRun: %v", err)
	}
	generic, _, err := scoring.ScoreIteration(IterationLogDir(run.RunDir), repo, EvalIteration)
	if err != nil {
		t.Fatalf("scoring.ScoreIteration: %v", err)
	}

	bridgedLanded := signalRow(t, bridged.Score, scoring.SignalLanded)
	genericLanded := signalRow(t, generic, scoring.SignalLanded)
	if bridgedLanded.Present {
		t.Errorf("bridge landed row = %+v, want absent by construction", bridgedLanded)
	}
	if !genericLanded.Present {
		t.Fatalf("generic landed row = %+v, want the base commit to have voted", genericLanded)
	}
	if generic.Value == bridged.Score.Value {
		t.Errorf("generic value %v equals the bridge's %v — the divergence this guards is gone",
			generic.Value, bridged.Score.Value)
	}

	// And the bridge's own re-score still reproduces the stored score.
	again, err := RescoreRun(run.RunDir)
	if err != nil {
		t.Fatalf("RescoreRun: %v", err)
	}
	if !reflect.DeepEqual(again.Score, bridged.Score) {
		t.Errorf("re-score differs from the original inside a real repo:\n%+v\n%+v",
			again.Score, bridged.Score)
	}
}

// A run dir that was never scored (no iteration-log) is reported, not
// scored as an empty run.
func TestRescoreRunMissingLog(t *testing.T) {
	_, err := RescoreRun(filepath.Join(t.TempDir(), "never-ran"))
	if err == nil || !strings.Contains(err.Error(), "no iter-1 record") {
		t.Fatalf("err = %v, want a missing-record error", err)
	}
}

// A half-written run — iteration-log present, record missing — is reported
// with the typed error callers can match.
func TestRescoreRunHalfWrittenRun(t *testing.T) {
	runDir := filepath.Join(t.TempDir(), "half")
	if err := os.MkdirAll(IterationLogDir(runDir), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := RescoreRun(runDir)
	if err == nil || !strings.Contains(err.Error(), ErrNoEvalRecord.Error()) {
		t.Fatalf("err = %v, want %v", err, ErrNoEvalRecord)
	}
}

// A corrupt iteration record surfaces the loader's error.
func TestRescoreRunCorruptRecord(t *testing.T) {
	runDir := filepath.Join(t.TempDir(), "corrupt")
	iterDir := IterationLogDir(runDir)
	if err := os.MkdirAll(iterDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(iterDir, "iter-1.yaml"), []byte("iteration: [unclosed"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := RescoreRun(runDir)
	if err == nil || !strings.Contains(err.Error(), "load eval iteration log") {
		t.Fatalf("err = %v, want a load error", err)
	}
}

// An empty run dir is refused with the typed error.
func TestRescoreRunEmptyRunDir(t *testing.T) {
	if _, err := RescoreRun("  "); err != ErrEmptyRunDir {
		t.Fatalf("err = %v, want %v", err, ErrEmptyRunDir)
	}
}

// A log holding some other iteration number is not an eval run this package
// produced.
func TestFindEvalRecordIgnoresOtherIterations(t *testing.T) {
	if _, ok := findEvalRecord([]scoring.IterationRecord{{Iteration: 7}}); ok {
		t.Error("iteration 7 was accepted as the 1-shot eval record")
	}
}

// newGitFixtureRepo builds a one-commit git repository on master.
func newGitFixtureRepo(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	gitRun(t, root, "init", "-q", "-b", "master")
	gitRun(t, root, "config", "user.email", "test@example.com")
	gitRun(t, root, "config", "user.name", "Test")
	gitRun(t, root, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("fixture"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", ".")
	gitRun(t, root, "commit", "-q", "-m", "initial")
	return root
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_DATE=2026-07-01T00:00:00Z", "GIT_COMMITTER_DATE=2026-07-01T00:00:00Z")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func headSHA(t *testing.T, dir string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("rev-parse: %v", err)
	}
	return strings.TrimSpace(string(out))
}
