# The docs site

## Docs Site, Keep These Files in Sync (MANDATORY)

The GitHub Pages site at `hydra.uvansa.com` serves static files from `docs/`. Several of these are **manually maintained**, they do not update themselves. Whenever a relevant change lands, update all affected files in the same commit or PR.

```
docs/index.html    ← landing page (features, stats, CLI tab, cost table)
docs/llms.txt      ← AI context file (ChatGPT/Claude/Perplexity read this)
docs/pricing.md    ← machine-readable pricing for AI agents
docs/sitemap.xml   ← lastmod date + any new public URLs
docs/robots.txt    ← AI crawler rules (only change if bot policy changes)
```

`docs/demo/` holds the README's demo GIF and what it is recorded from (`ground.tape`, the fixtures).
Re-record it with `vhs docs/demo/ground.tape` when `oracle ground` output changes; `TestDemo_*` fails first.
`social.tape` there builds `docs/social-preview.png`, the `og:image` card; rebuild it with the GIF.

`docs/releases/` is generated, never edited: `python3 docs/releases/generate.py` builds one page
per release, the index, `feed.xml` and the sitemap's `RELEASE-URLS` block from `CHANGELOG.md`,
`docs/releases/data/vX.Y.Z.json` (what GitHub knows: PR authors, linked issues, `## Upgrade notes`
sections and `BREAKING CHANGE:` footers from PR bodies, release files and digests, provenance,
published advisories; refresh with `generate.py fetch vX.Y.Z`) and an optional hand-written
`docs/releases/notes/vX.Y.Z.md` (`## Summary`, `## Highlights`, `## Upgrade notes`, `## Security`).
Without notes a page says its summary was generated and invents nothing. The CI step `Release
pages up to date` runs `generate.py --check`, and `cmd/hydra/docs_releases_test.go` fails when a
CHANGELOG release has no page or the newest page is not the manifest's version. Release pages use
`docs/assets/docs.css`, the layout they share with `docs.html`, plus `releases.css`.

### What triggers an update

| Change | Files to update |
|---|---|
| New CLI subcommand (`hyctl foo`) | `index.html` (CLI tab), `llms.txt` (What It Does) |
| New feature shipped | `index.html` (What's New section), `llms.txt` |
| Version bump (e.g. 1.0 → 1.1) | `index.html` (badge, structured data), `llms.txt`, `sitemap.xml` lastmod, **`app.html` download links** |
| New desktop build target | `app.html` download table, `README.md` platform table, `llms.txt` platform support |
| Pricing change (model rates) | `pricing.md`, cost comparison table in `index.html`, `llms.txt` |
| New public page or anchor | `sitemap.xml` |
| New release | nothing by hand: `release-please.yml` renders `docs/releases/` onto the release PR, and `release-notes.yml` adds the files, provenance and published advisories after publish through a `bot/release-notes` PR. For a minor or major, land `docs/releases/notes/vX.Y.Z.md` first |
| A change users must act on when they upgrade | the PR body's `## Upgrade notes` section (the template has one); the release page copies it |
| AI crawler policy change | `robots.txt` |

### Where each topic lives

One home per topic; the README keeps a short paragraph and links to it (#1796).

| Topic | Home |
|---|---|
| What Hydra is, what people use it for, how it checks, install, platform table, quick start | `README.md` |
| Every command, configuration, adding a model, serve, TUI, desktop app, security, egress, PII | `docs/docs.html` (one section each, linked from the README by anchor) |
| The math and the measured numbers | `docs/first-principles.html` (`#numbers` for the numbers) |
| Comparison with other gateways, landing numbers | `docs/index.html` (`#compare`, `#numbers`) |
| Package layout | `docs/dev/package-map.md` |
| Roadmap | GitHub milestones (the project board is private) |

A user-visible change updates its home, plus the README only if its short paragraph is now wrong.
`TestReadme_SiteLinksResolve` fails when a README link to the site names a missing page or anchor.

### Styling and the accessibility check
- Every page links `docs/assets/tokens.css` (generated) then `docs/assets/site.css`, the one shared
  stylesheet: header with its phone menu, footer, buttons, code blocks, focus ring, skip link.
  `docs/assets/site.js` runs the menu and copy buttons, and `Hydra.loop()` runs a canvas only while it
  is on screen. A page's own `<style>` holds only what is that page's alone.
- No colour or font-size literals: `cmd/hydra/docs_tokens_test.go` fails on a hex or `rgb()` colour
  and on a px font size inside the scale. Use `var(--hy-…)`, or `Hydra.color('role')` in script.
- `cd docs-check && npm ci && npx playwright install chromium && npx playwright test` runs axe on
  every page at phone and desktop width, plus overflow, 12px-floor and console-error checks (CI job
  `Website accessibility`). Both it and the Go guards find pages by globbing `docs/`.

### Rules
- `llms.txt` must always reflect what `hyctl --help` and `hyctl stats` actually do, no aspirational features
- `pricing.md` costs must match `hyctl pricing list` live output, never hardcode stale rates without noting the date
- `sitemap.xml` `lastmod` must be updated whenever `index.html` changes
- `app.html`'s direct download links are **version-pinned by necessity**, desktop asset names embed
  their version, so GitHub's `/releases/latest/download/` shortcut cannot address them. release-please
  bumps them in its release PR, through `extra-files` and the `x-release-please-start-version` /
  `x-release-please-end` comments around them; the `install-app.sh` command beside them resolves the
  newest tag at runtime and never goes stale, which is why it is the primary path on the page.
  **`cmd/hydra/docs_version_test.go` now fails the build when they drift**, so a missed bump is red
  rather than a 404 someone finds later. It checks three things: every version reference in
  `app.html`, `index.html` and `README.md` names one version; that version matches
  `.release-please-manifest.json`; and each asset URL's tag matches the version inside its filename.
  release-please's updater replaces only the **first** version on a line, so an asset URL is split
  after its tag, and every pinned version must sit between the markers.
  `TestReleasePlease_BumpsEveryDocsVersionPin` replays that bump and fails if one would be missed.
- Do not add features to `llms.txt` that haven't shipped to `main` yet
