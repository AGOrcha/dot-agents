package kgquery

import (
	"os"
	"path"
	"path/filepath"
	"strings"
)

// repoScope decides which of a code graph's files belong to the repository an
// eval task is being generated for, and what each of them is called inside it.
//
// It exists because a code graph is not guaranteed to describe only the
// repository under evaluation: the shared warm store accumulates every project
// `da kg warm --include-code` has ever been run in, and even a repository's own
// graph keeps rows for files that have since been deleted or renamed. A seed
// taken from either is worthless at best — the generated task is handed to an
// agent, so a seed from an unrelated project would put that project's symbols
// and paths into a prompt.
//
// The rule is deliberately strict and fail-closed: a file is in scope only when
// a repo-relative reading of its recorded path names a file that exists in the
// repository right now. Nothing else is inferred.
type repoScope struct {
	// root is the repository under evaluation.
	root string
	// graphRoot is the directory every recorded path in the graph shares. For
	// a repository's own graph this is the checkout it was built in, which
	// lets a graph built in one worktree be read from another worktree of the
	// same repository. For a graph spanning several projects it collapses to
	// their common ancestor, under which no repo-relative reading resolves —
	// so such a graph yields no seeds rather than foreign ones.
	graphRoot string
}

// newRepoScope builds the scope for root from the graph's recorded file paths.
func newRepoScope(root string, files []string) repoScope {
	return repoScope{
		root:      filepath.Clean(root),
		graphRoot: commonDirPrefix(files),
	}
}

// relPath resolves a recorded file path to a slash-separated path relative to
// the repository root, or "" when the path does not name a file that exists in
// the repository.
func (s repoScope) relPath(recorded string) string {
	for _, rel := range s.candidateRels(recorded) {
		if rel != "" && s.isRepoFile(rel) {
			return rel
		}
	}
	return ""
}

// candidateRels lists the repo-relative readings of a recorded path, most
// specific first: a path already inside the repository root, then the same path
// with the graph's own recorded root stripped. A path that was recorded
// relative is already the answer and is returned alone.
func (s repoScope) candidateRels(recorded string) []string {
	p := strings.TrimSpace(filepath.ToSlash(recorded))
	if p == "" {
		return nil
	}
	p = path.Clean(p)
	if !isAbsSlashPath(p) {
		return []string{p}
	}
	return []string{stripDirPrefix(p, s.root), stripDirPrefix(p, s.graphRoot)}
}

// isRepoFile reports whether rel names a regular file inside the repository.
// A reading that escapes the root is rejected outright — it cannot be a file of
// this repository regardless of what is on disk there.
func (s repoScope) isRepoFile(rel string) bool {
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return false
	}
	info, err := os.Stat(filepath.Join(s.root, filepath.FromSlash(rel)))
	return err == nil && info.Mode().IsRegular()
}

// stripDirPrefix returns the part of the slash path p below directory dir, or
// "" when dir is empty or p is not below it. The match is on whole path
// segments, so "/repo-old/x.go" is not treated as living under "/repo".
func stripDirPrefix(p, dir string) string {
	if dir == "" {
		return ""
	}
	d := strings.TrimSuffix(filepath.ToSlash(dir), "/")
	if !strings.HasPrefix(p, d+"/") {
		return ""
	}
	return p[len(d)+1:]
}

// commonDirPrefix returns the deepest directory shared by every absolute path
// in files, or "" when files holds no absolute path or they share nothing.
// Relative paths are ignored: they need no root stripped.
func commonDirPrefix(files []string) string {
	var segs []string
	seen := false
	for _, f := range files {
		p := path.Clean(filepath.ToSlash(f))
		if !isAbsSlashPath(p) {
			continue
		}
		dir := strings.Split(path.Dir(p), "/")
		if !seen {
			segs, seen = dir, true
			continue
		}
		segs = commonSegments(segs, dir)
	}
	return strings.Join(segs, "/")
}

// commonSegments returns the leading path segments a and b share.
func commonSegments(a, b []string) []string {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			return a[:i]
		}
	}
	return a[:n]
}

// isAbsSlashPath reports whether the slash path p is absolute for the running
// OS. A path absolute under a different OS convention reads as relative, so it
// never resolves and its node is dropped rather than misread.
func isAbsSlashPath(p string) bool {
	return filepath.IsAbs(filepath.FromSlash(p))
}
