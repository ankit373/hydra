# Hydra, working on this repository

## What Hydra Is
A **vendor-neutral verified cascade gateway** (RFC 0001, `docs/rfc/0001-verified-cascade-gateway.md`),
shipped as one Go binary (`hyctl`) plus a desktop app. In plain words: **Hydra picks the model best
suited to each task, and can check the answer before you rely on it.** Checking happens only with
`--confidence`, with `hyctl edit`'s validator, or for a task type with a configured verifier where
that is supported; a failed check moves to another model only when a better-measured one exists
(ordinary fallback on a model *error* is separate and always on). Never write copy that says every
answer is checked. It is for a general
audience as well as developers: code is one task type among others (summarising, extracting,
drafting, reviewing), and no vendor is the product's identity.

Mechanically, it discovers every model it can reach (hosted APIs, local servers, CLI agents), ranks
each on its measured record per task type, and routes with automatic fallback, enforcing policy
(PII/local-only) and logging spend. Answers are checked against a target P(correct): per-source
calibration (`internal/trust`) + an optimal-stopping SPRT ensemble (`hyctl dispatch --confidence`),
verification oracles (`internal/oracle`), graph-aware routing for code (`internal/graph`), causal
handoffs between agents (`internal/handoff`), a context-entropy governor (`internal/entropy`) and a local MCP
accountability ledger (`internal/ledger`), all shipped, not roadmap. Not yet shipped: the RFC's
`quality`/`balanced`/`cost` objective; today an unpinned request goes to the lowest-cost model
measured competent at the task type, priced with that model's own cache hits over 14 days. See
the [package map](docs/dev/package-map.md).

**User-facing vocabulary (site, README, `docs/llms.txt`, desktop app, CLI help).** Use RFC 0001 §4,
never the retired framing:
- Never "Trust Control Plane", "provable trust", "One Cortex · Many Heads", unbenchmarked savings
  percentages ("70–85%", "73% cheaper"), "saved vs all-Claude" or any "all to one model" saving. Compare
  cost per passed answer, with its pass rate and interval, against the best single model on the
  user's own record, or show nothing.
- "heads" → "models" (expert text: "sources": models, CLI agents, verifiers); "cortex" → "main model";
  "tier N" → "routing level" (1 = most capable) where a number must still show, never sold as a
  concept, and dropped from default UI where the layout allows; "confidence" →
  "P(correct)" / "likely correct"; "trust" → "calibration" / "checked"; "domain" → "task type";
  "dispatch" (noun) → "request".
- Command names, flags, config keys and Go identifiers keep their names (`hyctl trust`, `--tier`,
  `--confidence`, `cortex =`, `provider.Head`); only prose changes.
- Plain, specific, sentence case, full sentences. Vendors appear only as examples among several.

Whatever model you drive Hydra with acts as the **orchestrator**; Antigravity (agy), API providers,
and Ollama are interchangeable **heads**. No single vendor is privileged, the whole point is
routing *across* providers (and *away* from expensive ones), so keep it provider-neutral.
Never do work yourself that belongs to a lower tier. Never escalate work to yourself that a cheaper head can handle.

---

## Where things are

| Look in | For |
|---|---|
| `cmd/hydra` | the `hyctl` CLI, one file per larger command, the rest in `main.go` |
| `cmd/hyverify` | the standalone verifier |
| `internal/dispatch` | the router: policy, model choice, run, fallback |
| `internal/executor`, `internal/provider`, `internal/probe` | running a model, finding one, the machine scan |
| `internal/trust`, `internal/swarm`, `internal/rank` | calibration and `--confidence`, fan-out, ranking |
| `internal/checks`, `internal/checkgen`, `internal/oracle`, `internal/ground` | `--check`, generated checks, verifiers, grounding |
| `internal/policy`, `internal/egress`, `internal/ledger`, `internal/security` | PII rules, what may leave the machine, the access record |
| `internal/cost`, `internal/pricing`, `internal/budget` | spend, prices, quota and context windows |
| `internal/runlog`, `internal/waterfall`, `internal/evalset` | run logs, `hyctl trace view`, the checked-example corpus |
| `internal/serve`, `internal/mcpserve` | the OpenAI-compatible server, the MCP server |
| `internal/editor`, `internal/workspace`, `internal/parallel` | `hyctl edit`, the write boundary, batches |
| `internal/tui`, `desktop/` | the terminal app, the desktop app (its own Go module, `desktop/api`) |
| `registry/` | routing, models, prices and policy YAML, embedded in the binary |
| `design/` | design tokens for the site, desktop app and TUI; never edit the generated files |
| `docs/` | the website; `docs/rfc/` holds the RFCs |
| `ci/`, `scripts/`, `.github/workflows/` | coverage gate, routing bench, mutation script, CI |

Settings and logs live in `~/.hydra`, or `$HYDRA_HOME`.

Every package, with the reason behind it: [docs/dev/package-map.md](docs/dev/package-map.md). A new
or changed package gets its line there, in the same PR.

---

## Key invariants
- `internal/util.Accumulator` **must** be used for all subprocess stdout/stderr capture, never `bytes.Buffer` for unbounded output.
- `internal/pricing.DB` is the single source of truth for all cost estimation, never hardcode $/token values.
- `internal/swarm` uses `sync.WaitGroup` (not errgroup) for race mode to guarantee goroutine drain and prevent zombie agy subprocesses.
- All executors must set `Response.Truncated = true` when output was capped, by the accumulator or by the
  model's length limit (`Response.stopped`). Such an answer is never cached and never written by an edit (#2341).
- A User-Agent Hydra sets comes from `build.UserAgent()`, never a literal, and must never contain "hydra": Cloudflare's managed WAF 403s it, OpenRouter's included (#1370).

---

## Code Quality Standard, Non-Negotiable

**Everything written here must be industry-best. No exceptions. No "good enough".**

When reviewing or producing code:
- **Be brutally honest.** If it's wrong, say it's wrong. If it's mediocre, say it's mediocre. Do not soften findings to protect feelings.
- **Run the race detector.** `go test -race ./...`. If it fails, it ships nothing.
- **Never ship duplicate logic.** Three copies of the same threshold table is a bug, not an inconvenience.
- **Dead code is a lie.** A branch that can never execute is a statement about the code that is false. Delete it.
- **User-visible output must be correct.** `used/1000` truncating to zero is broken, not "close enough."
- **Exported symbols must be used.** An exported function with no callers is noise that misleads the next engineer.
- **If the race detector, linter, or vet flag it, fix it before asking for review.** Not after.

The bar is: would a senior engineer at a top systems shop approve this without comment? If not, keep working.

---

## Karpathy Guidelines (always apply)
- Think before coding. State assumptions. Push back when a simpler approach exists.
- Minimum code. No speculative features. No abstractions for single-use code.
- Surgical changes. Touch only what you must. Match existing style.
- If output is 200 lines and could be 50, ask the delegated head to rewrite.
- Never add error handling for impossible scenarios.

## Comments, 2-3 lines, hard cap
**No comment is longer than 2-3 lines. No exceptions, including file headers.**
Say why, not what; the code already says what. If the rationale genuinely needs a
page, it belongs in a planning doc or the PR body, not the source. A 20-line essay
at the top of a file is the tell that the design was argued in comments instead of
being made obvious in code, delete it and make the names carry it.

---

## Workflow rules

The steps, with commands: [docs/dev/workflow.md](docs/dev/workflow.md).

- No code without an issue, and no branch without its number: `feature/<n>-slug`, `fix/<n>-slug`, `chore/<n>-slug`.
- Branch from `main` and open the PR against `main`. Never push to `main`.
- PR titles and commits are conventional commits. They drive the changelog and the version.
- The PR body has `Closes #<n>`. The merge queue refuses a PR without it. A `BREAKING CHANGE:` or
  `Release-As:` line in the body changes the next version.
- Never merge unless every check is `SUCCESS`. Pending is not green. Never use `--admin`.
- `install.sh`, `install.ps1` and `install-app.sh` are live for users the moment they merge.
- Never edit a version number or create a release tag by hand.

## Docs rules

What to update for each kind of change: [docs/dev/docs-site.md](docs/dev/docs-site.md).

- A user-visible change updates its docs in the same PR: the docs page, `docs/llms.txt`, and the
  README when its short paragraph is now wrong.
- `docs/llms.txt` describes only what has shipped to `main`.
- `docs/releases/` is generated. Never edit it.

## More

| File | What is in it |
|---|---|
| [CONTRIBUTING.md](CONTRIBUTING.md) | from clone to a passing test, the test rules, the coverage gate |
| [docs/dev/package-map.md](docs/dev/package-map.md) | every package and registry file, pricing flow, swarm |
| [docs/dev/workflow.md](docs/dev/workflow.md) | issue, branch, commit, PR, merge |
| [docs/dev/release-pipeline.md](docs/dev/release-pipeline.md) | release channels, version rules, the workflow files ([RELEASING.md](RELEASING.md) is the procedure) |
| [docs/dev/docs-site.md](docs/dev/docs-site.md) | which page to update when, styling and accessibility checks |
| [docs/dev/commands.md](docs/dev/commands.md) | an example of every command |
| [docs/dev/orchestrator.md](docs/dev/orchestrator.md) | driving Hydra from another model: classify, dispatch, review, hand off, token budget |
