# Workflow: issue, branch, PR, merge

> **Golden rule**: No code without a GitHub issue. No branch without an issue number.
> **No merge without green CI**, every check `SUCCESS`, see Step 5.
> Follow it for every change.

## Branching Strategy

Trunk-based: everything merges into `main` through the Mergify queue, in small PRs.

```
main                ← the trunk. NEVER pushed directly. Every PR lands here. Edge builds fire here.
  ↑ squash PR (Mergify queue)
feature/#{n}-slug   ← short-lived. Always branch from main.
fix/#{n}-slug
chore/#{n}-slug
hotfix/#{n}-slug

release/vX.Y        ← only to patch an old release when main cannot ship yet (RELEASING.md).
```

`develop` is retired. It stays, locked, until no open PR targets it, then it is deleted;
`archive/develop-final` keeps its history.

### Branch rules (hard rules, no exceptions)

| Branch | Who pushes | Version bump? | CI publishes |
|---|---|---|---|
| `main` | the merge queue only | **YES**, when the release PR merges | edge pre-release on every merge; stable release + Homebrew/npm/PyPI from the release PR |
| `release-please--*` | release-please | no | nothing (its PR is the release) |
| `feature/*` `fix/*` `chore/*` `hotfix/*` | you | no | nothing |
| `release/vX.Y` | the maintainer, rarely | no | nothing by itself (RELEASING.md) |

**Installers are live on merge.** `install.sh`, `install.ps1` and `install-app.sh` are served
from `main` to every `curl | sh` user the moment a PR merges. A change to them must work with
the latest *published* release, not just with what is on main. `hyctl upgrade` and the desktop
app never run them: they download and verify the release in Go (`internal/update/install.go`).

## Issue Hygiene (MANDATORY)

Every issue must be:
1. **Linked to its branch**, GitHub auto-links when branch name contains the issue number (`feature/54-hydra-stats` links to #54)
2. **Linked to its PR**, PR body must contain `Closes #<issue>` so the PR shows on the issue
3. **Closed when its PR merges into `main`**, by GitHub, from `Closes #n` in the PR body

### Link a branch to an issue (GitHub auto-detection)
GitHub automatically links a branch to an issue when the branch name contains the issue number.
**Always name branches `feature/#{n}-slug`, `fix/#{n}-slug` etc.**, this is what creates the link.

To verify the link is showing on the issue:
```bash
gh issue view 54 --json linkedBranches
```

### Link a PR to an issue
Always include `Closes #<n>` in the PR body.

PRs target `main`, the default branch, so GitHub closes the issue when the PR merges. A PR body
without the keyword is an issue that stays open; the merge queue will not take it (the
"Closes keyword" merge protection).

Issues from the develop era that are still open after their release can be swept by hand:

```bash
gh workflow run close-shipped-issues.yml -f tag=v1.7.0 -f dry_run=true   # what would close
gh workflow run close-shipped-issues.yml -f tag=v1.7.0                   # close it
```

Re-running is safe: it only ever closes issues that are open, and never reopens anything.
No release runs it any more: on main its lineage walk would cover every PR ever merged.

## Step 1, Create a GitHub Issue FIRST

Before touching any code, create an issue:

```bash
# Feature
ISSUE_URL=$(gh issue create \
  --title "feat: <short description>" \
  --body "## Problem\n\n## Solution\n\n## Acceptance Criteria\n- [ ] " \
  --label "enhancement" \
  --assignee "@me")
ISSUE=$(echo "$ISSUE_URL" | grep -oE '[0-9]+$')

# Bug
ISSUE_URL=$(gh issue create \
  --title "fix: <short description>" \
  --body "## Steps to Reproduce\n\n## Expected\n\n## Actual\n\n## Fix" \
  --label "bug" \
  --assignee "@me")
ISSUE=$(echo "$ISSUE_URL" | grep -oE '[0-9]+$')
```

## Step 2, Create a Branch (from main)

Branch naming is strict, always include the issue number:

| Type | Pattern | Example |
|---|---|---|
| Feature | `feature/#{issue}-short-desc` | `feature/43-hydra-stats` |
| Bug fix | `fix/#{issue}-short-desc` | `fix/44-version-crash` |
| Hotfix (urgent) | `hotfix/#{issue}-short-desc` | `hotfix/45-nil-panic` |
| Chore / deps | `chore/#{issue}-short-desc` | `chore/46-bump-bubbletea` |

```bash
# Every branch starts from main
git checkout main && git pull origin main
git checkout -b feature/43-hydra-stats
```

## Step 3, Conventional Commits (required)

Every commit must follow the conventional commit spec.
**This drives automatic changelog generation and version bumps.**

| Prefix | Effect | Example |
|---|---|---|
| `feat:` | minor version bump | `feat: add hyctl stats subcommand` |
| `fix:` | patch bump | `fix: nil panic in dispatch on empty prompt` |
| `feat!:` or `BREAKING CHANGE:` in body | major bump | `feat!: rename --tier to --level` |
| `perf:` | patch bump | `perf: cache probe results for 60s` |
| `refactor:` | no bump | `refactor: extract dispatch logic` |
| `chore(deps):` | no bump | `chore(deps): bump bubbletea v0.28` |
| `docs:`, `test:`, `ci:`, `style:` | no bump, hidden in changelog |, |

```bash
git commit -m "feat(dispatch): add --dry-run flag to preview routing decisions"
git commit -m "fix(update): skip check when HYDRA_NO_UPDATE_CHECK is set"
git commit -m "chore(deps): bump golang.org/x/sys to v0.25.0"
```

## Step 4, Open a Pull Request → Link to Issue

```bash
gh pr create \
  --title "feat(stats): hyctl stats, cost breakdown by model/tier/day" \
  --body "$(cat <<'EOF'
## Summary
- Adds `hyctl stats` subcommand
- Reads cost.jsonl, groups by model / tier / day
- Outputs table with totals

## Changes
- `internal/stats/stats.go`, new package
- `cmd/hydra/main.go`, wire cmdStats()

Closes #43
EOF
)" \
  --base main \
  --draft=false
```

**PR rules:**
- Title must be a valid conventional commit (e.g. `feat(scope): description`)
- Body must contain `Closes #<issue>`. GitHub closes the issue when the PR merges into `main`.
- Every PR targets `main`. The body becomes the squash commit body, which release-please reads:
  a `BREAKING CHANGE:` or `Release-As:` line in it changes the next version (RELEASING.md).
- Every author signs the [CLA](../../CLA.md) once, through CLA Assistant on their first PR. The
  `license/cla` status gates the queue; there is no checkbox. `CONTRIBUTORS.md` is a thank-you
  list, not a gate. CI on a fork PR waits for the signature (`cla-approve-runs.yml`).

## Step 5, Review & Merge

### 🚨 Never merge unless CI is green. No exceptions.

**Every check `SUCCESS`, verified immediately before the merge.** This is a hard rule, not a
preference, and it is the first thing to check on every PR.

"Not green" is mostly not "red", which is what makes this easy to get wrong:

| State | Green? |
|---|---|
| every check `SUCCESS` | ✅ the only case you may merge |
| `PENDING` / `QUEUED` / `IN_PROGRESS` | ❌ an unfinished check is not a passing one |
| a green *subset* | ❌ 8 of 13 pass in under a minute while the three Go legs and the coverage gate still run, and the coverage gate is the one that catches things |
| `mergeStateStatus: BLOCKED` | ❌ the API saying not yet |
| any `FAILURE` | ❌ |

```bash
gh pr checks <n> --json state -q '[.[].state] | unique | join(",")'   # must print exactly SUCCESS
gh pr view <n> --json mergeable,mergeStateStatus                       # MERGEABLE + CLEAN
gh pr merge <n> --squash
```

**Never `--admin`**, and never `--auto` as a way of not looking. A red run that is not your
change's fault, a stale base is the usual cause, is fixed by rebasing on `main` and re-running,
never by merging around it: #790's red coverage gate was an old base, and a rebase cleared it.
A stuck or flaky check is something to report and ask about, not to decide does not count.

Do not poll with `gh pr checks --watch`; a short background poll loop costs far less.

### The rest

- PRs land through the Mergify queue: label `ready`, or the maintainer comments `@mergifyio queue`
- PRs to `main` need CI green; release-please's PR also needs the maintainer's approval
- A docs-only PR into `main` (only `docs/`, `*.md` or `registry/*.yaml`) runs Go on Linux and the
  cheap checks; the desktop, cross-compile and release jobs still report success but build
  nothing (`changes` job, `scripts/ci-scope.sh`). The merge queue and other base branches run everything
- A PR into `main` has no macOS checks: they run in the merge queue, which requires them before it
  merges (`scripts/ci-macos.sh`). A macOS-only failure shows up there, and Mergify takes the PR out of the queue
- Mutation testing (`mutation.yml`) is report-only and not required: on a PR it mutates the changed
  lines and lists the survivors in the job summary. Before pushing a test, run
  `scripts/mutation.sh --diff origin/main` and kill what survives (CONTRIBUTING.md, "Mutation testing")
- Merge strategy: **Squash and merge** everywhere, clean linear history
- Never force-push to `release/*` or `main`

## Quick Start, Full Flow in One Go

```bash
# 1. Create the issue
ISSUE_URL=$(gh issue create --title "feat: hyctl stats" --label enhancement --assignee "@me" \
  --body "Add cost stats subcommand")
ISSUE=$(echo "$ISSUE_URL" | grep -oE '[0-9]+$')

# 2. Create the branch
git checkout main && git pull origin main
git checkout -b feature/${ISSUE}-hydra-stats

# 3. Write code, commit with conventional message
git add internal/stats/ cmd/hydra/main.go
git commit -m "feat(stats): add hyctl stats subcommand (#${ISSUE})"

# 4. Push and open the PR
git push -u origin HEAD
gh pr create --title "feat(stats): add hyctl stats subcommand" \
  --body "Closes #${ISSUE}" --base main

# 5. After merge, GitHub closes the issue from "Closes #n".
#    Check it did:
gh issue view ${ISSUE} --json state
```
