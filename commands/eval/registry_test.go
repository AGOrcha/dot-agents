package eval

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	evalcore "github.com/AGOrcha/dot-agents/internal/eval"
	"github.com/AGOrcha/dot-agents/internal/eval/gen/gencore"
	gogen "github.com/AGOrcha/dot-agents/internal/eval/gen/golang"
	"github.com/AGOrcha/dot-agents/internal/graphstore"
)

// TestRepoGraphPath pins that eval reads the repository's own code graph — the
// database `da kg build` writes — and not the shared warm store under KG_HOME,
// which mixes every project it has ever been run in.
func TestRepoGraphPath(t *testing.T) {
	t.Setenv("KG_HOME", "/custom/kg")
	root := filepath.Join("/some", "checkout")
	want := filepath.Join(root, ".code-review-graph", "graph.db")
	if got := repoGraphPath(root); got != want {
		t.Errorf("repoGraphPath = %q, want %q", got, want)
	}
}

// openRepoReader is the production seam: with a real graph already built in the
// repository, it opens a SQLite-backed reader and hands back a working closer.
func TestOpenRepoReaderOpensRealStore(t *testing.T) {
	root := t.TempDir()
	buildRepoGraph(t, root)

	reader, closeFn, err := openRepoReader(root)
	if err != nil {
		t.Fatalf("openRepoReader: %v", err)
	}
	if reader == nil {
		t.Fatal("openRepoReader returned a nil reader")
	}
	if closeFn == nil {
		t.Fatal("openRepoReader returned a nil closer")
	}
	// The reader is usable and the closer releases it.
	if _, err := reader.GetAllFiles(); err != nil {
		t.Errorf("GetAllFiles on repo reader: %v", err)
	}
	closeReader(closeFn)
}

// gen/run are read paths: an absent graph is an operator error, not a reason to
// create one. openRepoReader must fail cleanly with a build-the-graph message
// AND leave the filesystem untouched (no empty graph.db, no .code-review-graph/).
func TestOpenRepoReaderMissingDBFails(t *testing.T) {
	root := t.TempDir()

	reader, closeFn, err := openRepoReader(root)
	if err == nil {
		closeReader(closeFn)
		t.Fatal("openRepoReader against an absent graph should fail")
	}
	if reader != nil || closeFn != nil {
		t.Fatal("openRepoReader must return no reader/closer on the absent-graph error")
	}
	if !strings.Contains(err.Error(), "da kg build") {
		t.Errorf("absent-graph error not actionable: %v", err)
	}
	// The read path created nothing: no graph.db and no .code-review-graph/.
	if _, statErr := os.Stat(repoGraphPath(root)); !os.IsNotExist(statErr) {
		t.Errorf("openRepoReader created a graph on the read path: stat err = %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(root, ".code-review-graph")); !os.IsNotExist(statErr) {
		t.Error("openRepoReader created the .code-review-graph/ directory on the read path")
	}
}

// A store-open failure that is NOT os.ErrNotExist (e.g. a corrupt store)
// surfaces as the wrapped open error, NOT the build-the-graph message. The error
// is injected through the openRepoStore seam so the test does not depend on
// OS-specific filesystem error semantics (Unix ENOTDIR vs Windows
// ERROR_PATH_NOT_FOUND classify differently).
func TestOpenRepoReaderNonNotExistError(t *testing.T) {
	swapOpenRepoStore(t, func(string) (*graphstore.SQLiteStore, error) {
		return nil, errors.New("graphstore: db is corrupt")
	})
	reader, closeFn, err := openRepoReader(t.TempDir())
	if err == nil {
		closeReader(closeFn)
		t.Fatal("openRepoReader should surface a non-not-exist open error")
	}
	if reader != nil || closeFn != nil {
		t.Fatal("openRepoReader must return no reader/closer on the open error")
	}
	if strings.Contains(err.Error(), "da kg build") {
		t.Errorf("a non-not-exist open error must not be reported as an unbuilt graph: %v", err)
	}
	if !strings.Contains(err.Error(), "open code graph") {
		t.Errorf("open error lost its command context: %v", err)
	}
}

// An os.ErrNotExist from the store open (however the OS spells it) maps to the
// build-the-graph message. Injected through the seam so the mapping is asserted
// independently of the OS-specific not-exist errno.
func TestOpenRepoReaderMapsNotExist(t *testing.T) {
	swapOpenRepoStore(t, func(string) (*graphstore.SQLiteStore, error) {
		return nil, fmt.Errorf("graphstore: db does not exist: %w", os.ErrNotExist)
	})
	_, _, err := openRepoReader(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "da kg build") {
		t.Fatalf("os.ErrNotExist should map to the build-the-graph message, got %v", err)
	}
}

// buildRepoGraph materialises a real (empty-schema) SQLite graph at the
// repository's graph path so openRepoReader's exists-then-open path is
// exercised.
func buildRepoGraph(t *testing.T, root string) {
	t.Helper()
	store, err := graphstore.OpenSQLite(repoGraphPath(root))
	if err != nil {
		t.Fatalf("build repo graph: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close repo graph: %v", err)
	}
}

func TestBuildRegistryRegistersEveryLanguage(t *testing.T) {
	reg, err := buildRegistry(fixtureReader(), t.TempDir())
	if err != nil {
		t.Fatalf("buildRegistry: %v", err)
	}
	for _, lang := range []evalcore.Language{evalcore.LanguageGo, evalcore.LanguagePython, evalcore.LanguageTypeScript} {
		if _, ok := reg.Lookup(lang); !ok {
			t.Errorf("registry missing generator for %q", lang)
		}
	}
}

func TestBuildRegistryNilReaderErrors(t *testing.T) {
	if _, err := buildRegistry(nil, t.TempDir()); err == nil {
		t.Fatal("buildRegistry(nil): expected error from kgquery.New")
	}
}

// A duplicate profile forces the per-language gencore.Register error branch.
func TestBuildRegistryDuplicateProfileErrors(t *testing.T) {
	swapLanguageProfiles(t, []gencore.Profile{gogen.Profile, gogen.Profile})
	if _, err := buildRegistry(fixtureReader(), t.TempDir()); err == nil {
		t.Fatal("buildRegistry with duplicate profile: expected registration error")
	}
}

func TestKGRegistrySuccess(t *testing.T) {
	swapOpenReader(t, fixtureOpenReader)
	reg, closeFn, err := kgRegistry(t.TempDir())
	if err != nil {
		t.Fatalf("kgRegistry: %v", err)
	}
	defer closeReader(closeFn)
	if _, ok := reg.Lookup(evalcore.LanguageGo); !ok {
		t.Error("kgRegistry did not register the go generator")
	}
}

func TestKGRegistryOpenError(t *testing.T) {
	swapOpenReader(t, func(string) (graphstore.CodeGraphReader, func() error, error) {
		return nil, nil, errors.New("boom")
	})
	if _, _, err := kgRegistry(t.TempDir()); err == nil {
		t.Fatal("kgRegistry: expected open error")
	}
}

// openReader succeeds but hands back a nil reader → buildRegistry fails and the
// closer must still run (covers the kgRegistry build-error cleanup branch).
func TestKGRegistryBuildErrorClosesReader(t *testing.T) {
	closed := false
	swapOpenReader(t, func(string) (graphstore.CodeGraphReader, func() error, error) {
		return nil, func() error { closed = true; return nil }, nil
	})
	if _, _, err := kgRegistry(t.TempDir()); err == nil {
		t.Fatal("kgRegistry: expected build error from nil reader")
	}
	if !closed {
		t.Error("kgRegistry build error did not release the reader")
	}
}

func TestCloseReaderToleratesNil(t *testing.T) {
	closeReader(nil) // must not panic
	closed := false
	closeReader(func() error { closed = true; return nil })
	if !closed {
		t.Error("closeReader did not invoke a non-nil closer")
	}
}

func TestValidateLanguage(t *testing.T) {
	if err := validateLanguage(""); err == nil {
		t.Error("empty language should error")
	}
	if err := validateLanguage("ruby"); err == nil {
		t.Error("invalid language should error")
	}
	if err := validateLanguage(evalcore.LanguageGo); err != nil {
		t.Errorf("go should validate: %v", err)
	}
}

func TestValidateDifficulty(t *testing.T) {
	// Empty is allowed — it means "generator's choice".
	if err := validateDifficulty(""); err != nil {
		t.Errorf("empty difficulty should be allowed: %v", err)
	}
	for _, d := range []evalcore.Difficulty{evalcore.DifficultyEasy, evalcore.DifficultyMedium, evalcore.DifficultyHard} {
		if err := validateDifficulty(d); err != nil {
			t.Errorf("%q should validate: %v", d, err)
		}
	}
	err := validateDifficulty("bogus")
	if err == nil {
		t.Fatal("invalid difficulty should error")
	}
	if !strings.Contains(err.Error(), `invalid difficulty "bogus"`) ||
		!strings.Contains(err.Error(), "easy, medium, or hard") {
		t.Errorf("difficulty error not actionable: %v", err)
	}
}
