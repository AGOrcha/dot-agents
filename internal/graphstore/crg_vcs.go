package graphstore

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/execabs"
)

// This file ports the version-control probes upstream code-review-graph
// v2.3.8 keeps in `code_review_graph/incremental.py`. Both code-graph
// providers depend on them — the bridge to answer `status --json` without
// shelling out to the Python CLI, the kg-native engine to resolve an
// incremental diff base and stamp build metadata — so there is exactly one
// spelling of each rule and the two backends cannot drift.

// VCS kinds `status --json` reports in its `vcs` field.
const (
	VCSGit  = "git"
	VCSSVN  = "svn"
	VCSNone = "none"
)

// vcsTimeout bounds the one probe that still leaves this process. Upstream
// reads CRG_GIT_TIMEOUT with a 30 second default; a probe that hangs must not
// wedge a build.
var vcsTimeout = gitTimeoutFromEnv()

func gitTimeoutFromEnv() time.Duration {
	if raw := os.Getenv("CRG_GIT_TIMEOUT"); raw != "" {
		if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
	}
	return 30 * time.Second
}

// safeGitRef is upstream's `_SAFE_GIT_REF`. A ref that does not match is
// rejected outright rather than resolved, so a caller-supplied base can never
// smuggle an option or a shell metacharacter into a revision lookup.
var safeGitRef = regexp.MustCompile(`^[A-Za-z0-9_.~^/@{}\-]+$`)

// RecurseSubmodulesDefault is upstream's CRG_RECURSE_SUBMODULES fallback,
// applied when a caller leaves the tri-state option unset.
func RecurseSubmodulesDefault() bool {
	switch strings.ToLower(os.Getenv("CRG_RECURSE_SUBMODULES")) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// RecurseSubmodules resolves the tri-state option: nil defers to the
// environment, non-nil forces the caller's choice.
func RecurseSubmodules(opt *bool) bool {
	if opt == nil {
		return RecurseSubmodulesDefault()
	}
	return *opt
}

// recurseMembers resolves the same tri-state for the WORKSPACE enumeration —
// the per-member-repository builds and merges this package performs itself —
// where an unset option RECURSES.
//
// The difference from RecurseSubmodules is deliberate and is not a second
// spelling of one rule. RecurseSubmodules answers upstream's question ("does
// the CRG CLI pass --recurse-submodules to its own `git ls-files`?") and so
// keeps upstream's opt-in default. This answers dot-agents' question ("does a
// build cover the repository's member repositories?"), where covering the
// root alone while reporting success is the defect the enumeration exists to
// close. An explicit choice — the --no-recurse-submodules opt-out — is
// honoured by both.
func recurseMembers(opt *bool) bool {
	if opt == nil {
		return true
	}
	return *opt
}

// DetectVCS reports the version-control system backing root: "git" when a
// .git entry exists (worktrees carry a .git file, not a directory), "svn"
// when a .svn directory does, else "none".
func DetectVCS(root string) string {
	if _, err := os.Stat(filepath.Join(root, ".git")); err == nil {
		return VCSGit
	}
	if _, err := os.Stat(filepath.Join(root, ".svn")); err == nil {
		return VCSSVN
	}
	return VCSNone
}

// GitBranchInfo returns root's current branch name and HEAD sha, read
// in-process through go-git. Either is empty when the repository cannot
// answer; the probes only label a graph, so a failure is never fatal.
//
// A detached HEAD reports the branch as "HEAD", which is what
// `git rev-parse --abbrev-ref HEAD` prints for that state and therefore what
// upstream records in the graph's metadata.
func GitBranchInfo(root string) (branch, sha string) {
	repo, err := openRepo(root)
	if err != nil {
		return "", ""
	}
	head, err := repo.Head()
	if err != nil {
		return "", ""
	}
	return head.Name().Short(), head.Hash().String()
}

// SVNInfo returns root's SVN branch path and revision string, mirroring
// upstream's parse of `svn info`: the branch is the trunk/branches/tags
// segment of the URL, falling back to its last path element.
func SVNInfo(root string) (branch, revision string) {
	out, err := runSVN(root, "info", "--non-interactive")
	if err != nil {
		return "", ""
	}
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "URL: "):
			branch = svnBranchFromURL(strings.TrimSpace(line[len("URL: "):]))
		case strings.HasPrefix(line, "Revision: "):
			revision = strings.TrimSpace(line[len("Revision: "):])
		}
	}
	return branch, revision
}

// svnBranchFromURL extracts the branch segment upstream reports.
func svnBranchFromURL(url string) string {
	for _, marker := range []string{"/branches/", "/tags/", "/trunk"} {
		if idx := strings.Index(url, marker); idx >= 0 {
			return strings.TrimLeft(url[idx:], "/")
		}
	}
	if url == "" {
		return ""
	}
	parts := strings.Split(strings.TrimRight(url, "/"), "/")
	return parts[len(parts)-1]
}

// GitCommitExists reports whether ref resolves to a commit object that is
// still present in root, read in-process through go-git. This is deliberately
// an object-existence check and not an ancestry check: a commit reachable
// only from a branch the working copy has since left is still a valid diff
// base.
func GitCommitExists(root, ref string) bool {
	if ref == "" || strings.HasPrefix(ref, "-") || !safeGitRef.MatchString(ref) {
		return false
	}
	repo, err := openRepo(root)
	if err != nil {
		return false
	}
	_, err = resolveCommit(repo, ref)
	return err == nil
}

// runSVN runs Subversion in root and returns its stdout as text.
//
// Subversion is the one version-control system this package still reaches
// through a process: go-git covers Git entirely (gitnative.go), and there is
// no Go client for the SVN wire protocol to link against. The run is bounded
// by vcsTimeout with stdin closed, so a credential prompt can never block a
// build.
func runSVN(root string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), vcsTimeout)
	defer cancel()
	cmd := execabs.CommandContext(ctx, "svn", args...)
	cmd.Dir = root
	cmd.Stdin = nil
	out, err := cmd.Output()
	return string(out), err
}
