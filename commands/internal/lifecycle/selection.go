package lifecycle

// Projection name-selection resolution shared by `da install`, `da refresh`,
// `da add`, and `da import` (workspace-member-aggregation D12/D13/R10).
//
// Every command that projects into a consuming repo has to answer the same
// question before it calls Platform.CreateLinks: which hook bundles, rules, and
// MCP servers did the resolved layer stack actually select? Resolving that once
// per project, here, is what stops the four commands from each inventing their
// own access mode — and from each paying for a separate resolve of the same
// layer stack.
//
// The selection itself is never enumerated here: it comes from the resolved
// effective manifest via config.ProjectionSelectionOf, so a new selection kind
// is picked up by the projection layer without a second list to keep in sync.

import (
	"github.com/AGOrcha/dot-agents/internal/config"
)

// EffectiveProjectionSelection resolves the per-kind hooks/rules/MCP name
// selections (D12/D13) against the layer stack, returning the value every
// Platform.CreateLinks filters its projection with.
//
// It prefers the snapshot the caller already resolved. When the caller has none
// — refresh whose pass-1 resolve failed, or a caller outside the install/refresh
// flow — it resolves READ-ONLY (EnsureOpts{Frozen}: no fetch, no lock write, no
// cache write), so consulting the selection can never itself produce a lock a
// dry-run or best-effort path was supposed to avoid.
//
// An unresolvable project gets the zero ProjectionSelection: every filter
// INACTIVE, i.e. project everything. That is not a silent fallback, and unlike
// the gitignore knob it needs no third "unknown" state. Consumption is
// default-on BY CONSTRUCTION (D12/R10): a filter for a kind exists only because
// some scope was OBSERVED declaring a list for it, so with no observable
// declaration there is nothing to filter by. The unfiltered projection is
// always a SUPERSET of any filtered one, so an unresolvable project can never
// have content silently hidden from it — it simply projects exactly as it did
// before this model shipped. The asymmetry is what makes the two knobs differ:
// guessing a scalar like `gitignore_projections` wrong can retract a block the
// project asked for, whereas declining to filter can only ever project more.
func EffectiveProjectionSelection(projectPath string, snap *config.Snapshot) config.ProjectionSelection {
	if snap != nil {
		return config.ProjectionSelectionOf(&snap.Effective)
	}
	if res, err := config.EnsureResolved(projectPath, config.EnsureOpts{Frozen: true}); err == nil {
		return config.ProjectionSelectionOf(&res.Snapshot.Effective)
	}
	return config.ProjectionSelection{}
}
