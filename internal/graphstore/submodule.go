// Package graphstore — workspace-aware repository enumeration.
//
// A code-graph build over a multi-repository workspace has two blind spots,
// and both report success while indexing a fraction of the code:
//
//   - a SUBMODULE appears in its superproject's index as a single gitlink
//     entry, never as the files inside it. A build that enumerates the index
//     without descending therefore indexes 0 of a submodule's files — the
//     failure mode recorded in the kg-code-graph-submodule-blindness proposal
//     (47 nodes / 2 files indexed where reality was 5946 nodes / 885 files,
//     status READY).
//   - a workspace assembled WITHOUT submodules — member repositories cloned as
//     plain nested checkouts under the root — leaves those members out of the
//     parent index entirely. Even an index-complete enumeration sees none of
//     their files, and the index can never be asked about them.
//
// This file owns the enumeration side of the fix: discover every member
// repository of either kind, enumerate each one, and report what was (and was
// not) covered so a build can never claim completeness it does not have.
//
// All Git access is in-process (gitnative.go); no `git` subprocess is spawned.
package graphstore

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// maxSubmoduleDepth bounds both the member-repository recursion and the
// working-tree walk that finds plain nested checkouts. Real workspaces nest
// one or two levels; the bound exists so a pathological (or hand-crafted)
// checkout cannot drive an unbounded walk.
const maxSubmoduleDepth = 8

// scopeSeparator joins a member repository's scope to a qualified name when
// merging its graph into the workspace graph. It matches the `::`
// qualified-name separator CRG already uses, so a scoped name stays readable.
const scopeSeparator = "::"

// gitDirName is the entry whose presence makes a directory a repository
// working tree: a directory in an ordinary checkout, a file holding a worktree
// pointer in a submodule or a linked worktree.
const gitDirName = ".git"

// RootKind names how a repository became part of the workspace. It is carried
// through the plan, the build report and the readiness status, so an operator
// reading "3 roots" can tell which of them git itself knows about.
type RootKind string

const (
	// RootKindSuperproject is the workspace root the build was pointed at.
	RootKindSuperproject RootKind = "superproject"
	// RootKindSubmodule is a gitlink recorded in the parent repository's index.
	RootKindSubmodule RootKind = "submodule"
	// RootKindNestedRepo is a plain nested checkout: a repository inside the
	// parent's working tree that the parent index does not mention at all. A
	// workspace whose members were cloned rather than submodule-added is made
	// entirely of these, and nothing in git's own metadata points at them.
	RootKindNestedRepo RootKind = "nested-repo"
)

// MemberRepo is one repository discovered under a workspace root.
type MemberRepo struct {
	// Path is the member's path relative to the workspace root, always
	// slash-separated (git's own spelling, stable across platforms).
	Path string `json:"path"`
	// Kind records how the member was found.
	Kind RootKind `json:"kind"`
	// Initialized reports whether the member's working tree is present — a
	// cloned-but-uninitialized submodule is an empty directory with nothing to
	// index. A nested plain checkout is always initialized: its `.git` entry is
	// what made it a member in the first place.
	Initialized bool `json:"initialized"`
}

// AbsPath returns the member's absolute location under repoRoot.
func (m MemberRepo) AbsPath(repoRoot string) string {
	return filepath.Join(repoRoot, filepath.FromSlash(m.Path))
}

// Scope returns the qualified-name namespace for symbols from this member.
// Scoping is what keeps `Button` in one repo from colliding with `Button` in
// another once their graphs share a database, and it is derived from the path
// alone — identical for a gitlink submodule and a nested checkout at the same
// location, because the collision they would cause is identical too.
func (m MemberRepo) Scope() string { return m.Path }

// DiscoverMemberRepos returns every member repository under repoRoot — gitlink
// submodules and plain nested checkouts alike, at any nesting level — with
// paths relative to repoRoot, sorted by path.
//
// Submodules come from the git index rather than .gitmodules or HEAD's tree:
// the index is the ground truth for what is actually a submodule in this
// checkout. A STAGED gitlink, and a gitlink with no .gitmodules entry (both
// real states after a partial merge), are still roots whose files a plain
// enumeration would miss.
//
// Nested plain checkouts cannot come from the index at all — a member that was
// cloned rather than submodule-added is fully untracked in its parent — so
// they come from a bounded walk of the working tree instead. Walking is how
// CRG collects files in the first place, and it is the only way to see a
// member repository the parent has never heard of.
func DiscoverMemberRepos(repoRoot string) ([]MemberRepo, error) {
	members, err := discoverMemberRepos(repoRoot, "", 0)
	if err != nil {
		return nil, err
	}
	sort.Slice(members, func(i, j int) bool { return members[i].Path < members[j].Path })
	return members, nil
}

// discoverMemberRepos is the depth-bounded recursive worker behind
// DiscoverMemberRepos. prefix is the slash path of dir relative to the
// outermost workspace root ("" at the top level).
func discoverMemberRepos(dir, prefix string, depth int) ([]MemberRepo, error) {
	if depth >= maxSubmoduleDepth {
		return nil, nil
	}
	direct, err := directMembers(dir)
	if err != nil {
		return nil, err
	}
	var out []MemberRepo
	for _, member := range direct {
		abs := filepath.Join(dir, filepath.FromSlash(member.Path))
		if prefix != "" {
			member.Path = prefix + "/" + member.Path
		}
		out = append(out, member)
		if !member.Initialized {
			continue
		}
		nested, nestedErr := discoverMemberRepos(abs, member.Path, depth+1)
		if nestedErr != nil {
			// A member whose index cannot be read is reported as a root with no
			// children rather than failing the whole discovery: the parent still
			// needs to know it exists, and PlanWorkspace turns the unreadable
			// root into a skipped root with the reason attached.
			continue
		}
		out = append(out, nested...)
	}
	return out, nil
}

// directMembers returns the member repositories rooted DIRECTLY under dir:
// every gitlink in dir's index, plus every plain nested checkout the index
// does not mention. Paths are relative to dir and lexically sorted.
//
// Gitlink identity wins a tie. A checked-out submodule is also a directory
// containing `.git`, so the walk would find it a second time; reporting it as
// a nested checkout would lose the fact that the parent tracks it, and
// reporting it twice would build and merge the same repository twice.
func directMembers(dir string) ([]MemberRepo, error) {
	links, err := gitlinkPaths(dir)
	if err != nil {
		return nil, err
	}
	gitlinked := make(map[string]bool, len(links))
	members := make([]MemberRepo, 0, len(links))
	for _, path := range links {
		gitlinked[path] = true
		members = append(members, MemberRepo{
			Path:        path,
			Kind:        RootKindSubmodule,
			Initialized: repoCheckedOut(filepath.Join(dir, filepath.FromSlash(path))),
		})
	}
	for _, path := range nestedRepoPaths(dir, gitlinked) {
		members = append(members, MemberRepo{Path: path, Kind: RootKindNestedRepo, Initialized: true})
	}
	sort.Slice(members, func(i, j int) bool { return members[i].Path < members[j].Path })
	return members, nil
}

// nestedRepoPaths walks dir's working tree and returns the slash-separated
// paths of the plain nested checkouts strictly inside it.
//
// The walk is the deliberate part. A nested member repository is typically
// UNTRACKED in its parent and frequently gitignored there as well, so pruning
// with the parent's index or its ignore rules would hide exactly the roots
// being looked for. What the walk does prune is what cannot hold a new root
// anyway: git's own metadata, the inside of a root already found (that root's
// own enumeration covers its children), and anything more than
// maxSubmoduleDepth levels below dir.
//
// Containment needs no separate check here. WalkDir yields only descendants of
// dir and never follows symlinks, so a link pointing outside the checkout is a
// non-directory entry the walk steps over rather than a root it escapes into.
func nestedRepoPaths(dir string, gitlinked map[string]bool) []string {
	prefix := strings.TrimSuffix(filepath.ToSlash(dir), "/") + "/"
	var found []string
	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		// A directory that cannot be read hides whatever is under it. The roots
		// already found are still reported, which beats failing the whole
		// discovery over one unreadable corner of the working tree.
		if err != nil || !entry.IsDir() || path == dir {
			return nil
		}
		if entry.Name() == gitDirName {
			return fs.SkipDir
		}
		rel := strings.TrimPrefix(filepath.ToSlash(path), prefix)
		if strings.Count(rel, "/")+1 > maxSubmoduleDepth || gitlinked[rel] {
			return fs.SkipDir
		}
		if !repoCheckedOut(path) {
			return nil
		}
		found = append(found, rel)
		return fs.SkipDir
	})
	return found
}

// containedIn reports whether an index-supplied member path names a real
// location STRICTLY INSIDE the repository it came from.
//
// A gitlink path is untrusted input when the superproject was cloned from
// elsewhere, and it becomes a build root, a CRG `--repo` argument, and a
// database ATTACH target. An escaping path (`../`, absolute) is dropped rather
// than walked, and so are the paths that resolve to the repository ITSELF
// (empty, `.`): a member rooted at its own parent would be walked, built, and
// merged as if it were a separate repository.
func containedIn(path string) bool {
	clean := filepath.Clean(filepath.FromSlash(path))
	if clean == "." {
		return false // also covers the empty path, which Clean reports as "."
	}
	// Absolute, rooted, and volume-qualified paths all leave the checkout.
	// Windows needs all three tests: `\etc\passwd` is rooted but not absolute
	// there, and `C:evil` is drive-relative with no separator at all.
	if filepath.IsAbs(clean) || filepath.VolumeName(clean) != "" || os.IsPathSeparator(clean[0]) {
		return false
	}
	return clean != ".." && !strings.HasPrefix(clean, ".."+string(filepath.Separator))
}

// repoCheckedOut reports whether abs holds a repository working tree. A
// checkout carries a `.git` entry — a directory in an ordinary clone, a file
// holding a worktree pointer in a submodule — while a cloned-but-uninitialized
// submodule is an empty directory with neither.
func repoCheckedOut(abs string) bool {
	_, err := os.Stat(filepath.Join(abs, gitDirName))
	return err == nil
}

// WorkspaceRoot is one repository a build indexes: the workspace root itself
// or one of its member repositories.
type WorkspaceRoot struct {
	// Path is the root's path relative to the workspace root ("." for the
	// workspace root itself), slash-separated.
	Path string `json:"path"`
	// AbsPath is the root's absolute location on disk.
	AbsPath string `json:"-"`
	// Kind names what this root is, so a report distinguishes the members git
	// tracks as submodules from the nested checkouts only the walk found.
	Kind RootKind `json:"kind"`
	// Scope is the qualified-name namespace applied to this root's symbols
	// when they are merged into the workspace graph ("" for the workspace
	// root, whose names are stored unscoped).
	Scope string `json:"scope,omitempty"`
	// Files is the number of tracked files enumerated for this root.
	Files int `json:"files"`
}

// SkippedRoot is a member repository a build detected but did not index, with
// the reason stated. A skipped root is never silent: it is carried into the
// build report and the readiness status.
type SkippedRoot struct {
	Path   string   `json:"path"`
	Kind   RootKind `json:"kind"`
	Reason string   `json:"reason"`
}

// Reasons a detected member repository is not indexed. They are user-facing
// strings — the operator has to be able to act on them.
const (
	SkipReasonUninitialized  = "not initialized (run: git submodule update --init --recursive)"
	SkipReasonExcluded       = "submodule excluded by --no-recurse-submodules"
	SkipReasonNestedExcluded = "nested repository excluded by --no-recurse-submodules"
)

// excludeReason returns the skip reason for a member the operator opted out
// of. The flag is named for submodules but excludes every member repository,
// so a nested checkout says so in its own words rather than leaving the
// operator to wonder why a directory that is not a submodule went missing.
func excludeReason(kind RootKind) string {
	if kind == RootKindNestedRepo {
		return SkipReasonNestedExcluded
	}
	return SkipReasonExcluded
}

// WorkspacePlan is what a build intends to index, resolved before any work
// happens. It is the honest-readiness input: every root that will be indexed
// and every member that will not, with counts.
type WorkspacePlan struct {
	// Roots are the repositories that will be indexed, workspace root first.
	Roots []WorkspaceRoot `json:"roots"`
	// Skipped are member repositories detected but not indexed, each with a
	// reason.
	Skipped []SkippedRoot `json:"skipped,omitempty"`
	// RootOnlyFiles is the file count a non-recursive enumeration would have
	// seen — the pre-fix number. Compare against Files() to see the blind spot.
	// A nested plain checkout contributes nothing to it: the parent index has
	// never heard of those files, which is exactly why a root-only build over
	// such a workspace reports a completeness it does not have.
	RootOnlyFiles int `json:"root_only_files"`
}

// MemberRoots returns the plan's member-repository roots (everything but the
// workspace root itself).
func (p WorkspacePlan) MemberRoots() []WorkspaceRoot {
	if len(p.Roots) <= 1 {
		return nil
	}
	return p.Roots[1:]
}

// Files is the total number of tracked files across every indexed root.
func (p WorkspacePlan) Files() int {
	total := 0
	for _, r := range p.Roots {
		total += r.Files
	}
	return total
}

// Summary renders the per-root enumeration as a single operator-readable line,
// naming each root's kind and every skipped member explicitly.
func (p WorkspacePlan) Summary() string {
	parts := make([]string, 0, len(p.Roots)+len(p.Skipped))
	for _, r := range p.Roots {
		parts = append(parts, fmt.Sprintf("%s (%s): %d files", r.Path, r.Kind, r.Files))
	}
	for _, s := range p.Skipped {
		parts = append(parts, fmt.Sprintf("%s (%s): SKIPPED (%s)", s.Path, s.Kind, s.Reason))
	}
	return strings.Join(parts, "; ")
}

// PlanWorkspace resolves the roots a build over repoRoot should index.
//
// With recurseMembers true (the default everywhere) every initialized member
// repository becomes an indexed root, whether git tracks it as a submodule or
// it is a plain nested checkout; an uninitialized submodule is recorded as
// skipped with the reason, never dropped. With it false every detected member
// is recorded as explicitly excluded — the opt-out is loud, not blind.
func PlanWorkspace(repoRoot string, recurseMembers bool) (WorkspacePlan, error) {
	members, err := DiscoverMemberRepos(repoRoot)
	if err != nil {
		return WorkspacePlan{}, err
	}
	plan := WorkspacePlan{}
	// The workspace root is just the first root: every root is enumerated the
	// same way, so a root that cannot be read is reported the same way too.
	candidates := []WorkspaceRoot{{Path: ".", AbsPath: repoRoot, Kind: RootKindSuperproject}}
	for _, member := range members {
		switch {
		case !recurseMembers:
			plan.Skipped = append(plan.Skipped, SkippedRoot{
				Path: member.Path, Kind: member.Kind, Reason: excludeReason(member.Kind)})
		case !member.Initialized:
			plan.Skipped = append(plan.Skipped, SkippedRoot{
				Path: member.Path, Kind: member.Kind, Reason: SkipReasonUninitialized})
		default:
			candidates = append(candidates, WorkspaceRoot{
				Path:    member.Path,
				AbsPath: member.AbsPath(repoRoot),
				Kind:    member.Kind,
				Scope:   member.Scope(),
			})
		}
	}
	for _, root := range candidates {
		files, ferr := EnumerateTrackedFiles(root.AbsPath, false)
		if ferr != nil {
			plan.Skipped = append(plan.Skipped, SkippedRoot{
				Path: root.Path, Kind: root.Kind, Reason: "enumeration failed: " + ferr.Error()})
			continue
		}
		root.Files = len(files)
		if root.Path == "." {
			plan.RootOnlyFiles = root.Files
		}
		plan.Roots = append(plan.Roots, root)
	}
	return plan, nil
}
