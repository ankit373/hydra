# Release pipeline

## Release Cycle

**[RELEASING.md](../../RELEASING.md) is the procedure.** In short:

- release-please keeps one open release PR (`autorelease: pending`) on `main`, updated on every
  merge. It holds the CHANGELOG, the manifest bump and the docs version pins
  (`extra-files` in `release-please-config.json`).
- Nothing releases until the maintainer **approves that PR**. Mergify then queues it; no bot
  approves it. `release:hold` or `release:blocked` on it keeps it out of the queue.
- Merging it tags `vX.Y.Z`, and release-please.yml fans the release out through publish.yml.
- An RC, when a release needs one: `gh workflow run rc.yml -f sha=<commit on main>`.
- Never set `release-as` in `release-please-config.json`, it is sticky. To force a version, land
  an empty `chore:` commit with a `Release-As: X.Y.Z` footer in its PR body.

Until release-please runs with an App token, its PR gets no CI by itself (events made with
`GITHUB_TOKEN` start no workflow). Close and reopen the PR to start CI on it.

**Verify after a release**, a green `Release Please` run does not mean a release:

```bash
gh run list --branch main --workflow "Release Please" --limit 1   # must be success
git ls-remote --tags origin | grep "v1.8.0$"                      # the tag exists
gh release view v1.8.0 --json assets --jq '.assets|length'        # CLI + desktop assets
```

Never create a release tag by hand: a manual tag leaves `.release-please-manifest.json` behind
at the old version, and the next release is computed off the wrong base (#215).

### Release channels

| Channel | Built from | Tag pattern | Install |
|---|---|---|---|
| **stable** | `main` (tagged by release-please) | `v1.2.0` | `brew trust ankit373/hydra && brew install ankit373/hydra/hyctl` |
| **RC** | a commit on `main`, by hand | `v1.2.0-rc.1` | GitHub pre-release |
| **edge** | every merge to `main` | `edge` (overwritten) | GitHub pre-release |

### Version bump rules (CRITICAL)
- **Only `main` ever gets a semver tag**, release-please enforces this
- RC and edge are pre-release tags only, no semver bump
- Never manually bump version numbers, release-please reads conventional commits
- `BREAKING CHANGE:` in commit body → major bump; `feat:` → minor; `fix:`/`perf:` → patch

## Versioning Rules (SemVer)

```
v{MAJOR}.{MINOR}.{PATCH}

MAJOR, breaking CLI interface change (rare, needs migration guide in PR)
MINOR, new subcommand, new feature, new model support
PATCH, bug fix, security patch, dependency update
```

Current version is tracked in `.release-please-manifest.json`.
**Never edit version numbers manually**, release-please handles all bumps.

## Files Involved in the Release Pipeline

```
.goreleaser.yaml              ← build matrix, archives, homebrew tap config
release-please-config.json    ← release-please behaviour
.release-please-manifest.json ← last released version. release-please reads THIS, not tags,
                                to compute the next bump, if it drifts from the newest tag,
                                the next release is computed off the wrong base (#215).
CHANGELOG.md                  ← release-please prepends each release; the pre-1.0 tail is a
                                hand-written historical record. Do not edit the generated part.
internal/build/build.go       ← version vars set by ldflags at build time
internal/update/update.go     ← startup update checker (24h cache)
internal/update/install.go    ← verified install for `hyctl upgrade` and the desktop app (checksum, gh provenance)
.github/workflows/release.yml ← fires on a hand-pushed vX.Y.Z tag → publish.yml
.github/workflows/edge.yml    ← fires on main push → edge build
.github/workflows/rc.yml      ← run by hand from a commit on main (`-f sha=`), or on a release/vX.Y.Z
                                push (not a carry branch) → RC pre-release. Both build from a
                                branch, so they must tag HEAD themselves, see below.
.github/workflows/publish.yml ← fans a release out to brew/npm/pip. Its publishing jobs (and
                                edge.yml's) run in the `release` environment. npm and PyPI
                                publish by OIDC trusted publishing with provenance; NPM_TOKEN and
                                PYPI_API_TOKEN are a fallback until those publishers are set.
                                Callers pass secrets by name, never `secrets: inherit`.
.github/workflows/scorecard.yml ← OpenSSF Scorecard on main pushes and weekly, published.
.github/workflows/gosec.yml   ← gosec SARIF to code scanning on main pushes and weekly; never fails.
                                Every action is pinned to a commit (.github/zizmor.yml), and
                                checkouts keep no credential unless the job pushes with it.
                                All three pin GoReleaser to an exact version, guarded by
                                cmd/hydra/prerelease_naming_test.go. `latest` means upstream
                                picks what builds the release: 2.17.1 and 2.18.1 disagree on
                                whether a missing tag is fatal, which is #821's 24 dead edge
                                builds, and that was a minor bump inside v2, so `~> v2` is no
                                protection either. Bumping the pin is deliberate; Dependabot
                                does not track an action input (#881).
.github/workflows/release-please.yml ← fires on main push → release PR, then fans out to
                                       publish.yml once that PR merges. It reads
                                       release-please-config.json; it must not set
                                       `release-type`, which makes the action ignore the file.
.github/workflows/close-shipped-issues.yml ← backfill only, run by hand. Closes the issues a
                                       develop-era release shipped, read back from "Closes #n"
                                       in each PR body (#217). Its resolver is
                                       close_shipped_issues.py beside it, and the lineage it
                                       reads comes from shipped_lineage.sh, tested by
                                       cmd/hydra/shipped_lineage_test.go (#1140).
```

**A prerelease channel has to create the tag it names.** edge.yml and rc.yml build from a branch,
so they invent a version and hand it to GoReleaser as `GORELEASER_CURRENT_TAG`. GoReleaser reads
that tag's contents, and `--skip=validate` does not bypass that read, so naming a tag that does not
exist fails the build in 0s on `couldn't get tag contents`. Both now tag HEAD before the build,
local to the runner and never pushed, annotated with an explicit tagger because a runner has no git
identity of its own. Every edge build failed this way from #761 until #822 and nobody saw it, since
edge and RC gate no PR and nothing else reports them; `cmd/hydra/prerelease_naming_test.go` is what
fails at PR time now instead (#793, #821).
