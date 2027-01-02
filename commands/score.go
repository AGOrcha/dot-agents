// Package commands hosts the `da` subcommands. score.go provides the
// outcome-scoring command tree: `da score run` to score every iteration log
// the project owns (the active log plus every eval run, as separate groups)
// and write sidecars, and `da score iteration|session` to render a persisted
// score back. The scoring rubric and persistence live in internal/scoring;
// log-folder discovery lives in score_log_sources.go; this file is
// presentation and CLI wiring only.
package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"

	"go.yaml.in/yaml/v3"

	wf "github.com/AGOrcha/dot-agents/commands/workflow"
	"github.com/AGOrcha/dot-agents/internal/eval/scoringbridge"
	"github.com/AGOrcha/dot-agents/internal/scoring"
	"github.com/spf13/cobra"
)

// scoredHookInterventionClasses are the only intervention_class values that
// contribute to the v1 `hook_outcomes` sub-score (R1.5 design D3 / D6). The
// CLI readback honours the same filter as
// `internal/scoring/signal_hook_outcomes.go`'s extractor so the rendered
// rule-id / sentinel-id sources cannot suggest a record voted when it did
// not. Adding a future class to the score is a deliberate edit there AND
// here.
var scoredHookInterventionClasses = map[string]bool{
	"prevent_before_action": true,
	"remediate_at_stop":     true,
}

// hookOutcomeSource is the readback projection of one scored hook-outcome
// sidecar record: enough to attribute the contribution row to its source
// (sentinel + rule), and to show which lifecycle point + result drove it.
// Transcript content is excluded by construction — only the fields named
// here are surfaced (R1.5 spec D2 / docs/OUTCOME_SCORING_RUBRIC.md "expose
// outcome source and rule identifiers without printing transcript contents").
type hookOutcomeSource struct {
	SentinelID        string `json:"sentinel_id" yaml:"sentinel_id"`
	RuleID            string `json:"rule_id" yaml:"rule_id"`
	Result            string `json:"result" yaml:"result"`
	LifecyclePoint    string `json:"lifecycle_point" yaml:"lifecycle_point"`
	InterventionClass string `json:"intervention_class" yaml:"intervention_class"`
	CorrelationID     string `json:"correlation_id,omitempty" yaml:"correlation_id,omitempty"`
}

// defaultIterLogDir is the active iter-log root, relative to the PROJECT ROOT,
// that the CLI assumes when --iter-log-dir is not passed. It is resolved
// against the root projectRootDir discovers (the enclosing git worktree), not
// against the process working directory: a bare relative path only resolves
// from the root itself, which is why `da score` used to miss the log when run
// from a subdirectory.
const defaultIterLogDir = ".agents/active/iteration-log"

// iterLogDirFlagName / iterLogDirFlagHelp are shared by every score subcommand
// that takes an --iter-log-dir override (run / iteration / session). Pulled
// to constants so the flag surface stays identical across subcommands and a
// single edit reaches all three.
const (
	iterLogDirFlagName = "iter-log-dir"
	iterLogDirFlagHelp = "Iteration-log directory (default: .agents/active/iteration-log)"
)

type scoreRunOpts struct {
	iterLogDir     string
	repoDir        string
	transcriptDirs []string
	noWrite        bool
}

// NewScoreCmd builds the `da score` command group.
func NewScoreCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "score",
		Short: "Compute and query agent-run outcome scores",
		Example: "  da score run\n" +
			"  da score iteration 7\n" +
			"  da --json score session <session-id>",
		Long: "Scores every iteration of an agent run against the versioned outcome-scoring rubric\n" +
			"(docs/OUTCOME_SCORING_RUBRIC.md) and renders the result.\n\n" +
			"A project owns two kinds of iteration log, and `da score` works on both without\n" +
			"being handed a path: the active orchestration log (.agents/active/iteration-log)\n" +
			"and one log per eval run (.agents/eval/runs/<run-id>/iteration-log). They are\n" +
			"scored and reported as separate groups — an eval run never enters the active\n" +
			"log's scores, sessions or sidecars.\n\n" +
			"`score run` recomputes per-iteration and per-session scores for every one of\n" +
			"those logs and writes them as sidecars (iter-N.score.yaml, session-<id>.score.yaml).\n" +
			"`score iteration <N>` renders a persisted sidecar from the ACTIVE log;\n" +
			"`score iteration <run-id>` renders an eval run's. `score session <id>` finds the\n" +
			"session in whichever log holds it.",
	}
	cmd.AddCommand(newScoreRunCmd())
	cmd.AddCommand(newScoreIterationCmd())
	cmd.AddCommand(newScoreSessionCmd())
	return cmd
}

func newScoreRunCmd() *cobra.Command {
	var opts scoreRunOpts
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Score every iteration log the project owns and write score sidecars",
		Long: "Scores the active iteration log and every eval run under .agents/eval/runs,\n" +
			"reported as separate groups. A damaged or half-written eval run is reported\n" +
			"and skipped without stopping the others.\n\n" +
			"--iter-log-dir narrows the run to one folder — the way to score a log outside\n" +
			"the project — and restores the single-log output and JSON shape exactly.",
		Example: "  da score run\n" +
			"  da score run --iter-log-dir /elsewhere/iteration-log\n" +
			"  da score run --transcript-dir ~/.claude/projects --transcript-dir ~/.codex/sessions",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runScoreRun(cmd.OutOrStdout(), opts)
		},
	}
	cmd.Flags().StringVar(&opts.iterLogDir, iterLogDirFlagName, "", iterLogDirFlagHelp)
	cmd.Flags().StringVar(&opts.repoDir, "repo-dir", "", "Repository root (default: current working directory)")
	cmd.Flags().StringSliceVar(&opts.transcriptDirs, "transcript-dir", nil, "Agent transcript root for token backfill (repeatable)")
	cmd.Flags().BoolVar(&opts.noWrite, "no-write", false, "Render the summary without writing sidecars")
	return cmd
}

func newScoreIterationCmd() *cobra.Command {
	var (
		iterLogDir     string
		recompute      bool
		repoDir        string
		transcriptDirs []string
	)
	cmd := &cobra.Command{
		Use:   "iteration <N|run-id>",
		Short: "Render a persisted per-iteration score (or recompute it via --recompute)",
		Long: "An integer addresses an iteration of the ACTIVE log. An eval run is addressed\n" +
			"by its run ID alone (`da score iteration <run-id>`), never by a path — every\n" +
			"eval run holds exactly iter-1, so a bare number must not silently pick one.\n\n" +
			"Default behavior renders the persisted iter-N.score.yaml sidecar — fast, no\n" +
			"git work, no transcript scan. Pass --recompute to score the iteration fresh\n" +
			"from the canonical iter-N.yaml + git topology + transcripts, write the new\n" +
			"sidecar, and render it. close-task uses --recompute for its default\n" +
			"score-recompute=current flow so only the just-closed iteration's sidecar\n" +
			"is rewritten — older sidecars are computed from immutable inputs and stay\n" +
			"valid until a RubricVersion bump.\n\n" +
			"With --iter-log-dir the argument must be an integer: an explicit folder is\n" +
			"scored as a plain iteration log, exactly as before.",
		Example: "  da score iteration 12\n" +
			"  da score iteration 12 --recompute\n" +
			"  da score iteration go-parse-config-20260612T101500Z-4f2a9c11",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runScoreIterationTarget(cmd.OutOrStdout(), args[0], scoreIterationOpts{
				iterLogDir:     iterLogDir,
				recompute:      recompute,
				repoDir:        repoDir,
				transcriptDirs: transcriptDirs,
			})
		},
	}
	cmd.Flags().StringVar(&iterLogDir, iterLogDirFlagName, "", iterLogDirFlagHelp)
	cmd.Flags().BoolVar(&recompute, "recompute", false, "Recompute the score from canonical inputs and rewrite the iter-N.score.yaml sidecar")
	cmd.Flags().StringVar(&repoDir, "repo-dir", "", "Repository root for git topology (default: current working directory; used only with --recompute)")
	cmd.Flags().StringSliceVar(&transcriptDirs, "transcript-dir", nil, "Agent transcript root for token backfill (repeatable; used only with --recompute)")
	return cmd
}

func newScoreSessionCmd() *cobra.Command {
	var iterLogDir string
	cmd := &cobra.Command{
		Use:   "session <session-id>",
		Short: "Render a persisted per-session score",
		Long: "Finds the session in whichever of the project's logs holds it: the active\n" +
			"log first, then each eval run. --iter-log-dir narrows the search to one\n" +
			"folder.",
		Example: "  da score session 0384c739\n" +
			"  da --json score session 0384c739",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if iterLogDir != "" {
				return runScoreSession(cmd.OutOrStdout(), iterLogDir, args[0])
			}
			return runScoreSessionInProject(cmd.OutOrStdout(), projectRootDir(), args[0])
		},
	}
	cmd.Flags().StringVar(&iterLogDir, iterLogDirFlagName, "", iterLogDirFlagHelp)
	return cmd
}

// resolveIterLogDir resolves the single log dir a subcommand works on: the
// explicit --iter-log-dir when given, otherwise the project's active log.
func resolveIterLogDir(explicit string) string {
	if explicit != "" {
		return explicit
	}
	return activeIterLogDir(projectRootDir())
}

// scoreIterationOpts carries `da score iteration`'s flags to its handler.
type scoreIterationOpts struct {
	iterLogDir     string
	recompute      bool
	repoDir        string
	transcriptDirs []string
}

// runScoreIterationTarget resolves what `da score iteration <arg>` addresses
// and dispatches to the render-or-recompute handler.
//
// An integer always means the active log (or the explicit --iter-log-dir
// folder). Anything else is an eval RUN ID: it is validated as a plain
// directory name inside .agents/eval/runs and resolved to that run's
// iteration-log — a path is never accepted as the argument.
func runScoreIterationTarget(out io.Writer, arg string, opts scoreIterationOpts) error {
	if opts.iterLogDir != "" {
		iter, err := strconv.Atoi(arg)
		if err != nil {
			return fmt.Errorf("iteration must be an integer when --%s is set: %w", iterLogDirFlagName, err)
		}
		return scoreIterationIn(out, opts.iterLogDir, iter, opts)
	}
	root := projectRootDir()
	if iter, err := strconv.Atoi(arg); err == nil {
		return scoreIterationIn(out, activeIterLogDir(root), iter, opts)
	}
	runDir, err := resolveEvalRunDir(root, arg)
	if err != nil {
		return err
	}
	if opts.recompute {
		return runScoreEvalRunRecompute(out, runDir)
	}
	return runScoreIteration(out, scoringbridge.IterationLogDir(runDir), scoringbridge.EvalIteration)
}

// scoreIterationIn renders or recomputes iteration n of a named iteration
// log. A recompute of one of this project's eval-run folders goes through
// the eval bridge — see scoreLogGroup — so naming the folder instead of the
// run ID cannot rewrite the sidecar with a different score.
func scoreIterationIn(out io.Writer, iterLogDir string, n int, opts scoreIterationOpts) error {
	if !opts.recompute {
		return runScoreIteration(out, iterLogDir, n)
	}
	if runID, ok := evalRunIDForLogDir(projectRootDir(), iterLogDir); ok {
		if n != scoringbridge.EvalIteration {
			return fmt.Errorf("eval run %s has only iteration %d", runID, scoringbridge.EvalIteration)
		}
		return runScoreEvalRunRecompute(out, filepath.Dir(iterLogDir))
	}
	return runScoreIterationRecompute(out, iterLogDir, opts.repoDir, n, opts.transcriptDirs)
}

// runScoreEvalRunRecompute re-scores an eval run through the eval bridge and
// rewrites its iter-1.score.yaml. The generic recompute path is deliberately
// NOT used here — see scoreEvalGroup.
func runScoreEvalRunRecompute(out io.Writer, runDir string) error {
	res, err := scoringbridge.RescoreRun(runDir)
	if err != nil {
		return fmt.Errorf("score iteration: %w", err)
	}
	path, err := scoring.WriteIterationScoreWithRecord(res.IterLogDir, res.Score, res.Record)
	if err != nil {
		return fmt.Errorf("score iteration: persist sidecar: %w", err)
	}
	ps := scoring.BuildPersistedScore(res.Score, res.Record)
	if Flags.JSON {
		return emitIterationScoreJSON(out, ps, res.IterLogDir)
	}
	renderIterationScoreWithHooks(out, ps, path, res.IterLogDir)
	return nil
}

// runScoreRun scores every iteration log in scope and (unless --no-write)
// persists per-iteration + per-session sidecars.
//
// With --iter-log-dir the scope is that one folder — the released
// single-log contract, output and JSON unchanged. Without it the scope is
// every log the PROJECT owns: the active orchestration log plus one group
// per eval run under .agents/eval/runs. The groups are scored, persisted and
// reported separately; an eval iteration never enters the active log's
// scores, sessions or sidecars (R4 spec invariant D4.6).
func runScoreRun(out io.Writer, opts scoreRunOpts) error {
	if opts.iterLogDir != "" {
		return runScoreSingleLog(out, opts, opts.iterLogDir)
	}
	root := projectRootDir()
	evals := discoverEvalRunLogs(root)
	if len(evals) == 0 {
		return runScoreSingleLog(out, opts, activeIterLogDir(root))
	}
	return runScoreProjectLogs(out, opts, activeIterLogDir(root), evals)
}

// runScoreSingleLog is the released one-folder path: score, persist, render,
// with the one-log output and JSON shape unchanged. It is what
// --iter-log-dir selects, and also what a project with no eval runs gets, so
// the common case renders exactly as before.
func runScoreSingleLog(out io.Writer, opts scoreRunOpts, iterLogDir string) error {
	group := scoreLogGroup(opts, iterLogDir)
	if group.err != nil {
		return fmt.Errorf("score run: %w", group.err)
	}
	if len(group.records) == 0 {
		fmt.Fprintf(out, "score: no iterations found in %s\n", iterLogDir)
		return nil
	}
	if Flags.JSON {
		return emitScoreRunJSON(out, scoring.DefaultRubric(), group.records, group.scores, group.sessions)
	}
	if !opts.noWrite {
		if err := persistScoredLog(group); err != nil {
			return fmt.Errorf("score run: %w", err)
		}
	}
	renderRunSummary(out, scoring.DefaultRubric(), group.records, group.scores, group.sessions,
		!opts.noWrite, iterLogDir)
	return nil
}

// scoreLogGroup scores ONE named iteration-log folder. A folder that is one
// of this project's eval runs is scored through the eval bridge however it
// was addressed — the same folder must not score differently depending on
// whether it was reached by run ID or by --iter-log-dir.
func scoreLogGroup(opts scoreRunOpts, iterLogDir string) scoredLog {
	if runID, ok := evalRunIDForLogDir(projectRootDir(), iterLogDir); ok {
		return scoreEvalGroup(evalRunLog{runID: runID, dir: iterLogDir})
	}
	return scoreActiveGroup(opts, iterLogDir)
}

// scoredLog is one scored iteration-log group. runID is empty for the active
// log. err is set when the folder could not be scored at all — a damaged or
// half-written eval run — which is reported per group and never aborts the
// sweep over the other groups.
type scoredLog struct {
	runID      string
	iterLogDir string
	records    []scoring.IterationRecord
	scores     []scoring.Score
	sessions   []scoring.SessionScore
	err        error
}

// runScoreProjectLogs scores the active log and every eval run as separate
// groups, then renders (or emits) them together.
func runScoreProjectLogs(out io.Writer, opts scoreRunOpts, activeDir string, evals []evalRunLog) error {
	active := scoreActiveGroup(opts, activeDir)
	groups := make([]scoredLog, 0, len(evals))
	for _, run := range evals {
		groups = append(groups, scoreEvalGroup(run))
	}
	if !opts.noWrite {
		persistScoredLogs(append([]scoredLog{active}, groups...))
	}
	if Flags.JSON {
		return emitProjectScoreJSON(out, active, groups)
	}
	renderProjectSummary(out, active, groups, !opts.noWrite)
	return nil
}

// scoreActiveGroup scores the active orchestration log through the generic
// pipeline (git topology + transcript backfill), the same way the single-log
// path does.
func scoreActiveGroup(opts scoreRunOpts, iterLogDir string) scoredLog {
	group := scoredLog{iterLogDir: iterLogDir}
	rubric := scoring.DefaultRubric()
	records, err := scoring.LoadIterationLog(iterLogDir)
	if err != nil {
		group.err = fmt.Errorf("load iteration log: %w", err)
		return group
	}
	group.records = records
	if len(records) == 0 {
		return group
	}
	sets, err := scoring.BuildSignalSets(iterLogDir, scoreRepoDir(opts.repoDir), opts.transcriptDirs...)
	if err != nil {
		group.err = fmt.Errorf("build signals: %w", err)
		return group
	}
	group.scores = rubric.ScoreAll(sets)
	group.sessions = scoring.AggregateSessions(rubric, records, group.scores)
	return group
}

// scoreEvalGroup re-scores one eval run THROUGH THE EVAL BRIDGE
// (scoringbridge.RescoreRun), not through the generic pipeline: the bridge
// supplies the eval substitutions — absent-by-construction git topology, the
// run dir as artifact root, native token telemetry — so a re-score equals the
// run's original score under an unchanged rubric. Running the generic path
// here would report a `landed` sub-score for the base commit the run was
// provisioned at and silently degrade the stored score.
func scoreEvalGroup(run evalRunLog) scoredLog {
	group := scoredLog{runID: run.runID, iterLogDir: run.dir}
	res, err := scoringbridge.RescoreRun(filepath.Dir(run.dir))
	if err != nil {
		group.err = err
		return group
	}
	group.records = []scoring.IterationRecord{res.Record}
	group.scores = []scoring.Score{res.Score}
	group.sessions = scoring.AggregateSessions(scoring.DefaultRubric(), group.records, group.scores)
	return group
}

// persistScoredLogs writes each group's sidecars into ITS OWN log dir. A
// group that failed to score has nothing to persist, and a persistence
// failure is recorded on the group rather than aborting the sweep — one
// unwritable eval run must not cost the others their scores.
func persistScoredLogs(groups []scoredLog) {
	for i := range groups {
		if groups[i].err != nil || len(groups[i].scores) == 0 {
			continue
		}
		groups[i].err = persistScoredLog(groups[i])
	}
}

// persistScoredLog writes one group's iteration and session sidecars.
func persistScoredLog(group scoredLog) error {
	for i, s := range group.scores {
		if _, err := scoring.WriteIterationScoreWithRecord(group.iterLogDir, s, group.records[i]); err != nil {
			return fmt.Errorf("persist iter-%d: %w", s.Iteration, err)
		}
	}
	if _, err := scoring.WriteSessionScores(group.iterLogDir, group.sessions); err != nil {
		return fmt.Errorf("persist sessions: %w", err)
	}
	return nil
}

// scoreRepoDir resolves the repository root used for git topology: the
// explicit --repo-dir, else the working directory.
//
// os.Getwd is effectively infallible on a working process — the canonical
// guidance is to let downstream surface a more useful error if the result is
// somehow empty (BuildSignalSets reports non-git, etc.). Treating the
// unreachable error branch as untestable noise was bloating the allowlist.
func scoreRepoDir(explicit string) string {
	if explicit != "" {
		return explicit
	}
	cwd, _ := os.Getwd()
	return cwd
}

// scoreRunJSON is the `da score run` JSON envelope. The top-level
// rubric_version / iterations / sessions keys are the released shape and
// always describe ONE log: the --iter-log-dir folder, or the project's active
// log. Eval runs are carried in their own `eval_runs` array — separate
// groups, never folded into the top-level totals (R4 invariant D4.6) — and
// the key is omitted entirely when the project has none, so a single-log
// payload is byte-for-byte what existing callers already parse.
type scoreRunJSON struct {
	RubricVersion string                   `json:"rubric_version"`
	Iterations    []scoring.PersistedScore `json:"iterations"`
	Sessions      []scoring.SessionScore   `json:"sessions"`
	EvalRuns      []evalRunScoreJSON       `json:"eval_runs,omitempty"`
}

// evalRunScoreJSON is one eval run's group inside [scoreRunJSON]. A run that
// could not be scored carries `error` and no scores — a damaged run is
// reported, not silently dropped.
type evalRunScoreJSON struct {
	RunID      string                   `json:"run_id"`
	IterLogDir string                   `json:"iter_log_dir"`
	Iterations []scoring.PersistedScore `json:"iterations,omitempty"`
	Sessions   []scoring.SessionScore   `json:"sessions,omitempty"`
	Error      string                   `json:"error,omitempty"`
}

func emitScoreRunJSON(out io.Writer, rubric scoring.Rubric, records []scoring.IterationRecord, scores []scoring.Score, sessions []scoring.SessionScore) error {
	return encodeJSON(out, scoreRunJSON{
		RubricVersion: rubric.Version,
		Iterations:    persistedScores(records, scores),
		Sessions:      sessions,
	})
}

// emitProjectScoreJSON renders the grouped payload: the active log at the
// released top-level keys, every eval run under `eval_runs`.
func emitProjectScoreJSON(out io.Writer, active scoredLog, evals []scoredLog) error {
	payload := scoreRunJSON{
		RubricVersion: scoring.RubricVersion,
		Iterations:    persistedScores(active.records, active.scores),
		Sessions:      active.sessions,
		EvalRuns:      make([]evalRunScoreJSON, 0, len(evals)),
	}
	for _, group := range evals {
		entry := evalRunScoreJSON{
			RunID:      group.runID,
			IterLogDir: group.iterLogDir,
			Iterations: persistedScores(group.records, group.scores),
			Sessions:   group.sessions,
		}
		if group.err != nil {
			entry.Error = group.err.Error()
		}
		payload.EvalRuns = append(payload.EvalRuns, entry)
	}
	return encodeJSON(out, payload)
}

// persistedScores projects a group's scores to their persisted shape, paired
// with the records they were computed from.
func persistedScores(records []scoring.IterationRecord, scores []scoring.Score) []scoring.PersistedScore {
	out := make([]scoring.PersistedScore, len(scores))
	for i, s := range scores {
		out[i] = scoring.BuildPersistedScore(s, records[i])
	}
	return out
}

// encodeJSON writes v as the indented JSON every score subcommand emits.
func encodeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// renderProjectSummary prints the active log's summary followed by one block
// per eval run, each with its own header so the two spaces stay visibly
// separate in the report.
func renderProjectSummary(out io.Writer, active scoredLog, evals []scoredLog, wrote bool) {
	renderGroup(out, active, wrote)
	for _, group := range evals {
		fmt.Fprintf(out, "\n--- eval run %s ---\n", group.runID)
		renderGroup(out, group, wrote)
	}
}

// renderGroup prints one group: its failure, its empty-log notice, or its
// summary table.
func renderGroup(out io.Writer, group scoredLog, wrote bool) {
	switch {
	case group.err != nil:
		fmt.Fprintf(out, "score: %s: %v\n", group.iterLogDir, group.err)
	case len(group.records) == 0:
		fmt.Fprintf(out, "score: no iterations found in %s\n", group.iterLogDir)
	default:
		renderRunSummary(out, scoring.DefaultRubric(), group.records, group.scores,
			group.sessions, wrote, group.iterLogDir)
	}
}

func renderRunSummary(out io.Writer, rubric scoring.Rubric, records []scoring.IterationRecord, scores []scoring.Score, sessions []scoring.SessionScore, wrote bool, iterLogDir string) {
	fmt.Fprintf(out, "Outcome scoring — rubric %s\n", rubric.Version)
	fmt.Fprintf(out, "Iterations: %d   Sessions: %d   Source: %s\n\n", len(records), len(sessions), iterLogDir)
	fmt.Fprintf(out, "%-6s  %-12s  %-9s  %-26s  %s\n", "ITER", "TASK", "SCORE", "BAND", "DATE")
	for i, s := range scores {
		rec := records[i]
		scoreCol := "-"
		if s.Scored {
			scoreCol = fmt.Sprintf("%.3f", s.Value)
		}
		fmt.Fprintf(out, "%-6d  %-12s  %-9s  %-26s  %s\n",
			s.Iteration, truncStr(rec.TaskID, 12), scoreCol, s.Band, rec.Date)
	}

	if len(sessions) > 0 {
		fmt.Fprintln(out)
		fmt.Fprintf(out, "%-40s  %-9s  %-11s  %s\n", "SESSION", "SCORE", "ITERS", "BAND")
		for _, ss := range sessions {
			scoreCol := "-"
			if ss.Scored {
				scoreCol = fmt.Sprintf("%.3f", ss.Value)
			}
			fmt.Fprintf(out, "%-40s  %-9s  %-11d  %s\n",
				truncStr(ss.SessionID, 40), scoreCol, len(ss.Iterations), ss.Band)
		}
	}
	if wrote {
		fmt.Fprintf(out, "\nWrote %d iter sidecars + %d session sidecars to %s\n", len(scores), len(sessions), iterLogDir)
	}
}

// runScoreIterationRecompute scores iteration N fresh from the canonical
// inputs, writes the iter-N.score.yaml sidecar, and renders the same view
// runScoreIteration produces. close-task --score-recompute=current is the
// primary caller; operators can also run it ad-hoc after a rubric bump.
//
// repoDir defaults to the cwd when empty (matching runScoreRun's contract)
// so headless invocations from the repo root do not need to set the flag.
func runScoreIterationRecompute(out io.Writer, iterLogDir, repoDir string, iter int, transcriptDirs []string) error {
	score, rec, err := scoring.ScoreIteration(iterLogDir, scoreRepoDir(repoDir), iter, transcriptDirs...)
	if err != nil {
		return fmt.Errorf("score iteration: %w", err)
	}
	path, err := scoring.WriteIterationScoreWithRecord(iterLogDir, score, rec)
	if err != nil {
		return fmt.Errorf("score iteration: persist sidecar: %w", err)
	}
	ps := scoring.BuildPersistedScore(score, rec)
	if Flags.JSON {
		return emitIterationScoreJSON(out, ps, iterLogDir)
	}
	renderIterationScoreWithHooks(out, ps, path, iterLogDir)
	return nil
}

// runScoreIteration reads the iter-N.score.yaml sidecar and renders it. A
// missing sidecar is the most common failure mode — point the user at the
// fix (`da score run`) rather than a stack trace.
func runScoreIteration(out io.Writer, iterLogDir string, iter int) error {
	path := scoring.IterationScorePath(iterLogDir, iter)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("no score sidecar for iteration %d at %s — run `da score run` first", iter, path)
		}
		return fmt.Errorf("read %s: %w", path, err)
	}
	var ps scoring.PersistedScore
	if err := yaml.Unmarshal(data, &ps); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	if Flags.JSON {
		return emitIterationScoreJSON(out, ps, iterLogDir)
	}
	renderIterationScoreWithHooks(out, ps, path, iterLogDir)
	return nil
}

// iterationScoreJSON is the `da score iteration` JSON envelope: the
// PersistedScore inline (so existing consumers keep the same top-level
// fields) plus an optional `hook_outcome_sources` array surfacing the
// scored-record attributions for the hook_outcomes signal. The array is
// omitted when the signal did not vote or no sidecar exists — matching
// the text renderer's gate (hookRowPresent + non-empty sources).
type iterationScoreJSON struct {
	scoring.PersistedScore
	HookOutcomeSources []hookOutcomeSource `json:"hook_outcome_sources,omitempty"`
}

// emitIterationScoreJSON renders ps as JSON with the hook-outcome attribution
// list attached when applicable. Splitting it out of the run paths keeps both
// callers (sidecar-read + recompute) emitting the same shape so a downstream
// consumer does not have to special-case which subcommand produced the file.
func emitIterationScoreJSON(out io.Writer, ps scoring.PersistedScore, iterLogDir string) error {
	payload := iterationScoreJSON{PersistedScore: ps}
	if hookRowPresent(ps) && iterLogDir != "" {
		payload.HookOutcomeSources = loadHookOutcomeSources(iterLogDir, ps.Iteration)
	}
	return encodeJSON(out, payload)
}

// renderIterationScoreWithHooks is the iteration renderer with an explicit
// hook-outcome sidecar directory. When iterLogDir is non-empty and the
// hook_outcomes signal contributed to ps, the renderer appends a
// "Hook outcome sources:" block listing the scored records' sentinel_id and
// rule_id (and lifecycle_point / result / intervention_class) so an operator
// can attribute the sub-score to a concrete gate firing. Missing or
// unreadable sidecars degrade silently — the breakdown table is the
// authoritative score view; the source list is augmentation.
func renderIterationScoreWithHooks(out io.Writer, ps scoring.PersistedScore, source, iterLogDir string) {
	scoreCol := "-"
	if ps.Scored {
		scoreCol = fmt.Sprintf("%.3f", ps.Value)
	}
	fmt.Fprintf(out, "Iteration %d   rubric %s   score %s   band %s\n",
		ps.Iteration, ps.RubricVersion, scoreCol, ps.Band)
	if ps.LinkedTracesToOutcomes {
		fmt.Fprintln(out, "linked_traces_to_outcomes: yes (derived)")
	}
	fmt.Fprintln(out)
	fmt.Fprintf(out, "%-22s  %-7s  %-8s  %-8s  %-8s  %s\n",
		"SIGNAL", "PRESENT", "SUBSCORE", "WEIGHT", "CONTRIB", "DETAIL")
	for _, row := range ps.Breakdown {
		present := "no"
		sub := "-"
		weight := fmt.Sprintf("%.3f", row.NominalWeight)
		contrib := "-"
		if row.Present {
			present = "yes"
			sub = fmt.Sprintf("%.3f", row.SubScore)
			weight = fmt.Sprintf("%.3f", row.EffectiveWeight)
			contrib = fmt.Sprintf("%.3f", row.Contribution)
		}
		fmt.Fprintf(out, "%-22s  %-7s  %-8s  %-8s  %-8s  %s\n",
			string(row.Signal), present, sub, weight, contrib, truncStr(row.Detail, 60))
	}
	if hookRowPresent(ps) && iterLogDir != "" {
		if sources := loadHookOutcomeSources(iterLogDir, ps.Iteration); len(sources) > 0 {
			renderHookOutcomeSources(out, sources)
		}
	}
	fmt.Fprintf(out, "\nSource: %s\n", source)
}

// hookRowPresent reports whether the persisted score has a present
// hook_outcomes breakdown row — the gate that decides whether to read and
// render the sidecar source list. A row that is absent (sidecar missing,
// no scored records) does not vote and has no sources to surface.
func hookRowPresent(ps scoring.PersistedScore) bool {
	for _, row := range ps.Breakdown {
		if row.Signal == scoring.SignalHookOutcomes && row.Present {
			return true
		}
	}
	return false
}

// loadHookOutcomeSources reads iter-N.hook-outcomes.yaml and projects the
// scored records to the [hookOutcomeSource] readback shape. The filter
// matches `internal/scoring/signal_hook_outcomes.go`'s
// `filterScoredHookOutcomes` (only `prevent_before_action` and
// `remediate_at_stop` vote in v1) so the rendered list and the sub-score
// row agree on what was scored. A missing or malformed sidecar returns nil
// — readback is best-effort augmentation, not a hard contract.
//
// Output is sorted by (rule_id, sentinel_id) for deterministic rendering
// and stable test diffs; the on-disk record order is append-time and not
// meaningful for explainability.
func loadHookOutcomeSources(iterLogDir string, iter int) []hookOutcomeSource {
	path := filepath.Join(iterLogDir, fmt.Sprintf("iter-%d.hook-outcomes.yaml", iter))
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var sc wf.HookOutcomeSidecar
	if err := yaml.Unmarshal(data, &sc); err != nil {
		return nil
	}
	out := make([]hookOutcomeSource, 0, len(sc.Records))
	for _, r := range sc.Records {
		if !scoredHookInterventionClasses[r.InterventionClass] {
			continue
		}
		out = append(out, hookOutcomeSource{
			SentinelID:        r.SentinelID,
			RuleID:            r.RuleID,
			Result:            r.Result,
			LifecyclePoint:    r.LifecyclePoint,
			InterventionClass: r.InterventionClass,
			CorrelationID:     r.CorrelationID,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].RuleID != out[j].RuleID {
			return out[i].RuleID < out[j].RuleID
		}
		return out[i].SentinelID < out[j].SentinelID
	})
	return out
}

// renderHookOutcomeSources prints the per-record attribution block under the
// breakdown table. The columns are deliberately minimal — sentinel_id and
// rule_id are the readback contract (R1.5 spec D2 + OUTCOME_SCORING_RUBRIC.md);
// lifecycle_point + result are the immediate "why this row scored what it
// scored" context. No transcript content is loaded or printed.
func renderHookOutcomeSources(out io.Writer, sources []hookOutcomeSource) {
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Hook outcome sources:")
	fmt.Fprintf(out, "  %-40s  %-32s  %-22s  %-10s  %s\n",
		"RULE_ID", "SENTINEL_ID", "LIFECYCLE", "RESULT", "INTERVENTION")
	for _, s := range sources {
		fmt.Fprintf(out, "  %-40s  %-32s  %-22s  %-10s  %s\n",
			truncStr(s.RuleID, 40),
			truncStr(s.SentinelID, 32),
			truncStr(s.LifecyclePoint, 22),
			truncStr(s.Result, 10),
			s.InterventionClass)
	}
}

func runScoreSession(out io.Writer, iterLogDir, sessionID string) error {
	path, err := scoring.SessionScorePath(iterLogDir, sessionID)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("no session sidecar for %s at %s — run `da score run` first", sessionID, path)
		}
		return fmt.Errorf("read %s: %w", path, err)
	}
	var ss scoring.SessionScore
	if err := yaml.Unmarshal(data, &ss); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	if Flags.JSON {
		return encodeJSON(out, ss)
	}
	renderSessionScore(out, ss, path)
	return nil
}

// runScoreSessionInProject renders a session score from whichever of the
// project's logs holds it, searching the active log first and then each eval
// run. Precedence is deliberate and fixed: a session id that exists in both
// spaces resolves to the REAL work, and the rendered "Source:" line names the
// log it came from. The remaining matches are listed under the render so a
// duplicate id is visible rather than silently shadowed.
func runScoreSessionInProject(out io.Writer, root, sessionID string) error {
	dirs := []string{activeIterLogDir(root)}
	labels := map[string]string{}
	for _, run := range discoverEvalRunLogs(root) {
		dirs = append(dirs, run.dir)
		labels[run.dir] = "eval run " + run.runID
	}
	matches, err := sessionSidecarMatches(dirs, sessionID)
	if err != nil {
		return err
	}
	if len(matches) == 0 {
		return fmt.Errorf("no session sidecar for %s in %s or %d eval run(s) — run `da score run` first",
			sessionID, dirs[0], len(dirs)-1)
	}
	if err := runScoreSession(out, matches[0], sessionID); err != nil {
		return err
	}
	renderOtherSessionLogs(out, matches[1:], labels)
	return nil
}

// sessionSidecarMatches returns, in search order, the log dirs that hold a
// session-<id>.score.yaml. An unaddressable session id (the empty one) is an
// error from scoring.SessionScorePath, surfaced unchanged so the single-log
// and project-wide paths report it identically.
func sessionSidecarMatches(dirs []string, sessionID string) ([]string, error) {
	matches := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		path, err := scoring.SessionScorePath(dir, sessionID)
		if err != nil {
			return nil, err
		}
		if _, statErr := os.Stat(path); statErr == nil {
			matches = append(matches, dir)
		}
	}
	return matches, nil
}

// renderOtherSessionLogs names the additional logs that carry the same
// session id. JSON output stays the bare SessionScore the released shape
// promises, so the note is text-mode only.
func renderOtherSessionLogs(out io.Writer, others []string, labels map[string]string) {
	if len(others) == 0 || Flags.JSON {
		return
	}
	fmt.Fprintln(out, "\nAlso present in:")
	for _, dir := range others {
		fmt.Fprintf(out, "  %s (%s)\n", labels[dir], dir)
	}
}

func renderSessionScore(out io.Writer, ss scoring.SessionScore, source string) {
	scoreCol := "-"
	if ss.Scored {
		scoreCol = fmt.Sprintf("%.3f", ss.Value)
	}
	fmt.Fprintf(out, "Session %s   rubric %s   score %s   band %s\n",
		ss.SessionID, ss.RubricVersion, scoreCol, ss.Band)
	fmt.Fprintf(out, "Iterations: %d\n\n", len(ss.PerIteration))
	fmt.Fprintf(out, "%-6s  %-9s  %s\n", "ITER", "SCORE", "BAND")
	for _, r := range ss.PerIteration {
		v := "-"
		if r.Scored {
			v = fmt.Sprintf("%.3f", r.Value)
		}
		fmt.Fprintf(out, "%-6d  %-9s  %s\n", r.Iteration, v, r.Band)
	}
	fmt.Fprintf(out, "\nSource: %s\n", source)
}

// truncStr crops s to width, appending an ellipsis when it had to truncate.
// Padding is the caller's job (fmt verbs handle it).
func truncStr(s string, width int) string {
	if width <= 0 || len(s) <= width {
		return s
	}
	if width <= 3 {
		return s[:width]
	}
	return s[:width-3] + "..."
}
