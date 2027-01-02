package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// RuleFileSpec describes one canonical rule file under ~/.agents/rules/<scope>/.
type RuleFileSpec struct {
	Scope      string
	BaseName   string // full file name, e.g. rules.mdc
	SourcePath string
}

func isCanonicalRuleFileName(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".mdc", ".md", ".txt":
		return true
	default:
		return false
	}
}

// ruleNameFromFile returns the D12 selection vocabulary for a rule file: its
// STEM, i.e. the basename minus its canonical .mdc/.md/.txt extension. Every
// caller filters to canonical rule files first, so the extension stripped here
// is always one of those three. Scope prefixes used in PROJECTED filenames
// (`global--`, `<project>--`) are a projection-layout concern and are never
// part of this vocabulary.
func ruleNameFromFile(name string) string {
	base := filepath.Base(name)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// ListCanonicalRuleFiles returns non-directory rule files under ~/.agents/rules/<scope>/,
// sorted by basename. Subdirectories are ignored. If the scope directory is missing,
// the error satisfies os.IsNotExist.
func ListCanonicalRuleFiles(agentsHome, scope string) ([]RuleFileSpec, error) {
	root := filepath.Join(agentsHome, "rules", scope)
	entries, err := os.ReadDir(root)
	if err != nil {
		// Distinguish "bucket absent" (legitimate no-op; callers swallow via
		// os.IsNotExist) from "bucket exists but is not a listable directory"
		// (a regular file masquerading as the bucket, EACCES, EIO — real
		// corruption that must surface). This must be OS-independent: Windows
		// os.ReadDir on a regular-file path maps to a NotExist-class error,
		// which would otherwise silently hide the corruption — and `da config
		// verify` would then report "nothing de-selected" off a store it could
		// not actually read. The %v (not %w) deliberately breaks the
		// fs.ErrNotExist chain so the fault propagates on every OS. Mirrors
		// ListHookSpecs.
		if _, statErr := os.Lstat(root); statErr == nil {
			return nil, fmt.Errorf("rules bucket %s exists but is not a listable directory (%v)", root, err)
		}
		return nil, err
	}
	var out []RuleFileSpec
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !isCanonicalRuleFileName(name) {
			continue
		}
		out = append(out, RuleFileSpec{
			Scope:      scope,
			BaseName:   name,
			SourcePath: filepath.Join(root, name),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].BaseName) < strings.ToLower(out[j].BaseName)
	})
	return out, nil
}

// ResolveCanonicalRuleFile finds a rule file by scope and name. Name may be a full
// basename (e.g. rules.mdc) or a stem; stems try .mdc, .md, .txt in order.
func ResolveCanonicalRuleFile(agentsHome, scope, name string) (*RuleFileSpec, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("rule name is empty")
	}
	root := filepath.Join(agentsHome, "rules", scope)
	candidates := []string{name}
	if !strings.Contains(name, ".") {
		for _, ext := range []string{".mdc", ".md", ".txt"} {
			candidates = append(candidates, name+ext)
		}
	}
	for _, cand := range candidates {
		p := filepath.Join(root, cand)
		fi, statErr := os.Stat(p)
		if statErr == nil {
			if !fi.IsDir() && isCanonicalRuleFileName(cand) {
				return &RuleFileSpec{
					Scope:      scope,
					BaseName:   cand,
					SourcePath: p,
				}, nil
			}
			continue
		}
		if !os.IsNotExist(statErr) {
			// A real Stat failure (permission-denied, I/O error) is not the
			// same as "this candidate doesn't exist" — surface it directly
			// instead of letting the loop fall through to the generic
			// not-found error below, which would mask it as legitimate
			// absence.
			return nil, fmt.Errorf("checking rule candidate %s: %w", p, statErr)
		}
	}
	return nil, fmt.Errorf("rule not found: %s / %s", scope, name)
}

// EnsureUnderRulesScopeTree checks that target is under agentsHome/rules/scope (after clean).
func EnsureUnderRulesScopeTree(agentsHome, scope, target string) error {
	root := filepath.Join(agentsHome, "rules", scope)
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil {
		return err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("refusing to touch path outside %s", cleanRoot)
	}
	return nil
}
