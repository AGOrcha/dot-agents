package config

import (
	"fmt"
	"sort"
	"strings"
)

// Name-selection model — workspace-member-aggregation D12/D13/D16.
//
// skills, agents, rules, hooks and mcp are ONE model, not five: each is a
// name-selection list that merges across the value-precedence chain (product
// defaults → user-local → imported `extends` layers → repo-local →
// project-local overlay) under the D13 token algorithm. Per scope, lowest to
// highest:
//
//  1. `!*` in that scope's own list clears everything accumulated so far;
//  2. every plain name that scope declares is added;
//  3. every `!name` that scope declares is removed.
//
// The result carried into the next (higher) scope is therefore always a plain
// name set — tokens never survive a scope. A higher scope's `!name` always
// beats a lower scope's inclusion (step 3 runs after every lower scope's step
// 2), and a higher scope can always re-include a name a lower scope excluded by
// simply listing it.
//
// An ABSENT key defers to lower scopes. An EMPTY list is equivalent to absent:
// it never masks, and it never activates the selection filter — `!*` is the way
// to say "select nothing". Consumption is therefore default-on by construction
// (D12/R10): the filter for a kind exists only once some scope declares a
// non-empty list, so a project whose whole chain declares nothing projects
// byte-identically to before this model shipped.
const (
	// SelectionMaskToken clears every name accumulated from lower-precedence
	// scopes (D13 step 1). It composes with inclusion: `!*` followed by plain
	// names in the same list reads as "reset to exactly this list".
	SelectionMaskToken = "!*"
	// selectionExcludePrefix marks an exclusion token (`!name`).
	selectionExcludePrefix = "!"
)

// isSelectionKind reports whether a top-level manifest key resolves as a
// name-selection list. The set-union merge category IS the selection model —
// there is no second classification to keep in sync.
func isSelectionKind(key string) bool {
	return fieldCategories[key] == CategorySetUnion
}

// isExclusionToken reports whether tok excludes rather than includes.
func isExclusionToken(tok string) bool {
	return strings.HasPrefix(tok, selectionExcludePrefix)
}

// legacyHookEventTokens is the Claude-Code hook EVENT vocabulary a
// pre-amendment generator wrote into a `hooks` list. Event names are an
// implementation-internal firing vocabulary, not bundle names: keeping them
// would select nothing, because no bundle is ever named after an event (D16).
var legacyHookEventTokens = map[string]struct{}{
	"PreToolUse":       {},
	"PostToolUse":      {},
	"Notification":     {},
	"UserPromptSubmit": {},
	"Stop":             {},
	"SubagentStop":     {},
	"PreCompact":       {},
	"SessionStart":     {},
	"SessionEnd":       {},
}

// legacyRuleScopeTokens is the scope-token vocabulary a pre-amendment generator
// wrote into a `rules` list. Scope tokens are not rule names and fail exactly
// the way legacy hook event names do (D16).
var legacyRuleScopeTokens = map[string]struct{}{
	"project": {},
	"global":  {},
}

// legacyTokensFor returns the retired vocabulary for a selection kind, or nil
// when that kind never had one.
func legacyTokensFor(key string) map[string]struct{} {
	switch key {
	case "hooks":
		return legacyHookEventTokens
	case "rules":
		return legacyRuleScopeTokens
	default:
		return nil
	}
}

// Selection-warning outcomes recorded on Snapshot.Warnings. Every one of them
// is accepted-with-warning indefinitely (D16): a legacy manifest keeps loading,
// it just stops meaning what it used to.
const (
	// SelectionWarnLegacyBool marks a `false` that no longer masks.
	SelectionWarnLegacyBool = "legacy_bool_dropped"
	// SelectionWarnLegacyToken marks a retired vocabulary entry (a hook event
	// name, or a rules scope token) dropped from a selection list.
	SelectionWarnLegacyToken = "legacy_token_dropped"
)

// selectionWarning builds the ProvenanceWarning for one dropped legacy
// declaration, attributed to the layer that declared it.
func selectionWarning(key, layerID, outcome, detail string) ProvenanceWarning {
	return ProvenanceWarning{
		FieldPath:        key,
		AttemptedByLayer: layerID,
		Outcome:          outcome + ": " + detail,
	}
}

// normalizeSelectionDeclaration reduces one scope's raw declaration for a
// selection kind to the tokens that still carry meaning, plus any D16
// accepted-with-warning notices.
//
// A nil token slice means the scope contributes NOTHING — an absent key, an
// empty list, a legacy bool, or a list that was entirely retired vocabulary.
// None of those activate the selection filter (D12/R10).
func normalizeSelectionDeclaration(key, layerID string, raw any) ([]string, []ProvenanceWarning, error) {
	switch v := raw.(type) {
	case nil:
		return nil, nil, nil
	case bool:
		return legacyBoolWarnings(key, layerID, v)
	case []any:
		return normalizeSelectionTokens(key, layerID, v)
	default:
		return nil, nil, fmt.Errorf("%s is %T, want a list of names (a bool is the retired pre-D13 form)", key, raw)
	}
}

// legacyBoolWarnings applies D16's bool migration rows. `true` meant
// "everything", which is what absent now means, so it is a silent no-op.
// `false` used to mask and no longer does; migration cannot tell a deliberate
// mask from the value the pre-pointer manifest-injection defect fabricated, so
// it takes the safe (non-masking) reading and warns.
func legacyBoolWarnings(key, layerID string, value bool) ([]string, []ProvenanceWarning, error) {
	if _, ok := legacyBoolKinds[key]; !ok {
		return nil, nil, fmt.Errorf("%s is a bool, want a list of names", key)
	}
	if value {
		return nil, nil, nil
	}
	return nil, []ProvenanceWarning{selectionWarning(key, layerID, SelectionWarnLegacyBool,
		`false no longer masks and is ignored; re-express a deliberate mask as "!*"`)}, nil
}

// legacyBoolKinds are the two kinds that ever accepted a bool. A bool on any
// other selection kind was never legal and stays a hard error.
var legacyBoolKinds = map[string]struct{}{"hooks": {}, "mcp": {}}

// normalizeSelectionTokens validates one scope's list and strips retired
// vocabulary from it.
func normalizeSelectionTokens(key, layerID string, raw []any) ([]string, []ProvenanceWarning, error) {
	retired := legacyTokensFor(key)
	tokens := make([]string, 0, len(raw))
	var warnings []ProvenanceWarning
	for i, item := range raw {
		tok, ok := item.(string)
		if !ok {
			return nil, nil, fmt.Errorf("%s entry %d is %T, want a name, %q, or %q", key, i, item, "!name", SelectionMaskToken)
		}
		if tok == "" {
			return nil, nil, fmt.Errorf("%s entry %d is empty, want a name, %q, or %q", key, i, "!name", SelectionMaskToken)
		}
		if tok != SelectionMaskToken && isExclusionToken(tok) && tok == selectionExcludePrefix {
			return nil, nil, fmt.Errorf("%s entry %d is %q, want %q naming a specific entry", key, i, tok, "!name")
		}
		if _, drop := retired[tok]; drop {
			warnings = append(warnings, selectionWarning(key, layerID, SelectionWarnLegacyToken,
				fmt.Sprintf("%q is %s, not a %s", tok, retiredVocabulary(key), selectionVocabulary(key))))
			continue
		}
		tokens = append(tokens, tok)
	}
	if err := validateSelectionTokens(key, layerID, tokens); err != nil {
		return nil, nil, err
	}
	if len(tokens) == 0 {
		return nil, warnings, nil
	}
	return tokens, warnings, nil
}

// retiredVocabulary names what a dropped legacy token actually was, for the
// warning text.
func retiredVocabulary(key string) string {
	if key == "hooks" {
		return "a hook event name"
	}
	return "a scope token"
}

// selectionVocabulary names what a selection entry must be now, for the
// warning text.
func selectionVocabulary(key string) string {
	if key == "hooks" {
		return "hook bundle name"
	}
	return "rule name"
}

// validateSelectionTokens rejects a single scope declaring both `name` and
// `!name` in its OWN list. D13 resolves that with an author decision, never an
// implicit tie-break.
func validateSelectionTokens(key, layerID string, tokens []string) error {
	included := make(map[string]struct{}, len(tokens))
	for _, tok := range tokens {
		if !isExclusionToken(tok) {
			included[tok] = struct{}{}
		}
	}
	for _, tok := range tokens {
		if tok == SelectionMaskToken || !isExclusionToken(tok) {
			continue
		}
		name := strings.TrimPrefix(tok, selectionExcludePrefix)
		if _, clash := included[name]; clash {
			return fmt.Errorf("%s in layer %q declares both %q and %q; a single scope must pick one", key, layerID, name, tok)
		}
	}
	return nil
}

// applySelectionTokens folds one scope's declaration into the set accumulated
// from every lower-precedence scope, per D13's three ordered steps. prev is the
// accumulated value carried in the merged object; the returned slice becomes
// the input to the next higher scope.
func applySelectionTokens(prev any, tokens []string) []any {
	acc := accumulatedNames(prev)
	if containsMask(tokens) {
		acc = acc[:0]
	}
	for _, tok := range tokens {
		if isExclusionToken(tok) {
			continue
		}
		acc = AppendUnique(acc, tok)
	}
	acc = dropExclusions(acc, tokens)
	out := make([]any, len(acc))
	for i, name := range acc {
		out[i] = name
	}
	return out
}

// accumulatedNames copies the carried-forward set out of the merged object. It
// always allocates so later in-place filtering never aliases the caller's data.
func accumulatedNames(prev any) []string {
	items, _ := prev.([]any)
	acc := make([]string, 0, len(items))
	for _, item := range items {
		if name, ok := item.(string); ok {
			acc = AppendUnique(acc, name)
		}
	}
	return acc
}

func containsMask(tokens []string) bool {
	for _, tok := range tokens {
		if tok == SelectionMaskToken {
			return true
		}
	}
	return false
}

// dropExclusions applies D13 step 3 — this scope's own `!name` removals — in
// place over the accumulated set.
func dropExclusions(acc, tokens []string) []string {
	excluded := make(map[string]struct{}, len(tokens))
	for _, tok := range tokens {
		if tok != SelectionMaskToken && isExclusionToken(tok) {
			excluded[strings.TrimPrefix(tok, selectionExcludePrefix)] = struct{}{}
		}
	}
	if len(excluded) == 0 {
		return acc
	}
	kept := acc[:0]
	for _, name := range acc {
		if _, drop := excluded[name]; !drop {
			kept = append(kept, name)
		}
	}
	return kept
}

// SelectionSet is a resolved, token-evaluated name selection for one set-kind.
//
// A NIL *SelectionSet means no scope in the resolved chain declared a list, so
// the filter is INACTIVE: every discovered name is selected and projection is
// byte-identical to its pre-selection behavior (D12/R10). A non-nil but EMPTY
// set is the opposite and deliberate statement — some scope did declare a list
// and nothing survived it (a bare `!*`), so nothing is selected.
type SelectionSet struct {
	names map[string]struct{}
	order []string
}

// NewSelectionSet builds an ACTIVE selection over names. Passing an empty slice
// yields an active, empty selection (selects nothing) — pass a nil
// *SelectionSet instead to express "no selection declared".
func NewSelectionSet(names []string) *SelectionSet {
	s := &SelectionSet{names: make(map[string]struct{}, len(names)), order: make([]string, 0, len(names))}
	for _, n := range names {
		if _, dup := s.names[n]; dup {
			continue
		}
		s.names[n] = struct{}{}
		s.order = append(s.order, n)
	}
	return s
}

// Selected reports whether name survives this selection. A nil receiver selects
// everything — the inactive-filter case that keeps projection unchanged.
func (s *SelectionSet) Selected(name string) bool {
	if s == nil {
		return true
	}
	_, ok := s.names[name]
	return ok
}

// Active reports whether a selection list was declared anywhere in the chain.
func (s *SelectionSet) Active() bool { return s != nil }

// Names returns the selected names in declaration order. Nil for an inactive
// selection.
func (s *SelectionSet) Names() []string {
	if s == nil {
		return nil
	}
	return s.order
}

// ProjectionSelection carries the resolved per-kind name selections for all
// FIVE set-kinds, because D12 is one model and not five: the projection layer
// consumes Hooks/Rules/MCP to decide what is rendered, and the store-side D14
// prune consumes Skills/Agents/Hooks to decide what a de-selection may remove.
// Every field may be nil, which is the common case: a project whose chain
// declares no list for a kind gets an inactive filter for it.
type ProjectionSelection struct {
	Skills *SelectionSet
	Agents *SelectionSet
	Hooks  *SelectionSet
	Rules  *SelectionSet
	MCP    *SelectionSet
}

// ProjectionSelectionOf derives the projection selection from a resolved
// effective manifest. A nil manifest yields an all-inactive selection, which is
// precisely "project everything, exactly as before".
func ProjectionSelectionOf(rc *AgentsRC) ProjectionSelection {
	if rc == nil {
		return ProjectionSelection{}
	}
	return ProjectionSelection{
		Skills: DeclaredSelection(rc.Skills),
		Agents: DeclaredSelection(rc.Agents),
		Hooks:  DeclaredSelection(rc.Hooks.selectedNames()),
		Rules:  DeclaredSelection(rc.Rules),
		MCP:    DeclaredSelection(rc.MCP.selectedNames()),
	}
}

// DeclaredSelection converts a resolved effective list into a SelectionSet. A
// nil list is an undeclared kind (inactive); a non-nil list — including an
// empty one — is a declaration.
func DeclaredSelection(names []string) *SelectionSet {
	if names == nil {
		return nil
	}
	return NewSelectionSet(names)
}

// SelectionWarnings returns the selection-related D16 notices recorded on this
// snapshot, in resolution order. Reporting surfaces (`da config verify`) render
// them; nothing about resolution depends on them.
func (s *Snapshot) SelectionWarnings() []ProvenanceWarning {
	var out []ProvenanceWarning
	for _, w := range s.Warnings {
		if strings.HasPrefix(w.Outcome, SelectionWarnLegacyBool) || strings.HasPrefix(w.Outcome, SelectionWarnLegacyToken) {
			out = append(out, w)
		}
	}
	return out
}

// UnselectedNames returns the discovered names a selection excludes, sorted.
// It is the D14 present-but-unselected report input for the kinds pruning
// never touches — hooks, rules, mcp, and every global-scope entry — whose
// de-selection is filter-only: content that stays in the store but stops being
// projected must never become silently invisible. An inactive selection
// excludes nothing.
func UnselectedNames(sel *SelectionSet, discovered []string) []string {
	if sel == nil {
		return nil
	}
	var out []string
	for _, name := range discovered {
		if !sel.Selected(name) {
			out = AppendUnique(out, name)
		}
	}
	sort.Strings(out)
	return out
}
