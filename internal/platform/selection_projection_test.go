package platform

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AGOrcha/dot-agents/internal/config"
	"github.com/AGOrcha/dot-agents/internal/testutil"
)

// D12 name-selection at projection time. The vocabulary is the hook BUNDLE
// name and the rule file STEM; the scope prefixes that appear in projected
// filenames (`global--`, `<project>--`) are a layout detail and never part of
// it. A nil *config.SelectionSet means no scope declared a list for that kind,
// so the filter is inactive and projection is byte-identical to the
// pre-selection behavior (R10).
const (
	selHookGlobalAlpha = "alpha"
	selHookProjectBeta = "beta"
	selHookOtherGamma  = "gamma"
	selRuleGlobalStem  = "style"
	selRuleProjectStem = "lint"
	selUnnamedBundle   = "never-declared"
)

// selectionFixture is a two-scope canonical store: one hook bundle and one
// rule file in the global scope, one of each in the project scope. Cursor is
// the platform under test because it is the only one whose repo-local
// projection carries BOTH scopes' rules and BOTH scopes' hook bundles, so a
// single fixture exercises the cross-scope merge the filter sits behind.
type selectionFixture struct {
	paths       platformTestPaths
	alphaScript string
	betaScript  string
	gammaScript string
	globalRule  string
	projectRule string
}

func newSelectionFixture(t *testing.T) selectionFixture {
	t.Helper()
	paths := newPlatformTestPaths(t)
	f := selectionFixture{paths: paths}
	f.alphaScript = writeHookBundleFixture(t, filepath.Join(paths.agentsHome, "hooks", "global", selHookGlobalAlpha), hookBundleFixture{
		Name:      selHookGlobalAlpha,
		When:      "session_start",
		Command:   "./alpha.sh",
		EnabledOn: []string{"cursor"},
	})
	f.betaScript = writeHookBundleFixture(t, filepath.Join(paths.agentsHome, "hooks", fixtureProject, selHookProjectBeta), hookBundleFixture{
		Name:      selHookProjectBeta,
		When:      "session_start",
		Command:   "./beta.sh",
		EnabledOn: []string{"cursor"},
	})
	// gamma is enabled on a different platform entirely. Platform enablement
	// and D12 name-selection are independent filters; gamma must stay out of
	// cursor's projection no matter what the selection says.
	f.gammaScript = writeHookBundleFixture(t, filepath.Join(paths.agentsHome, "hooks", fixtureProject, selHookOtherGamma), hookBundleFixture{
		Name:      selHookOtherGamma,
		When:      "session_start",
		Command:   "./gamma.sh",
		EnabledOn: []string{"codex"},
	})
	f.globalRule = filepath.Join(paths.agentsHome, "rules", "global", selRuleGlobalStem+".md")
	f.projectRule = filepath.Join(paths.agentsHome, "rules", fixtureProject, selRuleProjectStem+".md")
	writeTextFile(t, f.globalRule, "global style rule\n")
	writeTextFile(t, f.projectRule, "project lint rule\n")
	mkdirAll(t, paths.repo)
	return f
}

func (f selectionFixture) project(t *testing.T, sel config.ProjectionSelection) {
	t.Helper()
	if err := NewCursor().CreateLinks(fixtureProject, f.paths.repo, sel); err != nil {
		t.Fatalf("cursor CreateLinks: %v", err)
	}
}

func (f selectionFixture) renderedHooks(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.paths.repo, dirCursor, fileHooksJSON))
	if err != nil {
		t.Fatalf("read rendered cursor hooks: %v", err)
	}
	return string(data)
}

func (f selectionFixture) globalRuleLink() string {
	return filepath.Join(f.paths.repo, dirCursor, "rules", globalRulesPrefix+selRuleGlobalStem+".mdc")
}

func (f selectionFixture) projectRuleLink() string {
	return filepath.Join(f.paths.repo, dirCursor, "rules", fixtureProject+"--"+selRuleProjectStem+".mdc")
}

// assertCanonicalStoreIntact pins the projection half of D14: rendering is
// ALWAYS filter-only. CreateLinks narrows the repo-local artifacts and never
// touches the canonical store under <agentsHome>, whatever the provenance of
// what it filtered out. Pruning is a separate, provenance-gated install step
// (ScanDeselected/PruneDeselected), and hooks/rules are outside it entirely.
func (f selectionFixture) assertCanonicalStoreIntact(t *testing.T) {
	t.Helper()
	for _, path := range []string{
		f.globalRule,
		f.projectRule,
		filepath.Join(f.paths.agentsHome, "hooks", "global", selHookGlobalAlpha, hookManifestName),
		filepath.Join(f.paths.agentsHome, "hooks", fixtureProject, selHookProjectBeta, hookManifestName),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("de-selection must never touch the canonical store, but %s is gone: %v", path, err)
		}
	}
}

// renderedNeedle encodes a filesystem path the way it actually appears INSIDE
// the rendered JSON. A Windows path separator is a backslash, which JSON
// escapes, so the raw path is never a substring of the rendered document
// there — comparing against the encoded form keeps the oracle identical on
// every OS instead of only matching on POSIX.
func renderedNeedle(t *testing.T, command string) string {
	t.Helper()
	encoded, err := json.Marshal(command)
	if err != nil {
		t.Fatalf("encoding %q: %v", command, err)
	}
	return string(encoded[1 : len(encoded)-1])
}

func assertRenderedMentions(t *testing.T, rendered, command string) {
	t.Helper()
	if !strings.Contains(rendered, renderedNeedle(t, command)) {
		t.Fatalf("expected rendered hooks to contain %q, got:\n%s", command, rendered)
	}
}

func assertRenderedOmits(t *testing.T, rendered, command string) {
	t.Helper()
	if strings.Contains(rendered, renderedNeedle(t, command)) {
		t.Fatalf("expected rendered hooks to drop %q, got:\n%s", command, rendered)
	}
}

// TestProjectionSelection_InactiveFilterProjectsEveryHookAndRule is the R10
// baseline: with no scope declaring a list, every bundle and every rule of
// both scopes still projects — except the bundle this platform is not enabled
// on, which the orthogonal enablement filter drops either way.
func TestProjectionSelection_InactiveFilterProjectsEveryHookAndRule(t *testing.T) {
	f := newSelectionFixture(t)

	f.project(t, config.ProjectionSelection{})

	rendered := f.renderedHooks(t)
	assertRenderedMentions(t, rendered, f.alphaScript)
	assertRenderedMentions(t, rendered, f.betaScript)
	assertRenderedOmits(t, rendered, f.gammaScript)
	assertHardlinked(t, f.globalRuleLink(), f.globalRule)
	assertHardlinked(t, f.projectRuleLink(), f.projectRule)
}

// TestProjectionSelection_ActiveHooksListProjectsOnlySelectedBundle proves the
// hooks filter selects on the merged BUNDLE name and that an active hooks list
// leaves the rules projection untouched (the kinds are independent).
func TestProjectionSelection_ActiveHooksListProjectsOnlySelectedBundle(t *testing.T) {
	f := newSelectionFixture(t)

	f.project(t, config.ProjectionSelection{Hooks: config.NewSelectionSet([]string{selHookGlobalAlpha})})

	rendered := f.renderedHooks(t)
	assertRenderedMentions(t, rendered, f.alphaScript)
	assertRenderedOmits(t, rendered, f.betaScript)
	assertRenderedOmits(t, rendered, f.gammaScript)
	assertHardlinked(t, f.globalRuleLink(), f.globalRule)
	assertHardlinked(t, f.projectRuleLink(), f.projectRule)
	f.assertCanonicalStoreIntact(t)
}

// TestProjectionSelection_ActiveRulesListKeepsGlobalStemAndPrunesProjectLink
// runs an unfiltered pass first so BOTH repo-local rule links exist, then
// re-projects under a rules list naming only the GLOBAL-scope stem. The
// de-selected project-scope link must be pruned (D14's filter-at-projection
// half) while the canonical store is left alone.
func TestProjectionSelection_ActiveRulesListKeepsGlobalStemAndPrunesProjectLink(t *testing.T) {
	f := newSelectionFixture(t)
	f.project(t, config.ProjectionSelection{})
	assertHardlinked(t, f.projectRuleLink(), f.projectRule)

	f.project(t, config.ProjectionSelection{Rules: config.NewSelectionSet([]string{selRuleGlobalStem})})

	assertHardlinked(t, f.globalRuleLink(), f.globalRule)
	assertNoFile(t, f.projectRuleLink())
	f.assertCanonicalStoreIntact(t)
}

// TestProjectionSelection_ActiveRulesListKeepsProjectStemAndPrunesGlobalLink
// is the mirror direction: selecting the PROJECT-scope stem keeps that link
// and prunes the global-scope one. Together the two cases pin that the
// selection vocabulary is the bare stem, independent of which scope the rule
// came from and of the `global--` / `<project>--` projected-filename prefix.
func TestProjectionSelection_ActiveRulesListKeepsProjectStemAndPrunesGlobalLink(t *testing.T) {
	f := newSelectionFixture(t)
	f.project(t, config.ProjectionSelection{})
	assertHardlinked(t, f.globalRuleLink(), f.globalRule)

	f.project(t, config.ProjectionSelection{Rules: config.NewSelectionSet([]string{selRuleProjectStem})})

	assertHardlinked(t, f.projectRuleLink(), f.projectRule)
	assertNoFile(t, f.globalRuleLink())
	f.assertCanonicalStoreIntact(t)
}

// TestProjectionSelection_SettingsBackedHookSurvivesActiveHooksList is the D16
// grandfather. A legacy settings-backed hook is expressed only inside
// <agentsHome>/settings/<scope>/claude-code.json and has no canonical bundle
// name, so there is nothing for an operator to select it by — it must stay
// always-on. The baseline pass proves the canonical bundle really is present
// and shadows it, so the second pass is a genuine grandfather, not an artifact
// of an empty fixture.
func TestProjectionSelection_SettingsBackedHookSurvivesActiveHooksList(t *testing.T) {
	paths := newPlatformTestPaths(t)
	settingsHook := filepath.Join(paths.agentsHome, "settings", fixtureProject, fileClaudeCodeJSON)
	writeTextFile(t, settingsHook, `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"legacy-banner.sh"}]}]}}`+"\n")
	bundleScript := writeHookBundleFixture(t, filepath.Join(paths.agentsHome, "hooks", fixtureProject, selHookProjectBeta), hookBundleFixture{
		Name:      selHookProjectBeta,
		When:      "session_start",
		Command:   "./beta.sh",
		EnabledOn: []string{"claude"},
	})
	mkdirAll(t, paths.repo)
	target := filepath.Join(paths.repo, dirClaude, fileSettingsLocalJSON)

	mustCreateClaudeLinks(t, paths.repo, config.ProjectionSelection{})
	assertRenderedMentions(t, readTextFile(t, target), bundleScript)

	mustCreateClaudeLinks(t, paths.repo, config.ProjectionSelection{Hooks: config.NewSelectionSet([]string{selUnnamedBundle})})

	assertSymlinkTarget(t, target, settingsHook)
	if _, err := os.Stat(filepath.Join(paths.agentsHome, "hooks", fixtureProject, selHookProjectBeta, hookManifestName)); err != nil {
		t.Fatalf("de-selection must never touch the canonical bundle: %v", err)
	}
}

// TestProjectionSelection_CopilotDeselectionNeverFallsBackToLegacyFanout pins
// the branch guard in createProjectHookFiles: the canonical-vs-legacy choice
// is made on the UNFILTERED bundle set. Deciding it on the filtered set would
// let a fully de-selected project drop into emitLegacyProjectHookFiles, whose
// ListHookSpecs fanout is unfiltered and would re-emit the very hooks the
// selection just excluded (plus resurrect legacy single-file hooks that the
// canonical bundles shadow).
func TestProjectionSelection_CopilotDeselectionNeverFallsBackToLegacyFanout(t *testing.T) {
	paths := newPlatformTestPaths(t)
	writeTextFile(t, filepath.Join(paths.agentsHome, "hooks", fixtureProject, filePostSaveJSON), "{\"legacy\":true}\n")
	writeHookBundleFixture(t, filepath.Join(paths.agentsHome, "hooks", fixtureProject, selHookProjectBeta), hookBundleFixture{
		Name:      selHookProjectBeta,
		When:      "session_start",
		Command:   "./beta.sh",
		EnabledOn: []string{"copilot"},
	})
	mkdirAll(t, paths.repo)
	hooksDir := filepath.Join(paths.repo, dirGithub, "hooks")
	c := NewCopilot().(*copilot)

	if err := c.createProjectHookFiles(fixtureProject, paths.repo, paths.agentsHome, inactiveSelection); err != nil {
		t.Fatalf("unfiltered createProjectHookFiles: %v", err)
	}
	if _, err := os.Stat(filepath.Join(hooksDir, selHookProjectBeta+".json")); err != nil {
		t.Fatalf("unfiltered pass must render the canonical bundle: %v", err)
	}
	assertNoFile(t, filepath.Join(hooksDir, filePostSaveJSON))

	if err := c.createProjectHookFiles(fixtureProject, paths.repo, paths.agentsHome, config.NewSelectionSet([]string{selUnnamedBundle})); err != nil {
		t.Fatalf("filtered createProjectHookFiles: %v", err)
	}
	assertNoFile(t, filepath.Join(hooksDir, selHookProjectBeta+".json"))
	assertNoFile(t, filepath.Join(hooksDir, filePostSaveJSON))
}

// TestProjectionSelection_ClaudeRulesListPrunesDeselectedProjectRuleLink
// covers claude's own rules path: createRulesLinks narrows `wanted` by stem
// and pruneProjectRuleLinks then reaps the de-selected rule's stale
// repo-local link, while the selected one keeps projecting.
func TestProjectionSelection_ClaudeRulesListPrunesDeselectedProjectRuleLink(t *testing.T) {
	paths := newPlatformTestPaths(t)
	keep := filepath.Join(paths.agentsHome, "rules", fixtureProject, selRuleProjectStem+".md")
	drop := filepath.Join(paths.agentsHome, "rules", fixtureProject, selRuleGlobalStem+".md")
	writeTextFile(t, keep, "keep me\n")
	writeTextFile(t, drop, "drop me\n")
	mkdirAll(t, paths.repo)
	keepLink := filepath.Join(paths.repo, dirClaude, "rules", fixtureProject+"--"+selRuleProjectStem+".md")
	dropLink := filepath.Join(paths.repo, dirClaude, "rules", fixtureProject+"--"+selRuleGlobalStem+".md")

	mustCreateClaudeLinks(t, paths.repo, config.ProjectionSelection{})
	assertSymlinkTarget(t, dropLink, drop)

	mustCreateClaudeLinks(t, paths.repo, config.ProjectionSelection{Rules: config.NewSelectionSet([]string{selRuleProjectStem})})

	assertSymlinkTarget(t, keepLink, keep)
	assertNoFile(t, dropLink)
	if _, err := os.Stat(drop); err != nil {
		t.Fatalf("de-selection must never touch the canonical rule file: %v", err)
	}
}

// TestProjectionSelection_CopilotInstructionsSkipDeselectedCandidate proves a
// de-selected stem behaves exactly like an absent candidate in the
// instructions priority ladder: the highest-priority `copilot-instructions`
// source is skipped and the lower-priority `rules` source wins instead,
// rather than the whole link being dropped.
func TestProjectionSelection_CopilotInstructionsSkipDeselectedCandidate(t *testing.T) {
	paths := newPlatformTestPaths(t)
	preferred := filepath.Join(paths.agentsHome, "rules", fixtureProject, fileCopilotInstructionsMD)
	fallback := filepath.Join(paths.agentsHome, "rules", "global", "rules.md")
	writeTextFile(t, preferred, "preferred\n")
	writeTextFile(t, fallback, "fallback\n")
	mkdirAll(t, paths.repo)
	c := NewCopilot().(*copilot)

	assertInstructionsSrc(t, c, paths.agentsHome, inactiveSelection, preferred)
	assertInstructionsSrc(t, c, paths.agentsHome, config.NewSelectionSet([]string{"rules"}), fallback)
	assertInstructionsSrc(t, c, paths.agentsHome, config.NewSelectionSet([]string{selUnnamedBundle}), "")
}

// TestProjectionSelection_CopilotInstructionsFallbackStatError proves the D12
// skip does not MASK a real error further down the ladder. Skipping a
// de-selected stem costs no filesystem call, so the first real Stat moves
// into the `rules.<ext>` fallback ladder — and a permission-denied there must
// still abort the search rather than be read as "no instructions source",
// which would silently drop the managed link.
func TestProjectionSelection_CopilotInstructionsFallbackStatError(t *testing.T) {
	paths := newPlatformTestPaths(t)
	scopeDir := filepath.Join(paths.agentsHome, "rules", fixtureProject)
	mkdirAll(t, scopeDir)
	testutil.MakeDirUnreadable(t, scopeDir)

	c := NewCopilot().(*copilot)
	got, err := c.resolveInstructionsSrc(fixtureProject, paths.agentsHome, config.NewSelectionSet([]string{"rules"}))
	if err == nil {
		t.Fatalf("fallback-candidate Stat error must propagate, got (%q, nil)", got)
	}
	if got != "" {
		t.Errorf("src = %q alongside the error, want empty", got)
	}
}

func assertInstructionsSrc(t *testing.T, c *copilot, agentsHome string, sel *config.SelectionSet, want string) {
	t.Helper()
	got, err := c.resolveInstructionsSrc(fixtureProject, agentsHome, sel)
	if err != nil || got != want {
		t.Fatalf("resolveInstructionsSrc(sel=%v) = (%q, %v), want (%q, nil)", sel.Names(), got, err, want)
	}
}

func mustCreateClaudeLinks(t *testing.T, repo string, sel config.ProjectionSelection) {
	t.Helper()
	if err := NewClaude().CreateLinks(fixtureProject, repo, sel); err != nil {
		t.Fatalf("claude CreateLinks: %v", err)
	}
}

func readTextFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// --- ListSettingsBackedHookEvents (D16 verify input) ------------------------

func TestListSettingsBackedHookEvents_SortedPopulatedEventsOnly(t *testing.T) {
	agentsHome := t.TempDir()
	writeTextFile(t, filepath.Join(agentsHome, "settings", "global", fileClaudeCodeJSON),
		`{"hooks":{"SessionStart":[{"x":1}],"PreToolUse":[{"x":1}],"Stop":[],"Bogus":"nope"}}`)

	got, err := ListSettingsBackedHookEvents(agentsHome, "global")
	if err != nil {
		t.Fatalf("ListSettingsBackedHookEvents: %v", err)
	}
	if strings.Join(got, ",") != "PreToolUse,SessionStart" {
		t.Fatalf("got %v, want sorted populated events [PreToolUse SessionStart]", got)
	}
}

func TestListSettingsBackedHookEvents_AbsenceIsNotAnError(t *testing.T) {
	agentsHome := t.TempDir()
	writeTextFile(t, filepath.Join(agentsHome, "settings", "noHooksKey", fileClaudeCodeJSON), `{"model":"x"}`)
	writeTextFile(t, filepath.Join(agentsHome, "settings", "notAnObject", fileClaudeCodeJSON), `{"hooks":["x"]}`)
	writeTextFile(t, filepath.Join(agentsHome, "settings", "unparseable", fileClaudeCodeJSON), `{not json`)
	writeTextFile(t, filepath.Join(agentsHome, "settings", "allEmpty", fileClaudeCodeJSON), `{"hooks":{"Stop":[]}}`)

	for _, scope := range []string{"missing", "noHooksKey", "notAnObject", "unparseable", "allEmpty"} {
		assertNoSettingsBackedHookEvents(t, agentsHome, scope)
	}
}

func assertNoSettingsBackedHookEvents(t *testing.T, agentsHome, scope string) {
	t.Helper()
	got, err := ListSettingsBackedHookEvents(agentsHome, scope)
	if err != nil || got != nil {
		t.Fatalf("scope %q: got (%v, %v), want (nil, nil)", scope, got, err)
	}
}

func TestListSettingsBackedHookEvents_RealIOErrorPropagates(t *testing.T) {
	agentsHome := t.TempDir()
	path := filepath.Join(agentsHome, "settings", "global", fileClaudeCodeJSON)
	writeTextFile(t, path, `{"hooks":{"Stop":[{"x":1}]}}`)
	testutil.MakeFileUnreadable(t, path)

	if got, err := ListSettingsBackedHookEvents(agentsHome, "global"); err == nil {
		t.Fatalf("expected the unreadable settings file to propagate, got (%v, nil)", got)
	}
}
