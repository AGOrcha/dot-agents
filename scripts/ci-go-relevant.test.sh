#!/usr/bin/env bash
# Self-test for scripts/ci-go-relevant.sh — drives the REAL decision logic of
# the production script against a REAL throwaway git repository, so the parts
# that only exist in git (merge-base selection, rename reporting, deletions,
# an empty diff, a broken revision) are exercised, not mocked.
#
# Each case builds a branch off the fixture's base commit, applies a change
# set, and asserts the script's stdout verdict:
#   true  = run the Go jobs (test / crg-parity-gate / release-packaging)
#   false = the change set cannot affect them
#
# Run: bash scripts/ci-go-relevant.test.sh
set -uo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="${here}/ci-go-relevant.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT

repo="${tmp}/repo"
mkdir -p "${repo}"
cd "${repo}" || exit 1
git init --quiet -b master .
git config user.email ci@example.com
git config user.name CI
git config commit.gpgsign false

seed() { # seed <path> [content]
  local path="$1"
  local content="${2:-seed}"
  mkdir -p "$(dirname "${path}")"
  printf '%s\n' "${content}" >"${path}"
}

# Base commit: a repo shaped like dot-agents (Go + the allowlisted trees).
seed commands/config/sync.go "package config"
seed go.mod "module example.com/fixture"
seed docs/CONFIG.md
seed docs/web/src/pages/index.astro
seed web/dashboard/src/App.tsx
seed obs/src/worker.ts
seed infra/cloudflare/main.tf
seed packaging/homebrew/da.rb
seed CHANGELOG.md
seed README.md
seed schemas/plugin.schema.json
seed scripts/verify.sh
seed .agents/workflow/specs/s1/design.md
seed research/articles/a.md
seed .github/workflows/test.yml
git add -A
git commit --quiet -m base
base_sha="$(git rev-parse HEAD)"

pass=0
fail=0

record() { # record <name> <got> <want>
  local name="$1" got="$2" want="$3"
  if [[ "${got}" == "${want}" ]]; then
    pass=$((pass + 1))
    printf 'ok   %-46s go=%s\n' "${name}" "${got}"
  else
    fail=$((fail + 1))
    printf 'FAIL %-46s go=%s want %s\n' "${name}" "${got}" "${want}"
  fi
}

commit_all() {
  local message="${1:-change}"
  git add -A
  git commit --quiet --allow-empty -m "${message}"
}

# check <name> <want-verdict> <change-fn> [args...]
# Runs the change function on a fresh branch off base_sha, then asserts the
# verdict the script prints for (base_sha, branch head).
check() {
  local name="$1" want="$2"
  shift 2
  local -a change=("$@")
  git checkout --quiet -B "case-${pass}-${fail}" "${base_sha}"
  "${change[@]}"
  local got
  got="$("${script}" "${base_sha}" "$(git rev-parse HEAD)" 2>/dev/null)"
  record "${name}" "${got}" "${want}"
}

edit() { # edit <path>...
  local -a paths=("$@")
  local path
  for path in "${paths[@]}"; do
    seed "${path}" "changed-${RANDOM}"
  done
  commit_all "edit ${paths[*]}"
}

check "docs-only"                 false edit docs/CONFIG.md
check "docs site (docs/web)"      false edit docs/web/src/pages/index.astro
check "web/dashboard-only"        false edit web/dashboard/src/App.tsx
check "obs-only"                  false edit obs/src/worker.ts
check "infra-only"                false edit infra/cloudflare/main.tf
check "packaging-only"            false edit packaging/homebrew/da.rb
check "CHANGELOG-only"            false edit CHANGELOG.md
check "docs + web + obs"          false edit docs/CONFIG.md web/dashboard/src/App.tsx obs/src/worker.ts
check "mixed docs + Go"           true  edit docs/CONFIG.md commands/config/sync.go
check "go.mod-only"               true  edit go.mod
check "embedded asset (schemas/)" true  edit schemas/plugin.schema.json
check "scripts/"                  true  edit scripts/verify.sh
check "the workflow itself"       true  edit .github/workflows/test.yml
check "the detection script"      true  edit scripts/ci-go-relevant.sh
check ".agents/ (real-corpus)"    true  edit .agents/workflow/specs/s1/design.md
check "research/ (real-corpus)"   true  edit research/articles/a.md
check "README (ships in archive)" true  edit README.md

add_new() { # a path nobody has classified yet
  local path="$1"
  seed "${path}"
  commit_all "add ${path}"
}
check "unknown new top-level path" true add_new newthing/data.json
check "new docs file"              false add_new docs/NEW.md
check "docs path with a space"     false add_new "docs/a file.md"

rename_path() { # rename_path <from> <to>
  local from="$1" to="$2"
  mkdir -p "$(dirname "${to}")"
  git mv "${from}" "${to}"
  commit_all "rename ${from} -> ${to}"
}
check "rename Go -> docs"       true  rename_path commands/config/sync.go docs/sync.go.md
check "rename docs -> docs"     false rename_path docs/CONFIG.md docs/CONFIG2.md

delete_path() {
  local path="$1"
  git rm --quiet "${path}"
  commit_all "delete ${path}"
}
check "deletion of a Go file"   true  delete_path commands/config/sync.go
check "deletion of a docs file" false delete_path docs/CONFIG.md

check "empty diff"              true  commit_all "empty"

# Merge base, not base tip: master gains a Go commit AFTER this branch forked.
# Diffing against the tip would see that Go file and wrongly force a full run.
merge_base_case() {
  local branch
  branch="$(git rev-parse --abbrev-ref HEAD)"
  git checkout --quiet master
  seed internal/unrelated/after.go "package unrelated"
  commit_all "master moves on"
  local tip
  tip="$(git rev-parse HEAD)"
  git checkout --quiet "${branch}"
  seed docs/CONFIG.md "docs only"
  commit_all "docs on the PR branch"
  local got
  got="$("${script}" "${tip}" "$(git rev-parse HEAD)" 2>/dev/null)"
  record "diff is against the merge base" "${got}" false
}
git checkout --quiet -B merge-base-case "${base_sha}"
merge_base_case

# Failure modes: every one of them must fall back to the full suite, and the
# script must still exit 0 so the caller reads a verdict rather than an error.
assert_verdict() { # assert_verdict <name> <want> [script args...]
  local name="$1" want="$2"
  shift 2
  local -a args=("$@")
  local got rc
  got="$("${script}" "${args[@]}" 2>/dev/null)"
  rc=$?
  if [[ ${rc} -ne 0 ]]; then
    fail=$((fail + 1))
    printf 'FAIL %-46s exit=%s want 0\n' "${name}" "${rc}"
    return
  fi
  record "${name}" "${got}" "${want}"
}

assert_verdict "failed diff (unknown head sha)" true "${base_sha}" 0000000000000000000000000000000000000000
assert_verdict "failed diff (unknown base sha)" true 0000000000000000000000000000000000000000 "${base_sha}"
assert_verdict "no arguments"                   true
assert_verdict "one argument"                   true "${base_sha}"

# Unrelated histories have no merge base at all.
git checkout --quiet --orphan orphan-case
git rm --quiet -rf .
seed docs/ORPHAN.md
commit_all "orphan"
assert_verdict "no common merge base" true "${base_sha}" "$(git rev-parse HEAD)"

printf '\n%s passed, %s failed\n' "${pass}" "${fail}"
[[ ${fail} -eq 0 ]]
