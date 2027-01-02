package platform

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/AGOrcha/dot-agents/internal/config"
)

// D14/R11 — provenance-aware de-selection pruning.
//
// The whole decision is "would deleting this lose content?". These tests build
// one project-scope store holding each origin side by side, de-select every
// name in it at once, and assert that exactly the re-materializable entries
// are removed. Building them together is deliberate: a regression that widens
// the prune shows up as a deleted promoted or hand-authored directory in the
// same run that proves the machine-fetched prune still works.

const (
	deselectProject  = "proj"
	deselectFetched  = "fetched"
	deselectLocked   = "locked"
	deselectPromoted = "promoted"
	deselectAuthored = "authored"
	deselectForeign  = "foreign"
	deselectKept     = "kept"
)

// deselectFixture is a sandboxed ~/.agents plus a repo checkout and a remote
// source root, seeded with one project-scope skill per D14 origin.
type deselectFixture struct {
	paths     platformTestPaths
	sourceDir string
	casPath   string
	foreign   string
}

func newDeselectFixture(t *testing.T) deselectFixture {
	t.Helper()
	paths := newPlatformTestPaths(t)
	f := deselectFixture{
		paths:     paths,
		sourceDir: filepath.Join(t.TempDir(), "source"),
		casPath:   filepath.Join(paths.agentsHome, "cache", "artifacts", "skills", "deadbeef"),
		foreign:   filepath.Join(t.TempDir(), "elsewhere"),
	}

	// Machine-fetched: the project bucket entry is a LINK into a resolved
	// source root, exactly what linkInstallResources writes.
	f.seedSkill(t, filepath.Join(f.sourceDir, "skills", deselectProject, deselectFetched))
	f.link(t, deselectFetched, filepath.Join(f.sourceDir, "skills", deselectProject, deselectFetched))

	// Lock-pinned: a LINK into the content-addressed store the lock records.
	f.seedSkill(t, f.casPath)
	f.link(t, deselectLocked, f.casPath)

	// Promoted: a real directory in the store with the repo-local path it was
	// promoted out of now a managed link back into it.
	promotedStore := f.storePath(deselectPromoted)
	f.seedSkill(t, promotedStore)
	repoLink := filepath.Join(paths.repo, ".agents", "skills", deselectPromoted)
	mkdirAll(t, filepath.Dir(repoLink))
	if err := os.Symlink(promotedStore, repoLink); err != nil {
		t.Fatalf("seed promoted repo link: %v", err)
	}

	// Hand-authored: a real directory and nothing else.
	f.seedSkill(t, f.storePath(deselectAuthored))

	// A link nothing accounts for: not the lock's, not under any root this
	// pass resolves from. Unknowable provenance must read as human.
	f.seedSkill(t, f.foreign)
	f.link(t, deselectForeign, f.foreign)

	// A selected name, to prove the scan only ever considers de-selected ones.
	f.seedSkill(t, f.storePath(deselectKept))
	return f
}

func (f deselectFixture) storePath(name string) string {
	return filepath.Join(f.paths.agentsHome, "skills", deselectProject, name)
}

func (f deselectFixture) seedSkill(t *testing.T, dir string) {
	t.Helper()
	writeTextFile(t, filepath.Join(dir, "SKILL.md"), "---\nname: "+filepath.Base(dir)+"\n---\n")
}

func (f deselectFixture) link(t *testing.T, name, target string) {
	t.Helper()
	path := f.storePath(name)
	mkdirAll(t, filepath.Dir(path))
	if err := os.Symlink(target, path); err != nil {
		t.Fatalf("seed store link %s: %v", name, err)
	}
}

func (f deselectFixture) scan() DeselectionScan {
	return DeselectionScan{
		AgentsHome:      f.paths.agentsHome,
		RepoPath:        f.paths.repo,
		Project:         deselectProject,
		FetchRoots:      []string{f.sourceDir, f.paths.agentsHome},
		LockPinnedPaths: map[string]struct{}{f.casPath: {}},
	}
}

func skillTargets(names ...string) []DeselectionTarget {
	return []DeselectionTarget{{Bucket: CanonicalBucketSkills, Selection: config.NewSelectionSet(names)}}
}

// TestScanDeselected_ClassifiesEveryOriginFromDurableRecords pins the
// provenance table: only a reference into content the lock or this pass can
// re-resolve is machine-fetched; everything that IS its own content, and every
// reference nothing accounts for, stays human-provenance.
func TestScanDeselected_ClassifiesEveryOriginFromDurableRecords(t *testing.T) {
	f := newDeselectFixture(t)
	entries, err := ScanDeselected(f.scan(), skillTargets(deselectKept))
	if err != nil {
		t.Fatalf("ScanDeselected: %v", err)
	}

	got := map[string]ResourceOrigin{}
	for _, entry := range entries {
		got[entry.Name] = entry.Origin
	}
	want := map[string]ResourceOrigin{
		deselectFetched:  OriginMachineFetched,
		deselectLocked:   OriginMachineFetched,
		deselectPromoted: OriginPromoted,
		deselectAuthored: OriginHandAuthored,
		deselectForeign:  OriginHandAuthored,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("origins = %v, want %v", got, want)
	}
}

// TestPruneDeselected_RemovesOnlyRematerializableEntries is DC11's first and
// second clauses in one run: the machine-fetched copies go, the human-
// provenance ones stay, and the content every pruned link referenced is
// untouched so re-selection can restore it.
func TestPruneDeselected_RemovesOnlyRematerializableEntries(t *testing.T) {
	f := newDeselectFixture(t)
	entries, err := ScanDeselected(f.scan(), skillTargets(deselectKept))
	if err != nil {
		t.Fatalf("ScanDeselected: %v", err)
	}
	pruned, kept, err := PruneDeselected(entries)
	if err != nil {
		t.Fatalf("PruneDeselected: %v", err)
	}

	assertEntryNames(t, "pruned", pruned, []string{deselectFetched, deselectLocked})
	assertEntryNames(t, "kept", kept, []string{deselectAuthored, deselectForeign, deselectPromoted})

	for _, name := range []string{deselectFetched, deselectLocked} {
		assertNoFile(t, f.storePath(name))
	}
	for _, name := range []string{deselectPromoted, deselectAuthored, deselectForeign, deselectKept} {
		assertStoreEntryPresent(t, f.storePath(name))
	}
	// The referenced content is what makes the prune reversible.
	for _, dir := range []string{filepath.Join(f.sourceDir, "skills", deselectProject, deselectFetched), f.casPath} {
		assertStoreEntryPresent(t, dir)
	}
}

// TestPruneDeselected_ReSelectionRestoresThePrunedEntry completes DC11's
// re-materialization clause at this layer: once the name is selected again the
// entry is no longer de-selected, and re-linking it from the SAME root the
// prune measured against reproduces it exactly.
func TestPruneDeselected_ReSelectionRestoresThePrunedEntry(t *testing.T) {
	f := newDeselectFixture(t)
	entries, err := ScanDeselected(f.scan(), skillTargets(deselectKept))
	if err != nil {
		t.Fatalf("ScanDeselected: %v", err)
	}
	if _, _, err := PruneDeselected(entries); err != nil {
		t.Fatalf("PruneDeselected: %v", err)
	}

	source := filepath.Join(f.sourceDir, "skills", deselectProject, deselectFetched)
	f.link(t, deselectFetched, source)

	reScanned, err := ScanDeselected(f.scan(), skillTargets(deselectKept, deselectFetched))
	if err != nil {
		t.Fatalf("re-scan: %v", err)
	}
	for _, entry := range reScanned {
		if entry.Name == deselectFetched {
			t.Fatalf("a re-selected name must not be de-selected again: %+v", entry)
		}
	}
	assertSymlinkTarget(t, f.storePath(deselectFetched), source)
}

// TestScanDeselected_NeverLeavesTheProjectScope is R11's orthogonal hard
// invariant: global-scope content may be depended on by other repos, so no
// project's de-selection ever reaches it — not even when that content is
// machine-fetched and would otherwise be prunable.
func TestScanDeselected_NeverLeavesTheProjectScope(t *testing.T) {
	f := newDeselectFixture(t)
	globalFetched := filepath.Join(f.paths.agentsHome, "skills", globalScope, deselectFetched)
	mkdirAll(t, filepath.Dir(globalFetched))
	if err := os.Symlink(filepath.Join(f.sourceDir, "skills", deselectProject, deselectFetched), globalFetched); err != nil {
		t.Fatalf("seed global link: %v", err)
	}

	entries, err := ScanDeselected(f.scan(), skillTargets(deselectKept))
	if err != nil {
		t.Fatalf("ScanDeselected: %v", err)
	}
	for _, entry := range entries {
		if entry.Scope != deselectProject {
			t.Errorf("scanned outside the project scope: %+v", entry)
		}
	}
	if _, _, err := PruneDeselected(entries); err != nil {
		t.Fatalf("PruneDeselected: %v", err)
	}
	assertStoreEntryPresent(t, globalFetched)

	// And a run whose own project scope IS global scans nothing at all.
	globalScan := f.scan()
	globalScan.Project = globalScope
	got, err := ScanDeselected(globalScan, skillTargets(deselectKept))
	if err != nil || got != nil {
		t.Errorf("ScanDeselected over the global scope = %v, %v; want nil, nil", got, err)
	}
}

// TestScanDeselected_InactiveSelectionDropsNothing pins R10 on the store side:
// a project whose chain declares no list for a kind has no filter, so nothing
// in that bucket is de-selected and the store is never even read for it.
func TestScanDeselected_InactiveSelectionDropsNothing(t *testing.T) {
	f := newDeselectFixture(t)
	entries, err := ScanDeselected(f.scan(), []DeselectionTarget{{Bucket: CanonicalBucketSkills, Selection: inactiveSelection}})
	if err != nil {
		t.Fatalf("ScanDeselected: %v", err)
	}
	if entries != nil {
		t.Errorf("an inactive selection de-selects nothing, got %+v", entries)
	}
}

// TestScanDeselected_MaskSelectsNothingAndStillSpares. A bare `!*` resolves to
// an ACTIVE, empty selection — "select nothing" — which is the widest prune
// D14 can ever authorize. Even then the provenance gate holds.
func TestScanDeselected_MaskSelectsNothingAndStillSparesHumanContent(t *testing.T) {
	f := newDeselectFixture(t)
	entries, err := ScanDeselected(f.scan(), []DeselectionTarget{
		{Bucket: CanonicalBucketSkills, Selection: config.NewSelectionSet(nil)},
	})
	if err != nil {
		t.Fatalf("ScanDeselected: %v", err)
	}
	pruned, kept, err := PruneDeselected(entries)
	if err != nil {
		t.Fatalf("PruneDeselected: %v", err)
	}
	assertEntryNames(t, "pruned", pruned, []string{deselectFetched, deselectLocked})
	assertEntryNames(t, "kept", kept, []string{deselectAuthored, deselectForeign, deselectKept, deselectPromoted})
}

// TestScanDeselected_UnreadableStoreScopeIsAnError: answering "nothing is
// de-selected" off a store that could not be read is the silent invisibility
// D14 exists to prevent, so the failure propagates instead.
func TestScanDeselected_UnreadableStoreScopeIsAnError(t *testing.T) {
	f := newDeselectFixture(t)
	scopeRoot := filepath.Join(f.paths.agentsHome, "agents", deselectProject)
	writeTextFile(t, scopeRoot, "not a directory\n")

	_, err := ScanDeselected(f.scan(), []DeselectionTarget{
		{Bucket: CanonicalBucketAgents, Selection: config.NewSelectionSet([]string{deselectKept})},
	})
	if err == nil {
		t.Fatal("an unreadable store scope must surface, not read as empty")
	}
}

func assertEntryNames(t *testing.T, label string, entries []DeselectedEntry, want []string) {
	t.Helper()
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s = %v, want %v", label, got, want)
	}
}

func assertStoreEntryPresent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("de-selection must not have removed %s: %v", path, err)
	}
}

// TestResourceOrigin_RendersAndGatesPruning pins the two things every caller
// reads off an origin: whether D14 lets it be deleted, and the word an
// operator sees for it in a report.
func TestResourceOrigin_RendersAndGatesPruning(t *testing.T) {
	cases := []struct {
		origin   ResourceOrigin
		prunable bool
		label    string
	}{
		{OriginHandAuthored, false, "hand-authored"},
		{OriginPromoted, false, "promoted"},
		{OriginMachineFetched, true, "machine-fetched"},
		// An out-of-range value must read as the never-delete default rather
		// than falling through to "prunable".
		{ResourceOrigin(99), false, "hand-authored"},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			if got := tc.origin.Prunable(); got != tc.prunable {
				t.Errorf("Prunable() = %v, want %v", got, tc.prunable)
			}
			if got := tc.origin.String(); got != tc.label {
				t.Errorf("String() = %q, want %q", got, tc.label)
			}
		})
	}
}

// TestScanDeselected_OrdersAcrossBuckets: the report and the prune log are
// both read by humans, so entries come back sorted by bucket then name
// regardless of the order the buckets were scanned in.
func TestScanDeselected_OrdersAcrossBuckets(t *testing.T) {
	f := newDeselectFixture(t)
	writeTextFile(t, filepath.Join(f.paths.agentsHome, "agents", deselectProject, "zeta", "AGENT.md"), "zeta\n")

	entries, err := ScanDeselected(f.scan(), []DeselectionTarget{
		{Bucket: CanonicalBucketSkills, Selection: config.NewSelectionSet(nil)},
		{Bucket: CanonicalBucketAgents, Selection: config.NewSelectionSet(nil)},
	})
	if err != nil {
		t.Fatalf("ScanDeselected: %v", err)
	}
	assertEntryNames(t, "entries", entries, []string{
		"zeta",
		deselectAuthored, deselectFetched, deselectForeign, deselectKept, deselectLocked, deselectPromoted,
	})
	if entries[0].Bucket != CanonicalBucketAgents {
		t.Errorf("first entry bucket = %q, want agents to sort ahead of skills", entries[0].Bucket)
	}
}

// TestScanDeselected_AbsentBucketScopeContributesNothing: an unmaterialized
// bucket is the steady state for most projects, not a failure.
func TestScanDeselected_AbsentBucketScopeContributesNothing(t *testing.T) {
	f := newDeselectFixture(t)
	entries, err := ScanDeselected(f.scan(), []DeselectionTarget{
		{Bucket: CanonicalBucketPlugins, Selection: config.NewSelectionSet(nil)},
	})
	if err != nil || entries != nil {
		t.Errorf("absent bucket = %v, %v; want nil, nil", entries, err)
	}
}

// TestScanDeselected_ResolvesRelativeLinksAndSkipsEmptyRoots covers the two
// remaining shapes the classifier has to survive: a POSIX symlink stored
// relative to its own directory, and a caller that passed a blank root.
func TestScanDeselected_ResolvesRelativeLinksAndSkipsEmptyRoots(t *testing.T) {
	f := newDeselectFixture(t)
	relative := f.storePath("relative")
	if err := os.Symlink(filepath.Join("..", globalScope, "shared"), relative); err != nil {
		t.Fatalf("seed relative link: %v", err)
	}
	f.seedSkill(t, filepath.Join(f.paths.agentsHome, "skills", globalScope, "shared"))

	scan := f.scan()
	scan.FetchRoots = []string{"", f.paths.agentsHome}
	entries, err := ScanDeselected(scan, skillTargets(deselectKept))
	if err != nil {
		t.Fatalf("ScanDeselected: %v", err)
	}
	for _, entry := range entries {
		if entry.Name != "relative" {
			continue
		}
		if entry.Origin != OriginMachineFetched {
			t.Errorf("a relative link into the store resolves to machine-fetched, got %v", entry.Origin)
		}
		return
	}
	t.Fatal("the relative link was never scanned")
}

// TestScanDeselected_NoRepoPathCannotRecognizePromotion: without a checkout
// there is no repo-local link to read, so a promoted entry is indistinguishable
// from hand-authored — and both are equally never deleted, which is why the
// degraded answer is safe.
func TestScanDeselected_NoRepoPathCannotRecognizePromotion(t *testing.T) {
	f := newDeselectFixture(t)
	scan := f.scan()
	scan.RepoPath = ""
	entries, err := ScanDeselected(scan, skillTargets(deselectKept))
	if err != nil {
		t.Fatalf("ScanDeselected: %v", err)
	}
	for _, entry := range entries {
		if entry.Name == deselectPromoted && entry.Origin != OriginHandAuthored {
			t.Errorf("promoted origin without a repo path = %v, want the hand-authored default", entry.Origin)
		}
	}
}

// TestPruneDeselected_RemovalFailureAbortsTheSweep: a partial prune must never
// be reported as a complete one, so the first failure stops the sweep and
// surfaces, carrying what was already removed.
func TestPruneDeselected_RemovalFailureAbortsTheSweep(t *testing.T) {
	f := newDeselectFixture(t)
	scopeRoot := filepath.Join(f.paths.agentsHome, "skills", deselectProject)
	if err := os.Chmod(scopeRoot, 0o500); err != nil {
		t.Skipf("could not make the store scope read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(scopeRoot, 0o755) })

	_, _, err := PruneDeselected([]DeselectedEntry{
		{Bucket: CanonicalBucketSkills, Name: deselectFetched, Path: f.storePath(deselectFetched), Origin: OriginMachineFetched},
	})
	if err == nil {
		t.Skip("filesystem ignored chmod 0o500; the removal-failure path was not exercised")
	}
	assertStoreEntryPresent(t, f.storePath(deselectFetched))
}
