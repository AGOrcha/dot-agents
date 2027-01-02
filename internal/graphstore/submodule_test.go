package graphstore

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// TestEnumerateTrackedFiles_PlainEnumerationMissesSubmoduleFiles is the
// regression pin for the defect itself: the non-recursive enumeration — what
// the build used to do — sees the submodule as a single gitlink entry and
// none of the files inside it. The recursive enumeration picks all of them up.
func TestEnumerateTrackedFiles_PlainEnumerationMissesSubmoduleFiles(t *testing.T) {
	super := superprojectFixture(t)

	plain, err := EnumerateTrackedFiles(super, false)
	if err != nil {
		t.Fatalf("plain enumeration: %v", err)
	}
	recursed, err := EnumerateTrackedFiles(super, true)
	if err != nil {
		t.Fatalf("recursive enumeration: %v", err)
	}

	submoduleFiles := []string{"vendor/lib/lib.go", "vendor/lib/widget.go", "vendor/lib/internal/x.go"}
	for _, f := range submoduleFiles {
		if contains(plain, f) {
			t.Errorf("plain enumeration unexpectedly saw %s", f)
		}
		if !contains(recursed, f) {
			t.Errorf("recursive enumeration missed %s (got %v)", f, recursed)
		}
	}
	if contains(plain, "vendor/lib") != true {
		t.Errorf("plain enumeration should list the gitlink entry itself, got %v", plain)
	}
	// The recursive walk replaces the single gitlink entry with the submodule's
	// real files: 4 entries become 6, and the three that appear are exactly the
	// files a plain-enumeration build never parsed.
	if len(plain) != 4 || len(recursed) != 6 {
		t.Errorf("enumeration counts = plain %d / recursed %d, want 4 / 6 (plain=%v recursed=%v)",
			len(plain), len(recursed), plain, recursed)
	}
}

// TestDiscoverMemberRepos_FindsInitializedGitlink pins discovery against a real
// `git submodule add`.
func TestDiscoverMemberRepos_FindsInitializedGitlink(t *testing.T) {
	super := superprojectFixture(t)

	subs, err := DiscoverMemberRepos(super)
	if err != nil {
		t.Fatalf("DiscoverMemberRepos: %v", err)
	}
	if len(subs) != 1 {
		t.Fatalf("expected 1 submodule, got %d (%+v)", len(subs), subs)
	}
	if subs[0].Path != "vendor/lib" || !subs[0].Initialized {
		t.Errorf("unexpected submodule: %+v", subs[0])
	}
	if got, want := subs[0].AbsPath(super), filepath.Join(super, "vendor", "lib"); got != want {
		t.Errorf("AbsPath = %q, want %q", got, want)
	}
	if subs[0].Scope() != "vendor/lib" {
		t.Errorf("Scope = %q", subs[0].Scope())
	}
}

// TestDiscoverMemberRepos_NestedSubmodule proves discovery descends: a
// submodule that itself carries a submodule yields both roots, with the nested
// path spelled relative to the outermost superproject.
func TestDiscoverMemberRepos_NestedSubmodule(t *testing.T) {
	requireGit(t)
	base := t.TempDir()
	leaf := initRepo(t, filepath.Join(base, "leaf"), map[string]string{"leaf.go": "package leaf\n"})
	mid := initRepo(t, filepath.Join(base, "mid"), map[string]string{"mid.go": "package mid\n"})
	addSubmodule(t, mid, leaf, "deps/leaf")
	super := initRepo(t, filepath.Join(base, "super"), map[string]string{"main.go": "package main\n"})
	addSubmodule(t, super, mid, "vendor/mid")
	// `submodule add` clones without recursing, so initialize the nested one.
	runGitFixture(t, super, "submodule", "update", "--init", "--recursive")

	subs, err := DiscoverMemberRepos(super)
	if err != nil {
		t.Fatalf("DiscoverMemberRepos: %v", err)
	}
	var paths []string
	for _, s := range subs {
		paths = append(paths, s.Path)
	}
	want := []string{"vendor/mid", "vendor/mid/deps/leaf"}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Errorf("nested discovery = %v, want %v", paths, want)
	}
}

// TestDiscoverMemberRepos_NotAGitRepo: a non-repo directory yields an error
// rather than a false "no submodules here" answer.
func TestDiscoverMemberRepos_NotAGitRepo(t *testing.T) {
	requireGit(t)
	if _, err := DiscoverMemberRepos(t.TempDir()); err == nil {
		t.Fatal("expected an error outside a git repository")
	}
}

// TestEnumerateTrackedFiles_NotAGitRepo mirrors the discovery error path.
func TestEnumerateTrackedFiles_NotAGitRepo(t *testing.T) {
	requireGit(t)
	if _, err := EnumerateTrackedFiles(t.TempDir(), true); err == nil {
		t.Fatal("expected an error outside a git repository")
	}
}

// TestPlanWorkspace_RecursesIntoSubmodule: the default plan indexes both roots
// and records what a root-only enumeration would have seen.
func TestPlanWorkspace_RecursesIntoSubmodule(t *testing.T) {
	super := superprojectFixture(t)

	plan, err := PlanWorkspace(super, true)
	if err != nil {
		t.Fatalf("PlanWorkspace: %v", err)
	}
	if len(plan.Roots) != 2 {
		t.Fatalf("expected 2 roots, got %+v", plan.Roots)
	}
	if plan.Roots[0].Path != "." || plan.Roots[0].Scope != "" || plan.Roots[0].Kind != RootKindSuperproject {
		t.Errorf("workspace root = %+v, want path=. kind=superproject and an empty scope", plan.Roots[0])
	}
	sub := plan.Roots[1]
	if sub.Path != "vendor/lib" || sub.Scope != "vendor/lib" || sub.Files != 3 || sub.Kind != RootKindSubmodule {
		t.Errorf("submodule root = %+v, want vendor/lib with 3 files", sub)
	}
	if plan.RootOnlyFiles != 4 || plan.Files() != 7 {
		t.Errorf("RootOnlyFiles=%d Files=%d, want 4 and 7", plan.RootOnlyFiles, plan.Files())
	}
	if len(plan.Skipped) != 0 {
		t.Errorf("nothing should be skipped, got %+v", plan.Skipped)
	}
	if got := plan.Summary(); !strings.Contains(got, "vendor/lib (submodule): 3 files") {
		t.Errorf("Summary() = %q, want it to name the submodule, its kind and its file count", got)
	}
	if len(plan.MemberRoots()) != 1 {
		t.Errorf("MemberRoots() = %+v", plan.MemberRoots())
	}
}

// TestPlanWorkspace_OptOutRecordsExclusion: opting out never hides the
// submodule — it is reported as explicitly excluded.
func TestPlanWorkspace_OptOutRecordsExclusion(t *testing.T) {
	super := superprojectFixture(t)

	plan, err := PlanWorkspace(super, false)
	if err != nil {
		t.Fatalf("PlanWorkspace: %v", err)
	}
	if len(plan.Roots) != 1 || len(plan.MemberRoots()) != 0 {
		t.Fatalf("opt-out should leave a single root, got %+v", plan.Roots)
	}
	if len(plan.Skipped) != 1 || plan.Skipped[0].Path != "vendor/lib" ||
		plan.Skipped[0].Kind != RootKindSubmodule || plan.Skipped[0].Reason != SkipReasonExcluded {
		t.Fatalf("expected vendor/lib recorded as excluded, got %+v", plan.Skipped)
	}
	if got := plan.Summary(); !strings.Contains(got, "vendor/lib (submodule): SKIPPED") {
		t.Errorf("Summary() = %q, want it to name the skipped submodule", got)
	}
}

// TestPlanWorkspace_UninitializedSubmoduleIsSkippedWithReason: a clone made
// without --recurse-submodules has an empty submodule directory. The plan must
// say so, with an actionable reason, instead of silently indexing nothing.
func TestPlanWorkspace_UninitializedSubmoduleIsSkippedWithReason(t *testing.T) {
	super := superprojectFixture(t)
	base := t.TempDir()
	clone := filepath.Join(base, "clone")
	runGitFixture(t, base, "clone", "--quiet", filepath.ToSlash(super), clone)

	subs, err := DiscoverMemberRepos(clone)
	if err != nil {
		t.Fatalf("DiscoverMemberRepos: %v", err)
	}
	if len(subs) != 1 || subs[0].Initialized {
		t.Fatalf("expected one uninitialized submodule, got %+v", subs)
	}
	plan, err := PlanWorkspace(clone, true)
	if err != nil {
		t.Fatalf("PlanWorkspace: %v", err)
	}
	if len(plan.Roots) != 1 {
		t.Fatalf("an uninitialized submodule must not become an indexed root: %+v", plan.Roots)
	}
	if len(plan.Skipped) != 1 || plan.Skipped[0].Reason != SkipReasonUninitialized {
		t.Fatalf("expected the uninitialized reason, got %+v", plan.Skipped)
	}
}

// TestPlanWorkspace_NoSubmodulesIsUnchanged: a plain repository keeps the
// single-root shape, so the fix costs nothing for the common case.
func TestPlanWorkspace_NoSubmodulesIsUnchanged(t *testing.T) {
	requireGit(t)
	repo := initRepo(t, filepath.Join(t.TempDir(), "plain"), map[string]string{"a.go": "package a\n"})

	plan, err := PlanWorkspace(repo, true)
	if err != nil {
		t.Fatalf("PlanWorkspace: %v", err)
	}
	if len(plan.Roots) != 1 || plan.Roots[0].Path != "." || plan.Roots[0].Files != 1 {
		t.Fatalf("unexpected plan for a plain repo: %+v", plan)
	}
	if plan.Summary() != ". (superproject): 1 files" {
		t.Errorf("Summary() = %q", plan.Summary())
	}
}

// TestPlanWorkspace_NotAGitRepo surfaces the enumeration error to the caller.
func TestPlanWorkspace_NotAGitRepo(t *testing.T) {
	requireGit(t)
	if _, err := PlanWorkspace(t.TempDir(), true); err == nil {
		t.Fatal("expected an error outside a git repository")
	}
}

// TestPlanWorkspace_UnreadableSubmoduleIsSkippedWithReason: a submodule whose
// checkout git cannot read (a broken .git pointer) is reported as skipped with
// the underlying failure, never silently indexed as empty.
func TestPlanWorkspace_UnreadableSubmoduleIsSkippedWithReason(t *testing.T) {
	super := breakSubmoduleCheckout(t)

	plan, err := PlanWorkspace(super, true)
	if err != nil {
		t.Fatalf("PlanWorkspace: %v", err)
	}
	if len(plan.Roots) != 1 || plan.Roots[0].Path != "." {
		t.Fatalf("an unreadable submodule must not become a root: %+v", plan.Roots)
	}
	if len(plan.Skipped) != 1 || !strings.Contains(plan.Skipped[0].Reason, "enumeration failed") {
		t.Fatalf("expected an enumeration-failure reason, got %+v", plan.Skipped)
	}
}

// TestDiscoverMemberRepos_UnreadableNestedCheckout: discovery still reports a
// gitlink whose own index cannot be read — the parent has to know it exists.
func TestDiscoverMemberRepos_UnreadableNestedCheckout(t *testing.T) {
	super := breakSubmoduleCheckout(t)

	subs, err := DiscoverMemberRepos(super)
	if err != nil {
		t.Fatalf("DiscoverMemberRepos: %v", err)
	}
	if len(subs) != 1 || subs[0].Path != "vendor/lib" || !subs[0].Initialized {
		t.Fatalf("expected the broken submodule to still be reported, got %+v", subs)
	}
}

// breakSubmoduleCheckout returns the superproject fixture with the submodule's
// .git pointer corrupted, so its working tree exists but git cannot read it.
func breakSubmoduleCheckout(t *testing.T) string {
	t.Helper()
	super := superprojectFixture(t)
	writeFiles(t, filepath.Join(super, "vendor", "lib"), map[string]string{".git": "not a git pointer\n"})
	return super
}

// TestDiscoverMemberRepos_StagedGitlinkIsFound is why the index — not HEAD's
// tree and not .gitmodules — is the ground truth. A gitlink that is STAGED but
// not yet committed, and one whose .gitmodules entry was lost, are both real
// states after a partial merge, and both are roots whose files a plain
// enumeration silently skips.
func TestDiscoverMemberRepos_StagedGitlinkIsFound(t *testing.T) {
	requireGit(t)
	base := t.TempDir()
	child := initRepo(t, filepath.Join(base, "child"), map[string]string{"c.go": "package c\n"})
	super := initRepo(t, filepath.Join(base, "super"), map[string]string{"main.go": "package main\n"})
	// `submodule add` stages the gitlink and .gitmodules; deliberately do NOT
	// commit, and drop .gitmodules so only the index knows this is a submodule.
	runGitFixture(t, super, "submodule", "add", "--quiet", filepath.ToSlash(child), "vendor/child")
	runGitFixture(t, super, "rm", "--quiet", "--cached", ".gitmodules")

	subs, err := DiscoverMemberRepos(super)
	if err != nil {
		t.Fatalf("DiscoverMemberRepos: %v", err)
	}
	if len(subs) != 1 || subs[0].Path != "vendor/child" || !subs[0].Initialized {
		t.Fatalf("a staged, .gitmodules-less gitlink must still be discovered, got %+v", subs)
	}

	files, err := EnumerateTrackedFiles(super, true)
	if err != nil {
		t.Fatalf("recursive enumeration: %v", err)
	}
	if !contains(files, "vendor/child/c.go") {
		t.Errorf("recursive enumeration missed the staged submodule's file, got %v", files)
	}
}

// TestEnumerateTrackedFiles_IsLexicallySorted pins the output order. Callers
// diff root-only against recursive counts and render the result to operators,
// so a stable order is part of the contract, not an accident of index layout.
func TestEnumerateTrackedFiles_IsLexicallySorted(t *testing.T) {
	super := superprojectFixture(t)
	for _, recurse := range []bool{false, true} {
		files, err := EnumerateTrackedFiles(super, recurse)
		if err != nil {
			t.Fatalf("enumeration (recurse=%v): %v", recurse, err)
		}
		if !sort.StringsAreSorted(files) {
			t.Errorf("enumeration (recurse=%v) is not sorted: %v", recurse, files)
		}
	}
}

// TestEnumerateTrackedFiles_UninitializedSubmoduleKeepsItsGitlink: there is no
// checkout to read, so the recursive walk reports the gitlink entry itself
// rather than dropping it and understating what the repository tracks.
func TestEnumerateTrackedFiles_UninitializedSubmoduleKeepsItsGitlink(t *testing.T) {
	super := superprojectFixture(t)
	base := t.TempDir()
	clone := filepath.Join(base, "clone")
	runGitFixture(t, base, "clone", "--quiet", filepath.ToSlash(super), clone)

	files, err := EnumerateTrackedFiles(clone, true)
	if err != nil {
		t.Fatalf("recursive enumeration of an uninitialized clone: %v", err)
	}
	if !contains(files, "vendor/lib") {
		t.Errorf("the uninitialized gitlink must still be listed, got %v", files)
	}
	if contains(files, "vendor/lib/lib.go") {
		t.Errorf("an uninitialized submodule has no files to list, got %v", files)
	}
}

// TestEnumerateTrackedFiles_UnreadableSubmoduleFails: an initialized submodule
// whose repository cannot be opened is an error, never a silent zero — the
// whole point of this file is that a build must not claim coverage it lacks.
func TestEnumerateTrackedFiles_UnreadableSubmoduleFails(t *testing.T) {
	super := breakSubmoduleCheckout(t)
	_, err := EnumerateTrackedFiles(super, true)
	if err == nil || !strings.Contains(err.Error(), "vendor/lib") {
		t.Fatalf("expected an error naming the unreadable submodule, got %v", err)
	}
}

// TestRepoCheckedOut covers both arms of the checkout probe.
func TestRepoCheckedOut(t *testing.T) {
	dir := t.TempDir()
	if repoCheckedOut(dir) {
		t.Error("a directory with no .git must read as uninitialized")
	}
	writeFiles(t, dir, map[string]string{".git": "gitdir: ../.git/modules/lib\n"})
	if !repoCheckedOut(dir) {
		t.Error("a .git worktree pointer must read as initialized")
	}
}

// TestDiscoverMemberRepos_DepthBound proves the recursion bound terminates the
// walk rather than following an unbounded chain.
func TestDiscoverMemberRepos_DepthBound(t *testing.T) {
	requireGit(t)
	repo := initRepo(t, filepath.Join(t.TempDir(), "r"), map[string]string{"a.go": "package a\n"})
	subs, err := discoverMemberRepos(repo, "", maxSubmoduleDepth)
	if err != nil || subs != nil {
		t.Errorf("at the depth bound discovery must stop: subs=%+v err=%v", subs, err)
	}
}

// TestContainedIn rejects the gitlink paths that would escape the checkout.
// Submodule paths come out of a repository's own index — untrusted input for a
// clone of someone else's superproject — and are used as a working directory,
// a --repo argument, and a database ATTACH target.
func TestContainedIn(t *testing.T) {
	cases := []struct {
		name string
		path string
		want bool
	}{
		{"plain child", "vendor/lib", true},
		{"nested child", "a/b/c", true},
		{"parent escape", "../evil", false},
		{"deep escape", "vendor/../../evil", false},
		{"absolute", filepath.Join(string(filepath.Separator), "etc", "passwd"), false},
		// Slash-rooted is how a git index would spell an escaping path. On
		// Windows it is rooted rather than absolute, which IsAbs alone misses.
		{"slash rooted", "/etc/passwd", false},
		// The repository itself is not a submodule OF itself: walking `.` (or
		// the empty path Clean reports as `.`) would build and merge the
		// superproject a second time under a scope.
		{"self", ".", false},
		{"empty", "", false},
		{"self via traversal", "vendor/..", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := containedIn(tc.path); got != tc.want {
				t.Errorf("containedIn(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

// TestDiscoverMemberRepos_FindsNestedPlainRepositories is the maintainer
// ruling in test form. A workspace whose members were CLONED rather than
// submodule-added has nothing in the parent index pointing at them, so an
// index-only enumeration indexes none of their code and still reports success.
// Every layout below is built with go-git in process.
func TestDiscoverMemberRepos_FindsNestedPlainRepositories(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T) string
		want  []MemberRepo
	}{
		{
			name: "a nested checkout one level down is a member",
			setup: func(t *testing.T) string {
				root := plainRootFixture(t)
				initRepoNative(t, filepath.Join(root, "app"), oneGoFile())
				return root
			},
			want: []MemberRepo{{Path: "app", Kind: RootKindNestedRepo}},
		},
		{
			name: "sibling members are all found, lexically ordered",
			setup: func(t *testing.T) string {
				root := plainRootFixture(t)
				initRepoNative(t, filepath.Join(root, "members", "tools"), oneGoFile())
				initRepoNative(t, filepath.Join(root, "members", "app"), oneGoFile())
				return root
			},
			want: []MemberRepo{
				{Path: "members/app", Kind: RootKindNestedRepo},
				{Path: "members/tools", Kind: RootKindNestedRepo},
			},
		},
		{
			name: "a nested checkout inside a submodule is found through the submodule",
			setup: func(t *testing.T) string {
				root := plainRootFixture(t)
				sub := initRepoNative(t, filepath.Join(root, "vendor", "lib"), oneGoFile())
				addGitlinkEntry(t, root, "vendor/lib")
				initRepoNative(t, filepath.Join(sub, "tools"), oneGoFile())
				return root
			},
			want: []MemberRepo{
				{Path: "vendor/lib", Kind: RootKindSubmodule},
				{Path: "vendor/lib/tools", Kind: RootKindNestedRepo},
			},
		},
		{
			// A checked-out submodule is also a directory holding `.git`, so the
			// walk finds it a second time. Gitlink identity wins: reporting it
			// as a nested checkout would lose the fact that the parent tracks
			// it, and reporting it twice would build and merge it twice.
			name: "a gitlink that is also a checkout is reported once as a submodule",
			setup: func(t *testing.T) string {
				root := plainRootFixture(t)
				initRepoNative(t, filepath.Join(root, "vendor", "lib"), oneGoFile())
				addGitlinkEntry(t, root, "vendor/lib")
				return root
			},
			want: []MemberRepo{{Path: "vendor/lib", Kind: RootKindSubmodule}},
		},
		{
			name: "the walk stops at maxSubmoduleDepth levels below the root",
			setup: func(t *testing.T) string {
				root := plainRootFixture(t)
				initRepoNative(t, chainPath(root, "a", maxSubmoduleDepth), oneGoFile())
				initRepoNative(t, chainPath(root, "b", maxSubmoduleDepth+1), oneGoFile())
				return root
			},
			want: []MemberRepo{{Path: chainSlashPath("a", maxSubmoduleDepth), Kind: RootKindNestedRepo}},
		},
		{
			// WalkDir never follows symlinks, so a link aimed outside the
			// checkout is an entry the walk steps over rather than a root it
			// escapes into — and a build, a --repo argument, and an ATTACH
			// target that would have pointed outside the workspace.
			name: "a symlink to an outside repository is not a member",
			setup: func(t *testing.T) string {
				outside := initRepoNative(t, filepath.Join(t.TempDir(), "outside"), oneGoFile())
				root := plainRootFixture(t)
				if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
					t.Skipf("symlinks unavailable on this platform: %v", err)
				}
				return root
			},
			want: nil,
		},
		{
			name: "an ordinary subdirectory is not a member",
			setup: func(t *testing.T) string {
				root := plainRootFixture(t)
				writeFiles(t, root, map[string]string{"pkg/util/util.go": "package util\n"})
				return root
			},
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertMembers(t, tc.setup(t), tc.want)
		})
	}
}

// assertMembers discovers root's members and compares them to want by path and
// kind. Every fixture member is checked out, so Initialized must always hold.
func assertMembers(t *testing.T, root string, want []MemberRepo) {
	t.Helper()
	got, err := DiscoverMemberRepos(root)
	if err != nil {
		t.Fatalf("DiscoverMemberRepos: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("members = %+v, want %+v", got, want)
	}
	for i, w := range want {
		if got[i].Path != w.Path || got[i].Kind != w.Kind || !got[i].Initialized {
			t.Errorf("member %d = %+v, want path %q kind %q initialized", i, got[i], w.Path, w.Kind)
		}
	}
}

// TestPlanWorkspace_NestedMembersBecomeIndexedRoots is the acceptance case: a
// workspace of cloned members plans every one of them as an indexed root, with
// per-root counts and the same path-derived scope a submodule gets.
func TestPlanWorkspace_NestedMembersBecomeIndexedRoots(t *testing.T) {
	root := nestedWorkspaceFixture(t)

	plan, err := PlanWorkspace(root, true)
	if err != nil {
		t.Fatalf("PlanWorkspace: %v", err)
	}
	want := []WorkspaceRoot{
		{Path: ".", Kind: RootKindSuperproject, Files: 3},
		{Path: "members/app", Kind: RootKindNestedRepo, Scope: "members/app", Files: 2},
		{Path: "members/tools", Kind: RootKindNestedRepo, Scope: "members/tools", Files: 1},
		{Path: "vendor/lib", Kind: RootKindSubmodule, Scope: "vendor/lib", Files: 3},
	}
	if len(plan.Roots) != len(want) {
		t.Fatalf("roots = %+v, want every member indexed: %+v", plan.Roots, want)
	}
	for i, w := range want {
		got := plan.Roots[i]
		if got.Path != w.Path || got.Kind != w.Kind || got.Scope != w.Scope || got.Files != w.Files {
			t.Errorf("root %d = %+v, want %+v", i, got, w)
		}
	}
	if len(plan.Skipped) != 0 {
		t.Errorf("nothing should be skipped, got %+v", plan.Skipped)
	}
	// The blindness number keeps its meaning: a root-only enumeration still
	// sees only what the parent index holds — two files and one gitlink, not
	// one line of the members' source.
	if plan.RootOnlyFiles != 3 || plan.Files() != 9 {
		t.Errorf("RootOnlyFiles=%d Files=%d, want 3 and 9", plan.RootOnlyFiles, plan.Files())
	}
	for _, want := range []string{"members/app (nested-repo): 2 files", "vendor/lib (submodule): 3 files"} {
		if got := plan.Summary(); !strings.Contains(got, want) {
			t.Errorf("Summary() = %q, must name %q", got, want)
		}
	}
}

// TestPlanWorkspace_OptOutExcludesNestedMembersToo: --no-recurse-submodules is
// named for submodules but declares the whole workspace out of scope, so a
// nested member is excluded too — and says so in its own words, since an
// operator cannot act on a flag that appears not to apply to it.
func TestPlanWorkspace_OptOutExcludesNestedMembersToo(t *testing.T) {
	root := nestedWorkspaceFixture(t)

	plan, err := PlanWorkspace(root, false)
	if err != nil {
		t.Fatalf("PlanWorkspace: %v", err)
	}
	if len(plan.Roots) != 1 || plan.Roots[0].Path != "." {
		t.Fatalf("opt-out should leave the workspace root alone, got %+v", plan.Roots)
	}
	want := []SkippedRoot{
		{Path: "members/app", Kind: RootKindNestedRepo, Reason: SkipReasonNestedExcluded},
		{Path: "members/tools", Kind: RootKindNestedRepo, Reason: SkipReasonNestedExcluded},
		{Path: "vendor/lib", Kind: RootKindSubmodule, Reason: SkipReasonExcluded},
	}
	if len(plan.Skipped) != len(want) {
		t.Fatalf("skipped = %+v, want every member excluded: %+v", plan.Skipped, want)
	}
	for i, w := range want {
		if plan.Skipped[i] != w {
			t.Errorf("skipped %d = %+v, want %+v", i, plan.Skipped[i], w)
		}
	}
}

// TestPlanWorkspace_UnreadableNestedRepoIsSkippedWithReason: a nested member
// whose .git is not a usable pointer is still discovered — the operator has to
// know the directory is a repository — and is recorded as skipped with the
// underlying failure rather than indexed as an empty root.
func TestPlanWorkspace_UnreadableNestedRepoIsSkippedWithReason(t *testing.T) {
	root := plainRootFixture(t)
	writeFiles(t, filepath.Join(root, "members", "broken"), map[string]string{
		".git": "not a git pointer\n",
		"a.go": "package a\n",
	})

	members, err := DiscoverMemberRepos(root)
	if err != nil {
		t.Fatalf("DiscoverMemberRepos: %v", err)
	}
	if len(members) != 1 || members[0].Path != "members/broken" || members[0].Kind != RootKindNestedRepo {
		t.Fatalf("members = %+v, want the broken nested repository reported", members)
	}
	plan, err := PlanWorkspace(root, true)
	if err != nil {
		t.Fatalf("PlanWorkspace: %v", err)
	}
	if len(plan.Roots) != 1 {
		t.Fatalf("an unreadable member must not become a root: %+v", plan.Roots)
	}
	if len(plan.Skipped) != 1 || plan.Skipped[0].Kind != RootKindNestedRepo ||
		!strings.Contains(plan.Skipped[0].Reason, "enumeration failed") {
		t.Fatalf("expected an enumeration-failure reason, got %+v", plan.Skipped)
	}
}

// TestNestedRepoPaths_UnwalkableTreeReportsNothing: a working tree that cannot
// be read yields no nested members, rather than dereferencing the nil
// directory entry WalkDir hands back for a root it could not stat.
func TestNestedRepoPaths_UnwalkableTreeReportsNothing(t *testing.T) {
	if got := nestedRepoPaths(filepath.Join(t.TempDir(), "gone"), nil); got != nil {
		t.Errorf("nestedRepoPaths over a missing tree = %v, want nothing", got)
	}
}

// contains reports whether haystack holds needle.
func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}
