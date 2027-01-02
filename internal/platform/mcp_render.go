package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"

	"github.com/AGOrcha/dot-agents/internal/config"
	"github.com/AGOrcha/dot-agents/internal/links"
)

// mcpBucket is the canonical store bucket holding per-scope MCP config files
// at <agentsHome>/mcp/<scope>/<candidate>.
const mcpBucket = "mcp"

// mcpGenericJSON is the platform-agnostic MCP source filename every platform
// falls back to after its own "<id>.json" candidate.
const mcpGenericJSON = "mcp.json"

// Per-platform ordered candidate filenames under <agentsHome>/mcp/<scope>/.
// Within a single scope the FIRST candidate that exists is that scope's sole
// contribution — at most one file per scope, unchanged from the pre-D15
// whole-file resolution. What D15 changes is that every scope contributes,
// instead of the first scope with a hit shadowing the rest.
var (
	claudeMCPCandidates      = []string{"claude.json", mcpGenericJSON}
	cursorMCPCandidates      = []string{cursorJSON, mcpGenericJSON}
	copilotMCPCandidates     = []string{"copilot.json", mcpGenericJSON}
	antigravityMCPCandidates = []string{antigravityJSON}
)

// mcpServerEnvelopeKeys are the accepted server-map keys, in precedence
// order: a file that declares "servers" (the VS Code / Copilot shape) is read
// through that key, otherwise "mcpServers" (the Claude / Cursor shape). This
// mirrors the canonical-store reader's existing key precedence.
var mcpServerEnvelopeKeys = []string{"servers", "mcpServers"}

// mcpScopeOrder returns the MCP scope chain in ASCENDING precedence order:
// "global" first, the project scope last. This is the deliberate reverse of
// resolveScopedFile's first-hit scopedNames order — under D15 the chain is
// walked to accumulate, not to stop at the first hit, so the last writer
// (the project scope) wins per server name.
func mcpScopeOrder(project string) []string {
	if project == "" || project == "global" {
		return []string{"global"}
	}
	return []string{"global", project}
}

// mcpScopeCandidates returns the contributing source file for each scope, in
// ascending precedence order. A scope with no existing candidate simply does
// not contribute.
func mcpScopeCandidates(agentsHome, project string, names []string) []string {
	order := mcpScopeOrder(project)
	out := make([]string, 0, len(order))
	for _, scope := range order {
		if src := firstExistingMCPCandidate(agentsHome, scope, names); src != "" {
			out = append(out, src)
		}
	}
	return out
}

// firstExistingMCPCandidate picks one scope's contributing file. A genuinely
// absent candidate is a silent skip; a real Stat failure cannot prove absence,
// so it is logged rather than masked — the same contract resolveScopedFile
// documents for the first-hit path.
func firstExistingMCPCandidate(agentsHome, scope string, names []string) string {
	for _, name := range names {
		src := filepath.Join(agentsHome, mcpBucket, scope, name)
		if _, err := os.Stat(src); err == nil {
			return src
		} else if !os.IsNotExist(err) {
			slog.Default().Warn("platform: stat failed while resolving MCP scope file, skipping candidate",
				"path", src, "error", err)
		}
	}
	return ""
}

// mcpDocument is one contributing scope file: its verbatim bytes, its decoded
// top-level object, and the server map addressed by whichever envelope key
// that file uses.
type mcpDocument struct {
	path       string
	raw        []byte
	top        map[string]json.RawMessage
	serversKey string
	servers    map[string]json.RawMessage
}

// parseMCPDocument reads and decodes one contributing MCP file. Server
// definitions are kept as raw JSON so a merge never rewrites a definition's
// own shape — only which definitions are present.
//
// A file that exists but does not decode is a REAL error naming the offending
// path, never a silent skip: the pre-D15 whole-file link never parsed its
// source, so a malformed canonical MCP file reached the harness unannounced.
func parseMCPDocument(path string) (*mcpDocument, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	doc := &mcpDocument{path: path, raw: raw}
	if err := json.Unmarshal(raw, &doc.top); err != nil {
		return nil, fmt.Errorf("parsing MCP config %s: %w", path, err)
	}
	for _, key := range mcpServerEnvelopeKeys {
		rawServers, ok := doc.top[key]
		if !ok {
			continue
		}
		if err := json.Unmarshal(rawServers, &doc.servers); err != nil {
			return nil, fmt.Errorf("parsing %q in MCP config %s: %w", key, path, err)
		}
		doc.serversKey = key
		break
	}
	return doc, nil
}

// resolveMCPArtifact produces the bytes of a platform's repo-local MCP
// artifact from the canonical store, implementing D15/R9: every contributing
// scope's server definitions MERGE by name (the project scope winning per
// name over global), THEN the D12 selection filter keeps only selected names,
// THEN the result RENDERS. A nil sel is the inactive filter and selects
// everything. (nil, nil) is returned when no scope contributes — there is
// nothing to project and nothing extra to remove, exactly as before.
//
// BYTE-PRESERVING FAST PATH (R10): when exactly ONE scope contributes AND the
// selection filter is inactive, nothing was merged and nothing was filtered,
// so the resolution IS that file — its bytes are emitted VERBATIM.
// Re-serializing would gratuitously reformat a user's own file (key order,
// indentation, comments-free round-trip) and break R10's "projection is
// byte-identical to today" guarantee for every project that never declares an
// mcp list.
//
// Every contributing file is parsed even on the fast path, so a malformed
// file still fails loudly instead of being copied through unexamined.
func resolveMCPArtifact(agentsHome, project string, names []string, sel *config.SelectionSet) ([]byte, error) {
	paths := mcpScopeCandidates(agentsHome, project, names)
	if len(paths) == 0 {
		return nil, nil
	}
	docs := make([]*mcpDocument, 0, len(paths))
	for _, path := range paths {
		doc, err := parseMCPDocument(path)
		if err != nil {
			return nil, err
		}
		docs = append(docs, doc)
	}
	if len(docs) == 1 && !sel.Active() {
		return docs[0].raw, nil
	}
	return renderMCPDocument(docs, sel)
}

// renderMCPDocument merges, filters, and serializes the contributing scope
// documents.
//
// The output envelope is the HIGHEST-precedence file's full top-level object,
// so non-server keys (VS Code's "inputs", for example) and that file's
// envelope key name survive; only the server map is replaced. The envelope
// key itself comes from the highest-precedence file that declares one, so a
// project file carrying only "inputs" still renders global's servers under
// global's key rather than inventing one.
//
// Output is deterministic: encoding/json emits object keys sorted, both for
// the merged server map and for the envelope.
func renderMCPDocument(docs []*mcpDocument, sel *config.SelectionSet) ([]byte, error) {
	merged := map[string]json.RawMessage{}
	serversKey := ""
	for _, doc := range docs {
		for name, def := range doc.servers {
			merged[name] = def
		}
		if doc.serversKey != "" {
			serversKey = doc.serversKey
		}
	}
	for name := range merged {
		if !sel.Selected(name) {
			delete(merged, name)
		}
	}
	top := docs[len(docs)-1].top
	out := make(map[string]any, len(top)+1)
	for key, value := range top {
		out[key] = value
	}
	if serversKey != "" {
		out[serversKey] = merged
	}
	return marshalJSON(out)
}

// writeMCPArtifact resolves the merged+filtered MCP document for a platform
// and renders it to dst through the shared managed-file writer, so it gets
// the same render-provenance record and BackupBeforeOverwrite sidecar every
// other rendered managed file gets. No contributing scope means no write and
// no extra removal, matching the pre-D15 no-source behavior.
func writeMCPArtifact(io platformIO, agentsHome, project, dst string, names []string, sel *config.SelectionSet) error {
	content, err := resolveMCPArtifact(agentsHome, project, names, sel)
	if err != nil {
		return err
	}
	if content == nil {
		return nil
	}
	return writeManagedFile(io, dst, content)
}

// removeMCPArtifact tears down a platform's repo-local MCP artifact.
//
// Under D15 the artifact is a RENDERED managed file, so the primary removal is
// provenance-proven: writeManagedFile records a content hash for every file it
// emits, and only a file whose current bytes still match that recorded hash is
// deleted — a user edit is left alone. That oracle is selection-independent,
// which matters because RemoveLinks has no selection: an artifact rendered
// under an ACTIVE selection is still recognized, where a re-render comparison
// would not recognize it.
//
// The managed-link removals stay so an upgrade converges: a repo last
// refreshed by a pre-D15 binary still carries a whole-file symlink (POSIX) or
// hard link (Windows) at dst, and removal must clean that shape too.
func removeMCPArtifact(io platformIO, agentsHome, project, dst string, names []string) error {
	return errors.Join(
		links.RemoveIfSymlinkUnder(dst, agentsHome),
		removeHardlinkedManaged(dst, mcpScopeSources(agentsHome, project, names)),
		removeManagedFileIf(io, dst, func(content []byte) bool {
			return renderManifestHash(dst) == renderContentHash(content)
		}),
	)
}

// mcpScopeSources enumerates every canonical MCP source path a pre-D15
// whole-file link could have pointed at, so removal can drop a Windows hard
// link (no reparse point) the way RemoveIfSymlinkUnder drops a symlink.
func mcpScopeSources(agentsHome, project string, names []string) []string {
	scopes := scopedNames(project)
	srcs := make([]string, 0, len(scopes)*len(names))
	for _, scope := range scopes {
		for _, name := range names {
			srcs = append(srcs, filepath.Join(agentsHome, mcpBucket, scope, name))
		}
	}
	return srcs
}

// allMCPCandidateNames is the UNION of every platform's candidate MCP source
// filenames. ListMergedMCPServerNames deliberately uses the union rather than
// one platform's set: `verify` reports what the canonical STORE contains, not
// what a single platform's projection would see, so a server defined only in
// copilot.json must still appear in the present-but-unselected report for a
// repo that happens to enable claude.
var allMCPCandidateNames = []string{
	antigravityJSON,
	"claude.json",
	"copilot.json",
	cursorJSON,
	mcpGenericJSON,
}

// ListMergedMCPServerNames returns every MCP server name the canonical store
// contributes for a project: merged by name across BOTH scopes and across the
// union of every platform's candidate file, de-duplicated and sorted, BEFORE
// the D12 selection filter runs. It is the discovered-name input to `verify`'s
// D14 present-but-unselected report.
//
// An absent scope directory or candidate file is simply no contribution, not
// an error; an empty store yields (nil, nil). A file that IS present but does
// not parse is an error naming the offending path, mirroring the projection
// path's refusal to silently skip malformed config.
func ListMergedMCPServerNames(agentsHome, project string) ([]string, error) {
	seen := map[string]struct{}{}
	for _, scope := range mcpScopeOrder(project) {
		for _, name := range allMCPCandidateNames {
			doc, err := parseMCPDocument(filepath.Join(agentsHome, mcpBucket, scope, name))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			for server := range doc.servers {
				seen[server] = struct{}{}
			}
		}
	}
	if len(seen) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(seen))
	for server := range seen {
		out = append(out, server)
	}
	sort.Strings(out)
	return out, nil
}
