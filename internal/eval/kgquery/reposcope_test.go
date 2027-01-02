package kgquery

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/AGOrcha/dot-agents/internal/eval"
	"github.com/AGOrcha/dot-agents/internal/graphstore"
)

// addRecorded registers a Go function under the OS-native path rel has inside
// the checkout the graph was built in.
func addRecorded(f *fakeReader, built, rel, qn string) {
	p := filepath.Join(built, filepath.FromSlash(rel))
	f.addFileNode(p, goFnAt(qn, p))
}

// goFnAt returns a Go function node recorded at file.
func goFnAt(qn, file string) graphstore.GraphNode {
	return graphstore.GraphNode{
		Kind:          graphstore.NodeKindFunction,
		Name:          qn,
		QualifiedName: qn,
		FilePath:      file,
		Language:      "go",
		LineStart:     1,
		LineEnd:       9,
	}
}

// TestSeedSymbolsKeepsOnlyRepositoryFiles is the regression for a code graph
// that is not exclusively about the repository being evaluated: the shared warm
// store accumulates every project `da kg warm --include-code` has been run in,
// and keeps rows for files that have since been deleted. A task generated from
// either goes to an agent, so neither may seed one.
func TestSeedSymbolsKeepsOnlyRepositoryFiles(t *testing.T) {
	repo := repoDir(t, "internal/own.go")
	// A real file of a different project, on disk but outside the repository.
	other := repoDir(t, "src/other.go")

	f := newFake()
	f.addFileNode("internal/own.go", goFnAt("pkg.Own", "internal/own.go"))
	f.addFileNode("internal/deleted.go", goFnAt("pkg.Deleted", "internal/deleted.go"))
	f.addFileNode(filepath.Join(other, "src/other.go"), goFnAt("other.Thing", filepath.Join(other, "src/other.go")))

	seeds, err := mustNew(t, f).SeedSymbols(context.Background(), eval.LanguageGo, 10, repo)
	if err != nil {
		t.Fatalf("SeedSymbols: %v", err)
	}
	if got := nodeNames(seeds); !equalSet(got, []string{"pkg.Own"}) {
		t.Fatalf("seeds = %v, want only the repository's own existing symbol", got)
	}
	if seeds[0].FilePath != "internal/own.go" {
		t.Errorf("seed file path = %q, want the repo-relative path", seeds[0].FilePath)
	}
}

// TestSeedSymbolsRerootsGraphBuiltInAnotherCheckout covers a graph whose rows
// record a checkout at a different absolute path — a worktree of the same
// repository, or a checkout that has since moved. The symbols still belong to
// this repository, and they resolve as long as the files are present.
func TestSeedSymbolsRerootsGraphBuiltInAnotherCheckout(t *testing.T) {
	repo := repoDir(t, "internal/eval/foo.go", "cmd/main.go")
	// An absolute checkout path that is not this one and does not exist.
	built := filepath.Join(t.TempDir(), "worktree-b")

	f := newFake()
	addRecorded(f, built, "internal/eval/foo.go", "pkg.Foo")
	addRecorded(f, built, "cmd/main.go", "pkg.Main")
	addRecorded(f, built, "internal/gone.go", "pkg.Gone")

	seeds, err := mustNew(t, f).SeedSymbols(context.Background(), eval.LanguageGo, 10, repo)
	if err != nil {
		t.Fatalf("SeedSymbols: %v", err)
	}
	if got := nodeNames(seeds); !equalSet(got, []string{"pkg.Foo", "pkg.Main"}) {
		t.Fatalf("seeds = %v, want the two symbols whose files exist in the repository", got)
	}
	for _, s := range seeds {
		if filepath.IsAbs(s.FilePath) {
			t.Errorf("seed %q kept the recorded absolute path %q", s.QualifiedName, s.FilePath)
		}
	}
}

// TestSeedSymbolsMultiProjectStoreYieldsNothing pins the fail-closed end of the
// rule. A store spanning several projects, none of whose recorded checkouts is
// the repository under evaluation, resolves nothing: the caller reports that the
// graph has to be built rather than seeding a task from whatever it does hold.
func TestSeedSymbolsMultiProjectStoreYieldsNothing(t *testing.T) {
	repo := repoDir(t, "internal/eval/foo.go")
	projects := t.TempDir()

	f := newFake()
	addRecorded(f, filepath.Join(projects, "dot-agents"), "internal/eval/foo.go", "pkg.Foo")
	addRecorded(f, filepath.Join(projects, "ledger"), "internal/eval/foo.go", "ledger.Foo")

	seeds, err := mustNew(t, f).SeedSymbols(context.Background(), eval.LanguageGo, 10, repo)
	if err != nil {
		t.Fatalf("SeedSymbols: %v", err)
	}
	if len(seeds) != 0 {
		t.Fatalf("a multi-project store must seed nothing, got %v", nodeNames(seeds))
	}
}

// A directory recorded where a file is expected is not a seed site.
func TestRepoScopeRejectsDirectory(t *testing.T) {
	repo := repoDir(t, "internal/eval/foo.go")
	s := newRepoScope(repo, nil)
	if got := s.relPath("internal/eval"); got != "" {
		t.Errorf("relPath(dir) = %q, want it rejected", got)
	}
}

// A recorded path that climbs out of the repository is rejected outright,
// whatever happens to sit at the resulting location.
func TestRepoScopeRejectsEscapingPath(t *testing.T) {
	repo := repoDir(t, "internal/eval/foo.go")
	s := newRepoScope(repo, nil)
	if got := s.relPath("../internal/eval/foo.go"); got != "" {
		t.Errorf("relPath(escaping) = %q, want it rejected", got)
	}
	if got := s.relPath(""); got != "" {
		t.Errorf("relPath(empty) = %q, want it rejected", got)
	}
}

// An absolute path written by the other OS convention cannot be read against a
// runtime-OS repository root, so it names no file and is dropped.
func TestRepoScopeRejectsForeignOSPath(t *testing.T) {
	repo := repoDir(t, "internal/eval/foo.go")
	s := newRepoScope(repo, []string{`C:\proj\repo\internal\eval\foo.go`})
	foreign := `C:\proj\repo\internal\eval\foo.go`
	if runtime.GOOS == "windows" {
		foreign = "/proj/repo/internal/eval/foo.go"
	}
	if got := s.relPath(foreign); got != "" {
		t.Errorf("relPath(foreign-OS) = %q, want it rejected", got)
	}
}

func TestCommonDirPrefix(t *testing.T) {
	cases := []struct {
		name  string
		files []string
		want  string
	}{
		{"single file", []string{"/a/b/c.go"}, "/a/b"},
		{"shared subtree", []string{"/a/b/c.go", "/a/b/d/e.go"}, "/a/b"},
		{"diverging trees", []string{"/a/b/c.go", "/a/x/y.go"}, "/a"},
		{"nothing shared", []string{"/a/b.go", "/x/y.go"}, ""},
		{"relative paths ignored", []string{"a/b.go", "c/d.go"}, ""},
		{"relative mixed in", []string{"/a/b/c.go", "rel.go", "/a/b/d.go"}, "/a/b"},
		{"empty", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("POSIX absolute paths are not absolute on Windows")
			}
			if got := commonDirPrefix(tc.files); got != tc.want {
				t.Errorf("commonDirPrefix(%v) = %q, want %q", tc.files, got, tc.want)
			}
		})
	}
}

func TestStripDirPrefix(t *testing.T) {
	cases := []struct {
		name, path, dir, want string
	}{
		{"below dir", "/a/b/c.go", "/a", "b/c.go"},
		{"trailing slash on dir", "/a/b/c.go", "/a/", "b/c.go"},
		{"not below dir", "/x/c.go", "/a", ""},
		{"segment prefix is not a parent", "/repo-old/c.go", "/repo", ""},
		{"empty dir", "/a/b/c.go", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripDirPrefix(tc.path, tc.dir); got != tc.want {
				t.Errorf("stripDirPrefix(%q, %q) = %q, want %q", tc.path, tc.dir, got, tc.want)
			}
		})
	}
}
