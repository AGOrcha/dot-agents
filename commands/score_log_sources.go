// score_log_sources.go resolves WHICH iteration-log folders `da score` works
// on when the operator names none. A project owns two kinds of log:
//
//   - the active orchestration log, .agents/active/iteration-log — real work;
//   - one log per eval run, .agents/eval/runs/<run-id>/iteration-log — each
//     holding exactly iter-1 (R4 spec OQ2, 1-shot scoring).
//
// The two are scored and reported as SEPARATE groups and never merged: R4 spec
// invariant D4.6 (see internal/eval/scoringbridge/doc.go) forbids eval
// iterations from reaching the active log's scores, totals, aggregates or
// sidecars. This file only discovers and validates folders; the scoring and
// rendering live in score.go.
package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/AGOrcha/dot-agents/internal/eval/scoringbridge"
	"github.com/AGOrcha/dot-agents/internal/eval/store"
	"github.com/go-git/go-git/v6"
)

// evalRunLog is one eval run's iteration-log folder: the run ID an operator
// names it by (`da score iteration <run-id>`) and the resolved log dir.
type evalRunLog struct {
	runID string
	dir   string
}

// projectRootDir returns the project root `da score` discovers log folders
// under: the git worktree root at or above the working directory. DetectDotGit
// is the same resolution `da workflow commit` and `da worktree` use, so a
// score invoked from any subdirectory finds the project's logs — the
// repo-relative default path alone does not, because it is resolved against
// the process working directory.
//
// A working directory outside any git repository has no project root to find;
// it falls back to the working directory itself, which is the pre-existing
// repo-relative behaviour.
func projectRootDir() string {
	// os.Getwd is effectively infallible on a live process — the same
	// guidance runScoreRun follows for its repo-dir fallback.
	cwd, _ := os.Getwd()
	repo, err := git.PlainOpenWithOptions(cwd, &git.PlainOpenOptions{DetectDotGit: true})
	if err != nil {
		return cwd
	}
	return worktreeRootOrCwd(repo, cwd)
}

// worktreeRootOrCwd returns repo's worktree root, falling back to cwd for a
// bare repository (which has no working tree to hold a .agents directory). It
// is split from projectRootDir so that branch is testable with an explicit
// bare-repository handle, the way commands/worktree does it.
func worktreeRootOrCwd(repo *git.Repository, cwd string) string {
	wt, err := repo.Worktree()
	if err != nil {
		return cwd
	}
	return wt.Filesystem().Root()
}

// activeIterLogDir returns the active orchestration log dir under root — the
// resolved form of defaultIterLogDir, which names the same path relative to
// the project root.
func activeIterLogDir(root string) string {
	return filepath.Join(root, defaultIterLogDir)
}

// discoverEvalRunLogs lists the eval runs under root that have reached the
// score stage, most-recent-first ordering being irrelevant here: os.ReadDir
// orders by name, which makes the score report deterministic.
//
// A run directory with no iteration-log yet is IN FLIGHT, not damaged — the
// sandbox creates the run dir before the score stage writes into it — so it is
// skipped silently, the way `da eval ls` skips a run with no sidecar. A run
// whose iteration-log exists but is empty or unreadable IS damaged: it is
// returned here and fails (and is reported) at scoring time, without stopping
// the other runs. Entries that are not plain directories inside the runs root
// — files, and symlinks, whose DirEntry is not a directory — are skipped.
func discoverEvalRunLogs(root string) []evalRunLog {
	runsRoot := store.RunsRoot(root)
	entries, err := os.ReadDir(runsRoot)
	if err != nil {
		return nil
	}
	runs := make([]evalRunLog, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || store.ValidateRunID(entry.Name()) != nil {
			continue
		}
		dir := scoringbridge.IterationLogDir(filepath.Join(runsRoot, entry.Name()))
		if info, statErr := os.Stat(dir); statErr != nil || !info.IsDir() {
			continue
		}
		runs = append(runs, evalRunLog{runID: entry.Name(), dir: dir})
	}
	return runs
}

// resolveEvalRunDir turns an operator-supplied run ID into the run directory
// under root's runs root, rejecting anything that is not a plain directory
// name sitting directly inside it:
//
//   - a separator, a ".." segment or an empty ID (store.ValidateRunID);
//   - a symlinked run dir that resolves outside the runs root.
//
// Both sides of the containment check are symlink-resolved, so the comparison
// holds on macOS (/var → /private/var) as well as on a deliberately planted
// escape link.
func resolveEvalRunDir(root, runID string) (string, error) {
	if err := store.ValidateRunID(runID); err != nil {
		return "", fmt.Errorf("eval run %q: %w", runID, err)
	}
	runsRoot, err := filepath.EvalSymlinks(store.RunsRoot(root))
	if err != nil {
		return "", fmt.Errorf("eval run %q: no eval runs under %s", runID, store.RunsRoot(root))
	}
	dir, err := filepath.EvalSymlinks(filepath.Join(runsRoot, runID))
	if err != nil {
		return "", fmt.Errorf("eval run %q not found under %s", runID, runsRoot)
	}
	if !withinDir(runsRoot, dir) {
		return "", fmt.Errorf("eval run %q resolves outside %s", runID, runsRoot)
	}
	return dir, nil
}

// evalRunIDForLogDir reports the run ID when iterLogDir IS one of this
// project's eval-run iteration-log folders — that is,
// <root>/.agents/eval/runs/<run-id>/iteration-log.
//
// An explicit --iter-log-dir is the released way to name a folder, and a
// folder must score the same however it is addressed: an eval run named this
// way is still scored through the eval bridge, never through the generic
// pipeline that would credit it with a `landed` signal for the base commit
// its sandbox was provisioned at. Folders outside the project's runs root —
// the flag's purpose — are not eval runs and answer false.
func evalRunIDForLogDir(root, iterLogDir string) (string, bool) {
	runsRoot, err := filepath.EvalSymlinks(store.RunsRoot(root))
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(iterLogDir)
	if err != nil {
		return "", false
	}
	runDir := filepath.Dir(resolved)
	if resolved != scoringbridge.IterationLogDir(runDir) || filepath.Dir(runDir) != runsRoot {
		return "", false
	}
	return filepath.Base(runDir), true
}

// withinDir reports whether path is dir itself or lies beneath it. Both
// arguments are cleaned, symlink-resolved paths, so a prefix test is exact.
func withinDir(dir, path string) bool {
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}
