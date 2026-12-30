package workflow

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AGOrcha/dot-agents/internal/config"
)

func TestValidateProfileKind(t *testing.T) {
	for _, k := range []string{profileKindExecutor, profileKindVerifier, profileKindReviewer, profileKindOrchestrator} {
		if err := validateProfileKind(k); err != nil {
			t.Fatalf("stage %q should be valid: %v", k, err)
		}
	}
	if err := validateProfileKind("nonsense"); err == nil {
		t.Fatal("expected error for unknown kind")
	}
}

func TestDecodeProfilePromptFiles(t *testing.T) {
	raw := map[string]any{
		"stage_profiles": map[string]any{
			"verifier": map[string]any{
				"cli-runner": map[string]any{
					// mixed legacy string + source-aware object form; blank, pathless
					// object, and non-string/non-object entries are dropped
					"prompt_files": []any{
						"verifiers/verifier.base.md",
						map[string]any{"source": "acme", "path": "verifiers/cli-runner.md", "version": "v2"},
						" ",
						map[string]any{"source": "no-path"},
						42,
					},
				},
				"no-files": map[string]any{"label": "x"},
			},
		},
	}
	// matched + entries (blank dropped, order preserved, source/version preserved)
	got, matched := decodeProfilePromptFiles(raw, "verifier", "cli-runner")
	if !matched {
		t.Fatal("cli-runner should be matched")
	}
	want := []config.PromptFileRef{
		{Path: "verifiers/verifier.base.md"},
		{Source: "acme", Path: "verifiers/cli-runner.md", Version: "v2"},
	}
	if len(got) != len(want) {
		t.Fatalf("entries = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("entry[%d] = %#v, want %#v", i, got[i], want[i])
		}
	}
	// profile exists, no prompt_files
	if g, matched := decodeProfilePromptFiles(raw, "verifier", "no-files"); !matched || len(g) != 0 {
		t.Fatalf("no-files: got %#v matched=%t, want matched empty", g, matched)
	}
	// missing slug
	if _, matched := decodeProfilePromptFiles(raw, "verifier", "ghost"); matched {
		t.Fatal("ghost slug must be unmatched")
	}
	// missing stage map
	if _, matched := decodeProfilePromptFiles(raw, "reviewer", "x"); matched {
		t.Fatal("absent reviewer stage map must be unmatched")
	}
	// no stage_profiles key at all
	if _, matched := decodeProfilePromptFiles(map[string]any{}, "verifier", "x"); matched {
		t.Fatal("absent stage_profiles must be unmatched")
	}
}

func TestDecodeProfileModelRoute(t *testing.T) {
	raw := map[string]any{
		"stage_profiles": map[string]any{
			"reviewer": map[string]any{
				"cross-harness-adversarial": map[string]any{
					"model":        " gpt-5.4 ",
					"model_family": " gpt ",
				},
			},
		},
	}
	model, family := decodeProfileModelRoute(raw, profileKindReviewer, "cross-harness-adversarial")
	if model != "gpt-5.4" || family != "gpt" {
		t.Fatalf("route = %q/%q, want gpt-5.4/gpt", model, family)
	}
	if model, family := decodeProfileModelRoute(raw, profileKindReviewer, "ghost"); model != "" || family != "" {
		t.Fatalf("missing slug route = %q/%q, want empty", model, family)
	}
	// missing stage map
	if model, family := decodeProfileModelRoute(raw, profileKindVerifier, "unit"); model != "" || family != "" {
		t.Fatalf("missing stage route = %q/%q, want empty", model, family)
	}
	// no stage_profiles key at all
	if model, family := decodeProfileModelRoute(map[string]any{}, profileKindReviewer, "x"); model != "" || family != "" {
		t.Fatalf("absent stage_profiles route = %q/%q, want empty", model, family)
	}
	// present profile with no model/family fields → empty strings, still matched elsewhere
	partial := map[string]any{"stage_profiles": map[string]any{"verifier": map[string]any{"unit": map[string]any{"label": "U"}}}}
	if model, family := decodeProfileModelRoute(partial, profileKindVerifier, "unit"); model != "" || family != "" {
		t.Fatalf("model-less profile route = %q/%q, want empty", model, family)
	}
}

func TestResolvePromptRef(t *testing.T) {
	project := t.TempDir()
	home := t.TempDir()
	mkfile := func(root, rel string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// repo-local committed overlay (full .agents/... ref) + a logical name in both scopes
	mkfile(project, ".agents/prompts/verifiers/cli-runner.project.md")
	mkfile(project, ".agents/prompts/verifiers/both.md")
	mkfile(home, "prompts/verifiers/both.md")
	mkfile(home, "prompts/verifiers/verifier.base.md")
	absent := "verifiers/ghost.md"

	cases := []struct {
		name       string
		entry      string
		wantScope  string
		wantExists bool
	}{
		{"full repo ref", ".agents/prompts/verifiers/cli-runner.project.md", "repo-local", true},
		{"logical repo wins over shared", "verifiers/both.md", "repo-local", true},
		{"logical shared-home", "verifiers/verifier.base.md", "shared-home", true},
		{"unresolved", absent, "unresolved", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := resolveLocalPromptRef(project, home, tc.entry)
			if e.Ref != tc.entry {
				t.Fatalf("ref = %q, want %q", e.Ref, tc.entry)
			}
			if e.Scope != tc.wantScope {
				t.Fatalf("scope = %q, want %q", e.Scope, tc.wantScope)
			}
			if e.Exists != tc.wantExists {
				t.Fatalf("exists = %t, want %t", e.Exists, tc.wantExists)
			}
		})
	}
}

// snapshotWithProfiles installs an appTypeSnapshot seam returning a Snapshot whose
// effective config carries the given verifier / reviewer profiles (a slug->profile
// JSON object) under the unified stage_profiles map.
func snapshotWithProfiles(t *testing.T, verifierProfiles, reviewerProfiles string) {
	t.Helper()
	orig := appTypeSnapshot
	t.Cleanup(func() { appTypeSnapshot = orig })
	sp := map[string]map[string]config.StageProfile{}
	parse := func(stage, raw string) {
		if raw == "" {
			return
		}
		var m map[string]config.StageProfile
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatalf("parse %s profiles: %v", stage, err)
		}
		sp[stage] = m
	}
	parse(profileKindVerifier, verifierProfiles)
	parse(profileKindReviewer, reviewerProfiles)
	eff := config.AgentsRC{Version: 1}
	if len(sp) > 0 {
		eff.StageProfiles = sp
	}
	appTypeSnapshot = func(string) (*config.Snapshot, error) {
		return &config.Snapshot{Effective: eff}, nil
	}
}

func TestComposeProfilePrompt_VerifierBaseFirst(t *testing.T) {
	project := t.TempDir()
	home := t.TempDir()
	write := func(root, rel string) {
		p := filepath.Join(root, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(home, "prompts/verifiers/verifier.base.md")
	write(home, "prompts/verifiers/cli-runner.md")
	write(project, ".agents/prompts/verifiers/cli-runner.project.md")

	snapshotWithProfiles(t, `{"cli-runner":{"model":"claude-opus-4-8","model_family":"claude","prompt_files":["verifiers/verifier.base.md","verifiers/cli-runner.md","verifiers/cli-runner.project.md"]}}`, "")

	view, err := composeProfilePrompt(project, home, profileKindVerifier, "cli-runner")
	if err != nil {
		t.Fatal(err)
	}
	if !view.Matched || len(view.Entries) != 3 {
		t.Fatalf("matched=%t entries=%d, want matched 3", view.Matched, len(view.Entries))
	}
	if view.Model != "claude-opus-4-8" || view.ModelFamily != "claude" {
		t.Fatalf("route = %q/%q, want claude-opus-4-8/claude", view.Model, view.ModelFamily)
	}
	// base-first order preserved; scopes resolved per file (base/per-type shared, overlay repo)
	wantScope := []string{"shared-home", "shared-home", "repo-local"}
	for i, e := range view.Entries {
		if !e.Exists {
			t.Fatalf("entry %d (%s) unresolved", i, e.Ref)
		}
		if e.Scope != wantScope[i] {
			t.Fatalf("entry %d scope = %q, want %q", i, e.Scope, wantScope[i])
		}
	}
}

// TestComposeProfilePrompt_Override proves a higher scope changing the merged
// profile's prompt_files list changes the effective composition — the same
// override path execution_profile rides (verifier/reviewer_profiles are
// scope-merged config).
func TestComposeProfilePrompt_Override(t *testing.T) {
	project := t.TempDir()
	home := t.TempDir()
	// base list
	snapshotWithProfiles(t, `{"unit":{"prompt_files":["verifiers/verifier.base.md","verifiers/unit.md"]}}`, "")
	base, err := composeProfilePrompt(project, home, profileKindVerifier, "unit")
	if err != nil || len(base.Entries) != 2 {
		t.Fatalf("base compose: %v entries=%d", err, len(base.Entries))
	}
	// higher scope replaced the array (CategoryScalar wholesale replace) — add an overlay
	snapshotWithProfiles(t, `{"unit":{"prompt_files":["verifiers/verifier.base.md","verifiers/unit.md","verifiers/unit.project.md"]}}`, "")
	over, err := composeProfilePrompt(project, home, profileKindVerifier, "unit")
	if err != nil {
		t.Fatal(err)
	}
	if len(over.Entries) != 3 || over.Entries[2].Ref != "verifiers/unit.project.md" {
		t.Fatalf("override should add a third entry, got %#v", over.Entries)
	}
}

func TestComposeProfilePrompt_Reviewer(t *testing.T) {
	project := t.TempDir()
	home := t.TempDir()
	snapshotWithProfiles(t, "", `{"architecture-standards":{"prompt_files":["reviewers/reviewer.base.md","reviewers/architecture-standards.md"]}}`)
	view, err := composeProfilePrompt(project, home, profileKindReviewer, "architecture-standards")
	if err != nil {
		t.Fatal(err)
	}
	if !view.Matched || len(view.Entries) != 2 {
		t.Fatalf("reviewer compose: matched=%t entries=%d", view.Matched, len(view.Entries))
	}
}

func TestComposeProfilePrompt_Unmatched(t *testing.T) {
	snapshotWithProfiles(t, `{"unit":{"prompt_files":["x"]}}`, "")
	view, err := composeProfilePrompt(t.TempDir(), t.TempDir(), profileKindVerifier, "ghost")
	if err != nil {
		t.Fatal(err)
	}
	if view.Matched || len(view.Entries) != 0 {
		t.Fatalf("ghost should be unmatched with no entries, got %#v", view)
	}
}

func TestComposeProfilePrompt_BadKind(t *testing.T) {
	if _, err := composeProfilePrompt(t.TempDir(), t.TempDir(), "bogus", "x"); err == nil {
		t.Fatal("expected error for bad kind")
	}
}

func TestComposeProfilePrompt_SnapshotErrors(t *testing.T) {
	orig := appTypeSnapshot
	t.Cleanup(func() { appTypeSnapshot = orig })
	// non-missing error propagates
	appTypeSnapshot = func(string) (*config.Snapshot, error) {
		return nil, fmt.Errorf("boom: locked layer missing from cache")
	}
	if _, err := composeProfilePrompt(t.TempDir(), t.TempDir(), profileKindVerifier, "unit"); err == nil {
		t.Fatal("expected snapshot error to propagate")
	}
	// missing-manifest error is swallowed to an unmatched view
	appTypeSnapshot = func(string) (*config.Snapshot, error) {
		return nil, fmt.Errorf("no %s found at /x", config.AgentsRCFile)
	}
	view, err := composeProfilePrompt(t.TempDir(), t.TempDir(), profileKindVerifier, "unit")
	if err != nil || view.Matched {
		t.Fatalf("missing-manifest should yield unmatched view: matched=%t err=%v", view.Matched, err)
	}
}

func TestResolvePromptRef_AbsoluteLiteral(t *testing.T) {
	dir := t.TempDir()
	abs := filepath.Join(dir, "abs.md")
	if err := os.WriteFile(abs, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := resolveLocalPromptRef(t.TempDir(), "", abs)
	if e.Scope != "literal" || !e.Exists {
		t.Fatalf("absolute existing path should be literal+exists, got scope=%q exists=%t", e.Scope, e.Exists)
	}
}

func TestRunWorkflowResolvePrompt(t *testing.T) {
	// missing slug + bad kind error early, no project needed
	if err := runWorkflowResolvePrompt("verifier", ""); err == nil {
		t.Fatal("empty slug must error")
	}
	if err := runWorkflowResolvePrompt("bogus", "x"); err == nil {
		t.Fatal("bad kind must error")
	}
	// end-to-end render against a real repo .agentsrc.json
	repo := setupWorkflowAppTypesProject(t, `{
  "project":"t","version":1,"sources":[{"type":"local"}],
  "verifier_profiles":{"cli-runner":{"prompt_files":["verifiers/verifier.base.md","verifiers/cli-runner.project.md"]}}
}`)
	out := captureWorkflowOutput(t, repo, func() error {
		return runWorkflowResolvePrompt(profileKindVerifier, "cli-runner")
	})
	if !strings.Contains(out, "matched : true") || !strings.Contains(out, "cli-runner") {
		t.Fatalf("resolve-prompt output missing expected content:\n%s", out)
	}
	if !strings.Contains(out, "composition (base-first)") {
		t.Fatalf("expected composition listing:\n%s", out)
	}
}

func TestResolvePromptCmd_Execute(t *testing.T) {
	// Drives the cobra command (constructor + RunE wrapper) end-to-end.
	repo := setupWorkflowAppTypesProject(t, `{
  "project":"t","version":1,"sources":[{"type":"local"}],
  "verifier_profiles":{"cli-runner":{"prompt_files":["verifiers/verifier.base.md","verifiers/cli-runner.project.md"]}}
}`)
	out := captureWorkflowOutput(t, repo, func() error {
		cmd := newWorkflowResolvePromptCmd()
		cmd.SetArgs([]string{"--kind", "verifier", "--slug", "cli-runner"})
		return cmd.Execute()
	})
	if !strings.Contains(out, "matched : true") || !strings.Contains(out, "cli-runner") {
		t.Fatalf("resolve-prompt cmd output missing expected content:\n%s", out)
	}
}

func TestRunWorkflowResolvePrompt_JSON(t *testing.T) {
	prior := deps.Flags.JSON
	deps.Flags.JSON = func() bool { return true }
	t.Cleanup(func() { deps.Flags.JSON = prior })
	repo := setupWorkflowAppTypesProject(t, `{
  "project":"t","version":1,"sources":[{"type":"local"}],
  "reviewer_profiles":{"architecture-standards":{"prompt_files":["reviewers/reviewer.base.md"]}}
}`)
	out := captureWorkflowOutput(t, repo, func() error {
		return runWorkflowResolvePrompt(profileKindReviewer, "architecture-standards")
	})
	var v composedPromptView
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("json branch should emit a valid composedPromptView: %v\n%s", err, out)
	}
	if !v.Matched || v.Kind != profileKindReviewer || v.Slug != "architecture-standards" {
		t.Fatalf("json view = %#v", v)
	}
}

// --- source-qualified prompt files -----------------------------------------

// promptPin is one prompt unit staged into a fixture: the ref, the digest the
// lock pins it at, and whether its content-addressed cache entry exists.
type promptPin struct {
	ref    config.PromptUnitRef
	digest string
	cached bool
}

// promptSourceFixture builds an isolated AGENTS_HOME + project whose
// .agentsrc.lock pins the given prompt units, optionally materializing each
// unit's cached bytes. It returns the project path, the home path, and the
// lock's units map (the exact offline inputs resolvePromptRef consumes).
func promptSourceFixture(t *testing.T, pins ...promptPin) (string, string, map[string]config.LockedUnit) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("AGENTS_HOME", home)
	project := t.TempDir()
	units := map[string]config.LockedUnit{}
	for _, p := range pins {
		units[p.ref.Key()] = config.LockedUnit{Kind: config.UnitKindPrompt, Digest: p.digest}
		if !p.cached {
			continue
		}
		path := config.CachedPromptPath(p.ref, p.digest)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("# prompt\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := config.WriteUnitsLock(project, config.UnitsLock{Units: units}); err != nil {
		t.Fatal(err)
	}
	read, err := config.ReadUnits(project)
	if err != nil {
		t.Fatal(err)
	}
	return project, home, read.Units
}

// promptRefCase is one resolvePromptRef expectation: the resolved ref/scope/
// source triple plus whether the entry must exist and carry a sync hint.
type promptRefCase struct {
	name       string
	entry      config.PromptFileRef
	wantRef    string
	wantScope  string
	wantSource string
	wantExists bool
	wantHint   bool
}

// assertPromptRefCase asserts a resolved entry against its expectation.
func assertPromptRefCase(t *testing.T, e composedPromptEntry, tc promptRefCase) {
	t.Helper()
	if e.Ref != tc.wantRef {
		t.Fatalf("ref = %q, want %q", e.Ref, tc.wantRef)
	}
	if e.Scope != tc.wantScope || e.Exists != tc.wantExists {
		t.Fatalf("scope/exists = %q/%t, want %q/%t", e.Scope, e.Exists, tc.wantScope, tc.wantExists)
	}
	if e.Source != tc.wantSource {
		t.Fatalf("source = %q, want %q", e.Source, tc.wantSource)
	}
	assertPromptRefHint(t, e, tc)
}

// assertPromptRefHint asserts the sync-hint and cache-path halves of a
// resolved entry.
func assertPromptRefHint(t *testing.T, e composedPromptEntry, tc promptRefCase) {
	t.Helper()
	if tc.wantHint && !strings.Contains(e.Hint, "da config sync") {
		t.Fatalf("hint = %q, want a `da config sync` hint", e.Hint)
	}
	if !tc.wantHint && e.Hint != "" {
		t.Fatalf("unexpected hint %q", e.Hint)
	}
	if tc.wantExists && !strings.Contains(e.Resolved, "cache") {
		t.Fatalf("resolved = %q, want a path under the config cache", e.Resolved)
	}
}

func TestResolvePromptRef_SourceQualified(t *testing.T) {
	base := config.PromptUnitRef{SourceID: "team", Path: "verifiers/verifier.base.md"}
	tsLint := config.PromptUnitRef{SourceID: "team", Path: "verifiers/ts-lint.md"}
	pruned := config.PromptUnitRef{SourceID: "team", Path: "verifiers/pruned.md"}
	project, home, units := promptSourceFixture(t,
		promptPin{ref: base, digest: "aaa111", cached: true},
		promptPin{ref: tsLint, digest: "bbb222", cached: true},
		promptPin{ref: pruned, digest: "ccc333"}, // pinned, cache never populated
	)
	env := promptResolveEnv{
		projectPath: project,
		agentsHome:  home,
		sources:     config.SourceIndex([]config.Source{{ID: "team", Type: "git", URL: "file:///team"}}),
		units:       units,
	}

	cases := []promptRefCase{
		{
			name:       "typed object resolves from the cache",
			entry:      config.PromptFileRef{Source: "team", Path: "verifiers/verifier.base.md"},
			wantRef:    "team:verifiers/verifier.base.md",
			wantScope:  "source",
			wantSource: "team",
			wantExists: true,
		},
		{
			name:       "colon string with a declared source prefix",
			entry:      config.PromptFileRef{Path: "team:verifiers/ts-lint.md"},
			wantRef:    "team:verifiers/ts-lint.md",
			wantScope:  "source",
			wantSource: "team",
			wantExists: true,
		},
		{
			// The prefix names no declared source, so the whole string keeps
			// local-path semantics (and resolves nowhere in this fixture).
			name:      "colon string with an undeclared prefix stays a local path",
			entry:     config.PromptFileRef{Path: "nope:verifiers/ts-lint.md"},
			wantRef:   "nope:verifiers/ts-lint.md",
			wantScope: "unresolved",
		},
		{
			name:       "pruned cache is unresolved with a sync hint",
			entry:      config.PromptFileRef{Source: "team", Path: "verifiers/pruned.md"},
			wantRef:    "team:verifiers/pruned.md",
			wantScope:  "unresolved",
			wantSource: "team",
			wantHint:   true,
		},
		{
			name:       "never-synced prompt is unresolved with a sync hint",
			entry:      config.PromptFileRef{Source: "team", Path: "verifiers/new.md"},
			wantRef:    "team:verifiers/new.md",
			wantScope:  "unresolved",
			wantSource: "team",
			wantHint:   true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertPromptRefCase(t, resolvePromptRef(env, tc.entry), tc)
		})
	}
}

// TestComposeProfilePrompt_SourceQualified is the end-to-end command view: a team
// layer's stage profile mixing typed source refs, a source-prefixed string, and a
// local path composes base-first with per-entry scopes.
func TestComposeProfilePrompt_SourceQualified(t *testing.T) {
	base := config.PromptUnitRef{SourceID: "team", Path: "verifiers/verifier.base.md"}
	tsLint := config.PromptUnitRef{SourceID: "team", Path: "verifiers/ts-lint.md"}
	project, home, _ := promptSourceFixture(t,
		promptPin{ref: base, digest: "aaa111", cached: true},
		promptPin{ref: tsLint, digest: "bbb222", cached: true},
	)
	local := filepath.Join(project, ".agents", "prompts", "verifiers", "local.md")
	if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	orig := appTypeSnapshot
	t.Cleanup(func() { appTypeSnapshot = orig })
	appTypeSnapshot = func(string) (*config.Snapshot, error) {
		return &config.Snapshot{Effective: config.AgentsRC{
			Version: 1,
			Sources: []config.Source{{ID: "team", Type: "git", URL: "file:///team"}},
			StageProfiles: map[string]map[string]config.StageProfile{
				profileKindVerifier: {"ts-lint": {PromptFiles: []config.PromptFileRef{
					{Source: "team", Path: "verifiers/verifier.base.md"},
					{Path: "team:verifiers/ts-lint.md"},
					{Path: "verifiers/local.md"},
				}}},
			},
		}}, nil
	}

	view, err := composeProfilePrompt(project, home, profileKindVerifier, "ts-lint")
	if err != nil {
		t.Fatal(err)
	}
	if !view.Matched || len(view.Entries) != 3 {
		t.Fatalf("matched=%t entries=%d, want matched 3", view.Matched, len(view.Entries))
	}
	wantScope := []string{"source", "source", "repo-local"}
	for i, e := range view.Entries {
		if !e.Exists {
			t.Fatalf("entry %d (%s) unresolved: %s", i, e.Ref, e.Hint)
		}
		if e.Scope != wantScope[i] {
			t.Fatalf("entry %d scope = %q, want %q", i, e.Scope, wantScope[i])
		}
	}
	if view.Entries[0].Source != "team" || view.Entries[2].Source != "" {
		t.Fatalf("source provenance = %q/%q, want team/empty", view.Entries[0].Source, view.Entries[2].Source)
	}
}

// TestComposeProfilePrompt_CorruptLock proves the offline lock read is a real
// input, not a best-effort one: an unreadable .agentsrc.lock surfaces as an error
// rather than silently composing with zero prompt pins.
func TestComposeProfilePrompt_CorruptLock(t *testing.T) {
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, config.AgentsLockFile), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	snapshotWithProfiles(t, `{"unit":{"prompt_files":["verifiers/unit.md"]}}`, "")
	if _, err := composeProfilePrompt(project, t.TempDir(), profileKindVerifier, "unit"); err == nil {
		t.Fatal("expected a corrupt lock to fail the composition")
	}
}

func TestRenderComposedPrompt_SourceHint(t *testing.T) {
	out := captureWorkflowStdout(t, func() {
		renderComposedPrompt(composedPromptView{Kind: "verifier", Slug: "ts-lint", Matched: true, Entries: []composedPromptEntry{
			{Ref: "team:verifiers/verifier.base.md", Resolved: "~/.agents/cache/config/team/base", Scope: "source", Source: "team", Exists: true},
			{Ref: "team:verifiers/ts-lint.md", Scope: "unresolved", Source: "team", Hint: "run `da config sync`"},
		}})
	})
	if !strings.Contains(out, "source -> ~/.agents/cache/config/team/base") {
		t.Fatalf("resolved source entry should render its cached path:\n%s", out)
	}
	if !strings.Contains(out, "team:verifiers/ts-lint.md") || !strings.Contains(out, "da config sync") {
		t.Fatalf("unresolved source entry should render its hint:\n%s", out)
	}
}

func TestRenderComposedPrompt_EdgeCases(t *testing.T) {
	// unmatched
	out := captureWorkflowStdout(t, func() {
		renderComposedPrompt(composedPromptView{Kind: "verifier", Slug: "ghost", Matched: false})
	})
	if !strings.Contains(out, "no stage_profiles.verifier entry") {
		t.Fatalf("unmatched render missing notice:\n%s", out)
	}
	// matched, no prompt_files
	out = captureWorkflowStdout(t, func() {
		renderComposedPrompt(composedPromptView{Kind: "verifier", Slug: "x", Matched: true})
	})
	if !strings.Contains(out, "no prompt_files") {
		t.Fatalf("empty render missing notice:\n%s", out)
	}
}
