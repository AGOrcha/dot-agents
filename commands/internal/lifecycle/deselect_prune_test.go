package lifecycle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AGOrcha/dot-agents/internal/config"
)

// D14/R11 end-to-end on the real `da install` path: de-selecting a name with a
// `!name` token both stops projecting it AND converges the project-scope store
// bucket, but only for content install itself can put back.
//
// These cases run RunInstall rather than the prune helper directly, because
// the property that matters is the PAIRING: the same pass that links the
// selected names prunes the de-selected ones from the same roots, which is
// what makes "re-selecting restores it" true rather than hopeful.

const (
	prunedSkill  = "fetched-skill"
	authoredName = "authored-skill"
)

// deselectInstallFixture stands up an isolated home + project whose manifest
// declares both skills from a single source root, and installs once so the
// project-scope bucket carries a link for each.
func deselectInstallFixture(t *testing.T) (projDir, agentsHome, sourceRoot string) {
	t.Helper()
	sourceRoot = t.TempDir()
	projDir = installFixture(t, `{"version":2,"project":"proj","skills":["`+prunedSkill+`"],`+
		`"sources":[{"type":"local","path":`+jsonQuoted(sourceRoot)+`}]}`)
	agentsHome = os.Getenv("AGENTS_HOME")
	writeSkill(t, sourceRoot, "proj", prunedSkill, "FROM SOURCE")

	if err := RunInstall(false, StdInstallDeps{}); err != nil {
		t.Fatalf("seed install: %v", err)
	}
	// Hand-authored content lands in the store directly, with no source and no
	// lock entry — the only copy of itself.
	writeSkill(t, agentsHome, "proj", authoredName, "HAND AUTHORED")
	return projDir, agentsHome, sourceRoot
}

// rewriteManifest replaces the project's .agentsrc.json, which is how an
// author expresses a de-selection.
func rewriteManifest(t *testing.T, projDir, manifest string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(projDir, ".agentsrc.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
}

func deselectManifest(sourceRoot string, skills string) string {
	return `{"version":2,"project":"proj","skills":[` + skills + `],` +
		`"sources":[{"type":"local","path":` + jsonQuoted(sourceRoot) + `}]}`
}

// TestRunInstall_DeselectionPrunesFetchedSkillAndRestoresOnReselection is
// DC11's first clause on the real command path: the machine-fetched bucket
// copy is pruned, the source content behind it is untouched, and re-selecting
// the name re-materializes the entry byte-for-byte.
func TestRunInstall_DeselectionPrunesFetchedSkillAndRestoresOnReselection(t *testing.T) {
	projDir, agentsHome, sourceRoot := deselectInstallFixture(t)
	bucketEntry := filepath.Join(agentsHome, "skills", "proj", prunedSkill)
	if got := linkedSkillBody(t, "proj", prunedSkill); got != "FROM SOURCE" {
		t.Fatalf("fixture did not link the fetched skill, body = %q", got)
	}

	rewriteManifest(t, projDir, deselectManifest(sourceRoot, `"!`+prunedSkill+`"`))
	if err := RunInstall(false, StdInstallDeps{}); err != nil {
		t.Fatalf("install after de-selection: %v", err)
	}
	if _, err := os.Lstat(bucketEntry); !os.IsNotExist(err) {
		t.Errorf("de-selecting a machine-fetched name must prune its project-scope bucket copy (stat err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(sourceRoot, "skills", "proj", prunedSkill, "SKILL.md")); err != nil {
		t.Fatalf("pruning must never reach the source content it was re-materializable from: %v", err)
	}

	rewriteManifest(t, projDir, deselectManifest(sourceRoot, `"`+prunedSkill+`"`))
	if err := RunInstall(false, StdInstallDeps{}); err != nil {
		t.Fatalf("install after re-selection: %v", err)
	}
	if got := linkedSkillBody(t, "proj", prunedSkill); got != "FROM SOURCE" {
		t.Errorf("re-selected skill body = %q, want the entry re-materialized from the same source", got)
	}
}

// TestRunInstall_DeselectionNeverDeletesHumanProvenanceContent is DC11's
// second clause: hand-authored store content is the only copy of itself, so
// de-selecting it is filter-only no matter how many install passes run.
func TestRunInstall_DeselectionNeverDeletesHumanProvenanceContent(t *testing.T) {
	projDir, agentsHome, sourceRoot := deselectInstallFixture(t)
	authored := filepath.Join(agentsHome, "skills", "proj", authoredName, "SKILL.md")

	// Neither name is selected: the fetched one goes, the authored one stays.
	rewriteManifest(t, projDir, deselectManifest(sourceRoot, `"!`+prunedSkill+`","!`+authoredName+`"`))
	for pass := range 2 {
		if err := RunInstall(false, StdInstallDeps{}); err != nil {
			t.Fatalf("install pass %d: %v", pass, err)
		}
	}
	body, err := os.ReadFile(authored)
	if err != nil {
		t.Fatalf("hand-authored store content must survive de-selection: %v", err)
	}
	if string(body) != "HAND AUTHORED" {
		t.Errorf("authored skill body = %q, want it untouched", body)
	}
}

// TestRunInstall_DeselectionNeverPrunesGlobalScope is R11's orthogonal
// invariant on the command path: another repo may depend on a global-scope
// entry, so one project's manifest edit never removes it — even though this
// very entry is machine-fetched and would be prunable in a project scope.
func TestRunInstall_DeselectionNeverPrunesGlobalScope(t *testing.T) {
	projDir, agentsHome, sourceRoot := deselectInstallFixture(t)
	globalEntry := filepath.Join(agentsHome, "skills", "global", prunedSkill)
	if err := os.MkdirAll(filepath.Dir(globalEntry), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(sourceRoot, "skills", "proj", prunedSkill), globalEntry); err != nil {
		t.Fatalf("seed global bucket entry: %v", err)
	}

	rewriteManifest(t, projDir, deselectManifest(sourceRoot, `"!`+prunedSkill+`"`))
	if err := RunInstall(false, StdInstallDeps{}); err != nil {
		t.Fatalf("install after de-selection: %v", err)
	}
	if _, err := os.Lstat(globalEntry); err != nil {
		t.Errorf("a global-scope bucket entry must survive any project's de-selection: %v", err)
	}
}

// TestRunInstall_NoSelectionListLeavesTheStoreAlone pins R10 on the store
// side: a project that declares no skills list has no filter, so install adds
// nothing and removes nothing from the project-scope bucket.
func TestRunInstall_NoSelectionListLeavesTheStoreAlone(t *testing.T) {
	projDir, agentsHome, sourceRoot := deselectInstallFixture(t)

	rewriteManifest(t, projDir, `{"version":2,"project":"proj","sources":[{"type":"local","path":`+jsonQuoted(sourceRoot)+`}]}`)
	if err := RunInstall(false, StdInstallDeps{}); err != nil {
		t.Fatalf("install without a skills list: %v", err)
	}
	for _, name := range []string{prunedSkill, authoredName} {
		if _, err := os.Lstat(filepath.Join(agentsHome, "skills", "proj", name)); err != nil {
			t.Errorf("an undeclared kind has no filter, so %q must stay: %v", name, err)
		}
	}
}

// ---------- prune-driver branches ----------

// TestPruneDeselectedResources_WithoutASnapshotPrunesNothing: the flat
// manifest still carries raw `!name` tokens, so a run with no resolved
// effective config has no token-EVALUATED selection to act on and must not
// guess one.
func TestPruneDeselectedResources_WithoutASnapshotPrunesNothing(t *testing.T) {
	_, agentsHome, _ := deselectInstallFixture(t)
	if err := pruneDeselectedResources("proj", t.TempDir(), nil, nil); err != nil {
		t.Fatalf("pruneDeselectedResources: %v", err)
	}
	for _, name := range []string{prunedSkill, authoredName} {
		if _, err := os.Lstat(filepath.Join(agentsHome, "skills", "proj", name)); err != nil {
			t.Errorf("no snapshot must mean no prune, but %q is gone: %v", name, err)
		}
	}
}

// TestPruneDeselectedResources_UnreadableStoreIsAnError: "nothing is
// de-selected" must never be answered off a store that could not be read.
func TestPruneDeselectedResources_UnreadableStoreIsAnError(t *testing.T) {
	projDir, agentsHome, _ := deselectInstallFixture(t)
	if err := os.RemoveAll(filepath.Join(agentsHome, "skills", "proj")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsHome, "skills", "proj"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	snap := &config.Snapshot{Effective: config.AgentsRC{Project: "proj", Skills: []string{"keep"}}}
	if err := pruneDeselectedResources("proj", projDir, snap, nil); err == nil {
		t.Fatal("an unreadable project-scope store must surface, not read as empty")
	}
}

// TestPruneDeselectedResources_DryRunReportsWithoutDeleting: a preview has to
// describe the converge it WOULD do, and touch nothing.
func TestPruneDeselectedResources_DryRunReportsWithoutDeleting(t *testing.T) {
	projDir, agentsHome, _ := deselectInstallFixture(t)
	saved := Flags
	t.Cleanup(func() { Flags = saved })
	Flags = GlobalFlags{DryRun: true}

	snap := &config.Snapshot{Effective: config.AgentsRC{Project: "proj", Skills: []string{"keep"}}}
	if err := pruneDeselectedResources("proj", projDir, snap, nil); err != nil {
		t.Fatalf("pruneDeselectedResources: %v", err)
	}
	for _, name := range []string{prunedSkill, authoredName} {
		if _, err := os.Lstat(filepath.Join(agentsHome, "skills", "proj", name)); err != nil {
			t.Errorf("a dry-run must not delete %q: %v", name, err)
		}
	}
}

// TestPruneDeselectedResources_RemovalFailureSurfaces: a prune that could not
// complete is an error, not a silent partial converge.
func TestPruneDeselectedResources_RemovalFailureSurfaces(t *testing.T) {
	projDir, agentsHome, sourceRoot := deselectInstallFixture(t)
	scopeRoot := filepath.Join(agentsHome, "skills", "proj")
	if err := os.Chmod(scopeRoot, 0o500); err != nil {
		t.Skipf("could not make the store scope read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(scopeRoot, 0o755) })

	snap := &config.Snapshot{Effective: config.AgentsRC{Project: "proj", Skills: []string{"keep"}}}
	err := pruneDeselectedResources("proj", projDir, snap, []string{sourceRoot})
	if err == nil {
		t.Skip("filesystem ignored chmod 0o500; the removal-failure path was not exercised")
	}
	if !strings.Contains(err.Error(), "converging de-selected resources") {
		t.Errorf("error = %v, want it to name the converge step", err)
	}
}

// TestLockPinnedStorePaths_CollectsOnlyResolvableArtifactUnits pins the lock
// half of the provenance rule: an artifact unit with a digest contributes the
// content-addressed path it resolved to, and every other unit shape — a layer,
// a digestless entry, an unparseable ref — contributes nothing rather than a
// bogus delete candidate.
func TestLockPinnedStorePaths_CollectsOnlyResolvableArtifactUnits(t *testing.T) {
	proj := installFixture(t, `{"version":2,"project":"proj"}`)
	digest := "sha256:" + strings.Repeat("a", 64)
	if err := config.WriteUnitsLock(proj, config.UnitsLock{
		InputsDigest: "sha256:seed",
		Units: map[string]config.LockedUnit{
			"dev:skill/demo@1":  {Kind: config.UnitKindArtifact, Digest: digest},
			"dev:layer.json@1":  {Kind: config.UnitKindLayer, Digest: digest},
			"dev:skill/none@1":  {Kind: config.UnitKindArtifact, Digest: ""},
			"not-a-package-ref": {Kind: config.UnitKindArtifact, Digest: digest},
		},
	}); err != nil {
		t.Fatalf("WriteUnitsLock: %v", err)
	}

	want := filepath.Clean(config.ArtifactStorePath(config.AgentsHome(), "skills", digest))
	got := lockPinnedStorePaths(proj)
	if len(got) != 1 {
		t.Fatalf("lockPinnedStorePaths = %v, want exactly the one resolvable artifact path", got)
	}
	if _, ok := got[want]; !ok {
		t.Errorf("lockPinnedStorePaths = %v, want %q", got, want)
	}
}

// TestLockPinnedStorePaths_UnreadableLockProvesNothing: the lock can only ever
// PROVE machine provenance, so a lock it cannot read simply contributes no
// pins and leaves every entry to the never-delete default.
func TestLockPinnedStorePaths_UnreadableLockProvesNothing(t *testing.T) {
	proj := installFixture(t, `{"version":2,"project":"proj"}`)
	if err := os.WriteFile(filepath.Join(proj, config.AgentsLockFile), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := lockPinnedStorePaths(proj); got != nil {
		t.Errorf("lockPinnedStorePaths = %v, want nil for an unreadable lock", got)
	}
}
