#!/usr/bin/env bash
# ci-go-relevant.sh — decide whether a pull request's change set can affect the
# Go lanes of .github/workflows/test.yml (`test`, `crg-parity-gate`,
# `release-packaging`).
#
# Usage: ci-go-relevant.sh <base-sha> <head-sha>
#   Prints "true" (run the Go jobs) or "false" (they cannot be affected) on
#   stdout; the reason goes to stderr. Exit status is always 0 — the decision
#   is the output, and every failure mode decides "true".
#
# THE RULE IS AN ALLOWLIST, never "no *.go file changed". Go builds and tests
# in this repo consume far more than *.go:
#   * go.mod / go.sum                      — the module graph.
#   * schemas/, commands/workflow/static/, internal/scaffold/{home,hooks,
#     templates}/, internal/adapters/builtin/*/schema.yaml,
#     internal/dashboard/server/dist/      — //go:embed inputs.
#   * testdata/                            — the crg-parity corpus read by
#     internal/adapters/builtin/crg{,-bridge} and internal/graphstore.
#   * .agents/                             — real-corpus tests read it:
#     commands/kg/real_corpus_e2e_test.go (.agents/workflow/specs),
#     internal/adapters/builtin/sdd-register (.agents/workflow),
#     internal/adapters/sdk/dogfood (.agents/sandbox/ttrpg-adapter),
#     commands/agents (.agents/history/.../TASKS.yaml).
#   * research/                            — commands/kg/real_corpus_e2e_test.go.
#   * scripts/                             — verify.sh, the coverage gates and
#     the .goreleaser build hooks (sign-macos.sh / sign-windows.sh).
#   * tools/                               — fsguard / execguard / importguard.
#   * .goreleaser.yaml, .agentsrc.json, README.md, LICENSE — README and LICENSE
#     are shipped inside every release archive (.goreleaser.yaml `archives.files`).
#   * .github/                             — including this workflow itself.
# So the allowlist below names only paths PROVEN not to feed any of that, and
# anything else — an unknown or brand-new top-level path, an empty change set,
# this script, the workflow that calls it, or any git failure — decides "true".
set -uo pipefail

# go_irrelevant: paths that cannot reach the Go build, the Go test suite or the
# release archive.
#   docs/      — documentation + the Astro site under docs/web (deploy-docs.yml);
#                no Go file or test reads it (the only docs/ strings in Go are
#                comments and temp-dir fixtures).
#   web/       — the dashboard SPA (vitest/Playwright). Go embeds
#                internal/dashboard/server/dist, a committed placeholder that no
#                release step rebuilds from web/, so web/ ships in nothing.
#   obs/       — the Cloudflare worker (node --test + c8).
#   infra/     — Terraform / Azure + Apple code-signing setup, no Go references.
#   packaging/ — Homebrew formula drafts; goreleaser emits casks to the tap repo
#                and never reads this directory.
#   CHANGELOG.md — release notes; not embedded, not archived, not read by tests.
# The dashboard/obs/Sonar half of `coverage-gate` still runs for these paths —
# only the Go jobs are skipped.
go_irrelevant() {
  local path="$1"
  case "${path}" in
  docs/* | web/* | obs/* | infra/* | packaging/* | CHANGELOG.md) return 0 ;;
  *) return 1 ;;
  esac
}

decide() { # decide <true|false> <reason>
  local verdict="$1" reason="$2"
  printf '%s\n' "${verdict}"
  printf 'ci-go-relevant: go=%s (%s)\n' "${verdict}" "${reason}" >&2
  exit 0
}

[[ $# -eq 2 ]] || decide true "expected <base-sha> <head-sha>, got $# argument(s)"

base_rev="$1"
head_rev="$2"

# A pull_request diff must be taken against the MERGE BASE: diffing against the
# base branch tip would attribute unrelated master commits to this PR.
merge_base="$(git merge-base "${base_rev}" "${head_rev}" 2>&1)" ||
  decide true "git merge-base ${base_rev} ${head_rev} failed: ${merge_base}"

diff_out="$(mktemp)" || decide true "mktemp failed"
trap 'rm -f "${diff_out}"' EXIT

# --no-renames: with rename detection on, moving a .go file to docs/ reports
# only the allowlisted destination and the Go deletion disappears. Listing both
# sides keeps the decision honest. -z keeps odd filenames intact.
git diff -z --no-renames --name-only "${merge_base}" "${head_rev}" >"${diff_out}" 2>/dev/null ||
  decide true "git diff ${merge_base}..${head_rev} failed"

total=0
relevant=0
while IFS= read -r -d '' changed; do
  [[ -n "${changed}" ]] || continue
  total=$((total + 1))
  if ! go_irrelevant "${changed}"; then
    relevant=$((relevant + 1))
    [[ ${relevant} -gt 10 ]] || printf 'ci-go-relevant: Go-relevant path: %s\n' "${changed}" >&2
  fi
done <"${diff_out}"

[[ ${total} -gt 0 ]] || decide true "empty change set"
[[ ${relevant} -eq 0 ]] || decide true "${relevant} of ${total} changed path(s) are Go-relevant"
decide false "all ${total} changed path(s) are on the Go-irrelevant allowlist"
