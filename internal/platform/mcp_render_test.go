package platform

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AGOrcha/dot-agents/internal/config"
)

// D15/R9 — MCP server definitions merge by name across every contributing
// scope, THEN the D12 selection filter applies, THEN the platform artifact is
// rendered. The oracles below run across two platforms on purpose: claude
// renders .mcp.json from claude.json under the "mcpServers" envelope, copilot
// renders .vscode/mcp.json from copilot.json under VS Code's "servers"
// envelope, and before D15 the two used different link kinds (symlink vs
// symlink-with-mkdir) over genuinely different document shapes.

const mcpTestProject = "proj"

// mcpRenderCase binds one platform's MCP projection entry point to the scope
// filename, envelope key, and repo-relative destination it owns.
type mcpRenderCase struct {
	name       string
	sourceName string
	envelope   string
	dest       string
	project    func(t *testing.T, agentsHome, repo string, sel *config.SelectionSet) error
}

func mcpRenderCases() []mcpRenderCase {
	return []mcpRenderCase{
		{
			name:       "claude",
			sourceName: "claude.json",
			envelope:   "mcpServers",
			dest:       claudeMCPFile,
			project: func(t *testing.T, agentsHome, repo string, sel *config.SelectionSet) error {
				t.Helper()
				return NewClaude().(*claude).linkProjectMCP(mcpTestProject, repo, agentsHome, sel)
			},
		},
		{
			name:       "copilot",
			sourceName: "copilot.json",
			envelope:   "servers",
			dest:       filepath.Join(copilotVSCodeDir, copilotMCPJSON),
			project: func(t *testing.T, agentsHome, repo string, sel *config.SelectionSet) error {
				t.Helper()
				return NewCopilot().(*copilot).createMCPLinks(mcpTestProject, repo, agentsHome, sel)
			},
		},
	}
}

// seedMCPScope writes one canonical MCP scope file.
func seedMCPScope(t *testing.T, agentsHome, scope, name, body string) {
	t.Helper()
	writeScopeFile(t, agentsHome, mcpBucket, scope, name, []byte(body))
}

// mcpEnvelope wraps a server-map body in the envelope key a case uses.
func (c mcpRenderCase) mcpEnvelope(servers string) string {
	return `{"` + c.envelope + `":` + servers + `}`
}

// projectAndDecode runs the case's projection and returns the rendered
// artifact's server map.
func (c mcpRenderCase) projectAndDecode(t *testing.T, agentsHome, repo string, sel *config.SelectionSet) map[string]json.RawMessage {
	t.Helper()
	if err := c.project(t, agentsHome, repo, sel); err != nil {
		t.Fatalf("%s MCP projection: %v", c.name, err)
	}
	var doc map[string]map[string]json.RawMessage
	if err := json.Unmarshal([]byte(mustReadFileT(t, filepath.Join(repo, c.dest))), &doc); err != nil {
		t.Fatalf("%s artifact is not a server document: %v", c.name, err)
	}
	return doc[c.envelope]
}

// assertServerNames fails unless the rendered server map holds exactly want.
func assertServerNames(t *testing.T, label string, servers map[string]json.RawMessage, want ...string) {
	t.Helper()
	if len(servers) != len(want) {
		t.Fatalf("%s: server names = %v, want exactly %v", label, mcpSortedKeys(servers), want)
	}
	for _, name := range want {
		if _, ok := servers[name]; !ok {
			t.Fatalf("%s: server %q missing, got %v", label, name, mcpSortedKeys(servers))
		}
	}
}

func mcpSortedKeys(servers map[string]json.RawMessage) []string {
	out := make([]string, 0, len(servers))
	for name := range servers {
		out = append(out, name)
	}
	return out
}

// --- retired shadow ---------------------------------------------------------

// runRetiredShadowCase seeds a global scope that defines only "g" and a
// project scope that defines only "p". Under the pre-D15 first-hit rule the
// project file shadowed global entirely and "g" never reached the repo; D15
// requires BOTH in the rendered artifact.
func runRetiredShadowCase(t *testing.T, c mcpRenderCase) {
	agentsHome, repo := setupAgentsHome(t)
	seedMCPScope(t, agentsHome, "global", c.sourceName, c.mcpEnvelope(`{"g":{"command":"gcmd"}}`))
	seedMCPScope(t, agentsHome, mcpTestProject, c.sourceName, c.mcpEnvelope(`{"p":{"command":"pcmd"}}`))

	servers := c.projectAndDecode(t, agentsHome, repo, inactiveSelection)
	assertServerNames(t, c.name+" retired shadow", servers, "g", "p")
}

func TestMCPRender_RetiredShadowMergesEveryScope(t *testing.T) {
	for _, c := range mcpRenderCases() {
		t.Run(c.name, func(t *testing.T) { runRetiredShadowCase(t, c) })
	}
}

// --- per-name precedence ----------------------------------------------------

// runPerNamePrecedenceCase defines the same server name in both scopes and
// requires the project definition to win — merge is per server name, not
// per file.
func runPerNamePrecedenceCase(t *testing.T, c mcpRenderCase) {
	agentsHome, repo := setupAgentsHome(t)
	seedMCPScope(t, agentsHome, "global", c.sourceName, c.mcpEnvelope(`{"s":{"command":"global"},"g":{"command":"gcmd"}}`))
	seedMCPScope(t, agentsHome, mcpTestProject, c.sourceName, c.mcpEnvelope(`{"s":{"command":"project"}}`))

	servers := c.projectAndDecode(t, agentsHome, repo, inactiveSelection)
	assertServerNames(t, c.name+" per-name precedence", servers, "g", "s")
	if got := string(servers["s"]); !strings.Contains(got, `"project"`) {
		t.Fatalf("%s: server %q = %s, want the project-scope definition", c.name, "s", got)
	}
}

func TestMCPRender_ProjectScopeWinsPerServerName(t *testing.T) {
	for _, c := range mcpRenderCases() {
		t.Run(c.name, func(t *testing.T) { runPerNamePrecedenceCase(t, c) })
	}
}

// --- selection filter -------------------------------------------------------

// runSelectionFilterCase proves the D12 filter runs AFTER the merge: an
// active selection naming only "p" drops the global-only "g", while the
// inactive (nil) selection keeps both.
func runSelectionFilterCase(t *testing.T, c mcpRenderCase) {
	agentsHome, repo := setupAgentsHome(t)
	seedMCPScope(t, agentsHome, "global", c.sourceName, c.mcpEnvelope(`{"g":{"command":"gcmd"}}`))
	seedMCPScope(t, agentsHome, mcpTestProject, c.sourceName, c.mcpEnvelope(`{"p":{"command":"pcmd"}}`))

	selected := c.projectAndDecode(t, agentsHome, repo, config.NewSelectionSet([]string{"p"}))
	assertServerNames(t, c.name+" active selection", selected, "p")

	unfiltered := c.projectAndDecode(t, agentsHome, repo, inactiveSelection)
	assertServerNames(t, c.name+" inactive selection", unfiltered, "g", "p")
}

func TestMCPRender_SelectionFilterAppliesAfterMerge(t *testing.T) {
	for _, c := range mcpRenderCases() {
		t.Run(c.name, func(t *testing.T) { runSelectionFilterCase(t, c) })
	}
}

// runMaskedSelectionCase pins the deliberate "!*" outcome: an active but
// empty selection renders an explicitly empty server map, not the unfiltered
// set and not a missing artifact.
func runMaskedSelectionCase(t *testing.T, c mcpRenderCase) {
	agentsHome, repo := setupAgentsHome(t)
	seedMCPScope(t, agentsHome, mcpTestProject, c.sourceName, c.mcpEnvelope(`{"p":{"command":"pcmd"}}`))

	servers := c.projectAndDecode(t, agentsHome, repo, config.NewSelectionSet(nil))
	assertServerNames(t, c.name+" masked selection", servers)
}

func TestMCPRender_MaskedSelectionRendersEmptyServerMap(t *testing.T) {
	for _, c := range mcpRenderCases() {
		t.Run(c.name, func(t *testing.T) { runMaskedSelectionCase(t, c) })
	}
}

// --- byte preservation (R10) ------------------------------------------------

// mcpUnrenderableSource is deliberately formatted the way no renderer would
// emit it — tab indent, trailing key order, no final newline — so an equality
// assertion can only pass if the bytes were copied rather than re-serialized.
const mcpUnrenderableSource = "{\n\t\"mcpServers\" : {\"z\":{\"command\":\"zcmd\"},\"a\":{\"command\":\"acmd\"}},\n\t\"servers\" : {\"z\":{\"command\":\"zcmd\"}}\n}"

// runBytePreservingCase pins R10 on the MCP path: exactly one contributing
// scope plus an inactive filter means nothing was merged and nothing was
// filtered, so the artifact must be the source file's bytes VERBATIM.
func runBytePreservingCase(t *testing.T, c mcpRenderCase) {
	agentsHome, repo := setupAgentsHome(t)
	seedMCPScope(t, agentsHome, mcpTestProject, c.sourceName, mcpUnrenderableSource)

	if err := c.project(t, agentsHome, repo, inactiveSelection); err != nil {
		t.Fatalf("%s MCP projection: %v", c.name, err)
	}
	if got := mustReadFileT(t, filepath.Join(repo, c.dest)); got != mcpUnrenderableSource {
		t.Fatalf("%s: artifact = %q, want the source bytes verbatim %q", c.name, got, mcpUnrenderableSource)
	}
}

func TestMCPRender_SingleScopeInactiveFilterIsBytePreserving(t *testing.T) {
	for _, c := range mcpRenderCases() {
		t.Run(c.name, func(t *testing.T) { runBytePreservingCase(t, c) })
	}
}

// runReserializedCase is the negative control for the fast path: once a
// second scope contributes there IS a merge, so the artifact is re-serialized
// and must no longer equal the source bytes.
func runReserializedCase(t *testing.T, c mcpRenderCase) {
	agentsHome, repo := setupAgentsHome(t)
	seedMCPScope(t, agentsHome, mcpTestProject, c.sourceName, mcpUnrenderableSource)
	seedMCPScope(t, agentsHome, "global", c.sourceName, c.mcpEnvelope(`{"g":{"command":"gcmd"}}`))

	if err := c.project(t, agentsHome, repo, inactiveSelection); err != nil {
		t.Fatalf("%s MCP projection: %v", c.name, err)
	}
	if got := mustReadFileT(t, filepath.Join(repo, c.dest)); got == mcpUnrenderableSource {
		t.Fatalf("%s: two contributing scopes must re-serialize, got the source bytes", c.name)
	}
}

func TestMCPRender_MultipleScopesReserialize(t *testing.T) {
	for _, c := range mcpRenderCases() {
		t.Run(c.name, func(t *testing.T) { runReserializedCase(t, c) })
	}
}

// --- envelope preservation --------------------------------------------------

// TestMCPRender_PreservesNonServerEnvelopeKeys pins that a merge rewrites the
// server map and nothing else: VS Code's "inputs" array on the
// highest-precedence file survives into the rendered .vscode/mcp.json.
func TestMCPRender_PreservesNonServerEnvelopeKeys(t *testing.T) {
	agentsHome, repo := setupAgentsHome(t)
	seedMCPScope(t, agentsHome, "global", "copilot.json", `{"servers":{"g":{"command":"gcmd"}}}`)
	seedMCPScope(t, agentsHome, mcpTestProject, "copilot.json",
		`{"inputs":[{"id":"token","type":"promptString"}],"servers":{"p":{"command":"pcmd"}}}`)

	c := NewCopilot().(*copilot)
	if err := c.createMCPLinks(mcpTestProject, repo, agentsHome, inactiveSelection); err != nil {
		t.Fatalf("createMCPLinks: %v", err)
	}
	var doc map[string]json.RawMessage
	raw := mustReadFileT(t, filepath.Join(repo, copilotVSCodeDir, copilotMCPJSON))
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("rendered artifact does not decode: %v", err)
	}
	if !strings.Contains(string(doc["inputs"]), "promptString") {
		t.Fatalf("inputs key lost in render: %s", raw)
	}
	if !strings.Contains(string(doc["servers"]), `"g"`) || !strings.Contains(string(doc["servers"]), `"p"`) {
		t.Fatalf("merged servers missing from render: %s", raw)
	}
}

// TestMCPRender_EnvelopeKeyComesFromHighestPrecedenceDeclarer pins the
// fallback: a project file that carries no server key at all still renders
// global's servers under global's key rather than inventing one.
func TestMCPRender_EnvelopeKeyComesFromHighestPrecedenceDeclarer(t *testing.T) {
	agentsHome, repo := setupAgentsHome(t)
	seedMCPScope(t, agentsHome, "global", "claude.json", `{"mcpServers":{"g":{"command":"gcmd"}}}`)
	seedMCPScope(t, agentsHome, mcpTestProject, "claude.json", `{"note":"no servers here"}`)

	c := NewClaude().(*claude)
	if err := c.linkProjectMCP(mcpTestProject, repo, agentsHome, inactiveSelection); err != nil {
		t.Fatalf("linkProjectMCP: %v", err)
	}
	var doc map[string]json.RawMessage
	raw := mustReadFileT(t, filepath.Join(repo, claudeMCPFile))
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("rendered artifact does not decode: %v", err)
	}
	if !strings.Contains(string(doc["mcpServers"]), `"g"`) {
		t.Fatalf("global servers lost under the inherited envelope key: %s", raw)
	}
	if !strings.Contains(string(doc["note"]), "no servers here") {
		t.Fatalf("project envelope keys lost: %s", raw)
	}
}

// --- malformed input --------------------------------------------------------

// runMalformedCase pins that a contributing file which exists but does not
// decode is a hard error naming the offending path. The pre-D15 whole-file
// link never parsed its source, so this is new, deliberate visibility.
func runMalformedCase(t *testing.T, scope string) {
	agentsHome, repo := setupAgentsHome(t)
	seedMCPScope(t, agentsHome, scope, "claude.json", "{not json")

	err := NewClaude().(*claude).linkProjectMCP(mcpTestProject, repo, agentsHome, inactiveSelection)
	if err == nil {
		t.Fatal("a malformed MCP scope file must fail the projection, got nil")
	}
	if !strings.Contains(err.Error(), filepath.Join(agentsHome, mcpBucket, scope, "claude.json")) {
		t.Fatalf("error must name the offending path, got %v", err)
	}
	if _, statErr := os.Lstat(filepath.Join(repo, claudeMCPFile)); !os.IsNotExist(statErr) {
		t.Fatalf("nothing may be written when a contributor is malformed: %v", statErr)
	}
}

func TestMCPRender_MalformedContributorIsAnError(t *testing.T) {
	for _, scope := range []string{"global", mcpTestProject} {
		t.Run(scope, func(t *testing.T) { runMalformedCase(t, scope) })
	}
}

// TestMCPRender_MalformedServerMapIsAnError covers the inner decode: the
// document is an object but its envelope value is not a server map.
func TestMCPRender_MalformedServerMapIsAnError(t *testing.T) {
	agentsHome, repo := setupAgentsHome(t)
	seedMCPScope(t, agentsHome, mcpTestProject, "claude.json", `{"mcpServers":["not","a","map"]}`)

	err := NewClaude().(*claude).linkProjectMCP(mcpTestProject, repo, agentsHome, inactiveSelection)
	if err == nil || !strings.Contains(err.Error(), "mcpServers") {
		t.Fatalf("a non-object server map must fail naming the key, got %v", err)
	}
}

// --- removal ----------------------------------------------------------------

// TestRemoveMCPArtifact_RemovesRenderedFileUnderActiveSelection pins the
// selection-independent removal oracle: an artifact rendered under an ACTIVE
// selection is still recognized by RemoveLinks, which has no selection of its
// own and therefore cannot re-render the same bytes to compare against.
func TestRemoveMCPArtifact_RemovesRenderedFileUnderActiveSelection(t *testing.T) {
	agentsHome, repo := setupAgentsHome(t)
	seedMCPScope(t, agentsHome, "global", "claude.json", `{"mcpServers":{"g":{"command":"gcmd"}}}`)
	seedMCPScope(t, agentsHome, mcpTestProject, "claude.json", `{"mcpServers":{"p":{"command":"pcmd"}}}`)

	c := NewClaude().(*claude)
	if err := c.linkProjectMCP(mcpTestProject, repo, agentsHome, config.NewSelectionSet([]string{"p"})); err != nil {
		t.Fatalf("linkProjectMCP: %v", err)
	}
	if err := c.RemoveLinks(mcpTestProject, repo); err != nil {
		t.Fatalf("RemoveLinks: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(repo, claudeMCPFile)); !os.IsNotExist(err) {
		t.Fatalf("rendered .mcp.json must be removed, got err=%v", err)
	}
}

// TestRemoveMCPArtifact_PreservesUserEditedArtifact is the other half of the
// provenance oracle: bytes that no longer match what we rendered are a user
// edit and must survive removal.
func TestRemoveMCPArtifact_PreservesUserEditedArtifact(t *testing.T) {
	agentsHome, repo := setupAgentsHome(t)
	seedMCPScope(t, agentsHome, mcpTestProject, "claude.json", `{"mcpServers":{"p":{"command":"pcmd"}}}`)

	c := NewClaude().(*claude)
	if err := c.linkProjectMCP(mcpTestProject, repo, agentsHome, inactiveSelection); err != nil {
		t.Fatalf("linkProjectMCP: %v", err)
	}
	dst := filepath.Join(repo, claudeMCPFile)
	mustWriteFileT(t, dst, `{"mcpServers":{"mine":{}}}`)

	if err := c.RemoveLinks(mcpTestProject, repo); err != nil {
		t.Fatalf("RemoveLinks: %v", err)
	}
	if got := mustReadFileT(t, dst); !strings.Contains(got, "mine") {
		t.Fatalf("user-edited artifact was destroyed: %q", got)
	}
}

// --- ListMergedMCPServerNames ----------------------------------------------

// TestListMergedMCPServerNames_UnionsScopesAndPlatforms pins the verify-side
// discovery input: names merge across both scopes AND across every platform's
// candidate filename, sorted and de-duplicated, with no selection applied.
func TestListMergedMCPServerNames_UnionsScopesAndPlatforms(t *testing.T) {
	agentsHome, _ := setupAgentsHome(t)
	seedMCPScope(t, agentsHome, "global", "claude.json", `{"mcpServers":{"shared":{},"global-only":{}}}`)
	seedMCPScope(t, agentsHome, mcpTestProject, "copilot.json", `{"servers":{"shared":{},"copilot-only":{}}}`)
	seedMCPScope(t, agentsHome, mcpTestProject, mcpGenericJSON, `{"mcpServers":{"generic-only":{}}}`)

	got, err := ListMergedMCPServerNames(agentsHome, mcpTestProject)
	if err != nil {
		t.Fatalf("ListMergedMCPServerNames: %v", err)
	}
	want := []string{"copilot-only", "generic-only", "global-only", "shared"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("names = %v, want %v", got, want)
	}
}

// TestListMergedMCPServerNames_EmptyStoreIsNotAnError pins the absent-store
// contract verify relies on: nothing discovered, no error.
func TestListMergedMCPServerNames_EmptyStoreIsNotAnError(t *testing.T) {
	agentsHome, _ := setupAgentsHome(t)
	got, err := ListMergedMCPServerNames(agentsHome, mcpTestProject)
	if err != nil || got != nil {
		t.Fatalf("empty store = (%v, %v), want (nil, nil)", got, err)
	}
}

// TestListMergedMCPServerNames_MalformedFileIsAnError pins that a present but
// undecodable store file surfaces rather than silently shrinking the report.
func TestListMergedMCPServerNames_MalformedFileIsAnError(t *testing.T) {
	agentsHome, _ := setupAgentsHome(t)
	seedMCPScope(t, agentsHome, "global", mcpGenericJSON, "nope")

	got, err := ListMergedMCPServerNames(agentsHome, mcpTestProject)
	if err == nil || got != nil {
		t.Fatalf("malformed store = (%v, %v), want a named error", got, err)
	}
	if !strings.Contains(err.Error(), filepath.Join(agentsHome, mcpBucket, "global", mcpGenericJSON)) {
		t.Fatalf("error must name the offending path, got %v", err)
	}
}

// TestMCPScopeOrder_GlobalProjectCollapsesToOneScope pins the degenerate
// project name: a project literally called "global" must not make the single
// global scope contribute twice (which would also cost it the byte-preserving
// fast path).
func TestMCPScopeOrder_GlobalProjectCollapsesToOneScope(t *testing.T) {
	for _, project := range []string{"", "global"} {
		t.Run("project-"+project, func(t *testing.T) { assertSingleGlobalScope(t, project) })
	}
}

func assertSingleGlobalScope(t *testing.T, project string) {
	t.Helper()
	if got := mcpScopeOrder(project); len(got) != 1 || got[0] != "global" {
		t.Fatalf("mcpScopeOrder(%q) = %v, want [global]", project, got)
	}
}

// TestMCPRender_UnstattableCandidateScopeIsSkipped pins the not-absent Stat
// failure branch: a scope path that is a FILE makes every candidate under it
// fail with ENOTDIR, which cannot prove absence. The candidate is skipped and
// logged rather than masked, so the remaining scope still contributes.
func TestMCPRender_UnstattableCandidateScopeIsSkipped(t *testing.T) {
	agentsHome, repo := setupAgentsHome(t)
	seedMCPScope(t, agentsHome, "global", "claude.json", `{"mcpServers":{"g":{"command":"gcmd"}}}`)
	// <agentsHome>/mcp/proj is a regular file, so every project-scope
	// candidate Stat fails with ENOTDIR rather than ENOENT.
	mustWriteFileT(t, filepath.Join(agentsHome, mcpBucket, mcpTestProject), "not a directory")

	c := NewClaude().(*claude)
	if err := c.linkProjectMCP(mcpTestProject, repo, agentsHome, inactiveSelection); err != nil {
		t.Fatalf("linkProjectMCP: %v", err)
	}
	if got := mustReadFileT(t, filepath.Join(repo, claudeMCPFile)); !strings.Contains(got, `"g"`) {
		t.Fatalf("global scope must still contribute, got %q", got)
	}
}
