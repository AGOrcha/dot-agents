package platform

import (
	"os"
	"testing"

	"github.com/AGOrcha/dot-agents/internal/config"
	"github.com/AGOrcha/dot-agents/internal/testutil"
)

// allSelected is the zero config.ProjectionSelection: no scope declared a
// hooks/rules/MCP list, so every D12 filter is inactive and projection is
// byte-identical to the pre-selection behavior (R10). It is the selection
// every pre-existing projection test runs under, which keeps their original
// oracles intact.
var allSelected config.ProjectionSelection

// inactiveSelection is the per-kind counterpart of allSelected: a nil
// *config.SelectionSet, i.e. no scope declared a list for that kind. It is
// what the helper-level projection tests pass so their pre-selection oracles
// still describe exactly what the helper must emit.
var inactiveSelection *config.SelectionSet

// TestMain installs the package-wide hermeticity guard. This package IS the
// mirror mechanism (BuildSharedSkillMirrorIntents, ExecuteSharedSkillMirrorPlan,
// and the per-platform CreateLinks/RemoveLinks implementations) that resolves
// AGENTS_HOME/HOME to write into a user's real ~/.claude, ~/.cursor, ~/.codex,
// etc. A test here that forgets to sandbox HOME alongside AGENTS_HOME is the
// most direct way for this class of bug to leak into the developer's machine.
// See internal/testutil/homeguard.go and
// .agents/lessons/hermetic-home-for-state-resolving-tests/LESSON.md.
func TestMain(m *testing.M) {
	homeGuard := testutil.HomeGuardBefore()
	code := m.Run()
	if n := homeGuard.CheckAndReport(); n > 0 && code == 0 {
		code = 1
	}
	os.Exit(code)
}
