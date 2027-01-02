package lifecycle

import (
	"os"
	"slices"
	"testing"

	"github.com/AGOrcha/dot-agents/internal/config"
)

// TestEffectiveProjectionSelection_NoDeclarationLeavesEveryFilterInactive is
// the R10 pin on the lifecycle seam: a project whose chain never declares a
// hooks/rules/mcp list must hand the projection layer an INACTIVE filter for
// every kind, so CreateLinks projects exactly what it projected before the
// selection model shipped. An empty list is not a mask either (D12), so a
// declaration of `[]` has to land here too.
func TestEffectiveProjectionSelection_NoDeclarationLeavesEveryFilterInactive(t *testing.T) {
	cases := []struct {
		name     string
		manifest string
	}{
		{name: "nothing declared", manifest: `{"version":2,"project":"proj","skills":["s"]}`},
		{name: "empty lists are equivalent to absent", manifest: `{"version":2,"project":"proj","hooks":[],"rules":[],"mcp":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { assertSelectionAllInactive(t, tc.manifest) })
	}
}

// assertSelectionAllInactive resolves the fixture's selection with no caller
// snapshot and requires every kind to be unfiltered.
func assertSelectionAllInactive(t *testing.T, manifest string) {
	t.Helper()
	proj := installFixture(t, manifest)
	sel := EffectiveProjectionSelection(proj, nil)
	assertFilterInactive(t, "hooks", sel.Hooks)
	assertFilterInactive(t, "rules", sel.Rules)
	assertFilterInactive(t, "mcp", sel.MCP)
}

// TestEffectiveProjectionSelection_DeclaredListActivatesThatFilter is the other
// half of the same contract: once a scope declares a list, the filter for that
// kind activates and carries exactly the declared names. The per-kind isolation
// matters — declaring `hooks` must not start filtering rules or MCP.
func TestEffectiveProjectionSelection_DeclaredListActivatesThatFilter(t *testing.T) {
	proj := installFixture(t, `{"version":2,"project":"proj","hooks":["isp-gate","pre-compact-gate"]}`)

	sel := EffectiveProjectionSelection(proj, nil)

	assertFilterSelects(t, "hooks", sel.Hooks, []string{"isp-gate", "pre-compact-gate"})
	if sel.Hooks.Selected("some-other-bundle") {
		t.Error("a declared hooks list must exclude a bundle it never names")
	}
	assertFilterInactive(t, "rules", sel.Rules)
	assertFilterInactive(t, "mcp", sel.MCP)
}

// TestEffectiveProjectionSelection_PrefersTheCallerSnapshot pins that a caller
// holding a resolved snapshot is believed rather than re-resolved: install and
// refresh both already paid for the layer stack, and a second resolve could
// disagree with the one `da config explain` reports.
func TestEffectiveProjectionSelection_PrefersTheCallerSnapshot(t *testing.T) {
	proj := installFixture(t, `{"version":2,"project":"proj","mcp":["on-disk-server"]}`)
	snap := &config.Snapshot{Effective: config.AgentsRC{MCP: &config.StringsOrBool{Names: []string{"snapshot-server"}}}}

	sel := EffectiveProjectionSelection(proj, snap)

	assertFilterSelects(t, "mcp", sel.MCP, []string{"snapshot-server"})
}

// TestEffectiveProjectionSelection_ResolvesReadOnly pins the access mode.
// Consulting the selection is something `da add`, `da import`, and a dry-run
// refresh all do on best-effort paths that are specifically not supposed to
// mint a lock, so the fallback resolve must be Frozen.
func TestEffectiveProjectionSelection_ResolvesReadOnly(t *testing.T) {
	proj := installFixture(t, `{"version":2,"project":"proj","rules":["house-style"]}`)

	sel := EffectiveProjectionSelection(proj, nil)

	assertFilterSelects(t, "rules", sel.Rules, []string{"house-style"})
	if _, err := os.Stat(config.AgentsLockPath(proj)); !os.IsNotExist(err) {
		t.Errorf("consulting the selection wrote a lock (stat err=%v), want no write", err)
	}
}

// TestEffectiveProjectionSelection_UnresolvableProjectIsUnfiltered covers the
// zero-value return. An `extends` project whose layers cannot be replayed
// offline has no observable declaration, so there is nothing to filter by — and
// the unfiltered projection is a superset, so nothing can be silently hidden.
func TestEffectiveProjectionSelection_UnresolvableProjectIsUnfiltered(t *testing.T) {
	proj := installFixture(t, `{"version":2,"project":"proj",
		"sources":[{"id":"org","type":"local","path":"/nonexistent"}],
		"extends":["org:org/base.json"],
		"hooks":["isp-gate"]}`)

	sel := EffectiveProjectionSelection(proj, nil)

	assertFilterInactive(t, "hooks", sel.Hooks)
	assertFilterInactive(t, "rules", sel.Rules)
	assertFilterInactive(t, "mcp", sel.MCP)
}

// assertFilterInactive requires kind's filter to select everything.
func assertFilterInactive(t *testing.T, kind string, s *config.SelectionSet) {
	t.Helper()
	if s.Active() {
		t.Errorf("%s filter is active with names %v, want inactive (project everything)", kind, s.Names())
	}
	if !s.Selected("anything-at-all") {
		t.Errorf("%s filter rejected a name while inactive", kind)
	}
}

// assertFilterSelects requires kind's filter to be active over exactly want.
func assertFilterSelects(t *testing.T, kind string, s *config.SelectionSet, want []string) {
	t.Helper()
	if !s.Active() {
		t.Fatalf("%s filter is inactive, want it active over %v", kind, want)
	}
	if got := s.Names(); !slices.Equal(got, want) {
		t.Fatalf("%s filter names = %v, want %v", kind, got, want)
	}
	for _, n := range want {
		if !s.Selected(n) {
			t.Errorf("%s filter dropped declared name %q", kind, n)
		}
	}
}
