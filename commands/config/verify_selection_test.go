package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	cfg "github.com/AGOrcha/dot-agents/internal/config"
)

// seedLegacyHookFile writes a single-file JSON hook under
// ~/.agents/hooks/<scope>/<name>.json, which ListHookSpecs reports as a hook
// bundle named <name> — the vocabulary a hooks selection list selects over.
func seedLegacyHookFile(t *testing.T, scope, name string) {
	t.Helper()
	dir := filepath.Join(cfg.AgentsHome(), "hooks", scope)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
}

// seedCanonicalRuleFile writes a canonical rule file under
// ~/.agents/rules/<scope>/<stem>.md; the rule name is the stem.
func seedCanonicalRuleFile(t *testing.T, scope, stem string) {
	t.Helper()
	dir := filepath.Join(cfg.AgentsHome(), "rules", scope)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, stem+".md"), []byte("# rule\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// seedSettingsBackedHook writes a platform settings file declaring a hook under
// an event name with no corresponding bundle — the D16 grandfathered shape.
func seedSettingsBackedHook(t *testing.T, scope, event string) {
	t.Helper()
	dir := filepath.Join(cfg.AgentsHome(), "settings", scope)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"hooks":{"` + event + `":[{"matcher":"*","hooks":[{"type":"command","command":"echo hi"}]}]}}`
	if err := os.WriteFile(filepath.Join(dir, "claude-code.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// selectionCheckFor resolves the project and returns its selection check line.
func selectionCheckFor(t *testing.T, project string) VerifyCheck {
	t.Helper()
	check, ok := findCheck(buildVerifyReport(mustVerifyOptions(project, false, okProbe)).Checks, selectionCheckName)
	if !ok {
		t.Fatal("verify report carries no selection check")
	}
	return check
}

// assertSelectionWarn asserts the selection check warned and its detail carries
// every expected fragment. The check is advisory, so the overall report must
// still be OK — a migration notice or a de-selected name never fails CI.
func assertSelectionWarn(t *testing.T, project string, want ...string) {
	t.Helper()
	report := buildVerifyReport(mustVerifyOptions(project, false, okProbe))
	if !report.OK {
		t.Errorf("selection findings are advisory and must not flip OK: %+v", report.Checks)
	}
	check, ok := findCheck(report.Checks, selectionCheckName)
	if !ok {
		t.Fatal("verify report carries no selection check")
	}
	if check.Status != verifyWarn {
		t.Fatalf("expected warn, got %+v", check)
	}
	for _, frag := range want {
		if !strings.Contains(check.Detail, frag) {
			t.Errorf("selection detail missing %q; got: %s", frag, check.Detail)
		}
	}
}

// ---------- D16 migration notices ----------

func TestVerifySelection_LegacyBoolWarns(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj","hooks":false}`, "")
	assertSelectionWarn(t, project, "hooks declared by layer", cfg.SelectionWarnLegacyBool, `re-express a deliberate mask as "!*"`)
}

func TestVerifySelection_LegacyBoolTrueIsSilent(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj","hooks":true}`, "")
	if c := selectionCheckFor(t, project); c.Status != verifyPass {
		t.Fatalf("`true` migrates to absent silently, expected pass, got %+v", c)
	}
}

func TestVerifySelection_LegacyRulesScopeTokenWarns(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj","rules":["project"]}`, "")
	assertSelectionWarn(t, project, "rules declared by layer", cfg.SelectionWarnLegacyToken, "rule name")
}

// ---------- D14 present-but-unselected ----------

func TestVerifySelection_UnselectedHookBundleReported(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj","hooks":["alpha"]}`, "")
	seedLegacyHookFile(t, "proj", "alpha")
	seedLegacyHookFile(t, "proj", "beta")
	assertSelectionWarn(t, project, "hooks present but not selected: beta",
		"de-selection is filter-only", "the store copy is NOT deleted")
}

func TestVerifySelection_UnselectedRuleReportedFromGlobalScope(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj","rules":["keep"]}`, "")
	seedCanonicalRuleFile(t, "global", "keep")
	seedCanonicalRuleFile(t, "global", "drop")
	assertSelectionWarn(t, project, "rules present but not selected: drop")
}

func TestVerifySelection_InactiveFilterNeverReportsUnselected(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj"}`, "")
	seedLegacyHookFile(t, "proj", "alpha")
	seedCanonicalRuleFile(t, "global", "drop")
	if c := selectionCheckFor(t, project); c.Status != verifyPass {
		t.Fatalf("an undeclared chain has no filter and nothing to report, got %+v", c)
	}
}

func TestVerifySelection_MaskTokenDeselectsEverything(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj","hooks":["!*"]}`, "")
	seedLegacyHookFile(t, "proj", "alpha")
	assertSelectionWarn(t, project, "hooks present but not selected: alpha")
}

// ---------- D16 settings-backed hooks ----------

func TestVerifySelection_SettingsBackedHookGrandfathered(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj"}`, "")
	seedSettingsBackedHook(t, "proj", "PreToolUse")
	assertSelectionWarn(t, project, `settings-backed hook "PreToolUse"`,
		"grandfathered always-on and exempt from the selection filter",
		"convert it to a named bundle")
}

func TestVerifySelection_SettingsBackedHookWithBundleIsQuiet(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj"}`, "")
	seedSettingsBackedHook(t, "proj", "PreToolUse")
	seedLegacyHookFile(t, "proj", "PreToolUse")
	if c := selectionCheckFor(t, project); c.Status != verifyPass {
		t.Fatalf("an event backed by a same-named bundle is selectable, got %+v", c)
	}
}

// ---------- clean pass ----------

func TestVerifySelection_CleanUndeclaredChain(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj"}`, "")
	c := selectionCheckFor(t, project)
	if c.Status != verifyPass || !strings.Contains(c.Detail, "projection filter inactive") {
		t.Fatalf("expected inactive-filter pass detail, got %+v", c)
	}
}

func TestVerifySelection_CleanActiveSelectionNamesItsKinds(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj","hooks":["alpha"],"rules":["keep"]}`, "")
	seedLegacyHookFile(t, "proj", "alpha")
	seedCanonicalRuleFile(t, "global", "keep")
	c := selectionCheckFor(t, project)
	if c.Status != verifyPass {
		t.Fatalf("a selection that drops nothing must pass, got %+v", c)
	}
	if !strings.Contains(c.Detail, "selection active for hooks, rules") {
		t.Fatalf("pass detail must name the active kinds, got: %s", c.Detail)
	}
}

// seedMCPFile writes a canonical MCP config under ~/.agents/mcp/<scope>/mcp.json
// declaring each named server.
func seedMCPFile(t *testing.T, scope string, servers ...string) {
	t.Helper()
	dir := filepath.Join(cfg.AgentsHome(), "mcp", scope)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	entries := make([]string, 0, len(servers))
	for _, s := range servers {
		entries = append(entries, `"`+s+`":{"command":"echo"}`)
	}
	body := `{"mcpServers":{` + strings.Join(entries, ",") + `}}`
	if err := os.WriteFile(filepath.Join(dir, "mcp.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// blockBucket replaces ~/.agents/<bucket>/<scope> with a regular file, so the
// corresponding store listing fails with a real (non-absence) read error.
func blockBucket(t *testing.T, bucket, scope string) {
	t.Helper()
	root := filepath.Join(cfg.AgentsHome(), bucket)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, scope), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestVerifySelection_UnselectedMCPServerReported(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj","mcp":["keep"]}`, "")
	seedMCPFile(t, "proj", "keep", "drop")
	assertSelectionWarn(t, project, "mcp present but not selected: drop")
}

func TestVerifySelection_GlobalProjectScopeIsNotDoubleWalked(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"global","hooks":["alpha"]}`, "")
	seedLegacyHookFile(t, "global", "alpha")
	seedLegacyHookFile(t, "global", "beta")
	assertSelectionWarn(t, project, "hooks present but not selected: beta")
}

func TestVerifySelection_HookStoreReadFailureIsReported(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj","hooks":["alpha"]}`, "")
	blockBucket(t, "hooks", "proj")
	assertSelectionWarn(t, project,
		"hooks selection could not be audited against the store",
		"settings-backed hooks could not be audited against the hooks store")
}

func TestVerifySelection_RuleStoreReadFailureIsReported(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj","rules":["keep"]}`, "")
	blockBucket(t, "rules", "proj")
	assertSelectionWarn(t, project, "rules selection could not be audited against the store")
}

func TestVerifySelection_SettingsReadFailureIsReported(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj"}`, "")
	dir := filepath.Join(cfg.AgentsHome(), "settings", "proj", "claude-code.json")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	assertSelectionWarn(t, project, `settings-backed hooks could not be read for scope "proj"`)
}

// ---------- D14 provenance-classified project-scope report ----------

// seedStoreSkill writes a hand-authored skill straight into
// ~/.agents/skills/<scope>/<name>: the store copy with no source behind it.
func seedStoreSkill(t *testing.T, scope, name string) string {
	t.Helper()
	dir := filepath.Join(cfg.AgentsHome(), "skills", scope, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+name+"\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// promoteStoreSkill turns a store skill into the shape `da promote` leaves: a
// managed link at the repo-local path pointing back at the store copy, which
// makes the store copy the only real content.
func promoteStoreSkill(t *testing.T, project, name, storeDir string) {
	t.Helper()
	repoLink := filepath.Join(project, ".agents", "skills", name)
	if err := os.MkdirAll(filepath.Dir(repoLink), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(storeDir, repoLink); err != nil {
		t.Fatalf("seed promote link: %v", err)
	}
}

// TestVerifySelection_DeselectedStoreSkillsReportTheirProvenance pins D14's
// reporting contract: a de-selected skill that stays on disk is never silently
// invisible, and the report says WHY it stayed — promoted content and
// hand-authored content are distinguished, because only one of them has a repo
// path pointing back at it.
func TestVerifySelection_DeselectedStoreSkillsReportTheirProvenance(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj","skills":["keep"]}`, "")
	seedStoreSkill(t, "proj", "keep")
	seedStoreSkill(t, "proj", "authored")
	promoteStoreSkill(t, project, "promoted", seedStoreSkill(t, "proj", "promoted"))

	assertSelectionWarn(t, project,
		`skills "authored" is present but not selected`,
		"only machine-fetched, re-materializable content is ever pruned",
		`skills "promoted" is promoted and not selected`,
		"the store copy is the only copy")
}

// TestVerifySelection_DeselectedGlobalSkillIsReportedAsFilterOnly pins R11's
// orthogonal invariant on the reporting side: a global-scope entry is never
// pruned by any project's de-selection, so it is reported by name with no
// provenance question attached.
func TestVerifySelection_DeselectedGlobalSkillIsReportedAsFilterOnly(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj","skills":["keep"]}`, "")
	seedStoreSkill(t, "global", "shared")

	assertSelectionWarn(t, project,
		"skills (global scope) present but not selected: shared",
		"the store copy is NOT deleted")
}

// TestVerifySelection_ProjectStoreReadFailureIsReported: an unreadable
// project-scope bucket must surface, never read as "nothing is de-selected".
func TestVerifySelection_ProjectStoreReadFailureIsReported(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj","skills":["keep"]}`, "")
	blockBucket(t, "skills", "proj")
	assertSelectionWarn(t, project, "the project-scope store could not be audited against the selection")
}

// TestVerifySelection_DeselectedRematerializableSkillIsReportedAsPrunable:
// a project-scope entry that merely LINKS into the store is a reference, not
// the content, so the report says install will converge it away rather than
// claiming it stays forever.
func TestVerifySelection_DeselectedRematerializableSkillIsReportedAsPrunable(t *testing.T) {
	project := withRepoLayer(t, `{"version":2,"project":"proj","skills":["keep"]}`, "")
	shared := seedStoreSkill(t, "global", "shared")
	projScope := filepath.Join(cfg.AgentsHome(), "skills", "proj")
	if err := os.MkdirAll(projScope, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shared, filepath.Join(projScope, "linked")); err != nil {
		t.Fatalf("seed project-scope link: %v", err)
	}

	assertSelectionWarn(t, project,
		`skills "linked" is de-selected and machine-fetched`,
		"re-selecting the name re-materializes it")
}
