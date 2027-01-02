package graphstore

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing/object"
	"golang.org/x/sys/execabs"
)

// This file builds REAL git fixtures two ways, and the split is deliberate.
//
// The gitlink fixtures run `git submodule add` through the CLI because the
// original defect is entirely about what git's own enumeration does with a
// gitlink; a mocked layout would reproduce the fix and not the bug.
//
// The nested-member fixtures are built with go-git IN PROCESS instead. A plain
// nested checkout is just a repository inside another repository's working
// tree — no gitlink, no .gitmodules, nothing for the CLI to add — so there is
// nothing the subprocess would prove, and an in-process fixture cannot be
// skipped on a machine with no git binary.

// requireGit skips the test when git is unavailable.
func requireGit(t *testing.T) {
	t.Helper()
	if _, err := execabs.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
}

// runGitFixture runs a git command in dir and fails the test on error. Fixtures
// build REAL repositories with the git CLI on purpose (see the file comment);
// shipping graphstore code reads git in process instead (gitnative.go).
func runGitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	// protocol.file.allow=always is required for `submodule add` from a local
	// path (git blocks the file transport for submodules by default).
	full := append([]string{"-C", dir, "-c", "protocol.file.allow=always"}, args...)
	cmd := execabs.Command("git", full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// writeFiles materializes name→content under dir, creating parent dirs.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// initRepo creates a git repository at dir containing files, with one commit.
func initRepo(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitFixture(t, dir, "init", "--quiet", "--initial-branch=main")
	runGitFixture(t, dir, "config", "user.email", "fixture@example.test")
	runGitFixture(t, dir, "config", "user.name", "Fixture")
	runGitFixture(t, dir, "config", "commit.gpgsign", "false")
	// `git commit` spawns `maintenance run --auto --detach`, and that detached
	// process keeps writing and unlinking transient paths under .git
	// (objects/maintenance.lock, multi-pack-index, bitmap-ref-tips_*) after the
	// commit returns — racing t.TempDir's RemoveAll on teardown.
	runGitFixture(t, dir, "config", "maintenance.auto", "false")
	runGitFixture(t, dir, "config", "gc.auto", "0")
	writeFiles(t, dir, files)
	runGitFixture(t, dir, "add", "-A")
	runGitFixture(t, dir, "commit", "--quiet", "-m", "fixture")
	return dir
}

// addSubmodule adds subRepo into super at the given repo-relative path and
// commits the gitlink.
func addSubmodule(t *testing.T, super, subRepo, at string) {
	t.Helper()
	runGitFixture(t, super, "submodule", "add", "--quiet", filepath.ToSlash(subRepo), at)
	runGitFixture(t, super, "commit", "--quiet", "-m", "add submodule "+at)
}

// superprojectFixture builds the canonical fixture for these tests: a
// superproject with two tracked files plus a submodule at `vendor/lib`
// carrying three tracked files of its own. It returns the superproject path.
//
// Plain `git ls-files` in the superproject sees 4 entries (2 files, the
// gitlink, and .gitmodules) and NONE of the submodule's three source files —
// that gap is the defect.
func superprojectFixture(t *testing.T) string {
	t.Helper()
	requireGit(t)
	base := t.TempDir()
	sub := initRepo(t, filepath.Join(base, "lib-origin"), map[string]string{
		"lib.go":        "package lib\n",
		"widget.go":     "package lib\n",
		"internal/x.go": "package internal\n",
	})
	super := initRepo(t, filepath.Join(base, "super"), map[string]string{
		"main.go":   "package main\n",
		"README.md": "fixture\n",
	})
	addSubmodule(t, super, sub, "vendor/lib")
	return super
}

// initRepoNative creates a git repository at dir holding files, with one
// commit, entirely in process. Nothing here needs the git binary, which is why
// every nested-member fixture uses it.
func initRepoNative(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatalf("init %s: %v", dir, err)
	}
	worktree, err := repo.Worktree()
	if err != nil {
		t.Fatalf("worktree %s: %v", dir, err)
	}
	writeFiles(t, dir, files)
	for name := range files {
		if _, addErr := worktree.Add(name); addErr != nil {
			t.Fatalf("add %s in %s: %v", name, dir, addErr)
		}
	}
	signature := &object.Signature{Name: "Fixture", Email: "fixture@example.test", When: time.Unix(0, 0).UTC()}
	if _, err := worktree.Commit("fixture", &git.CommitOptions{Author: signature}); err != nil {
		t.Fatalf("commit %s: %v", dir, err)
	}
	return dir
}

// addGitlinkEntry stages path as a gitlink in repoRoot's index — what `git
// submodule add` leaves behind once the clone is done: the parent tracks the
// member's commit and none of its files. Appending to the existing index
// (rather than replacing it) keeps the parent's own tracked files intact.
func addGitlinkEntry(t *testing.T, repoRoot, path string) {
	t.Helper()
	repo, err := git.PlainOpen(repoRoot)
	if err != nil {
		t.Fatalf("open %s: %v", repoRoot, err)
	}
	idx, err := repo.Storer.Index()
	if err != nil {
		t.Fatalf("read index %s: %v", repoRoot, err)
	}
	idx.Entries = append(idx.Entries, gitlinkEntry(path, 0))
	if err := repo.Storer.SetIndex(idx); err != nil {
		t.Fatalf("write index %s: %v", repoRoot, err)
	}
}

// nestedWorkspaceFixture builds the workspace this change exists for: a root
// repository whose members were CLONED rather than submodule-added, so two of
// them are plain nested checkouts the parent index has never heard of, beside
// one the parent does track as a gitlink.
//
// A root-only enumeration sees 3 index entries (two files and the gitlink) and
// none of the 6 files the three members hold between them.
func nestedWorkspaceFixture(t *testing.T) string {
	t.Helper()
	root := initRepoNative(t, filepath.Join(t.TempDir(), "workspace"), map[string]string{
		"main.go":   "package main\n",
		"README.md": "fixture\n",
	})
	initRepoNative(t, filepath.Join(root, "members", "app"), map[string]string{
		"app.go":        "package app\n",
		"internal/y.go": "package internal\n",
	})
	initRepoNative(t, filepath.Join(root, "members", "tools"), map[string]string{
		"tools.go": "package tools\n",
	})
	initRepoNative(t, filepath.Join(root, "vendor", "lib"), map[string]string{
		"lib.go":        "package lib\n",
		"widget.go":     "package lib\n",
		"internal/x.go": "package internal\n",
	})
	addGitlinkEntry(t, root, "vendor/lib")
	return root
}

// plainRootFixture is a workspace root with one tracked file and no members —
// the starting point every nested-member layout builds on.
func plainRootFixture(t *testing.T) string {
	t.Helper()
	return initRepoNative(t, filepath.Join(t.TempDir(), "root"), map[string]string{"main.go": "package main\n"})
}

// oneGoFile is the minimal tracked content a fixture repository needs.
func oneGoFile() map[string]string { return map[string]string{"a.go": "package a\n"} }

// chainSlashPath spells a prefix1/prefix2/… directory chain of the given depth
// the way discovery reports it, and chainPath is the same chain under root as
// an OS path. They exist to place a repository at an exact depth below a root.
func chainSlashPath(prefix string, levels int) string {
	parts := make([]string, 0, levels)
	for i := 1; i <= levels; i++ {
		parts = append(parts, fmt.Sprintf("%s%d", prefix, i))
	}
	return strings.Join(parts, "/")
}

func chainPath(root, prefix string, levels int) string {
	return filepath.Join(root, filepath.FromSlash(chainSlashPath(prefix, levels)))
}
