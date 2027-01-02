package eval

import (
	"errors"
	"fmt"
	"os"

	evalcore "github.com/AGOrcha/dot-agents/internal/eval"
	"github.com/AGOrcha/dot-agents/internal/eval/gen/gencore"
	gogen "github.com/AGOrcha/dot-agents/internal/eval/gen/golang"
	pygen "github.com/AGOrcha/dot-agents/internal/eval/gen/python"
	tsgen "github.com/AGOrcha/dot-agents/internal/eval/gen/typescript"
	"github.com/AGOrcha/dot-agents/internal/eval/kgquery"
	"github.com/AGOrcha/dot-agents/internal/graphstore"
)

// languageProfiles enumerates the per-language generator profiles the v1 eval
// harness ships. Adding a language is one entry here — the shared gencore
// engine drives them all (see internal/eval/gen/gencore).
var languageProfiles = []gencore.Profile{gogen.Profile, pygen.Profile, tsgen.Profile}

// openReader is the seam that opens a read-only code-graph reader over the
// repository's code graph. Production wiring is openRepoReader; tests replace it
// with an in-memory fixture reader so the gen/run pipelines are exercised
// without a populated KG (the same fixture-reader pattern the harness and
// generator tests use).
var openReader = openRepoReader

// openRepoStore is the seam over the no-create read-only store open, so
// openRepoReader's not-exist vs other-error classification is testable by
// injecting a synthetic error rather than relying on OS-specific filesystem
// error semantics (which differ between Unix ENOTDIR and Windows
// ERROR_PATH_NOT_FOUND).
var openRepoStore = graphstore.OpenSQLiteReadOnly

// openRepoReader opens the code graph of the repository at root as a
// graphstore.CodeGraphReader and returns it alongside a closer the caller must
// invoke when done.
//
// It reads the repository's OWN graph (<root>/.code-review-graph/graph.db, the
// database `da kg build` writes), not the shared warm store under KG_HOME. The
// warm store is an append-only roll-up of every repository `da kg warm
// --include-code` has been run in, so it mixes projects and keeps rows for
// checkouts that no longer exist — and a generated task is handed to an agent,
// which makes a seed from an unrelated project a leak, not just a wrong answer.
// The per-repository graph cannot mix projects by construction.
//
// gen/run are read paths, so a missing graph is an operator error — it has not
// been built — NOT a reason to create one. It opens through
// graphstore.OpenSQLiteReadOnly (a `mode=ro`, creation-safe-by-construction
// open) rather than the open-or-CREATE OpenSQLite, so an absent graph can never
// leave a useless empty graph.db behind regardless of timing. A missing graph
// surfaces as os.ErrNotExist, which maps to the actionable build-the-graph
// message.
func openRepoReader(root string) (graphstore.CodeGraphReader, func() error, error) {
	path := repoGraphPath(root)
	store, err := openRepoStore(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("eval: no code graph at %s; run 'da kg build' in %s", path, root)
		}
		return nil, nil, fmt.Errorf("eval: open code graph: %w", err)
	}
	return store, store.Close, nil
}

// repoGraphPath is the code-graph database path of the repository at root.
func repoGraphPath(root string) string {
	return graphstore.CRGDBPath(root)
}

// kgRegistry opens the code-graph reader for the repository at root and builds a
// generator registry over it for every supported language. The returned closer
// releases the reader and must be invoked by the caller (via closeReader) once
// generation is done.
func kgRegistry(root string) (*evalcore.Registry, func() error, error) {
	reader, closeFn, err := openReader(root)
	if err != nil {
		return nil, nil, err
	}
	reg, err := buildRegistry(reader, root)
	if err != nil {
		closeReader(closeFn)
		return nil, nil, err
	}
	return reg, closeFn, nil
}

// buildRegistry constructs a generator registry backed by reader for every
// profile in languageProfiles, scoped to the repository at root. Registration
// only wires the querier and root through each generator (it issues no graph
// queries), so it succeeds for any non-nil reader and non-empty root.
func buildRegistry(reader graphstore.CodeGraphReader, root string) (*evalcore.Registry, error) {
	q, err := kgquery.New(reader)
	if err != nil {
		return nil, fmt.Errorf("eval: %w", err)
	}
	reg := evalcore.NewRegistry()
	for _, p := range languageProfiles {
		if err := gencore.Register(reg, q, p, root); err != nil {
			return nil, fmt.Errorf("eval: register %s generator: %w", p.Language, err)
		}
	}
	return reg, nil
}

// closeReader invokes a reader closer, tolerating a nil closer (a test seam may
// hand back an already-owned reader with nothing to release). A close error is
// deliberately dropped: it is a best-effort release of a read-only handle after
// the useful work is done.
func closeReader(closeFn func() error) {
	if closeFn != nil {
		_ = closeFn()
	}
}

// validateLanguage rejects an empty or unrecognised language before it reaches
// the registry, so a typo surfaces as an actionable CLI error rather than a
// bare "no generator" lookup miss.
func validateLanguage(lang evalcore.Language) error {
	if lang == "" {
		return fmt.Errorf("eval: --%s is required", languageFlagName)
	}
	if !lang.Valid() {
		return fmt.Errorf("eval: invalid language %q (want go, python, or typescript)", lang)
	}
	return nil
}

// validateDifficulty rejects an unrecognised difficulty band before it reaches
// the generator. An empty value is allowed — it means "generator's choice" (the
// documented default). A non-empty typo must surface as an actionable "invalid
// difficulty" error rather than the generator's ambiguous "no seed matches
// difficulty" filter-miss, mirroring how validateLanguage guards --language.
func validateDifficulty(diff evalcore.Difficulty) error {
	if diff == "" {
		return nil
	}
	if !diff.Valid() {
		return fmt.Errorf("eval: invalid difficulty %q (want easy, medium, or hard)", diff)
	}
	return nil
}
