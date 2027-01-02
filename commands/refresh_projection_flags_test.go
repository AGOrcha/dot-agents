package commands

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/AGOrcha/dot-agents/internal/config"
)

// This file pins the GROUND TRUTH for how `da refresh` treats the manifest's
// hooks / mcp / settings keys once config layers (`extends`) are in play.
//
// HISTORY. PR #535 made the three keys POINTERS on AgentsRC so an ABSENT key
// stayed distinguishable from an explicit `false` across a load→save round
// trip; that fixed the MARSHAL side, which had been injecting
// `"hooks": false` into manifests that omitted it. The audit that followed
// found projection read the three keys NOT AT ALL — neither flat nor
// effective — so the reported "my org layer's hooks are ignored" symptom could
// not have had the claimed cause. These tests encoded that as an invariant.
//
// NOW (workspace-member-aggregation D12/D13/D16). Projection DOES consume
// hooks/mcp/rules — but as NAME-SELECTION LISTS, and the filter for a kind
// activates only once some scope declares a list for it. The retired bool form
// never declares one: `true` resolves as absent silently and `false` resolves
// as absent with a warning (D16), so the fleet of manifests carrying an
// injected `false` is unaffected. settings stays a plain scalar bool (RD13).
//
// Three invariants therefore matter:
//
//  1. R10 — BYTE-IDENTICAL PROJECTION. Every chain that declares no selection
//     list produces exactly the artifacts the no-declaration baseline does.
//     This is the guard that made default-on consumption safe to ship without
//     a flag: the flag only ever existed to protect against a fabricated
//     `false`, and D13 retired `false` as a masking primitive.
//
//  2. D16 — the effective value of hooks/mcp is ABSENT for every retired form,
//     while settings keeps its scalar layer precedence.
//
//  3. D12 — once a scope DOES declare a list, the filter bites.

// projectionFlagsHookCommand is the command the seeded canonical hook bundle
// runs. Asserting on it (rather than merely on file existence) proves the
// rendered settings file actually carries the projected hook.
const projectionFlagsHookCommand = "/bin/echo projected"

// projectionFlagsHookBundle is the seeded bundle's NAME — the hooks-selection
// vocabulary under D12, as opposed to the event it fires on.
const projectionFlagsHookBundle = "probe"

// projectionFlagsMCPServer is the seeded global MCP server's name — the
// mcp-selection vocabulary under D12/D15.
const projectionFlagsMCPServer = "probe"

// seedProjectionFlagsHome prepares an isolated HOME/AGENTS_HOME with every
// platform detectable, plus one canonical hook bundle, one MCP config, and one
// cursor settings file in the GLOBAL scope — the three home-store inputs whose
// projection the hooks/mcp/settings manifest keys nominally govern. Returns the
// temp HOME.
func seedProjectionFlagsHome(t *testing.T) string {
	t.Helper()
	tmp := seedAllPlatformInstallSignals(t)
	agentsHome := filepath.Join(tmp, ".agents")
	t.Setenv("AGENTS_HOME", agentsHome)

	writeProjectionFile(t, filepath.Join(agentsHome, "hooks", "global", projectionFlagsHookBundle, "HOOK.yaml"),
		"name: "+projectionFlagsHookBundle+"\nwhen: post_tool_use\nrun:\n  command: "+projectionFlagsHookCommand+"\n")
	writeProjectionFile(t, filepath.Join(agentsHome, "mcp", "global", "mcp.json"),
		`{"mcpServers":{"`+projectionFlagsMCPServer+`":{"command":"/bin/echo","args":["mcp"]}}}`)
	writeProjectionFile(t, filepath.Join(agentsHome, "settings", "global", "cursor.json"),
		`{"projectionProbe":true}`)
	return tmp
}

// seedProjectionFlagsLayer writes an extends layer declaring hooks/mcp/settings
// with the given boolean and returns the local source root holding it.
func seedProjectionFlagsLayer(t *testing.T, value bool) string {
	t.Helper()
	src := t.TempDir()
	body := `{"hooks":` + strconv.FormatBool(value) +
		`,"mcp":` + strconv.FormatBool(value) +
		`,"settings":` + strconv.FormatBool(value) + `}`
	writeProjectionFile(t, filepath.Join(src, "org", "base.json"), body)
	return src
}

func writeProjectionFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// projectionFlagsManifest builds a manifest for a repo named "p". repoDecl is
// the raw JSON fragment for the selection keys (empty ⇒ every key ABSENT);
// layerSrc, when non-empty, adds the local source + extends entry that pulls in
// the layer written by seedProjectionFlagsLayer.
func projectionFlagsManifest(repoDecl, layerSrc string) string {
	sources := `{"type":"local"}`
	extends := ""
	if layerSrc != "" {
		sources += `,{"id":"org","type":"local","path":` + strconv.Quote(layerSrc) + `}`
		extends = `,"extends":["org:org/base.json"]`
	}
	body := `{"version":2,"project":"p","sources":[` + sources + `]` + extends
	if repoDecl != "" {
		body += "," + repoDecl
	}
	return body + "}"
}

// refreshProjectionFlagsRepo registers a repo carrying manifest and runs the real
// `da refresh` over it. Returns the repo path.
func refreshProjectionFlagsRepo(t *testing.T, home, manifest string) string {
	t.Helper()
	repo := filepath.Join(home, "p")
	writeProjectionFile(t, filepath.Join(repo, config.AgentsRCFile), manifest)

	cfg := &config.Config{Version: 1, Projects: map[string]config.Project{}, Agents: map[string]config.Agent{}}
	cfg.AddProject("p", repo)
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	saved := Flags
	Flags = GlobalFlags{Yes: true}
	defer func() { Flags = saved }()

	if err := runRefresh(refreshScope{Project: "p"}, stdRefreshConfigLoader{}, stdImportDeps{}, stdAddDeps{}); err != nil {
		t.Fatalf("runRefresh: %v", err)
	}
	return repo
}

// projectedArtifacts returns every projected repo-local file as
// relative-path → content. The manifest and lock are excluded: they are the
// INPUT this table varies, and the lock additionally records layer digests that
// legitimately differ between rows. Everything else is projection output and is
// expected to be identical across every no-declaration row (R10).
func projectedArtifacts(t *testing.T, repo string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(repo, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, relErr := filepath.Rel(repo, path)
		if relErr != nil {
			return relErr
		}
		if skipProjectionArtifact(rel) {
			return nil
		}
		body, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		out[filepath.ToSlash(rel)] = string(body)
		return nil
	})
	if err != nil {
		t.Fatalf("walking projected repo: %v", err)
	}
	if len(out) == 0 {
		t.Fatal("no projected artifacts found — the fixture projects nothing, so the comparison proves nothing")
	}
	return out
}

func skipProjectionArtifact(rel string) bool {
	base := filepath.Base(rel)
	return base == config.AgentsRCFile || base == config.AgentsLockFile ||
		strings.HasSuffix(base, ".dot-agents-backup")
}

// runProjectionFlagsCase is the whole body of one table row, kept out of the
// t.Run closure so the closure stays a one-liner (S3776).
func runProjectionFlagsCase(t *testing.T, repoDecl string, layer *bool, baseline map[string]string) {
	t.Helper()
	home := seedProjectionFlagsHome(t)
	layerSrc := ""
	if layer != nil {
		layerSrc = seedProjectionFlagsLayer(t, *layer)
	}
	repo := refreshProjectionFlagsRepo(t, home, projectionFlagsManifest(repoDecl, layerSrc))
	assertHooksAndMCPResolveAbsent(t, repo)
	assertArtifactsMatch(t, projectedArtifacts(t, repo), baseline)
}

// assertHooksAndMCPResolveAbsent is D16's effective-value half: every retired
// form resolves to an absent key, which is exactly what leaves the selection
// filter inactive.
func assertHooksAndMCPResolveAbsent(t *testing.T, repo string) {
	t.Helper()
	snap := resolveProjectionFlagsSnapshot(t, repo)
	if snap.Effective.Hooks != nil {
		t.Errorf("effective hooks = %+v, want absent (a retired form never declares a selection)", snap.Effective.Hooks)
	}
	if snap.Effective.MCP != nil {
		t.Errorf("effective mcp = %+v, want absent (a retired form never declares a selection)", snap.Effective.MCP)
	}
}

func resolveProjectionFlagsSnapshot(t *testing.T, repo string) *config.Snapshot {
	t.Helper()
	snap, err := config.NewLayeredResolver().ResolveLocked(repo)
	if err != nil {
		t.Fatalf("ResolveLocked: %v", err)
	}
	return snap
}

func assertArtifactsMatch(t *testing.T, got, want map[string]string) {
	t.Helper()
	if reflect.DeepEqual(got, want) {
		return
	}
	for path, wantBody := range want {
		gotBody, ok := got[path]
		if !ok {
			t.Errorf("projection dropped %s", path)
			continue
		}
		if gotBody != wantBody {
			t.Errorf("projection changed %s:\n got: %s\nwant: %s", path, gotBody, wantBody)
		}
	}
	for path := range got {
		if _, ok := want[path]; !ok {
			t.Errorf("projection added %s, which the baseline does not produce", path)
		}
	}
}

// TestRunRefresh_NoSelectionListProjectsByteIdentically is R10/DC8 executed.
// Every row below declares NO selection list — absent, a retired bool at either
// scope, a retired hook-event list, or a retired rules scope token — and every
// row must project exactly what the baseline row projects, byte for byte.
//
// A regression that made any retired form activate the filter (or mask) shows
// up here as a diff, not as a silently emptied repo.
func TestRunRefresh_NoSelectionListProjectsByteIdentically(t *testing.T) {
	yes, no := true, false
	const allTrue = `"hooks":true,"mcp":true,"settings":true`
	const allFalse = `"hooks":false,"mcp":false,"settings":false`
	const legacyHookEvents = `"hooks":["PreToolUse","PostToolUse"]`
	const legacyRuleScopes = `"rules":["project","global"]`

	baseline := projectedArtifacts(t,
		refreshProjectionFlagsRepo(t, seedProjectionFlagsHome(t), projectionFlagsManifest("", "")))

	cases := []struct {
		name     string
		repoDecl string
		layer    *bool
	}{
		// THE PAYOUT-REPORT SHAPE. Manifest omits everything; an org layer says
		// true. The artifacts must land — this row protects against the
		// originally reported failure mode.
		{"absent-layer-true", "", &yes},
		// The injected-false fleet: a layer, or the repo itself, carries a
		// `false` its author never wrote. It must not mask anything.
		{"absent-layer-false", "", &no},
		{"repo-false-layer-true", allFalse, &yes},
		{"repo-true-layer-false", allTrue, &no},
		// D16's retired vocabularies: event names are not bundle names and
		// scope tokens are not rule names, so both drop to absent.
		{"repo-legacy-hook-events", legacyHookEvents, nil},
		{"repo-legacy-rule-scopes", legacyRuleScopes, nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runProjectionFlagsCase(t, tc.repoDecl, tc.layer, baseline)
		})
	}
}

// TestRunRefresh_SettingsKeepsScalarPrecedence pins the one key this amendment
// deliberately did NOT convert (RD13): settings is still a scalar bool whose
// value is decided by key presence across the layer stack.
func TestRunRefresh_SettingsKeepsScalarPrecedence(t *testing.T) {
	yes, no := true, false
	cases := []struct {
		name     string
		repoDecl string
		layer    *bool
		want     string
	}{
		{"absent-no-layer", "", nil, "absent"},
		{"absent-layer-true", "", &yes, "true"},
		{"repo-false-layer-true", `"settings":false`, &yes, "false"},
		{"repo-true-layer-false", `"settings":true`, &no, "true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runSettingsPrecedenceCase(t, tc.repoDecl, tc.layer, tc.want)
		})
	}
}

func runSettingsPrecedenceCase(t *testing.T, repoDecl string, layer *bool, want string) {
	t.Helper()
	home := seedProjectionFlagsHome(t)
	layerSrc := ""
	if layer != nil {
		layerSrc = seedProjectionFlagsLayer(t, *layer)
	}
	repo := refreshProjectionFlagsRepo(t, home, projectionFlagsManifest(repoDecl, layerSrc))
	snap := resolveProjectionFlagsSnapshot(t, repo)
	if got := describeEffectiveBool(snap.Effective.Settings); got != want {
		t.Errorf("effective settings = %s, want %s", got, want)
	}
	if _, err := os.Lstat(filepath.Join(repo, ".cursor", "settings.json")); err != nil {
		t.Errorf("settings: .cursor/settings.json not projected: %v", err)
	}
}

func describeEffectiveBool(b *bool) string {
	if b == nil {
		return "absent"
	}
	return strconv.FormatBool(*b)
}

// TestRunRefresh_DeclaredSelectionFilters is D12's other half: once a scope
// declares a list, the filter bites. Without this the byte-identical table
// above would pass trivially on an implementation that never filters at all.
func TestRunRefresh_DeclaredSelectionFilters(t *testing.T) {
	cases := []struct {
		name       string
		repoDecl   string
		wantHook   bool
		wantServer bool
	}{
		{
			// Per-kind independence: masking hooks says nothing about mcp, whose
			// filter stays inactive because no scope declared an mcp list.
			name:       "masking hooks with !* drops the bundle but leaves mcp alone",
			repoDecl:   `"hooks":["` + config.SelectionMaskToken + `"]`,
			wantServer: true,
		},
		{
			name:       "selecting the bundle by name keeps it",
			repoDecl:   `"hooks":["` + projectionFlagsHookBundle + `"]`,
			wantHook:   true,
			wantServer: true,
		},
		{
			// An exclusion subtracts from what LOWER scopes included; with
			// nothing included anywhere the resolved selection is empty, so the
			// rendered artifact carries no servers at all. The per-name
			// "higher scope excludes what a lower one included" algebra is
			// pinned in internal/config; this row pins the end-to-end wiring.
			name:     "an exclusion-only mcp list resolves empty and renders no server",
			repoDecl: `"mcp":["!` + projectionFlagsMCPServer + `"]`,
			wantHook: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runDeclaredSelectionCase(t, tc.repoDecl, tc.wantHook, tc.wantServer)
		})
	}
}

func runDeclaredSelectionCase(t *testing.T, repoDecl string, wantHook, wantServer bool) {
	t.Helper()
	home := seedProjectionFlagsHome(t)
	repo := refreshProjectionFlagsRepo(t, home, projectionFlagsManifest(repoDecl, ""))
	assertProjectedContains(t, filepath.Join(repo, ".claude", "settings.local.json"),
		projectionFlagsHookCommand, wantHook, "hook bundle")
	assertProjectedContains(t, filepath.Join(repo, ".mcp.json"),
		projectionFlagsMCPServer, wantServer, "mcp server")
}

// assertProjectedContains checks whether a projected artifact carries needle.
// A missing artifact counts as "not carrying it": de-selecting the only entry
// legitimately leaves nothing worth rendering.
func assertProjectedContains(t *testing.T, path, needle string, want bool, what string) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("reading %s: %v", path, err)
	}
	got := err == nil && strings.Contains(string(body), needle)
	if got != want {
		t.Errorf("%s in %s: present=%v, want %v; content:\n%s", what, path, got, want, body)
	}
}
