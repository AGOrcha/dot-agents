package lifecycle

import (
	"fmt"
	"path/filepath"

	"github.com/AGOrcha/dot-agents/internal/config"
	"github.com/AGOrcha/dot-agents/internal/platform"
	"github.com/AGOrcha/dot-agents/internal/ui"
)

// deselect_prune.go is install's half of workspace-member-aggregation D14/R11.
//
// linkInstallResources materializes the project-scope store buckets for the
// names the resolved selection KEEPS. This file is the exact inverse, running
// in the same pass over the same roots: for the names that selection DROPS, it
// prunes the project-scope bucket copy — but only where provenance proves the
// copy is re-materializable, so the very next `da install` that re-selects the
// name puts it back from the same source.
//
// Pairing the two directions in one pass is what makes the guarantee true
// rather than aspirational: nothing is pruned that this pass could not
// re-create, because both halves resolve from the identical root list.
//
// `da refresh`, `da add` and `da import` deliberately do NOT prune. They never
// materialize these buckets either, so pruning there would delete content with
// no re-materializing counterpart in the same command.

// deselectionBuckets are the store buckets D14's prune applies to: the ones
// linkInstallResources materializes, whose project-scope entries are discrete
// units addressed by exactly the name the selection list carries.
//
// hooks, rules and mcp are deliberately absent. No resolve path fetches any of
// them into a project scope — a hook bundle is imported or hand-written, a
// rule is a bare file, an MCP server is a key inside a shared per-platform
// document — so all three are human-provenance by construction and D14 leaves
// them filter-only. `verify` still reports them as present-but-unselected.
func deselectionBuckets(sel config.ProjectionSelection) []platform.DeselectionTarget {
	return []platform.DeselectionTarget{
		{Bucket: platform.CanonicalBucketSkills, Selection: sel.Skills},
		{Bucket: platform.CanonicalBucketAgents, Selection: sel.Agents},
	}
}

// pruneDeselectedResources converges the project-scope store buckets to the
// resolved selection, deleting only what it can prove re-materializable and
// reporting every entry it kept.
//
// It takes the SNAPSHOT, not a manifest, on purpose. Only the resolved
// effective config is a token-EVALUATED selection; the flat on-disk manifest
// still carries raw `!name`/`!*` tokens, and reading a destructive decision off
// those would invert the author's meaning. No snapshot (a dry-run over a
// project that was never resolved) therefore prunes nothing.
//
// A store that cannot be enumerated, or an entry that cannot be removed, is a
// real error and surfaces; a name that is simply absent is not.
func pruneDeselectedResources(projectName, projectPath string, snap *config.Snapshot, resolvedSources []string) error {
	if snap == nil {
		return nil
	}
	scan := platform.DeselectionScan{
		AgentsHome:      config.AgentsHome(),
		RepoPath:        projectPath,
		Project:         projectName,
		FetchRoots:      installResourceRoots(resolvedSources),
		LockPinnedPaths: lockPinnedStorePaths(projectPath),
	}
	entries, err := platform.ScanDeselected(scan, deselectionBuckets(config.ProjectionSelectionOf(&snap.Effective)))
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	if Flags.DryRun {
		reportDeselected(entries, nil)
		return nil
	}
	pruned, kept, err := platform.PruneDeselected(entries)
	reportDeselected(kept, pruned)
	if err != nil {
		return fmt.Errorf("converging de-selected resources: %w", err)
	}
	return nil
}

// reportDeselected narrates both D14 outcomes. The KEPT half matters most: a
// de-selected name that stays on disk has stopped being projected, and an
// operator who is never told would have to guess why `verify` still lists it.
func reportDeselected(kept, pruned []platform.DeselectedEntry) {
	for _, entry := range pruned {
		ui.Bullet("ok", fmt.Sprintf("Pruned de-selected %s '%s' (machine-fetched; re-selecting restores it)", entry.Bucket, entry.Name))
	}
	for _, entry := range kept {
		ui.Bullet("skip", fmt.Sprintf("De-selected %s '%s' stays in the store (%s content is the only copy) — filtered from projection only", entry.Bucket, entry.Name, entry.Origin))
	}
}

// installResourceRoots is the root list the project-scope resource pass
// resolves from: the manifest's resolved sources plus the canonical home
// store, which linkInstallResources always appends last. Both halves of the
// pass — linking and D14 pruning — read this one list so a pruned entry is
// provably re-linkable by the same pass.
func installResourceRoots(resolvedSources []string) []string {
	return append(append([]string{}, resolvedSources...), config.AgentsHome())
}

// lockPinnedStorePaths collects the content-addressed store paths this
// project's lock pins to a source and a digest: for every `kind:artifact`
// unit, the CAS entry its recorded digest addresses. A bucket entry that
// links into one of those paths is machine-fetched on the lock's own
// authority — the lock names both where it came from and what it hashed to,
// so re-materializing it is a re-resolve, not a guess.
//
// An unreadable or absent lock yields no paths rather than an error: the lock
// can only ever PROVE machine provenance, never human provenance, so its
// absence simply leaves the entry to the fetch-root check and, failing that,
// to the never-delete default.
func lockPinnedStorePaths(projectPath string) map[string]struct{} {
	units, err := config.ReadUnits(projectPath)
	if err != nil {
		return nil
	}
	agentsHome := config.AgentsHome()
	pinned := make(map[string]struct{}, len(units.Units))
	for ref, unit := range units.Units {
		if unit.Kind != config.UnitKindArtifact || unit.Digest == "" {
			continue
		}
		bucket, ok := packageArtifactBucket(ref)
		if !ok {
			continue
		}
		pinned[filepath.Clean(config.ArtifactStorePath(agentsHome, bucket, unit.Digest))] = struct{}{}
	}
	return pinned
}
