package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/AGOrcha/dot-agents/internal/config"
	"github.com/AGOrcha/dot-agents/internal/links"
)

// D14 — de-selection is filter-at-projection PLUS provenance-aware bucket
// pruning (workspace-member-aggregation D14/R11).
//
// De-selecting a name always filters it out of projection; that half lives in
// the per-platform CreateLinks paths and never touches the canonical store.
// This file owns the second half: whether the store copy under
// <agentsHome>/<bucket>/<scope>/<name> is ALSO deleted.
//
// The governing predicate is PROVENANCE, not physical location: may this copy
// be removed without losing the content? Only machine-fetched,
// re-materializable content qualifies — the next resolve re-creates it from
// the same lock entry or the same resolved source root, so pruning is a cache
// eviction. Promoted and hand-authored content is the ONLY copy of itself, so
// pruning it would be unrecoverable data loss, and it stays put.
//
// Two gates, both hard:
//
//  1. Provenance (the table below). Anything this file cannot positively
//     establish as re-materializable is treated as human-provenance and kept.
//     The safe default is never deleting.
//  2. Scope. Only a PROJECT-scope bucket is ever scanned. A global-scope entry
//     is never pruned, whatever its provenance, because another repo may
//     depend on it and one project's manifest edit is never the trigger that
//     removes shared content.
//
// Every kept entry is returned to the caller so `da config verify` can report
// it: filter-only content that stops being projected must never become
// silently invisible.

// ResourceOrigin classifies where a canonical-store entry's content came from.
// It is derived from durable records — this project's lock and the store entry
// itself — never from the shape of a path or the spelling of a name.
type ResourceOrigin int

const (
	// OriginHandAuthored is the entry that IS its own content with nothing
	// recording an origin for it: a skill written straight into a store
	// directory, or anything whose provenance cannot be established. D14's
	// safe default — the store copy is the only copy, so it is never pruned.
	OriginHandAuthored ResourceOrigin = iota
	// OriginPromoted is the entry that is its own content AND is referenced by
	// a managed link from the repo-local path it was promoted out of. The
	// repo-local copy is now only a link back, so the store copy is again the
	// only real content and is never pruned.
	OriginPromoted
	// OriginMachineFetched is the re-materializable entry: this project's lock
	// pins it to a source plus a digest, or the store entry is a managed link
	// into content the resolve pass re-creates it from. De-selection may prune
	// it, and re-selection re-materializes it automatically.
	OriginMachineFetched
)

// Prunable reports whether D14 permits de-selection to delete this entry's
// store copy. Only machine-fetched content qualifies.
func (o ResourceOrigin) Prunable() bool { return o == OriginMachineFetched }

func (o ResourceOrigin) String() string {
	switch o {
	case OriginPromoted:
		return "promoted"
	case OriginMachineFetched:
		return "machine-fetched"
	default:
		return "hand-authored"
	}
}

// DeselectedEntry is one canonical-store entry an active selection drops,
// carrying the provenance that decides whether it may be pruned.
type DeselectedEntry struct {
	Bucket CanonicalBucket
	Scope  string
	Name   string
	// Path is the absolute store path, i.e. the thing a prune would remove.
	Path   string
	Origin ResourceOrigin
}

// DeselectionTarget pairs one bucket with the resolved selection governing it.
// An inactive (nil) selection contributes nothing: no scope in the chain
// declared a list for that kind, so nothing is de-selected (R10).
type DeselectionTarget struct {
	Bucket    CanonicalBucket
	Selection *config.SelectionSet
}

// DeselectionScan is the per-project input the provenance rules need.
type DeselectionScan struct {
	AgentsHome string
	// RepoPath is the project checkout. It is what makes a promoted entry
	// recognizable: promote leaves a managed link at
	// <RepoPath>/.agents/<bucket>/<name> pointing back into the store.
	RepoPath string
	// Project is the project-scope bucket name — the ONLY scope scanned.
	Project string
	// FetchRoots are the roots this resolve pass materializes project
	// resources from (the resolved source roots plus the canonical home
	// store). A store entry that is a managed link INTO one of them is
	// re-creatable by the very pass that is pruning it, which is what makes
	// the prune reversible rather than destructive.
	FetchRoots []string
	// LockPinnedPaths holds the absolute store paths this project's lock pins
	// to a source and a digest — the CAS entries its `kind:artifact` units
	// resolved to. It is the one record that names an origin outright, so a
	// link INTO one of those paths is machine-fetched on the lock's authority,
	// independent of which roots this pass happens to resolve.
	LockPinnedPaths map[string]struct{}
}

// repoResourceDir is the repo-local directory promote materializes out of.
const repoResourceDir = ".agents"

// ScanDeselected enumerates the project-scope store entries each target's
// active selection drops, classified by provenance. Results are sorted by
// bucket then name so callers (prune output, verify report) are deterministic.
//
// A missing bucket scope directory is not an error — an unmaterialized bucket
// simply has nothing to de-select. An unreadable one IS an error: reporting
// "nothing is de-selected" off a store that could not be read is exactly the
// silent invisibility D14 forbids.
func ScanDeselected(scan DeselectionScan, targets []DeselectionTarget) ([]DeselectedEntry, error) {
	if scan.Project == "" || scan.Project == globalScope {
		return nil, nil
	}
	var out []DeselectedEntry
	for _, target := range targets {
		entries, err := scanBucketDeselected(scan, target)
		if err != nil {
			return nil, err
		}
		out = append(out, entries...)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Bucket != out[j].Bucket {
			return out[i].Bucket < out[j].Bucket
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func scanBucketDeselected(scan DeselectionScan, target DeselectionTarget) ([]DeselectedEntry, error) {
	if !target.Selection.Active() {
		return nil, nil
	}
	names, err := ListScopedResourceNames(scan.AgentsHome, target.Bucket, scan.Project)
	if err != nil {
		return nil, err
	}
	root := CanonicalBucketScopeRoot(scan.AgentsHome, target.Bucket, scan.Project)
	var out []DeselectedEntry
	for _, name := range names {
		if target.Selection.Selected(name) {
			continue
		}
		path := filepath.Join(root, name)
		out = append(out, DeselectedEntry{
			Bucket: target.Bucket,
			Scope:  scan.Project,
			Name:   name,
			Path:   path,
			Origin: scan.classify(target.Bucket, name, path),
		})
	}
	return out, nil
}

// ListScopedResourceNames returns the entry names directly under
// <agentsHome>/<bucket>/<scope>, sorted. It is the discovery every name-level
// consumer of a directory-shaped bucket shares — D14's prune and `verify`'s
// present-but-unselected report — so neither can see a store the other does
// not.
//
// An absent scope directory is no contribution, not an error: an
// unmaterialized bucket simply holds nothing. Any other read failure DOES
// surface: answering "this bucket is empty" off a store that could not be read
// is exactly the silent invisibility D14 forbids.
func ListScopedResourceNames(agentsHome string, bucket CanonicalBucket, scope string) ([]string, error) {
	entries, err := os.ReadDir(CanonicalBucketScopeRoot(agentsHome, bucket, scope))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading %s store scope %q: %w", bucket, scope, err)
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry.Name())
	}
	sort.Strings(out)
	return out, nil
}

// classify applies D14's provenance rules to one project-scope store entry.
//
// The first question is the one D14's own table asks: is this the ONLY copy?
// A store entry that is not a link IS the content, so removing it would be
// unrecoverable — it is never pruned, whatever any other record says. A name
// collision between a locked artifact and a promoted directory must not become
// a delete, which is why no lock record can override this branch.
//
// Only once the entry is known to be a mere REFERENCE do the origin records
// decide: the lock first (it names a source and a digest outright), then the
// roots this very pass re-materializes from. A reference nothing can account
// for stays human-provenance, because an unexplained link is exactly the case
// where deleting could lose something.
func (s DeselectionScan) classify(bucket CanonicalBucket, name, path string) ResourceOrigin {
	target, isLink := links.ManagedLinkTarget(path)
	if !isLink {
		if s.isPromotedOutOfRepo(bucket, name, path) {
			return OriginPromoted
		}
		return OriginHandAuthored
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(path), target)
	}
	if _, pinned := s.LockPinnedPaths[filepath.Clean(target)]; pinned {
		return OriginMachineFetched
	}
	if s.isRematerializableLink(path) {
		return OriginMachineFetched
	}
	return OriginHandAuthored
}

// isRematerializableLink reports whether the store entry is a managed link
// into a root this resolve pass materializes from. Such an entry is a
// REFERENCE, not the content: removing it leaves the referenced bytes intact
// and the next resolve re-links it from the same root.
func (s DeselectionScan) isRematerializableLink(path string) bool {
	for _, root := range s.FetchRoots {
		if root == "" {
			continue
		}
		if links.IsManagedLinkUnder(path, root) {
			return true
		}
	}
	return false
}

// isPromotedOutOfRepo reports whether the repo-local path this entry would
// have been promoted out of is now a managed link back into the store entry.
// That link is promote's durable residue and the one signal that separates a
// promoted store copy from one hand-authored in place.
func (s DeselectionScan) isPromotedOutOfRepo(bucket CanonicalBucket, name, path string) bool {
	if s.RepoPath == "" {
		return false
	}
	repoPath := filepath.Join(s.RepoPath, repoResourceDir, string(bucket), name)
	return links.IsManagedLink(repoPath, path)
}

// PruneDeselected removes the store copy of every entry whose provenance makes
// it re-materializable, and returns the pruned entries alongside the ones it
// deliberately KEPT. The kept set is the filter-only report input: those names
// stay on disk, stop being projected, and must be surfaced by `verify`.
//
// A removal failure aborts the sweep and returns what was already pruned, so a
// caller never treats a partial prune as a complete one.
func PruneDeselected(entries []DeselectedEntry) (pruned, kept []DeselectedEntry, err error) {
	for _, entry := range entries {
		if !entry.Origin.Prunable() {
			kept = append(kept, entry)
			continue
		}
		if rmErr := os.RemoveAll(entry.Path); rmErr != nil {
			return pruned, kept, fmt.Errorf("pruning de-selected %s %q: %w", entry.Bucket, entry.Name, rmErr)
		}
		pruned = append(pruned, entry)
	}
	return pruned, kept, nil
}
