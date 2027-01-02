package kg

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AGOrcha/dot-agents/internal/graphstore"
	"github.com/AGOrcha/dot-agents/internal/journal"
	"github.com/AGOrcha/dot-agents/internal/ui"
	"github.com/spf13/cobra"
	"golang.org/x/sys/execabs"
)

// ── Command registration ──────────────────────────────────────────────────────

func commandJSON(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	v, err := cmd.Flags().GetBool("json")
	return err == nil && v
}

const warmStoreOpenErrFmt = "open warm store: %w"

// noRecurseSubmodulesFlag opts a build out of indexing the repository's member
// repositories — gitlink submodules and plain nested checkouts alike. It
// exists so the exclusion is a deliberate, visible choice — the default
// indexes them, because a workspace build that quietly covered the root alone
// is the defect this flag's absence used to be.
const noRecurseSubmodulesFlag = "no-recurse-submodules"

// incompleteGraphTitle heads every warning about a graph that is missing a
// repository root. One spelling so build, update, and the readiness gate all
// name the same condition.
const incompleteGraphTitle = "Code graph is incomplete"

// ── Phase 6C: kg sync ─────────────────────────────────────────────────────────

// runKGSync is a thin wrapper: git pull (or push) followed by kg lint.
// It does not implement a custom sync protocol — git provides the transport.
//
// Cobra wires this via `RunE: runKGSync` (no Deps); the body delegates to
// runKGSyncIO so tests can drive the post-pull lint-error branch with a
// fakeKGIO that fault-injects the lint's underlying ReadDir.
func runKGSync(cmd *cobra.Command, args []string) error {
	return runKGSyncIO(stdKGIO{}, cmd, args)
}

// runKGSyncIO is the threaded implementation of runKGSync. Production wires
// stdKGIO{} via runKGSync; tests construct a fakeKGIO and call this directly.
func runKGSyncIO(io kgIO, cmd *cobra.Command, _ []string) error {
	home := kgHome()
	if _, err := os.Stat(kgConfigPath()); os.IsNotExist(err) {
		return fmt.Errorf("knowledge graph not initialized at %s: run 'da kg setup' first", home)
	}

	push, _ := cmd.Flags().GetBool("push")

	// kg sync moves a git remote and is not locally snapshot-recoverable, so it
	// is journaled fully (KGSyncObserved). ok flips true the moment the git op
	// lands; a post-pull lint error is reported to the operator but does not undo
	// the pull, so it still records success (mirrors p3a's ok-after-mutation).
	repoPath := crgRepoRoot()
	input := &journal.KGSyncInput{Push: push}
	observed := &journal.KGSyncObserved{}
	ok := false
	defer func() { journalKG(repoPath, journal.CmdKGSync, input, observed, ok) }()

	// `-c maintenance.auto=false -c gc.auto=0`: git would otherwise spawn a
	// DETACHED `git maintenance run --auto` that inherits this process's
	// stdout and outlives the pull. A backgrounded grandchild holding the
	// CLI's output handle keeps a caller that reads that handle waiting long
	// after `da kg sync` has returned.
	subcommand := "pull"
	if push {
		subcommand = "push"
	}
	gitArgs := []string{
		"-c", "maintenance.auto=false", "-c", "gc.auto=0",
		"-C", home, subcommand,
	}

	ui.Info(fmt.Sprintf("Running git %s in %s ...", subcommand, home))
	gitCmd := execabs.Command("git", gitArgs...)
	gitCmd.Stdout = os.Stdout
	gitCmd.Stderr = os.Stderr
	if err := gitCmd.Run(); err != nil {
		return fmt.Errorf("git %s failed: %w", subcommand, err)
	}

	if push {
		observed.PushStatus = "ok"
		ok = true
		ui.Success("Graph pushed.")
		return nil
	}
	observed.PullStatus = "ok"
	ok = true

	// After pull, run lint to surface any content drift
	ui.Info("Running kg lint after pull ...")
	report, err := runGraphLint(io, home)
	if err != nil {
		return fmt.Errorf("lint after sync: %w", err)
	}

	if report.ErrorCount > 0 || report.WarnCount > 0 {
		ui.InfoBox(
			fmt.Sprintf("Sync complete — lint found issues (%d errors, %d warnings)", report.ErrorCount, report.WarnCount),
			"Run 'da kg lint' for details",
		)
	} else {
		ui.Success(fmt.Sprintf("Sync complete — graph is clean (%d notes)", len(report.Results)+report.InfoCount))
	}
	return nil
}

// ── Phase B: CRG code-graph commands ─────────────────────────────────────────

// crgRepoRoot returns the nearest git repo root above the cwd, falling back to cwd.
func crgRepoRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return "."
	}
	cur := dir
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return dir
}

func runKGBuild(cmd *cobra.Command, _ []string) error {
	root, _ := cmd.Flags().GetString("repo")
	if root == "" {
		root = crgRepoRoot()
	}

	// KG decision event: record the build outcome + resulting graph counts
	// (KGDecisionObserved), never node/edge bodies (D4). repoPath is the graphed
	// repo itself.
	input := &journal.KGDecisionInput{Repo: root}
	observed := &journal.KGDecisionObserved{}
	ok := false
	defer func() { journalKG(root, journal.CmdKGBuild, input, observed, ok) }()

	provider, release, err := codeGraphProvider(root)
	if err != nil {
		return err
	}
	defer release()
	if !commandJSON(cmd) {
		ui.Info(fmt.Sprintf("Building code graph for %s ...", root))
	}
	report, err := provider.BuildReport(graphstore.BuildOptions{
		Postprocess:       postprocessLevelFromFlags(cmd),
		RecurseSubmodules: recurseSubmodulesFromFlags(cmd),
	})
	if err != nil {
		return err
	}
	observed.Outcome = report.BuildType
	status := recordGraphCounts(provider, observed)
	ok = true
	if commandJSON(cmd) {
		return printJSON(report)
	}
	reportGraphOperation("Code graph build status", report.Summary, status)
	return nil
}

// postprocessLevelFromFlags maps the CLI's two skip flags onto upstream's
// post-processing level, exactly as upstream's own `build`/`update` commands
// do: --skip-postprocess wins over --skip-flows.
func postprocessLevelFromFlags(cmd *cobra.Command) string {
	if skip, _ := cmd.Flags().GetBool("skip-postprocess"); skip {
		return graphstore.PostprocessNone
	}
	if skip, _ := cmd.Flags().GetBool("skip-flows"); skip {
		return graphstore.PostprocessMinimal
	}
	return graphstore.PostprocessFull
}

// recurseSubmodulesFromFlags resolves the CLI's --no-recurse-submodules
// opt-out into the backends' tri-state option.
//
// A command that registers the flag always answers EXPLICITLY — recurse
// unless the operator opted out — because at the CLI the absence of the flag
// is itself an answer, and leaving it unset would hand the decision to
// CRG_RECURSE_SUBMODULES, whose upstream default is to skip member
// repositories. A command that does not register the flag at all has no
// answer to give and leaves the tri-state unset.
func recurseSubmodulesFromFlags(cmd *cobra.Command) *bool {
	no, err := cmd.Flags().GetBool(noRecurseSubmodulesFlag)
	if err != nil {
		return nil
	}
	return new(!no)
}

// recordGraphCounts reads the resulting graph status onto the decision event
// and returns it for display. Upstream's operation result carries no status
// block, so the counts come from a follow-up read; it is best-effort, because
// the operation itself already landed.
func recordGraphCounts(provider graphstore.CodeGraphProvider, observed *journal.KGDecisionObserved) *graphstore.CRGStatus {
	status, err := provider.Status()
	if err != nil {
		return nil
	}
	setDecisionGraphCounts(observed, status)
	return status
}

// reportGraphOperation prints a build/update result, escalating the box when
// the resulting graph is not actually usable.
func reportGraphOperation(title, summary string, status *graphstore.CRGStatus) {
	switch {
	case status == nil:
		ui.InfoBox(title, summary)
	case status.Ready:
		ui.SuccessBox(summary)
	case status.State == graphstore.CRGReadinessIncomplete:
		// The summary reports what the operation did; the readiness message
		// is the only place the missing roots are named, so it is carried
		// into the box rather than left for a follow-up `code-status`.
		ui.WarnBox(incompleteGraphTitle, summary+"\n"+status.Message)
	case status.State == graphstore.CRGReadinessBusyOrLocked:
		ui.WarnBox("Code graph is busy or locked", summary)
	case status.State == graphstore.CRGReadinessUnbuilt:
		ui.InfoBox("Code graph remains unbuilt", summary)
	default:
		ui.InfoBox(title, summary)
	}
}

// printJSON writes one indented JSON document to stdout.
func printJSON(value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(data))
	return nil
}

// setDecisionGraphCounts copies the post-operation node/edge/file counts from a
// CRG status onto a KG decision-event observed payload (pointer fields so an
// absent status omits them). It records counts only — never node/edge bodies (D4).
func setDecisionGraphCounts(observed *journal.KGDecisionObserved, status *graphstore.CRGStatus) {
	if status == nil {
		return
	}
	nodes, edges, files := status.Nodes, status.Edges, status.Files
	observed.Nodes = &nodes
	observed.Edges = &edges
	observed.Files = &files
}

func runKGUpdate(cmd *cobra.Command, _ []string) error {
	root, _ := cmd.Flags().GetString("repo")
	if root == "" {
		root = crgRepoRoot()
	}
	// The selected backend's tooling is an optional dependency. The kg-native
	// backend is always present, but the crg-bridge rollback path needs the
	// Python `code-review-graph` CLI installed; when it isn't, degrade
	// gracefully (exit 0) instead of erroring — the graph-update post_tool_use
	// hook runs on every edit and must not fail the session.
	provider, release, err := codeGraphProvider(root)
	if err != nil {
		if !codeGraphUnavailable(err) {
			return err
		}
		if !commandJSON(cmd) {
			ui.Info("code graph backend not installed; skipping code graph update")
		}
		return nil
	}
	defer release()

	base, _ := cmd.Flags().GetString("base")

	// Journal only once we know the backend is usable (the graceful no-op above
	// mutates nothing). Decision event: outcome + graph counts, never bodies (D4).
	input := &journal.KGDecisionInput{Repo: root, Base: base}
	observed := &journal.KGDecisionObserved{}
	ok := false
	defer func() { journalKG(root, journal.CmdKGUpdate, input, observed, ok) }()

	if !commandJSON(cmd) {
		ui.Info(fmt.Sprintf("Updating code graph for %s ...", root))
	}
	// An empty base means "resolve automatically" — the commit the graph was
	// last built at — which is what reconciles a multi-commit pull in one
	// update. BaseSet stays false so that remains the meaning.
	report, err := provider.UpdateReport(graphstore.UpdateOptions{
		Base:        base,
		Postprocess: postprocessLevelFromFlags(cmd),
	})
	if err != nil {
		return err
	}
	observed.Outcome = report.BuildType
	status := recordGraphCounts(provider, observed)
	ok = true
	if commandJSON(cmd) {
		return printJSON(report)
	}
	if report.FilesUpdated != nil && *report.FilesUpdated == 0 {
		ui.InfoBox("No code diff to update", report.Summary)
		return nil
	}
	warnIncompleteWorkspace(status)
	reportGraphOperation("Code graph update status", report.Summary, status)
	return nil
}

func runKGCodeStatus(deps Deps, cmd *cobra.Command, _ []string) error {
	root, _ := cmd.Flags().GetString("repo")
	if root == "" {
		root = crgRepoRoot()
	}
	status, err := crgBridgeStatus(root)
	if err != nil {
		return err
	}
	if commandJSON(cmd) {
		data, _ := json.MarshalIndent(status, "", "  ")
		fmt.Println(string(data))
		return nil
	}
	ui.Header(fmt.Sprintf("Code Graph Status  [%s]", strings.ToUpper(status.State)))
	ui.Info(fmt.Sprintf("  Nodes:        %d", status.Nodes))
	ui.Info(fmt.Sprintf("  Edges:        %d", status.Edges))
	ui.Info(fmt.Sprintf("  Files:        %d", status.Files))
	ui.Info(fmt.Sprintf("  Languages:    %s", strings.Join(status.Languages, ", ")))
	ui.Info(fmt.Sprintf("  Last updated: %s", status.LastUpdatedOrNever()))
	if status.BuiltOnBranch != nil {
		ui.Info(fmt.Sprintf("  Built on:     %s", *status.BuiltOnBranch))
	}
	if status.BuiltAtCommit != nil && status.CurrentBranch != nil &&
		status.BuiltOnBranch != nil && *status.BuiltOnBranch != *status.CurrentBranch {
		ui.Warn(fmt.Sprintf("  Graph was built on %q but the working copy is on %q; rebuild it.",
			*status.BuiltOnBranch, *status.CurrentBranch))
	}
	if status.Message != "" {
		ui.Info(fmt.Sprintf("  State:        %s", status.Message))
	}
	printRootBreakdown(status.Roots)
	return nil
}

// warnIncompleteWorkspace reports, after an incremental update, that the graph
// is missing a root — and that an incremental update never refreshes member
// roots even when they are present, so the operator knows a full build is the
// only way to pick their changes up.
func warnIncompleteWorkspace(status *graphstore.CRGStatus) {
	if status == nil {
		return
	}
	if status.State == graphstore.CRGReadinessIncomplete {
		ui.WarnBox(incompleteGraphTitle, status.Message)
		return
	}
	if len(status.Roots) > 1 {
		ui.Info("Note: an incremental update covers the workspace root only — run 'da kg build' to refresh member repository roots.")
	}
}

// printRootBreakdown renders the per-repository row attribution so an operator
// can see at a glance which roots the counts above actually cover — the
// workspace root and every member repository, indexed or not, each named with
// the kind that found it.
func printRootBreakdown(roots []graphstore.RootStatus) {
	if len(roots) == 0 {
		return
	}
	ui.Info("  Roots:")
	for _, r := range roots {
		label := fmt.Sprintf("%s (%s)", r.Path, r.Kind)
		if r.Indexed {
			ui.Info(fmt.Sprintf("    %-40s %d nodes, %d files", label, r.Nodes, r.Files))
			continue
		}
		ui.Info(fmt.Sprintf("    %-40s NOT INDEXED — %s", label, r.Note))
	}
}

// crgStatusState returns the selected backend's readiness state string.
// If status cannot be determined (e.g. the bridge rollback path is selected and
// its CLI is not installed), "unknown" is returned.
func crgStatusState(root string) string {
	status, err := crgBridgeStatus(root)
	if err != nil || status == nil {
		return "unknown"
	}
	return status.State
}

// crgBridgeStatus is the single status seam every readiness check goes through.
// It opens the configured backend — kg-native by default, the Python bridge
// when `kg.graph_backend` selects the crg-bridge family — and returns its
// Status(). Tests substitute it to inject a real-error response (a live
// Status() never returns a non-nil error today, but callers must not silently
// swallow one if that changes).
var crgBridgeStatus = func(root string) (*graphstore.CRGStatus, error) {
	provider, release, err := codeGraphProvider(root)
	if err != nil {
		if codeGraphUnavailable(err) {
			// Backend tooling absent is a readiness fact, not a fault: report it
			// the way the bridge's missing-database branch did.
			return &graphstore.CRGStatus{
				Languages: []string{},
				State:     graphstore.CRGReadinessUnbuilt,
				VCS:       graphstore.DetectVCS(root),
				Message:   err.Error(),
			}, nil
		}
		return nil, err
	}
	defer release()
	return provider.Status()
}

// checkCRGReadiness calls Status() and emits warnings for unbuilt/busy states.
// When requireGraph is true and the graph is not ready, an error is returned.
func checkCRGReadiness(root string, requireGraph bool) error {
	status, err := crgBridgeStatus(root)
	if err != nil {
		// Status() failed — this is a REAL error (permission/db/I-O fault), not
		// "CRG not installed" (that case is reported via status.State/Message
		// with a nil error, handled below). Warn, and — critically — do not let
		// --require-graph silently pass when readiness could not be determined.
		ui.WarnBox("Code graph status unavailable", fmt.Sprintf("could not determine code graph readiness: %v", err))
		if requireGraph {
			return fmt.Errorf("code graph readiness unknown: %w", err)
		}
		return nil
	}
	switch status.State {
	case graphstore.CRGReadinessUnbuilt:
		ui.WarnBox("Code graph not built", "Run 'kg build' first — results will be empty or incomplete.")
		if requireGraph {
			return fmt.Errorf("code graph is not built")
		}
	case graphstore.CRGReadinessBusyOrLocked:
		ui.WarnBox("Code graph is busy or locked", "Wait for concurrent operation to finish and retry.")
		if requireGraph {
			return fmt.Errorf("code graph is busy or locked")
		}
	case graphstore.CRGReadinessIncomplete:
		// The graph has rows but is missing a repository root that exists in
		// the checkout. Results are not empty — they are silently partial,
		// which is the harder failure to notice, so it is never a bare warning
		// under --require-graph.
		ui.WarnBox(incompleteGraphTitle, status.Message)
		if requireGraph {
			return fmt.Errorf("code graph is incomplete: %s", status.Message)
		}
	}
	return nil
}

// kgImpactJSONOutput is the JSON wrapper for kg impact output, adding graph_state.
type kgImpactJSONOutput struct {
	GraphState string `json:"graph_state"`
	*graphstore.CRGImpactResult
}

// kgChangesJSONOutput is the JSON wrapper for kg changes output, adding graph_state.
type kgChangesJSONOutput struct {
	GraphState string `json:"graph_state"`
	*graphstore.CRGChangeReport
}

func runKGImpact(deps Deps, cmd *cobra.Command, args []string) error {
	root, _ := cmd.Flags().GetString("repo")
	if root == "" {
		root = crgRepoRoot()
	}
	base, _ := cmd.Flags().GetString("base")
	maxDepth, _ := cmd.Flags().GetInt("depth")
	maxResults, _ := cmd.Flags().GetInt("limit")
	requireGraph, _ := cmd.Flags().GetBool("require-graph")

	if err := checkCRGReadiness(root, requireGraph); err != nil {
		return err
	}

	var files []string
	if len(args) > 0 {
		files = args
	}

	provider, release, err := codeGraphProvider(root)
	if err != nil {
		return err
	}
	defer release()
	result, err := provider.GetImpactRadius(graphstore.ImpactOptions{
		ChangedFiles: files,
		MaxDepth:     maxDepth,
		MaxResults:   maxResults,
		Base:         base,
	})
	if err != nil {
		return err
	}
	if commandJSON(cmd) {
		data, _ := json.MarshalIndent(kgImpactJSONOutput{
			GraphState:      crgStatusState(root),
			CRGImpactResult: result,
		}, "", "  ")
		fmt.Println(string(data))
		return nil
	}
	renderImpactResultText(result)
	return nil
}

// renderImpactResultText prints the human-readable impact-radius report.
func renderImpactResultText(result *graphstore.CRGImpactResult) {
	ui.Header("Impact Radius")
	ui.Info(result.Summary)
	renderImpactNodeSection("Changed nodes", "warn", result.ChangedNodes)
	renderImpactNodeSection("Impacted nodes", "found", result.ImpactedNodes)
	if len(result.ImpactedFiles) > 0 {
		ui.Section("Impacted files")
		for _, f := range result.ImpactedFiles {
			ui.Bullet("found", f)
		}
	}
	if result.Truncated {
		ui.Info(fmt.Sprintf("  (results truncated — %d total impacted)", result.TotalImpacted))
	}
	if len(result.ChangedNodes) == 0 && len(result.ImpactedNodes) == 0 {
		ui.Info("Note: run 'kg code-status' to verify the code graph is current.")
	}
}

// renderImpactNodeSection prints a section header followed by one bullet
// per non-file node, using the supplied bullet glyph. The section is
// suppressed entirely when nodes is empty.
func renderImpactNodeSection(header, glyph string, nodes []graphstore.ImpactNode) {
	if len(nodes) == 0 {
		return
	}
	ui.Section(header)
	for _, n := range nodes {
		if n.Kind == "File" {
			continue // file-level nodes are noisy
		}
		ui.Bullet(glyph, fmt.Sprintf("[%s] %s", n.Kind, n.Name))
	}
}

func runKGFlows(deps Deps, cmd *cobra.Command, _ []string) error {
	root, _ := cmd.Flags().GetString("repo")
	if root == "" {
		root = crgRepoRoot()
	}
	limit, _ := cmd.Flags().GetInt("limit")
	sortBy, _ := cmd.Flags().GetString("sort")

	provider, release, err := codeGraphProvider(root)
	if err != nil {
		return err
	}
	defer release()
	result, err := provider.ListFlows(limit, sortBy)
	if err != nil {
		return err
	}
	if commandJSON(cmd) {
		data, _ := json.MarshalIndent(result, "", "  ")
		fmt.Println(string(data))
		return nil
	}
	ui.Header(fmt.Sprintf("Execution Flows  [%s]", result.Summary))
	if len(result.Flows) == 0 {
		ui.Info("No flows detected. Run 'da kg postprocess' to detect flows.")
		return nil
	}
	for _, f := range result.Flows {
		ui.Bullet("found", fmt.Sprintf("[%s] %s (steps=%d, criticality=%.2f)", f.Kind, f.Name, f.StepCount, f.Criticality))
		if f.EntryPoint != "" {
			ui.Info(fmt.Sprintf("        entry: %s", f.EntryPoint))
		}
	}
	return nil
}

func runKGCommunities(deps Deps, cmd *cobra.Command, _ []string) error {
	root, _ := cmd.Flags().GetString("repo")
	if root == "" {
		root = crgRepoRoot()
	}
	minSize, _ := cmd.Flags().GetInt("min-size")
	sortBy, _ := cmd.Flags().GetString("sort")

	provider, release, err := codeGraphProvider(root)
	if err != nil {
		return err
	}
	defer release()
	result, err := provider.ListCommunities(minSize, sortBy)
	if err != nil {
		return err
	}
	if commandJSON(cmd) {
		data, _ := json.MarshalIndent(result, "", "  ")
		fmt.Println(string(data))
		return nil
	}
	ui.Header(fmt.Sprintf("Code Communities  [%s]", result.Summary))
	for _, c := range result.Communities {
		ui.Bullet("found", fmt.Sprintf("[%s] %s (size=%d, cohesion=%.2f)", c.DominantLanguage, c.Name, c.Size, c.Cohesion))
		if c.Description != "" {
			ui.Info(fmt.Sprintf("        %s", c.Description))
		}
	}
	return nil
}

func runKGPostprocess(cmd *cobra.Command, _ []string) error {
	root, _ := cmd.Flags().GetString("repo")
	if root == "" {
		root = crgRepoRoot()
	}
	noFlows, _ := cmd.Flags().GetBool("no-flows")
	noCommunities, _ := cmd.Flags().GetBool("no-communities")
	noFTS, _ := cmd.Flags().GetBool("no-fts")

	// Decision event: postprocess rebuilds derived data; record the outcome, not
	// the rebuilt flow/community bodies (D4).
	input := &journal.KGDecisionInput{Repo: root}
	observed := &journal.KGDecisionObserved{Outcome: "postprocessed"}
	ok := false
	defer func() { journalKG(root, journal.CmdKGPostprocess, input, observed, ok) }()

	provider, release, err := codeGraphProvider(root)
	if err != nil {
		return err
	}
	defer release()
	ui.Info(fmt.Sprintf("Running post-processing on %s ...", root))
	// The step flags are tri-states because each one defaults to ON; the CLI
	// only ever turns a step OFF, so an unset flag stays nil rather than
	// being forced to false.
	report, err := provider.PostprocessReport(graphstore.PostprocessOptions{
		Flows:       disabledIfSet(noFlows),
		Communities: disabledIfSet(noCommunities),
		FTS:         disabledIfSet(noFTS),
	})
	if err != nil {
		return err
	}
	// Upstream's post-process result carries no status block, so the counts
	// the decision event records come from a follow-up read. It is
	// best-effort: the post-process already landed, so a failed status read
	// omits the counts rather than failing the command.
	recordGraphCounts(provider, observed)
	ok = true
	if commandJSON(cmd) {
		return printJSON(report)
	}
	ui.Success(report.Summary)
	return nil
}

// disabledIfSet turns a `--no-<step>` flag into the tri-state the option
// struct takes: set means "off", unset means "upstream's default".
func disabledIfSet(off bool) *bool {
	if off {
		return new(false)
	}
	return nil
}

func runKGChanges(deps Deps, cmd *cobra.Command, _ []string) error {
	root, _ := cmd.Flags().GetString("repo")
	if root == "" {
		root = crgRepoRoot()
	}
	base, _ := cmd.Flags().GetString("base")
	brief, _ := cmd.Flags().GetBool("brief")
	requireGraph, _ := cmd.Flags().GetBool("require-graph")

	if err := checkCRGReadiness(root, requireGraph); err != nil {
		return err
	}

	provider, release, err := codeGraphProvider(root)
	if err != nil {
		return err
	}
	defer release()
	report, err := provider.DetectChanges(graphstore.DetectChangesOptions{
		Base:  base,
		Brief: brief,
	})
	if err != nil {
		return err
	}
	if commandJSON(cmd) {
		data, _ := json.MarshalIndent(kgChangesJSONOutput{
			GraphState:      crgStatusState(root),
			CRGChangeReport: report,
		}, "", "  ")
		fmt.Println(string(data))
		return nil
	}
	ui.Header("Change Impact")
	ui.Info(report.Summary)
	if len(report.ChangedFunctions) > 0 {
		ui.Section("Changed symbols")
		for _, n := range report.ChangedFunctions {
			ui.Bullet("warn", fmt.Sprintf("[risk=%.2f] %s", n.RiskScore, n.QualifiedName))
		}
	}
	if len(report.TestGaps) > 0 {
		ui.Section("Test gaps")
		for _, g := range report.TestGaps {
			ui.Bullet("error", g.QualifiedName)
		}
	}
	if len(report.ReviewPriorities) > 0 {
		ui.Section("Review priorities")
		for _, p := range report.ReviewPriorities {
			ui.Bullet("found", fmt.Sprintf("[risk=%.2f] %s — %s", p.RiskScore, p.QualifiedName, p.Reason))
		}
	}
	if len(report.ChangedFunctions) == 0 {
		ui.Info("Note: run 'kg code-status' to verify the code graph is current.")
	}
	return nil
}

// ── Phase D: Hot/cold note lifecycle ─────────────────────────────────────────

// graphstoreDBPath returns the path to the SQLite warm-layer database.
func graphstoreDBPath(kgHomeDir string) string {
	return filepath.Join(kgHomeDir, "ops", "graphstore.db")
}

// openKGStore opens (or creates) the warm-layer SQLite database. It returns
// the contract-typed graphstore.Store handle (gcc3 binding — callers depend
// on the published contract, never on the concrete backend). The provider
// behind the returned Store owns pooling/serialization per CONTRACT.md
// guarantee #3; lifecycle stays explicit (callers Close when done) per #4.
func openKGStore(kgHomeDir string) (graphstore.Store, error) {
	return graphstore.OpenSQLite(graphstoreDBPath(kgHomeDir))
}

// noteToKGNote converts a GraphNote from the hot filesystem layer to a
// graphstore.KGNote for the warm database layer.
func noteToKGNote(note *GraphNote, filePath string) graphstore.KGNote {
	archivedAt := ""
	if note.Status == "archived" || note.Status == "superseded" {
		archivedAt = note.UpdatedAt
	}
	return graphstore.KGNote{
		ID:         note.ID,
		Title:      note.Title,
		NoteType:   note.Type,
		Status:     note.Status,
		Summary:    note.Summary,
		FilePath:   filePath,
		Version:    note.Version,
		ArchivedAt: archivedAt,
	}
}

// runKGWarmCodeImport imports CRG code nodes and edges into the warm SQLite layer.
// It reads directly from .code-review-graph/graph.db in the repo root. The
// store parameter is the published contract type (gcc3 binding) — this
// caller exercises both the Writer and a Closer-adjacent lifetime via its
// outer scope, so it depends on the whole-store Store rather than a narrower
// role.
func runKGWarmCodeImport(store graphstore.Store, repoRoot string) (nodesImported, edgesImported int, err error) {
	provider, release, berr := codeGraphProvider(repoRoot)
	if berr != nil {
		return 0, 0, fmt.Errorf("code graph not available: %w", berr)
	}
	defer release()
	nodes, nerr := provider.ReadNodes(0)
	if nerr != nil {
		return 0, 0, fmt.Errorf("read code graph nodes: %w", nerr)
	}
	for _, n := range nodes {
		info := graphstore.NodeInfo{
			Kind:       n.Kind,
			Name:       n.Name,
			FilePath:   n.FilePath,
			LineStart:  n.LineStart,
			LineEnd:    n.LineEnd,
			Language:   n.Language,
			ParentName: n.ParentName,
			Params:     n.Params,
			ReturnType: n.ReturnType,
			IsTest:     n.IsTest,
			Extra:      n.Extra,
		}
		if _, uerr := store.UpsertNode(info, n.FileHash); uerr == nil {
			nodesImported++
		}
	}
	edges, eerr := provider.ReadEdges(0)
	if eerr != nil {
		return nodesImported, 0, fmt.Errorf("read code graph edges: %w", eerr)
	}
	for _, e := range edges {
		info := graphstore.EdgeInfo{
			Kind:     e.Kind,
			Source:   e.SourceQualified,
			Target:   e.TargetQualified,
			FilePath: e.FilePath,
			Line:     e.Line,
			Extra:    e.Extra,
		}
		if _, uerr := store.UpsertEdge(info); uerr == nil {
			edgesImported++
		}
	}
	return nodesImported, edgesImported, nil
}

// runKGWarm syncs all hot filesystem notes into the warm SQLite layer.
//
// IO note: runKGWarm is wired into Cobra via the RunE: runKGWarm pointer (no
// Deps), and its tests invoke it as runKGWarm(cmd, nil) without a fake. It
// uses stdKGIO{} for the underlying warmNotesInDir walks; the per-operation
// fault-injection tests call warmNotesInDir directly with a fakeKGIO.
func runKGWarm(cmd *cobra.Command, _ []string) error {
	io := stdKGIO{}
	home := kgHome()
	noteTypeFilter, _ := cmd.Flags().GetString("type")
	includeCode, _ := cmd.Flags().GetBool("include-code")

	// Content-delta event: record how many notes were indexed/skipped (counts
	// only, never note bodies — D4). The optional type filter is the only target.
	repoPath := crgRepoRoot()
	input := &journal.KGContentDeltaInput{Operation: "warm"}
	if noteTypeFilter != "" {
		input.Targets = []string{noteTypeFilter}
	}
	observed := &journal.KGContentDeltaObserved{}
	ok := false
	defer func() { journalKG(repoPath, journal.CmdKGWarm, input, observed, ok) }()

	store, err := openKGStore(home)
	if err != nil {
		return fmt.Errorf(warmStoreOpenErrFmt, err)
	}
	defer store.Close()

	subdirs, err := warmNoteSubdirs(noteTypeFilter)
	if err != nil {
		return err
	}

	indexed, skipped := warmActiveNotes(io, store, home, subdirs)
	archIndexed, archSkipped := warmArchivedNotes(io, store, home)
	indexed += archIndexed
	skipped += archSkipped

	_ = store.SetMetadata("last_warm_sync", time.Now().UTC().Format(time.RFC3339))

	// Build the observed counts AFTER the code lane so the event reflects the
	// full mutation: --include-code upserts code nodes/edges into the warm store,
	// and even a partial import (nodes before an edge-read error) is a real
	// change that must be journaled, not just the note lane (D4: counts, no bodies).
	counts := map[string]int{"indexed": indexed, "skipped": skipped}
	codeMsg := ""
	if includeCode {
		codeNodes, codeEdges, msg := warmCodeLane(store)
		codeMsg = msg
		counts["code_nodes"] = codeNodes
		counts["code_edges"] = codeEdges
	}
	observed.Counts = counts
	ok = true

	lines := []string{
		"da kg link add <note-id> <symbol> — link a note to a code symbol",
		"da kg link list <note-id>         — list all symbol links for a note",
	}
	summary := fmt.Sprintf("Warm sync complete: %d notes indexed, %d skipped", indexed, skipped)
	if codeMsg != "" {
		summary += "\n" + codeMsg
	}
	ui.SuccessBox(summary, lines...)
	return nil
}

// warmNoteSubdirs translates a note-type filter (or empty for all types)
// into the matching notes/<sub> subdirectory list. Returns an error when
// the explicit type filter is unrecognized.
func warmNoteSubdirs(noteTypeFilter string) ([]string, error) {
	allTypes := []string{"source", "entity", "concept", "synthesis", "decision", "repo", "session"}
	typeList := allTypes
	if noteTypeFilter != "" {
		if !isValidNoteType(noteTypeFilter) {
			return nil, fmt.Errorf("invalid note type %q: valid values are %s", noteTypeFilter, strings.Join(allTypes, ", "))
		}
		typeList = []string{noteTypeFilter}
	}
	subdirs := make([]string, len(typeList))
	for i, t := range typeList {
		subdirs[i] = noteSubdir(t)
	}
	return subdirs, nil
}

// warmActiveNotes upserts each note found under the given notes/ subdirs
// into store and returns the indexed/skipped counters. The store parameter
// is the published contract (gcc3 binding); concretely this caller uses the
// KGNoteStore role, but we keep the whole-store type to share the same
// handle across the warm/code-import passes in runKGWarm.
func warmActiveNotes(io kgIO, store graphstore.Store, home string, subdirs []string) (indexed, skipped int) {
	for _, sub := range subdirs {
		i, s := warmNotesInDir(io, store, filepath.Join(home, "notes", sub), nil)
		indexed += i
		skipped += s
	}
	return indexed, skipped
}

// warmArchivedNotes upserts the contents of notes/_archived, marking each
// resulting KGNote as archived when the source frontmatter omits the
// archive timestamp. store is the published contract (gcc3 binding).
func warmArchivedNotes(io kgIO, store graphstore.Store, home string) (indexed, skipped int) {
	return warmNotesInDir(io, store, filepath.Join(home, "notes", "_archived"), func(kn *graphstore.KGNote, note *GraphNote) {
		if kn.ArchivedAt == "" {
			kn.ArchivedAt = note.UpdatedAt
		}
	})
}

// warmNotesInDir reads every top-level .md file under dir, parses it as a
// GraphNote, applies the optional adjust callback, and upserts the
// resulting KGNote into store. Returns the indexed/skipped counters.
// Missing directories are not counted as skips. store is the published
// contract (gcc3 binding); only the KGNoteStore role is exercised here.
func warmNotesInDir(io kgIO, store graphstore.Store, dir string, adjust func(*graphstore.KGNote, *GraphNote)) (indexed, skipped int) {
	entries, err := io.ReadDir(dir)
	if err != nil {
		return 0, 0
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		fpath := filepath.Join(dir, e.Name())
		data, err := io.ReadFile(fpath)
		if err != nil {
			skipped++
			continue
		}
		note, _, err := parseGraphNote(data)
		if err != nil || note.ID == "" {
			skipped++
			continue
		}
		kn := noteToKGNote(note, fpath)
		if adjust != nil {
			adjust(&kn, note)
		}
		if err := store.UpsertKGNote(kn); err != nil {
			skipped++
			continue
		}
		indexed++
	}
	return indexed, skipped
}

// warmCodeLane runs the optional code-lane import from CRG and returns the
// number of code nodes/edges actually upserted plus a summary line for the
// SuccessBox body (empty on failure). store is the published contract (gcc3
// binding).
//
// The counts are returned even when the import errors: runKGWarmCodeImport
// upserts nodes before reading edges, so an edge-read failure still leaves real
// node mutations behind. The caller journals these so the warm event reflects
// the FULL mutation (note lane + code lane), not just the note lane.
func warmCodeLane(store graphstore.Store) (nodes, edges int, summary string) {
	repoRoot, _ := os.Getwd()
	nodesIn, edgesIn, cerr := runKGWarmCodeImport(store, repoRoot)
	if cerr != nil {
		ui.Warn(fmt.Sprintf("code-lane import skipped: %v", cerr))
		return nodesIn, edgesIn, ""
	}
	_ = store.SetMetadata("last_code_import", time.Now().UTC().Format(time.RFC3339))
	return nodesIn, edgesIn, fmt.Sprintf("  code-lane: %d nodes, %d edges imported from CRG", nodesIn, edgesIn)
}

// The note→symbol link-kind vocabulary is declared once as kgLinkKindEnum in
// enums.go, which also generates the `--kind` help text and completions, so
// `kg link add` and `kg link import` validate against exactly what help lists.

// validLinkKindList is the pipe-joined form used in error messages.
var validLinkKindList = kgLinkKindEnum.ValueList()

func isValidLinkKind(k string) bool { return k != "" && kgLinkKindEnum.Contains(k) }

// runKGLinkAdd creates a note→symbol link.
func runKGLinkAdd(deps Deps, cmd *cobra.Command, args []string) error {
	if len(args) < 2 {
		return kgUsageError(deps, "kg link add expects 2 arguments",
			"Usage: da kg link add <note-id> <qualified-name>.")
	}
	kind, _ := cmd.Flags().GetString("kind")
	if kind == "" {
		kind = "mentions"
	}
	if !isValidLinkKind(kind) {
		return kgUsageError(deps,
			fmt.Sprintf("invalid link kind %q: valid values are %s", kind, validLinkKindList),
			"Pass one of: "+validLinkKindList+".")
	}
	if deps.Flags.DryRun {
		ui.InfoBox("Dry run — would create link",
			fmt.Sprintf("%s -[%s]-> %s", args[0], kind, args[1]))
		return nil
	}

	// Content-delta event: record the link add as a count + the affected ids
	// (note id, symbol, link id) — never bodies (D4). Armed after flag validation
	// so a usage error is a pre-mutation rejection, not a journaled attempt.
	repoPath := crgRepoRoot()
	input := &journal.KGContentDeltaInput{Operation: "link add", Targets: []string{args[0], args[1]}}
	observed := &journal.KGContentDeltaObserved{}
	ok := false
	defer func() { journalKG(repoPath, journal.CmdKGLinkAdd, input, observed, ok) }()

	store, err := openKGStore(kgHome())
	if err != nil {
		return fmt.Errorf(warmStoreOpenErrFmt, err)
	}
	defer store.Close()

	link := graphstore.NoteSymbolLink{
		NoteID:        args[0],
		QualifiedName: args[1],
		LinkKind:      kind,
	}
	id, err := store.UpsertNoteSymbolLink(link)
	if err != nil {
		return fmt.Errorf("create link: %w", err)
	}
	observed.Counts = map[string]int{"links_added": 1}
	observed.IDs = []string{fmt.Sprintf("%d", id)}
	ok = true
	ui.Success(fmt.Sprintf("Link created (id=%d): %s -[%s]-> %s", id, args[0], kind, args[1]))
	return nil
}

// linkManifestRow is one parsed `kg link import` manifest line.
type linkManifestRow struct {
	noteID string
	symbol string
	kind   string
}

// parseLinkManifest parses a link manifest: each non-comment, non-blank line is
// `<note-id> <qualified-name> [<kind>]` (whitespace-separated; kind defaults to
// "mentions"). It returns the valid rows plus a per-line error slice (bad shape
// or invalid kind) so every problem can be reported at once.
func parseLinkManifest(content string) ([]linkManifestRow, []string) {
	var rows []linkManifestRow
	var errs []string
	for n, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || len(fields) > 3 {
			errs = append(errs, fmt.Sprintf("line %d: expected `<note-id> <qualified-name> [kind]` (2 or 3 fields), got %d in %q", n+1, len(fields), line))
			continue
		}
		kind := "mentions"
		if len(fields) >= 3 {
			kind = fields[2]
		}
		if !isValidLinkKind(kind) {
			errs = append(errs, fmt.Sprintf("line %d: invalid kind %q (valid: %s)", n+1, kind, validLinkKindList))
			continue
		}
		rows = append(rows, linkManifestRow{noteID: fields[0], symbol: fields[1], kind: kind})
	}
	return rows, errs
}

// runKGLinkImport bulk-applies note→symbol links from a manifest file. Deciding
// which note documents/implements/references which symbol is a judgment call the
// caller (agent/skill) makes when authoring the manifest; this command is the
// mechanical batch execution. Invalid rows are collected and reported while the
// valid rows are still applied (upsert is idempotent); the command exits
// non-zero if any row failed so the caller sees every problem in one pass. With
// --dry-run it validates + previews without writing.
func runKGLinkImport(deps Deps, _ *cobra.Command, args []string) error {
	if len(args) < 1 {
		return kgUsageError(deps, "kg link import expects 1 argument",
			"Usage: da kg link import <manifest-file>.")
	}
	data, err := os.ReadFile(args[0])
	if err != nil {
		return fmt.Errorf("read manifest %q: %w", args[0], err)
	}
	rows, failures := parseLinkManifest(string(data))

	applied := len(rows)
	if deps.Flags.DryRun {
		previewLinkRows(rows)
	} else {
		var aerr error
		if applied, failures, aerr = applyLinkRows(rows, failures); aerr != nil {
			return aerr
		}
	}

	verb := "linked"
	if deps.Flags.DryRun {
		verb = "would link"
	}
	ui.Success(fmt.Sprintf("%s %d note→symbol link(s); %d row(s) failed", verb, applied, len(failures)))
	for _, f := range failures {
		ui.Bullet("error", f)
	}
	if len(failures) > 0 {
		return fmt.Errorf("kg link import: %d row(s) failed", len(failures))
	}
	return nil
}

// previewLinkRows prints the dry-run preview line for each parsed manifest row.
func previewLinkRows(rows []linkManifestRow) {
	for _, r := range rows {
		ui.Bullet("info", fmt.Sprintf("would link: %s -[%s]-> %s", r.noteID, r.kind, r.symbol))
	}
}

// applyLinkRows idempotently upserts each parsed row, returning the applied
// count and the failure list (extended from the parse failures with any per-row
// upsert error). A store-open failure aborts before any write.
func applyLinkRows(rows []linkManifestRow, failures []string) (int, []string, error) {
	store, err := openKGStore(kgHome())
	if err != nil {
		return 0, failures, fmt.Errorf(warmStoreOpenErrFmt, err)
	}
	defer store.Close()
	applied := 0
	for _, r := range rows {
		if _, uerr := store.UpsertNoteSymbolLink(graphstore.NoteSymbolLink{
			NoteID: r.noteID, QualifiedName: r.symbol, LinkKind: r.kind,
		}); uerr != nil {
			failures = append(failures, fmt.Sprintf("%s -[%s]-> %s: %v", r.noteID, r.kind, r.symbol, uerr))
			continue
		}
		applied++
	}
	return applied, failures, nil
}

// runKGLinkList shows all symbol links for a note.
func runKGLinkList(deps Deps, _ *cobra.Command, args []string) error {
	if len(args) < 1 {
		return kgUsageError(deps, "kg link list expects 1 argument",
			"Usage: da kg link list <note-id>.")
	}
	store, err := openKGStore(kgHome())
	if err != nil {
		return fmt.Errorf(warmStoreOpenErrFmt, err)
	}
	defer store.Close()

	links, err := store.GetLinksForNote(args[0])
	if err != nil {
		return fmt.Errorf("get links: %w", err)
	}
	if len(links) == 0 {
		ui.Info(fmt.Sprintf("No symbol links for note %q. Run 'kg warm' first if notes are not yet indexed.", args[0]))
		return nil
	}
	for _, l := range links {
		fmt.Printf("  [%d] %s -[%s]-> %s\n", l.ID, l.NoteID, l.LinkKind, l.QualifiedName)
	}
	return nil
}

// runKGLinkRemove deletes a note→symbol link by ID.
func runKGLinkRemove(deps Deps, _ *cobra.Command, args []string) error {
	if len(args) < 1 {
		return kgUsageError(deps, "kg link remove expects 1 argument",
			"Usage: da kg link remove <link-id>.")
	}
	var id int64
	if _, err := fmt.Sscanf(args[0], "%d", &id); err != nil {
		return kgUsageError(deps,
			fmt.Sprintf("invalid link ID %q: expected an integer", args[0]),
			"Pass the numeric link ID shown by `da kg link list`.")
	}
	// Content-delta event: record the link removal as a count + the removed link
	// id — never bodies (D4). Armed after the id-parse validation.
	repoPath := crgRepoRoot()
	input := &journal.KGContentDeltaInput{Operation: "link remove", Targets: []string{args[0]}}
	observed := &journal.KGContentDeltaObserved{}
	ok := false
	defer func() { journalKG(repoPath, journal.CmdKGLinkRemove, input, observed, ok) }()

	store, err := openKGStore(kgHome())
	if err != nil {
		return fmt.Errorf(warmStoreOpenErrFmt, err)
	}
	defer store.Close()

	if err := store.DeleteNoteSymbolLink(id); err != nil {
		return fmt.Errorf("remove link: %w", err)
	}
	observed.Counts = map[string]int{"links_removed": 1}
	observed.IDs = []string{args[0]}
	ok = true
	ui.Success(fmt.Sprintf("Link %d removed", id))
	return nil
}

// runKGWarmStats shows warm layer stats without doing a sync.
func runKGWarmStats(_ *cobra.Command, _ []string) error {
	store, err := openKGStore(kgHome())
	if err != nil {
		return fmt.Errorf(warmStoreOpenErrFmt, err)
	}
	defer store.Close()

	stats, err := store.GetStats()
	if err != nil {
		return fmt.Errorf("get stats: %w", err)
	}
	lastSync, _ := store.GetMetadata("last_warm_sync")
	if lastSync == "" {
		lastSync = "never"
	}
	ui.InfoBox("Warm Layer Stats",
		fmt.Sprintf("Notes indexed:    %d", stats.NotesCount),
		fmt.Sprintf("Symbol links:     %d", stats.LinksCount),
		fmt.Sprintf("Code nodes:       %d", stats.TotalNodes),
		fmt.Sprintf("Code edges:       %d", stats.TotalEdges),
		fmt.Sprintf("Last warm sync:   %s", lastSync),
		fmt.Sprintf("DB path:          %s", graphstoreDBPath(kgHome())),
	)
	return nil
}
