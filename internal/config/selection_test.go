package config

import (
	"reflect"
	"strings"
	"testing"
)

// selectionChain resolves a value-precedence chain of `hooks` declarations —
// index 0 is the LOWEST-precedence scope — and returns the resolved names, or
// nil when no scope activated the selection.
func selectionChain(t *testing.T, declarations ...any) []string {
	t.Helper()
	snap, err := resolveSnapshot(selectionLayers(declarations))
	if err != nil {
		t.Fatalf("resolveSnapshot: %v", err)
	}
	return snap.Effective.Hooks.selectedNames()
}

// selectionChainErr is selectionChain's failure twin: it returns the validation
// error instead of failing the test.
func selectionChainErr(declarations ...any) error {
	_, err := resolveSnapshot(selectionLayers(declarations))
	return err
}

func selectionLayers(declarations []any) []ResolvedLayer {
	layers := make([]ResolvedLayer, 0, len(declarations))
	for i, decl := range declarations {
		raw := map[string]any{}
		if decl != nil {
			raw["hooks"] = decl
		}
		layers = append(layers, ResolvedLayer{ID: selectionLayerID(i), Present: true, Raw: raw})
	}
	return layers
}

func selectionLayerID(i int) string {
	return []string{"scope-0", "scope-1", "scope-2", "scope-3"}[i]
}

// TestSelectionTokenAlgorithm executes D13's evaluation order across the
// value-precedence chain: per scope, lowest to highest, apply own `!*`, add own
// plain names, remove own `!name`.
func TestSelectionTokenAlgorithm(t *testing.T) {
	tests := []struct {
		name         string
		declarations []any
		want         []string
	}{
		{
			name:         "absent everywhere leaves the filter inactive",
			declarations: []any{nil, nil},
			want:         nil,
		},
		{
			name:         "a single scope's plain names are the selection",
			declarations: []any{[]any{"a", "b"}},
			want:         []string{"a", "b"},
		},
		{
			name:         "plain names union across scopes in precedence order",
			declarations: []any{[]any{"a"}, []any{"b"}},
			want:         []string{"a", "b"},
		},
		{
			name:         "a repeated name is not duplicated",
			declarations: []any{[]any{"a", "b"}, []any{"b", "c"}},
			want:         []string{"a", "b", "c"},
		},
		{
			name:         "an empty list is equivalent to absent and never masks",
			declarations: []any{[]any{"a"}, []any{}},
			want:         []string{"a"},
		},
		{
			name:         "a higher scope's !name beats a lower scope's inclusion",
			declarations: []any{[]any{"a", "b"}, []any{"!b"}},
			want:         []string{"a"},
		},
		{
			name:         "!* clears everything accumulated from lower scopes",
			declarations: []any{[]any{"a", "b"}, []any{SelectionMaskToken}},
			want:         []string{},
		},
		{
			name:         "!* then plain names reads as reset-to-exactly-this-list",
			declarations: []any{[]any{"a", "b"}, []any{SelectionMaskToken, "c"}},
			want:         []string{"c"},
		},
		{
			name:         "a higher scope re-includes a name a lower scope excluded",
			declarations: []any{[]any{"a"}, []any{"!a"}, []any{"a"}},
			want:         []string{"a"},
		},
		{
			name:         "a higher scope re-includes a name a lower scope masked",
			declarations: []any{[]any{"a", "b"}, []any{SelectionMaskToken}, []any{"b"}},
			want:         []string{"b"},
		},
		{
			name:         "an exclusion for a name nobody declared is inert but still activates",
			declarations: []any{[]any{"!ghost"}},
			want:         []string{},
		},
		{
			// D13's three steps run in a FIXED order, so a token's position
			// inside its own list is irrelevant: `!*` clears first even when it
			// is written after a plain name.
			name:         "token position within one scope's list does not matter",
			declarations: []any{[]any{"a"}, []any{"c", SelectionMaskToken, "b"}},
			want:         []string{"c", "b"},
		},
		{
			name:         "a scope's own !name cannot be resurrected by its own !*",
			declarations: []any{[]any{"a", "b"}, []any{SelectionMaskToken, "b", "!a"}},
			want:         []string{"b"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertSelectionChain(t, tc.declarations, tc.want)
		})
	}
}

// assertSelectionChain keeps the table closure a one-liner (S3776). nil and
// empty are DIFFERENT expectations: nil means no scope declared a list (filter
// inactive), empty means a scope declared one and nothing survived it.
func assertSelectionChain(t *testing.T, declarations []any, want []string) {
	t.Helper()
	got := selectionChain(t, declarations...)
	if (got == nil) != (want == nil) {
		t.Fatalf("resolved = %#v, want %#v (an inactive filter is nil, a declared-empty one is not)", got, want)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("resolved = %#v, want %#v", got, want)
	}
}

// TestSelectionSameScopeContradictionIsRejected pins D13's one hard error: a
// single scope declaring both a name and its own exclusion is an author
// decision, never an implicit tie-break.
func TestSelectionSameScopeContradictionIsRejected(t *testing.T) {
	err := selectionChainErr([]any{"a", "!a"})
	if err == nil {
		t.Fatal("expected a validation error for a same-scope name/!name contradiction")
	}
	for _, want := range []string{"scope-0", `"a"`, `"!a"`, "must pick one"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q must mention %s", err, want)
		}
	}
}

// TestSelectionContradictionAcrossScopesIsLegal is the contradiction check's
// boundary: the rejection is SAME-scope only. Across scopes, `!name` over an
// inclusion is the primary mechanism of the whole model.
func TestSelectionContradictionAcrossScopesIsLegal(t *testing.T) {
	assertSelectionChain(t, []any{[]any{"a"}, []any{"!a"}}, []string{})
}

func TestSelectionMalformedDeclarationsAreRejected(t *testing.T) {
	tests := []struct {
		name        string
		declaration any
		wantDetail  string
	}{
		{"a non-list scalar", "a", "want a list of names"},
		{"a non-string entry", []any{float64(3)}, "entry 0 is float64"},
		{"an empty entry", []any{""}, "entry 0 is empty"},
		{"a bare exclusion prefix", []any{"!"}, "naming a specific entry"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertSelectionRejected(t, tc.declaration, tc.wantDetail)
		})
	}
}

func assertSelectionRejected(t *testing.T, declaration any, wantDetail string) {
	t.Helper()
	err := selectionChainErr(declaration)
	if err == nil {
		t.Fatalf("expected a validation error for %#v", declaration)
	}
	if !strings.Contains(err.Error(), wantDetail) {
		t.Errorf("error %q must mention %q", err, wantDetail)
	}
}

// TestSelectionBoolOnANonBoolKindIsRejected draws D16's boundary: only hooks
// and mcp ever accepted a bool, so only they are grandfathered. A bool on
// skills/agents/rules was never legal and stays a hard error rather than being
// silently swallowed as "absent".
func TestSelectionBoolOnANonBoolKindIsRejected(t *testing.T) {
	_, err := resolveSnapshot([]ResolvedLayer{
		{ID: "scope-0", Present: true, Raw: map[string]any{"skills": true}},
	})
	if err == nil {
		t.Fatal("expected a validation error for a bool skills declaration")
	}
	if !strings.Contains(err.Error(), "skills is a bool") {
		t.Errorf("error %q must name the offending key and shape", err)
	}
}

// TestSelectionAppliesToEveryKind pins R7: the same algorithm governs all five
// set-kinds, not just the three that were already set-union.
func TestSelectionAppliesToEveryKind(t *testing.T) {
	snap, err := resolveSnapshot([]ResolvedLayer{
		{ID: "org", Present: true, Raw: map[string]any{
			"skills": []any{"s1", "s2"}, "agents": []any{"a1", "a2"},
			"rules": []any{"r1", "r2"}, "hooks": []any{"h1", "h2"}, "mcp": []any{"m1", "m2"},
		}},
		{ID: LayerRepoLocal, Present: true, Raw: map[string]any{
			"skills": []any{"!s2"}, "agents": []any{"!a2"},
			"rules": []any{"!r2"}, "hooks": []any{"!h2"}, "mcp": []any{"!m2"},
		}},
	})
	if err != nil {
		t.Fatalf("resolveSnapshot: %v", err)
	}
	eff := snap.Effective
	assertNames(t, "skills", eff.Skills, []string{"s1"})
	assertNames(t, "agents", eff.Agents, []string{"a1"})
	assertNames(t, "rules", eff.Rules, []string{"r1"})
	assertNames(t, "hooks", eff.Hooks.selectedNames(), []string{"h1"})
	assertNames(t, "mcp", eff.MCP.selectedNames(), []string{"m1"})
}

func assertNames(t *testing.T, kind string, got, want []string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %#v, want %#v", kind, got, want)
	}
}

// TestFieldAtResolvesSelectionTokens pins that `da config explain` and the
// resolver never disagree: the explain fold evaluates the same tokens instead
// of surfacing an unevaluated raw list.
func TestFieldAtResolvesSelectionTokens(t *testing.T) {
	snap, err := resolveSnapshot([]ResolvedLayer{
		{ID: "org", Present: true, Raw: map[string]any{"hooks": []any{"a", "b"}}},
		{ID: LayerRepoLocal, Present: true, Raw: map[string]any{"hooks": []any{"!b", "c"}}},
	})
	if err != nil {
		t.Fatalf("resolveSnapshot: %v", err)
	}
	want := []any{"a", "c"}
	if got := snap.FieldAt("hooks").Value; !jsonEqual(got, want) {
		t.Errorf("FieldAt(hooks).Value = %v, want %v", got, want)
	}
	if got := snap.Effective.Hooks.selectedNames(); !reflect.DeepEqual(got, []string{"a", "c"}) {
		t.Errorf("effective hooks = %#v, want [a c]", got)
	}
}

func TestProjectionSelectionOf(t *testing.T) {
	if sel := ProjectionSelectionOf(nil); sel.Hooks != nil || sel.Rules != nil || sel.MCP != nil {
		t.Errorf("a nil manifest must yield an all-inactive selection, got %+v", sel)
	}

	rc := &AgentsRC{
		Rules: []string{"r1"},
		Hooks: &StringsOrBool{Names: []string{"h1"}},
		MCP:   &StringsOrBool{All: true}, // retired bool form — not a declaration
	}
	sel := ProjectionSelectionOf(rc)
	if !sel.Rules.Active() || !sel.Rules.Selected("r1") || sel.Rules.Selected("r2") {
		t.Errorf("rules selection = %#v, want an active selection of exactly r1", sel.Rules.Names())
	}
	if !sel.Hooks.Active() || !sel.Hooks.Selected("h1") {
		t.Errorf("hooks selection = %#v, want an active selection of exactly h1", sel.Hooks.Names())
	}
	if sel.MCP.Active() {
		t.Error("the retired bool form must not activate the mcp filter")
	}
	if !sel.MCP.Selected("anything") {
		t.Error("an inactive selection must select everything")
	}
}

func TestNewSelectionSetDedupesAndPreservesOrder(t *testing.T) {
	s := NewSelectionSet([]string{"b", "a", "b"})
	if got := s.Names(); !reflect.DeepEqual(got, []string{"b", "a"}) {
		t.Errorf("Names() = %#v, want [b a]", got)
	}
	if empty := NewSelectionSet(nil); !empty.Active() || empty.Selected("x") {
		t.Error("an explicitly empty selection must be active and select nothing")
	}
	var inactive *SelectionSet
	if got := inactive.Names(); got != nil {
		t.Errorf("an inactive selection has no names to report, got %#v", got)
	}
}

// TestSelectionExplicitNullDefersLikeAnAbsentKey pins the JSON shape a layer
// writes when it wants to say "I have nothing to contribute here" explicitly:
// `null` must behave exactly like omitting the key, not like a malformed
// declaration and not like a mask.
func TestSelectionExplicitNullDefersLikeAnAbsentKey(t *testing.T) {
	snap, err := resolveSnapshot([]ResolvedLayer{
		{ID: "org", Present: true, Raw: map[string]any{"hooks": []any{"a"}}},
		{ID: LayerRepoLocal, Present: true, Raw: map[string]any{"hooks": nil}},
	})
	if err != nil {
		t.Fatalf("resolveSnapshot: %v", err)
	}
	if got := snap.Effective.Hooks.selectedNames(); !reflect.DeepEqual(got, []string{"a"}) {
		t.Errorf("hooks = %#v, want [a] — an explicit null defers to lower scopes", got)
	}
	if w := snap.SelectionWarnings(); len(w) != 0 {
		t.Errorf("an explicit null is not a retired form and must not warn, got %+v", w)
	}
}

// TestUnselectedNames pins the D14 report input: de-selection is FILTER-ONLY
// here, so everything discovered-but-unselected has to be reportable or it
// becomes silently invisible.
func TestUnselectedNames(t *testing.T) {
	discovered := []string{"keep", "drop", "also-drop"}
	if got := UnselectedNames(nil, discovered); got != nil {
		t.Errorf("an inactive selection excludes nothing, got %#v", got)
	}
	got := UnselectedNames(NewSelectionSet([]string{"keep"}), discovered)
	if !reflect.DeepEqual(got, []string{"also-drop", "drop"}) {
		t.Errorf("UnselectedNames = %#v, want sorted [also-drop drop]", got)
	}
}
