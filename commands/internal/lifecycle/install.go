package lifecycle

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/AGOrcha/dot-agents/internal/agentslock"
	"github.com/AGOrcha/dot-agents/internal/config"
	"github.com/AGOrcha/dot-agents/internal/platform"
	"github.com/AGOrcha/dot-agents/internal/projectsync"
	"github.com/AGOrcha/dot-agents/internal/ui"
	"github.com/spf13/cobra"
)

// InstallDeps is the multi-method collaborator RunInstall, RunInstallGenerate,
// and their helpers need (interface-DI per docs/TEST_SEAMS.md). File-scoped —
// do not share with other commands files. The four operations are the install
// pipeline's fault-injectable touch points: working-directory resolution
// (Getwd), filesystem materialization of resource link parents and git cache
// roots (MkdirAll), the resource symlink itself (Symlink), and config.json
// load (LoadConfig) for project registration and lookup.
type InstallDeps interface {
	Getwd() (string, error)
	MkdirAll(path string, perm os.FileMode) error
	Symlink(oldname, newname string) error
	LoadConfig() (*config.Config, error)
}

// StdInstallDeps is the production InstallDeps backed by the os package and
// config.Load.
type StdInstallDeps struct{}

func (StdInstallDeps) Getwd() (string, error)                       { return os.Getwd() }
func (StdInstallDeps) MkdirAll(path string, perm os.FileMode) error { return os.MkdirAll(path, perm) }
func (StdInstallDeps) Symlink(oldname, newname string) error        { return os.Symlink(oldname, newname) }
func (StdInstallDeps) LoadConfig() (*config.Config, error)          { return config.Load() }

const installLockSection = "install"

// installOptions carries the install-specific invocation state this file
// threads through the install pipeline: the EXACT/PRUNE opt-out (previously the
// install-local `installInexact` mutable package var) and the build-stamp
// values (Version/Commit/Describe) finalizeInstall records in the lock section.
//
// t17 removes the install-local mutable seam and the direct build-stamp global
// reads inside the pipeline by passing this struct explicitly. The broader
// lifecycle Flags / ErrorWithHintsFn package-var seams are intentionally left
// in place per the t01 SHAPE.md "PRESERVE current package-var seams" decision.
//
// NewInstallCmd's RunE builds one from live state; the exported RunInstall /
// RunInstallGenerate entrypoints fall back to installOptionsFromGlobals() so
// callers outside this file stay source-compatible.
type installOptions struct {
	// inexact opts out of the EXACT/PRUNE shared-target projection
	// (config-v2-coherence §7A.5 / D10), mirroring refreshInexact in
	// commands/refresh.go. Default false ⇒ install projects the resolved set AND
	// prunes managed outputs no longer in it, so the repo tree converges to
	// exactly what the lock declares. True (`--inexact`) keeps the additive
	// behavior: write the wanted set, leave stale managed outputs in place.
	inexact bool
	// forceGenerate lets `--generate`'s fresh scan REPLACE an explicit
	// hooks/mcp/settings declaration in an existing manifest instead of only
	// filling an absent one. Default false ⇒ a committed declaration wins, so
	// regenerating cannot silently re-enable a projection the repo turned off.
	forceGenerate bool
	// version/commit/describe are the build-stamp values finalizeInstall writes
	// into the install lock section, sourced from the lifecycle Version/Commit/
	// Describe package vars (populated by applyDepsToGlobals) at invocation time.
	version  string
	commit   string
	describe string
}

// installOptionsFromGlobals snapshots the current lifecycle build-stamp package
// vars into an installOptions with the default (exact) projection. The exported
// RunInstall / RunInstallGenerate entrypoints use it so callers outside this
// file need not thread opts themselves.
func installOptionsFromGlobals() installOptions {
	return installOptions{
		version:  Version,
		commit:   Commit,
		describe: Describe,
	}
}

type installLockStamp struct {
	Project  string `json:"project"`
	Version  string `json:"version,omitempty"`
	Commit   string `json:"commit,omitempty"`
	Describe string `json:"describe,omitempty"`
	Stamped  string `json:"stamped_at"`
}

// NewInstallCmd builds the `da install` cobra command. The Deps argument
// carries UX helpers and the global-flags snapshot from the commands package;
// the RunE wrapper calls applyDepsToGlobals(deps) before each invocation so
// the helper functions in this file (which read lifecycle.Flags / .Version /
// .Commit / .Describe / .ErrorWithHintsFn package vars directly per the t01
// SHAPE.md "PRESERVE current package-var seams during the moves" decision)
// stay in sync with the parent process's live state.
//
// After t13a this absorbs what the parent commands/install.go shim's
// syncLifecycleGlobals helper used to do — a t13b call site of the form
// `lifecycle.NewInstallCmd(buildLifecycleDeps())` works end-to-end without a
// separate sync step. The existing parent shim's wrap remains compatible:
// the shim's syncLifecycleGlobals runs before the inner RunE, then this
// wrapper re-applies the same values from deps. Both writes are idempotent.
func NewInstallCmd(deps Deps) *cobra.Command {
	var generate bool
	var forceGenerate bool
	var strict bool
	var inexact bool

	cmd := &cobra.Command{
		Use:   "install",
		Short: "Set up project from .agentsrc.json manifest",
		Long: `Reads .agentsrc.json in the current directory, materializes declared skills and
agents into ~/.agents/ from configured sources, then applies the manifest to each
installed platform (rules, hooks, MCP configs, settings) with the same link pass
as da refresh.

By default the platform link pass is EXACT: it prunes managed shared-target links
that are no longer in the resolved set, so the tree converges to exactly what the
lock declares. Pass --inexact to keep the additive behavior and leave stale
managed links in place.

Commit .agentsrc.json to git so any contributor can run 'da install'
after cloning — no manual init or sync required.

Use --generate to create or refresh .agentsrc.json from the current ~/.agents/ state.
If a manifest already exists, the merge is ADDITIVE: generated skill, agent and rule
lists replace stale values (that is how a stale manifest converges), sources are
unioned, absent fields are filled from the scan, and everything the author declared
is preserved — project name, repo_id, extends, hooks/mcp/settings, unknown JSON keys.

An explicit hooks/mcp/settings declaration therefore survives regeneration, so
--generate cannot silently re-enable a projection the repo deliberately turned off.
Pass --force-generate to let the fresh scan replace those declarations instead.`,
		Example: deps.ExampleBlock(
			"  da install",
			"  da install --strict",
			"  da install --generate",
			"  da install --generate --force",
			"  da install --generate --force-generate",
		),
		Args: deps.NoArgsWithHints("Run install from the target repository directory instead of passing a path."),
		RunE: func(cmd *cobra.Command, args []string) error {
			applyDepsToGlobals(deps)
			opts := installOptionsFromGlobals()
			opts.inexact = inexact
			opts.forceGenerate = forceGenerate
			if generate {
				return runInstallGenerate(StdInstallDeps{}, opts)
			}
			return runInstall(strict, StdInstallDeps{}, opts)
		},
	}
	cmd.Flags().BoolVar(&generate, "generate", false, "Create .agentsrc.json from current ~/.agents/ state")
	cmd.Flags().BoolVar(&forceGenerate, "force-generate", false, "With --generate: let the fresh scan REPLACE an explicit hooks/mcp/settings declaration instead of only filling an absent one")
	cmd.Flags().BoolVar(&strict, "strict", false, "Fail if any declared resource is not found")
	cmd.Flags().BoolVar(&inexact, "inexact", false, "Keep additive behavior: write the resolved set but do NOT prune managed outputs no longer in it (install otherwise converges the tree to exactly what the lock declares)")
	return cmd
}

// ─── RunInstall ──────────────────────────────────────────────────────────────

func RunInstall(strict bool, deps InstallDeps) error {
	return runInstall(strict, deps, installOptionsFromGlobals())
}

func runInstall(strict bool, deps InstallDeps, opts installOptions) error {
	projectPath, err := deps.Getwd()
	if err != nil {
		return fmt.Errorf("getting working directory: %w", err)
	}

	ui.Header("da install")

	rc, err := loadInstallManifest(projectPath)
	if err != nil {
		return err
	}
	if err := ensureAgentsHomeInitialized(); err != nil {
		return err
	}

	projectName := installProjectName(rc.Project, projectPath)
	fmt.Fprintf(os.Stdout, "Project: %s\n", ui.BoldText(projectName))
	fmt.Fprintf(os.Stdout, "Path:    %s\n", ui.DimText(config.DisplayPath(projectPath)))

	ensureRes, err := ensureInstallResolved(projectPath)
	if err != nil {
		return err
	}
	// ONE effective-config read per install. Both the resource set and the
	// resource SOURCE roots come from this snapshot, so they can never
	// disagree about which layer stack is in force.
	snap := installSnapshot(projectPath, ensureRes)
	// Resolve roots from the provenance-preserving source PLAN, not from the
	// raw repo `sources` and not from Effective.Sources. The raw list omits
	// every source an org/team layer declared — so install could select an
	// inherited skill name it had no root to fetch from — while
	// Effective.Sources is ordered-replace and discards that ancestry
	// entirely. The plan keeps both halves: inherited roots are searched, and
	// user-scope/default-home roots are excluded from project materialization.
	plan, err := installSourcePlan(rc, snap)
	if err != nil {
		return err
	}
	resolvedSources, err := resolveInstallSources(plan.ProjectSources(), strict, deps)
	if err != nil {
		return err
	}
	// Project the RESOLVED, layered resource set: skills/agents supplied by
	// extends layers (org→team) live in the effective manifest, never the flat
	// on-disk .agentsrc.json, so linking from the resolved snapshot (not the raw
	// rc) is what materializes transitively-inherited resources
	// (config-transitive-layering). Effective ⊇ the flat rc's skills/agents.
	resolvedManifest := rc
	if snap != nil {
		resolvedManifest = &snap.Effective
	}
	if err := linkInstallResources(projectName, resolvedManifest, resolvedSources, strict, deps); err != nil {
		return err
	}
	// D14: the inverse half of the same pass. Linking materialized the names
	// the selection KEEPS; this prunes the project-scope bucket copies it
	// DROPS, but only the ones provenance proves re-materializable from the
	// roots just used above.
	if err := pruneDeselectedResources(projectName, projectPath, snap, resolvedSources); err != nil {
		return err
	}
	if err := ensureInstallProjectDirs(projectName); err != nil {
		return err
	}
	if err := RegisterInstallProject(projectName, projectPath, deps); err != nil {
		return err
	}

	packagesUnits, packagesParticipated, err := hydrateInstallPackages(projectPath, projectName, ensureRes)
	if err != nil {
		return err
	}

	if err := createInstallPlatformLinks(projectName, projectPath, snap, opts, packagesUnits, packagesParticipated); err != nil {
		return err
	}
	ensureManagedGitignoreForInstall(projectPath, snap, deps)
	if err := finalizeInstall(projectName, projectPath, opts); err != nil {
		return err
	}

	ui.SuccessBox(
		fmt.Sprintf("Project '%s' installed successfully!", projectName),
		"Check links: da status --audit",
		"Update manifest: da install --generate",
	)
	return nil
}

// ensureInstallResolved runs the §7A.5 lock half and returns the EnsureResult
// so the caller (hydrateInstallPackages) can tell whether pass-1 actually
// rewrote the lock this call (H9: pass-2 mirrors that same write/no-write
// decision rather than deciding independently). nil under dry-run — install
// performs no real resolution or packages hydration in that mode.
//
// UnitDigest is the H7 production artifact-store integrity resolver
// (PackagesArtifactDigestResolver): a `kind:artifact` unit whose CAS content
// no longer matches what a locally-cached, digest-pinned re-fetch verifies
// registers as unit-digest-mismatch staleness, so a post-install store tamper
// is caught here — the same seam `da config verify` uses — instead of being
// silently trusted.
func ensureInstallResolved(projectPath string) (*config.EnsureResult, error) {
	ui.Section("Resolving config")
	if Flags.DryRun {
		ui.DryRun("ensure config lock is current")
		return nil, nil
	}
	res, err := config.EnsureResolved(projectPath, config.EnsureOpts{
		UnitDigest: PackagesArtifactDigestResolver(projectPath),
	})
	if err != nil {
		return nil, fmt.Errorf("ensuring resolved config: %w", err)
	}
	ui.Bullet("ok", "Config lock current")
	return res, nil
}

// installSnapshot returns the ONE effective-config snapshot this install run
// reads from, or nil when no layered view can be produced.
//
// The real run already has it: ensureInstallResolved resolved (and, when
// stale, rewrote) the lock. A dry-run resolved nothing, but its PREVIEW must
// still describe the layered config rather than the flat manifest — so it
// resolves read-only from the committed lock (Frozen: no write, no fetch),
// which is also why a dry-run over a project that has never been resolved
// simply gets nil and falls back to the raw manifest.
//
// Centralizing the access mode here is deliberate: every downstream consumer
// (resource set, source plan, managed .gitignore) takes this snapshot instead
// of calling EnsureResolved on its own, so no consumer can accidentally
// promote a dry-run into a lock write or disagree about the layer stack.
func installSnapshot(projectPath string, ensureRes *config.EnsureResult) *config.Snapshot {
	if ensureRes != nil {
		return ensureRes.Snapshot
	}
	if !Flags.DryRun {
		return nil
	}
	ro, err := config.EnsureResolved(projectPath, config.EnsureOpts{Frozen: true})
	if err != nil {
		return nil
	}
	return ro.Snapshot
}

// installSourcePlan produces the provenance-preserving resource-source plan
// install materializes project skills/agents from: every root the resolved
// layer stack made reachable (including the ones only an org/team layer
// declares), minus the roots that belong to the user's machine rather than to
// the project.
//
// Without a snapshot (dry-run before the first resolve) the repo's own
// declarations are classified under the same rules, so the preview never
// resolves a root the real install would refuse.
func installSourcePlan(rc *config.AgentsRC, snap *config.Snapshot) (config.ResourceSourcePlan, error) {
	if snap == nil {
		return config.RepoResourceSourcePlan(rc), nil
	}
	return snap.ResourceSourcePlan()
}

// hydrateInstallPackages runs pass 2 (H9/H13) after pass-1 config resolution
// and before any platform projection reads the store. Returns the resolved
// unit set plus `participated` — true whenever pass-2 ran (packages declared
// OR artifact units still locked from a prior install), which the caller uses
// to decide whether projection must go through the CAS-aware
// one-to-zero-prune path even for an empty set (review #4). Only false when
// the project has never used packages (D6 no-op).
//
// Under dry-run (ensureRes is nil — no fetch, no lock write) the unit set is
// reconstructed read-only from the lock by PreviewPackagesUnits, so the
// projection preview carries the same wanted set the real run would project
// and never reports a prune of a still-declared package.
func hydrateInstallPackages(projectPath, projectName string, ensureRes *config.EnsureResult) ([]platform.ResolvedUnit, bool, error) {
	// ensureInstallResolved returns a nil result for exactly one reason: a dry
	// run, which performs no resolution and writes no lock.
	if ensureRes == nil {
		ui.DryRun("materialize and lock resolved packages[] artifacts")
		units, participated, err := PreviewPackagesUnits(projectPath)
		if err != nil {
			return nil, false, fmt.Errorf("resolving packages: %w", err)
		}
		return units, participated, nil
	}
	units, participated, err := HydratePackagesUnits(projectPath, projectName, ensureRes)
	if err != nil {
		return nil, false, fmt.Errorf("resolving packages: %w", err)
	}
	if !participated {
		return nil, false, nil
	}
	ui.Section("Resolving packages")
	if len(units) == 0 {
		ui.Bullet("ok", "no packages artifacts declared — pruning any stale projected links")
	} else {
		ui.Bullet("ok", fmt.Sprintf("%d packages artifact(s) materialized", len(units)))
	}
	return units, true, nil
}

func loadInstallManifest(projectPath string) (*config.AgentsRC, error) {
	rc, err := config.LoadAgentsRC(projectPath)
	if err == nil {
		return rc, nil
	}
	if os.IsNotExist(err) {
		return nil, ErrorWithHintsFn(
			config.AgentsRCFile+" not found in current directory",
			"Run `da install --generate` to create one from the current shared state.",
			"If this project is not managed yet, run `da add .` first.",
		)
	}
	return nil, fmt.Errorf("reading %s: %w", config.AgentsRCFile, err)
}

func ensureAgentsHomeInitialized() error {
	if _, err := os.Stat(filepath.Join(config.AgentsHome(), "config.json")); err != nil {
		return ErrorWithHintsFn(
			"~/.agents/ not initialized",
			"Run `da init` once on this machine before using install.",
		)
	}
	return nil
}

func installProjectName(manifestProject, projectPath string) string {
	if manifestProject != "" {
		return manifestProject
	}
	return filepath.Base(projectPath)
}

func resolveInstallSources(sources []config.Source, strict bool, deps InstallDeps) ([]string, error) {
	ui.Section("Resolving sources")
	resolvedSources, err := resolveSources(sources, deps)
	if err != nil && strict {
		return nil, err
	}
	return resolvedSources, nil
}

func linkInstallResources(projectName string, rc *config.AgentsRC, resolvedSources []string, strict bool, deps InstallDeps) error {
	// Canonical resources live in the home store (~/.agents/<bucket>/<scope>/), so
	// it is ALWAYS a valid resource source alongside any resolved project/layer
	// sources — a skill/agent supplied by an extends layer (or by `da promote`)
	// resolves from home even when the manifest also declares sources. The D14
	// prune reads the identical list (installResourceRoots), which is what makes
	// every entry it removes provably re-linkable by this same pass.
	sources := installResourceRoots(resolvedSources)
	if err := linkInstallResourceList("skills", "skill", rc.Skills, projectName, sources, strict, deps); err != nil {
		return err
	}
	return linkInstallResourceList("agents", "agent", rc.Agents, projectName, sources, strict, deps)
}

func linkInstallResourceList(resourceType, label string, names []string, projectName string, sources []string, strict bool, deps InstallDeps) error {
	for _, name := range names {
		if err := LinkResourceFromSources(resourceType, name, projectName, sources, deps); err != nil {
			msg := fmt.Sprintf("%s '%s' not found in any source", label, name)
			if strict {
				return fmt.Errorf("%s (--strict mode)", msg)
			}
			ui.Bullet("warn", msg+" — skipping")
		}
	}
	return nil
}

func ensureInstallProjectDirs(projectName string) error {
	if Flags.DryRun {
		ui.DryRun("create ~/.agents/ directories for '" + projectName + "'")
		return nil
	}
	if err := projectsync.CreateProjectDirs(projectName); err != nil {
		return err
	}
	ui.Bullet("ok", "Ensured ~/.agents/ project directories")
	return nil
}

// RegisterInstallProject upserts the project into ~/.agents/config.json,
// honoring --dry-run. Exported because the t03 shim in commands/install.go
// forwards to it and seams_test.go reaches it through the shim.
func RegisterInstallProject(projectName, projectPath string, deps InstallDeps) error {
	cfg, err := deps.LoadConfig()
	if err != nil {
		return fmt.Errorf("loading config: %w", err)
	}
	if cfg.GetProjectPath(projectName) != "" {
		ui.Bullet("skip", "Already registered in config.json")
		return nil
	}
	if Flags.DryRun {
		ui.DryRun("register '" + projectName + "' in config.json")
		return nil
	}
	// A project already in the SYNCED identity registry but unbound on this
	// machine (machine-B rebind) is rebound via BindProject — machine-local path
	// only, preserving the synced repo_id. AddProject (which re-derives repo_id
	// from this machine's git remotes) is reserved for a genuinely new project;
	// using it on a known identity would overwrite/corrupt the synced identity.
	if cfg.IsProjectKnown(projectName) {
		cfg.BindProject(projectName, projectPath)
	} else {
		cfg.AddProject(projectName, projectPath)
	}
	if err := cfg.Save(); err != nil {
		return fmt.Errorf("saving config: %w", err)
	}
	ui.Bullet("ok", "Registered '"+projectName+"' in config.json")
	return nil
}

func createInstallPlatformLinks(projectName, projectPath string, snap *config.Snapshot, opts installOptions, units []platform.ResolvedUnit, packagesParticipated bool) error {
	return createInstallPlatformLinksFor(projectName, projectPath, snap, platform.All(), opts, units, packagesParticipated)
}

// createInstallPlatformLinksFor resolves the projection name-selection ONCE
// for this project (D12/D13) and hands the same value to every platform, so
// the platforms in one install can never disagree about which hook bundles,
// rules, and MCP servers the layer stack selected. snap is the snapshot
// install already resolved (installSnapshot); a nil one makes
// EffectiveProjectionSelection fall back to a read-only Frozen resolve.
func createInstallPlatformLinksFor(projectName, projectPath string, snap *config.Snapshot, platforms []platform.Platform, opts installOptions, units []platform.ResolvedUnit, packagesParticipated bool) error {
	ui.Section("Creating platform links")
	config.SetWindowsMirrorContext(projectPath)

	if err := runInstallSharedTargetsFor(projectName, projectPath, platforms, opts, units, packagesParticipated); err != nil {
		return err
	}

	sel := EffectiveProjectionSelection(projectPath, snap)
	for _, p := range platforms {
		if err := createInstallPlatformLink(p, projectName, projectPath, sel); err != nil {
			return err
		}
	}
	return nil
}

// runInstallSharedTargets runs the shared-target projection across all
// installed platforms and surfaces the resulting plan or warning lines.
func runInstallSharedTargets(projectName, projectPath string, opts installOptions) error {
	return runInstallSharedTargetsFor(projectName, projectPath, platform.All(), opts, nil, false)
}

// runInstallSharedTargetsFor projects the local-authored shared-target set
// plus, when pass-2 participated, the caller-resolved packages units (H13) —
// each linking DIRECTLY to its immutable CAS digest path — through ONE merged
// plan (platform.ProjectResolvedUnits), never a parallel linker (D4).
//
// packagesParticipated (not len(units)) selects the path: it stays true even
// when units is EMPTY (the last package was just removed), so the CAS-aware
// ProjectResolvedUnits still runs and its one-to-zero prune removes the final
// orphaned CAS link (review #4). Only a project that never used packages takes
// the plain RunSharedTargetProjectionExact path (R6 byte-parity).
func runInstallSharedTargetsFor(projectName, projectPath string, platforms []platform.Platform, opts installOptions, units []platform.ResolvedUnit, packagesParticipated bool) error {
	var installed []platform.Platform
	for _, p := range platforms {
		if p.IsInstalled() {
			installed = append(installed, p)
		}
	}
	var lines []string
	var err error
	if packagesParticipated {
		lines, err = platform.ProjectResolvedUnits(projectName, projectPath, units, installed, Flags.DryRun, !opts.inexact, projectName)
	} else {
		lines, err = platform.RunSharedTargetProjectionExact(projectName, projectPath, installed, Flags.DryRun, !opts.inexact)
	}
	if err != nil {
		return fmt.Errorf("shared targets: %w", err)
	}
	for _, line := range lines {
		ui.DryRun(line)
	}
	return nil
}

// createInstallPlatformLink refreshes (or skips) the link bundle for a
// single platform during install, honoring verbose / dry-run flags.
func createInstallPlatformLink(p platform.Platform, projectName, projectPath string, sel config.ProjectionSelection) error {
	if !p.IsInstalled() {
		if Flags.Verbose {
			ui.Skip(p.DisplayName() + " (not installed)")
		}
		return nil
	}
	if Flags.DryRun {
		ui.DryRun("refresh " + p.DisplayName() + " links")
		return nil
	}
	if err := p.CreateLinks(projectName, projectPath, sel); err != nil {
		return fmt.Errorf("%s links: %w", p.DisplayName(), err)
	}
	ui.Bullet("ok", p.DisplayName()+" links created")
	return nil
}

// ensureManagedGitignoreForInstall maintains the dot-agents-managed .gitignore
// block for the project install just projected into (§15 D14 / R8), so the
// generated outputs are untracked from the very first `da install` rather than
// only after the next `da refresh` — the gap that left every freshly-installed
// repo with a handful of untracked generated paths.
//
// It runs after the platform links exist so the block describes a projection
// that has actually happened, and it is keyed off the CONFIG-enabled platform
// set (platform.EnabledPlatforms) — the same input refresh uses — so install and
// refresh converge on a byte-identical block instead of fighting over it.
//
// The knob is read from the snapshot install already resolved (installSnapshot)
// so a `gitignore_projections: false` that only an org/team layer declares is
// honored here exactly as `da config explain` reports it.
//
// Non-fatal by design, matching refresh: a repo whose .gitignore cannot be
// written (read-only tree, exotic permissions) is a fully working install with
// noisier `git status`, not a failed one, so this warns and returns rather than
// unwinding the install.
func ensureManagedGitignoreForInstall(projectPath string, snap *config.Snapshot, deps InstallDeps) {
	if Flags.DryRun {
		ui.DryRun("Update dot-agents managed .gitignore block")
		return
	}
	cfg, err := deps.LoadConfig()
	if err != nil {
		ui.Bullet("warn", fmt.Sprintf("managed .gitignore: loading config: %v", err))
		return
	}
	line, err := MaintainManagedGitignore(projectPath, platform.EnabledPlatforms(cfg), snap)
	if err != nil {
		ui.Bullet("warn", fmt.Sprintf("managed .gitignore: %v", err))
		return
	}
	ui.Bullet("ok", line)
}

func finalizeInstall(projectName, projectPath string, opts installOptions) error {
	if Flags.DryRun {
		return nil
	}
	lf, err := agentslock.Open(config.AgentsLockPath(projectPath))
	if err != nil {
		return fmt.Errorf("open install lock: %w", err)
	}
	if err := lf.SetSection(installLockSection, installLockStamp{
		Project:  projectName,
		Version:  opts.version,
		Commit:   opts.commit,
		Describe: opts.describe,
		Stamped:  time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return fmt.Errorf("stage install lock stamp: %w", err)
	}
	if err := lf.Flush(); err != nil {
		return fmt.Errorf("write install lock stamp: %w", err)
	}
	ui.Bullet("ok", "Recorded install stamp in .agentsrc.lock")
	return nil
}

// ─── RunInstallGenerate ──────────────────────────────────────────────────────

func RunInstallGenerate(deps InstallDeps) error {
	return runInstallGenerate(deps, installOptionsFromGlobals())
}

func runInstallGenerate(deps InstallDeps, opts installOptions) error {
	projectPath, err := deps.Getwd()
	if err != nil {
		return fmt.Errorf("getting working directory: %w", err)
	}

	ui.Header("da install --generate")

	// Derive project name from config.json or directory name
	projectName := FindProjectByPath(projectPath, deps)
	if projectName == "" {
		projectName = filepath.Base(projectPath)
		ui.Info("Project not registered — using directory name: " + projectName)
	}

	rc, err := config.GenerateAgentsRC(projectName, projectPath)
	if err != nil {
		return fmt.Errorf("generating manifest: %w", err)
	}

	manifestPath := filepath.Join(projectPath, config.AgentsRCFile)
	if _, statErr := os.Stat(manifestPath); statErr == nil {
		existing, loadErr := config.LoadAgentsRC(projectPath)
		if loadErr != nil {
			return fmt.Errorf("loading existing %s: %w", config.AgentsRCFile, loadErr)
		}
		rc = config.MergeGenerateAgentsRC(existing, rc, config.MergeGenerateOptions{Force: opts.forceGenerate})
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("accessing %s: %w", config.AgentsRCFile, statErr)
	}

	if Flags.DryRun {
		ui.DryRun(fmt.Sprintf("Would write %s with:", config.AgentsRCFile))
		ui.DryRun(fmt.Sprintf("  project:  %s", rc.Project))
		ui.DryRun(fmt.Sprintf("  sources:  %d entries", len(rc.Sources)))
		ui.DryRun(fmt.Sprintf("  skills:   %v", rc.Skills))
		ui.DryRun(fmt.Sprintf("  rules:    %v", rc.Rules))
		ui.DryRun(fmt.Sprintf("  agents:   %v", rc.Agents))
		ui.DryRun(fmt.Sprintf("  hooks:    %s", describeStringsOrBool(rc.Hooks)))
		ui.DryRun(fmt.Sprintf("  mcp:      %s", describeStringsOrBool(rc.MCP)))
		ui.DryRun(fmt.Sprintf("  settings: %s", describeOptionalBool(rc.Settings)))
		return nil
	}

	if err := rc.Save(projectPath); err != nil {
		return fmt.Errorf("writing %s: %w", config.AgentsRCFile, err)
	}

	ui.Success("Generated " + config.AgentsRCFile)
	fmt.Fprintf(os.Stdout, "  %sSkills: %d, Rules: %d, Agents: %d%s\n",
		ui.Dim, len(rc.Skills), len(rc.Rules), len(rc.Agents), ui.Reset)
	fmt.Fprintln(os.Stdout)
	fmt.Fprintln(os.Stdout, "Next steps:")
	fmt.Fprintf(os.Stdout, "  1. Review:  cat %s\n", config.AgentsRCFile)
	fmt.Fprintf(os.Stdout, "  2. Commit:  git add %s && git commit -m 'Add da manifest'\n", config.AgentsRCFile)
	fmt.Fprintln(os.Stdout, "  3. Others:  da install   (after cloning)")
	return nil
}

// describeStringsOrBool renders an optional hooks/mcp declaration for the
// --dry-run preview. Those keys are name-selection lists now (D12/D13), so the
// preview has four materially different realities to keep apart:
//
//   - ABSENT (nil pointer): the key will be omitted from the manifest and the
//     answer comes from the layer stack.
//   - A DECLARED list: the names and `!name`/`!*` tokens this manifest
//     contributes to the merge — the only form that can activate the filter.
//   - A DECLARED but EMPTY list: a real declaration that contributes nothing,
//     which D12 defines as equivalent to absent (an empty list never masks and
//     never activates the filter; `!*` is how you select nothing).
//   - The RETIRED bool form (Names == nil alongside All): still parsed and
//     round-tripped so an untouched manifest is never silently rewritten, but
//     no longer consumed — D16 resolves it as absent.
//
// Collapsing any pair of those would leave a user reviewing
// `da install --generate --dry-run` unable to tell which one they are about to
// get — the retired `false` in particular looks like a mask and is not one.
func describeStringsOrBool(s *config.StringsOrBool) string {
	switch {
	case s == nil:
		return "(absent — inherited from config layers)"
	case s.Names == nil:
		return fmt.Sprintf("%v (retired bool form — ignored, resolves as absent)", s.All)
	case len(s.Names) == 0:
		return "[] (empty selection list — equivalent to absent)"
	default:
		return fmt.Sprintf("%v (selection list)", s.Names)
	}
}

// describeOptionalBool renders `settings`, which stayed a plain scalar knob
// rather than becoming a selection list. Absent must still be rendered
// distinctly from an explicit false: only the latter wins the layer merge.
func describeOptionalBool(b *bool) string {
	if b == nil {
		return "(absent — inherited from config layers)"
	}
	return fmt.Sprintf("%v", *b)
}

// ─── source resolution ───────────────────────────────────────────────────────

// resolveSources resolves each source to a local root directory.
func resolveSources(sources []config.Source, deps InstallDeps) ([]string, error) {
	var resolved []string
	var firstErr error

	for _, src := range sources {
		root, err := resolveSourceRoot(src, deps)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if root == "" {
			continue
		}
		resolved = append(resolved, root)
	}
	return resolved, firstErr
}

func resolveSourceRoot(src config.Source, deps InstallDeps) (string, error) {
	switch src.Type {
	case "local":
		root := config.AgentsHome()
		if src.Path != "" {
			root = config.ExpandPath(src.Path)
		}
		ui.Bullet("ok", "Local source: "+config.DisplayPath(root))
		return root, nil
	case "git":
		if src.URL == "" {
			ui.Bullet("warn", "Git source missing 'url' — skipping")
			return "", nil
		}
		cacheDir, err := fetchGitSource(src.URL, src.Ref, deps)
		if err != nil {
			ui.Bullet("warn", fmt.Sprintf("Failed to fetch %s — skipping", src.URL))
			return "", err
		}
		ui.Bullet("ok", "Git source: "+src.URL)
		return cacheDir, nil
	default:
		// `http` and `oci` are legitimate CONFIG-LAYER source kinds (§15 D13):
		// a layer can declare one purely to fetch a nested layer, and since the
		// source plan now surfaces inherited declarations, install SEES those
		// for the first time. They resolve to a fetched blob, not to a resource
		// tree, so there is no root to search — but that is a declaration
		// install cannot use, NOT a broken install, so it must not fail the run
		// (and must not fail `--strict`, which is about unresolved RESOURCES).
		//
		// It is still named explicitly, with the source's identity, because a
		// silently ignored root is exactly how an inherited skill turns into an
		// unexplained "not found in any source". If a resource really did live
		// behind it, the resource lookup fails next with an actionable message.
		ui.Bullet("warn", fmt.Sprintf("Source %s (type '%s') cannot supply project resources — skipping", describeSourceIdentity(src), src.Type))
		return "", nil
	}
}

// describeSourceIdentity renders the most identifying thing a source declares,
// so a skip line points at a specific declaration rather than just its kind.
func describeSourceIdentity(src config.Source) string {
	switch {
	case src.ID != "":
		return "'" + src.ID + "'"
	case src.URL != "":
		return src.URL
	case src.Path != "":
		return config.DisplayPath(src.Path)
	default:
		return "(unnamed)"
	}
}

// fetchGitSource clones or updates a git repository to the cache.
func fetchGitSource(url, ref string, deps InstallDeps) (string, error) {
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return "", fmt.Errorf("git not installed")
	}

	cacheDir := config.GitSourceCacheDir(url)
	if hasCachedGitSource(cacheDir) {
		if ShouldUseCachedGitSource(cacheDir, url) {
			return cacheDir, nil
		}
		if Flags.DryRun {
			ui.DryRun("git -C " + cacheDir + " pull")
			return cacheDir, nil
		}
		updateCachedGitSource(gitBin, cacheDir, url)
		return cacheDir, nil
	}

	if Flags.DryRun {
		ui.DryRun(gitCloneDryRunCommand(url, ref, cacheDir))
		return cacheDir, nil
	}
	return CloneGitSource(gitBin, url, ref, cacheDir, deps)
}

func hasCachedGitSource(cacheDir string) bool {
	_, err := os.Stat(filepath.Join(cacheDir, ".git"))
	return err == nil
}

// ShouldUseCachedGitSource is exported so the t03 shim in commands/install.go
// can forward to it. seams_test.go's verbose-info branch test reaches it
// through the lower-case wrapper in the shim.
func ShouldUseCachedGitSource(cacheDir, url string) bool {
	if Flags.Force {
		return false
	}
	lastFetch := filepath.Join(cacheDir, ".last-fetch")
	info, err := os.Stat(lastFetch)
	if err != nil || time.Since(info.ModTime()) >= time.Hour {
		return false
	}
	if Flags.Verbose {
		ui.Info("Using cached source (< 1h old): " + url)
	}
	return true
}

func updateCachedGitSource(gitBin, cacheDir, url string) {
	if Flags.Verbose {
		ui.Info("Updating cached source: " + url)
	}
	// "--" separator prevents an attacker-controlled remote/branch from being
	// parsed as a git flag (CVE-2017-1000117 class). git pull treats subsequent
	// positional args as <repository> <refspec>...
	cmd := exec.Command(gitBin, "-C", cacheDir, "pull", "-q", "--")
	if err := cmd.Run(); err != nil {
		ui.Bullet("warn", "Could not update cached source — using existing copy")
		return
	}
	touchLastFetch(cacheDir)
}

func gitCloneDryRunCommand(url, ref, cacheDir string) string {
	args := "git clone --depth 1"
	if ref != "" {
		args += " --branch " + ref
	}
	// "--" mirrors the real argv built by cloneGitSource so the dry-run
	// preview matches what would actually execute.
	return args + " -- " + url + " " + cacheDir
}

// CloneGitSource is exported so the t03 shim in commands/install.go can
// forward to it. seams_test.go's TestCloneGitSource_MkdirAllError reaches
// it through the lower-case wrapper in the shim.
func CloneGitSource(gitBin, url, ref, cacheDir string, deps InstallDeps) (string, error) {
	if Flags.Verbose {
		ui.Info("Cloning source: " + url)
	}
	if err := deps.MkdirAll(cacheDir, 0755); err != nil {
		return "", err
	}
	args := []string{"clone", "--depth", "1"}
	if ref != "" {
		args = append(args, "--branch", ref)
	}
	// "--" separator forces git to treat url/cacheDir as positionals, even if
	// url starts with "-" or "--upload-pack=…" (CVE-2017-1000117 class).
	args = append(args, "--", url, cacheDir)
	cmd := exec.Command(gitBin, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		os.RemoveAll(cacheDir)
		return "", fmt.Errorf("git clone failed: %s", string(out))
	}
	touchLastFetch(cacheDir)
	return cacheDir, nil
}

func touchLastFetch(cacheDir string) {
	f := filepath.Join(cacheDir, ".last-fetch")
	_ = os.WriteFile(f, []byte(time.Now().Format(time.RFC3339)), 0644)
}

// LinkResourceFromSources symlinks a resource from the first matching source
// into ~/.agents/{resourceType}/{project}/{name}/. Exported because the t03
// shim in commands/install.go forwards to it and seams_test.go reaches it
// through the shim.
func LinkResourceFromSources(resourceType, name, project string, sources []string, deps InstallDeps) error {
	destDir := filepath.Join(config.AgentsHome(), resourceType, project, name)
	markerFile := resourceMarkerFile(resourceType)
	candidate, srcRoot, found := firstResourceCandidate(resourceType, name, markerFile, project, sources)
	if !found {
		return fmt.Errorf("not found in any source")
	}

	if Flags.DryRun {
		ui.DryRun(fmt.Sprintf("link %s/%s → %s", resourceType, name, config.DisplayPath(candidate)))
		return nil
	}
	if shouldSkipLinkDestination(destDir) {
		return nil
	}
	if err := deps.MkdirAll(filepath.Dir(destDir), 0755); err != nil {
		return err
	}
	if err := deps.Symlink(candidate, destDir); err != nil {
		return fmt.Errorf("symlinking %s: %w", name, err)
	}
	if Flags.Verbose {
		ui.Bullet("ok", fmt.Sprintf("Linked %s/%s from %s", resourceType, name, config.DisplayPath(srcRoot)))
	}
	return nil
}

func resourceMarkerFile(resourceType string) string {
	switch resourceType {
	case "skills":
		return "SKILL.md"
	case "agents":
		return "AGENT.md"
	default:
		return ""
	}
}

func firstResourceCandidate(resourceType, name, markerFile, project string, sources []string) (string, string, bool) {
	for _, srcRoot := range sources {
		// Prefer project-scoped canonical dirs (~/.agents/skills/<project>/…), then global/.
		candidates := []string{
			filepath.Join(srcRoot, resourceType, project, name),
			filepath.Join(srcRoot, resourceType, "global", name),
		}
		for _, candidate := range candidates {
			if resourceCandidateIsValid(candidate, markerFile) {
				return candidate, srcRoot, true
			}
		}
	}
	return "", "", false
}

func resourceCandidateIsValid(candidate, markerFile string) bool {
	info, err := os.Stat(candidate)
	if err != nil || !info.IsDir() {
		return false
	}
	if markerFile == "" {
		return true
	}
	_, err = os.Stat(filepath.Join(candidate, markerFile))
	return err == nil
}

func shouldSkipLinkDestination(destDir string) bool {
	if _, err := os.Lstat(destDir); err != nil {
		return false
	}
	if !Flags.Force {
		return true
	}
	_ = os.RemoveAll(destDir)
	return false
}

// FindProjectByPath looks up the registered project name for a given path.
// Exported because the t03 shim in commands/install.go forwards to it and
// seams_test.go reaches it through the shim.
func FindProjectByPath(projectPath string, deps InstallDeps) string {
	cfg, err := deps.LoadConfig()
	if err != nil {
		return ""
	}
	for _, name := range cfg.ListProjects() {
		if cfg.GetProjectPath(name) == projectPath {
			return name
		}
	}
	return ""
}
