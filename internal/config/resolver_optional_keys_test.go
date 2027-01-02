package config

import "testing"

// This file pins the layer-merge half of the hooks/mcp/settings story.
//
// HISTORY. These three keys were tri-state projection flags, and every manifest
// da re-saved gained an explicit `"hooks": false` its author never wrote — an
// injected value that WON the merge and silently disabled an org layer's
// declaration. PR #535 fixed the marshal side; the merge side was always
// correct.
//
// NOW (workspace-member-aggregation D12/D13/D16). hooks and mcp are no longer
// flags at all: they are name-selection lists that merge under the D13 token
// algorithm. The bool form is retired, and D16 grandfathers it
// accepted-with-warning indefinitely rather than hard-breaking old manifests —
// which also disarms the injected-`false` defect for good, because `false` no
// longer masks anything. settings stays a plain scalar bool (RD13), so its
// precedence behavior is untouched and is pinned separately below.

// TestResolveSnapshot_SettingsScalarLayerPrecedence proves the scalar path is
// NOT collateral damage of the set-kind flip: settings still merges
// key-presence-driven last-writer-wins.
func TestResolveSnapshot_SettingsScalarLayerPrecedence(t *testing.T) {
	const orgLayer = "org-layer"

	tests := []struct {
		name            string
		repoRaw         map[string]any
		wantValue       any
		wantActiveLayer string
	}{
		{"absent repo-local defers to org layer", map[string]any{"version": float64(2)}, true, orgLayer},
		{"explicit repo-local false overrides", map[string]any{"version": float64(2), "settings": false}, false, LayerRepoLocal},
		{"explicit repo-local true is preserved", map[string]any{"version": float64(2), "settings": true}, true, LayerRepoLocal},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertSettingsPrecedence(t, orgLayer, tc.repoRaw, tc.wantValue, tc.wantActiveLayer)
		})
	}
}

func assertSettingsPrecedence(t *testing.T, orgLayer string, repoRaw map[string]any, wantValue any, wantActiveLayer string) {
	t.Helper()
	snap := resolveLayersOrFail(t, orgLayer, map[string]any{"settings": true}, repoRaw)
	raw, err := snap.EffectiveRaw()
	if err != nil {
		t.Fatalf("EffectiveRaw: %v", err)
	}
	if got := raw["settings"]; !jsonEqual(got, wantValue) {
		t.Errorf("effective settings: got %v, want %v", got, wantValue)
	}
	if got := snap.FieldAt("settings").ActiveLayer; got != wantActiveLayer {
		t.Errorf("settings provenance: got active layer %q, want %q", got, wantActiveLayer)
	}
}

// resolveLayersOrFail resolves product-defaults → org → repo-local, the minimal
// chain every case in this file uses.
func resolveLayersOrFail(t *testing.T, orgLayer string, orgRaw, repoRaw map[string]any) *Snapshot {
	t.Helper()
	snap, err := resolveSnapshot([]ResolvedLayer{
		{ID: LayerProductDefaults, Present: true, Raw: map[string]any{}},
		{ID: orgLayer, Present: true, Raw: orgRaw},
		{ID: LayerRepoLocal, Present: true, Raw: repoRaw},
	})
	if err != nil {
		t.Fatalf("resolveSnapshot: %v", err)
	}
	return snap
}

// TestResolveSnapshot_LegacySelectionFormsMigrate is D16's migration table,
// executed: every retired form resolves to ABSENT, and every row the table
// marks warned produces exactly one warning attributed to the declaring layer.
//
// Absent is the load-bearing outcome. It is what keeps a retired form from
// ACTIVATING the selection filter, which is in turn what makes consumption
// behavior-preserving for the fleet of manifests carrying an injected `false`
// or a generator-written event-name list (D12/R10).
func TestResolveSnapshot_LegacySelectionFormsMigrate(t *testing.T) {
	const layer = "org-layer"

	tests := []struct {
		name        string
		key         string
		declaration any
		wantNames   []string
		wantWarning string
	}{
		{
			name: "hooks true is silently equivalent to absent", key: "hooks",
			declaration: true,
		},
		{
			name: "hooks false no longer masks and warns", key: "hooks",
			declaration: false,
			wantWarning: `legacy_bool_dropped: false no longer masks and is ignored; re-express a deliberate mask as "!*"`,
		},
		{
			name: "mcp true is silently equivalent to absent", key: "mcp",
			declaration: true,
		},
		{
			name: "mcp false no longer masks and warns", key: "mcp",
			declaration: false,
			wantWarning: `legacy_bool_dropped: false no longer masks and is ignored; re-express a deliberate mask as "!*"`,
		},
		{
			name: "hook event names are dropped with a warning", key: "hooks",
			declaration: []any{"PreToolUse"},
			wantWarning: `legacy_token_dropped: "PreToolUse" is a hook event name, not a hook bundle name`,
		},
		{
			name: "rules scope tokens are dropped with a warning", key: "rules",
			declaration: []any{"project"},
			wantWarning: `legacy_token_dropped: "project" is a scope token, not a rule name`,
		},
		{
			name: "a real rule name survives alongside a dropped scope token", key: "rules",
			declaration: []any{"global", "house-style"},
			wantNames:   []string{"house-style"},
			wantWarning: `legacy_token_dropped: "global" is a scope token, not a rule name`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertLegacyMigration(t, layer, tc.key, tc.declaration, tc.wantNames, tc.wantWarning)
		})
	}
}

func assertLegacyMigration(t *testing.T, layer, key string, declaration any, wantNames []string, wantWarning string) {
	t.Helper()
	snap := resolveLayersOrFail(t, layer,
		map[string]any{key: declaration},
		map[string]any{"version": float64(2)})
	assertEffectiveSelection(t, snap, key, wantNames)
	assertSelectionWarning(t, snap, key, layer, wantWarning)
}

// assertEffectiveSelection checks the resolved list for key. A nil wantNames
// means the key must be ABSENT from the effective config — the state that
// leaves the projection filter inactive.
func assertEffectiveSelection(t *testing.T, snap *Snapshot, key string, wantNames []string) {
	t.Helper()
	raw, err := snap.EffectiveRaw()
	if err != nil {
		t.Fatalf("EffectiveRaw: %v", err)
	}
	got, present := raw[key]
	if wantNames == nil {
		if present && got != nil {
			t.Errorf("effective %s: got %v, want the key absent", key, got)
		}
		return
	}
	want := make([]any, len(wantNames))
	for i, n := range wantNames {
		want[i] = n
	}
	if !jsonEqual(got, want) {
		t.Errorf("effective %s: got %v, want %v", key, got, want)
	}
}

func assertSelectionWarning(t *testing.T, snap *Snapshot, key, layer, want string) {
	t.Helper()
	warnings := snap.SelectionWarnings()
	if want == "" {
		if len(warnings) != 0 {
			t.Errorf("expected no selection warning, got %+v", warnings)
		}
		return
	}
	if len(warnings) != 1 {
		t.Fatalf("expected exactly 1 selection warning, got %+v", warnings)
	}
	w := warnings[0]
	if w.FieldPath != key || w.AttemptedByLayer != layer || w.Outcome != want {
		t.Errorf("warning = %+v, want field=%q layer=%q outcome=%q", w, key, layer, want)
	}
}

// TestResolveSnapshot_LegacyMigrationIsIdempotent pins DC9: migration is a pure
// read-side reinterpretation, so resolving the same layers twice produces the
// same effective config and the same warning stream — there is no state that
// "converges" on a second run.
func TestResolveSnapshot_LegacyMigrationIsIdempotent(t *testing.T) {
	org := map[string]any{"hooks": false, "mcp": true, "rules": []any{"project", "house-style"}}
	repo := map[string]any{"version": float64(2)}

	first := resolveLayersOrFail(t, "org-layer", org, repo)
	second := resolveLayersOrFail(t, "org-layer", org, repo)

	assertEffectiveSelection(t, first, "rules", []string{"house-style"})
	assertEffectiveSelection(t, second, "rules", []string{"house-style"})

	if len(first.SelectionWarnings()) != len(second.SelectionWarnings()) {
		t.Fatalf("warning count drifted between runs: %d then %d",
			len(first.SelectionWarnings()), len(second.SelectionWarnings()))
	}
	for i, w := range first.SelectionWarnings() {
		if w != second.SelectionWarnings()[i] {
			t.Errorf("warning %d drifted: %+v then %+v", i, w, second.SelectionWarnings()[i])
		}
	}
}
