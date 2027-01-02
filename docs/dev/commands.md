# Command examples

Every command in depth: [the docs page](https://hydra.uvansa.com/docs.html#commands).

## Quick Reference
```bash
# Dispatch by enum key (preferred)
hyctl dispatch --enum SIMPLE "write a User DTO in TypeScript"

# Dispatch by tier. These three are the same instruction: a --tier name is the
# lowercase of an enum key, both resolved through registry/routing.yaml.
hyctl dispatch --tier 8 "write a User DTO in TypeScript"
hyctl dispatch --tier simple "write a User DTO in TypeScript"
hyctl dispatch --tier local "write a User DTO in TypeScript"   # alias for grunt, the free floor

# A head that answered, or was passed over on its record, and got worse or recovered at
# this kind in the last 14 days gets one dim line under the route line (#1877)
hyctl dispatch --kind summary "summarise these meeting notes"

# Piped, stdout is the answer alone and the rest goes to stderr; --json adds model, cost, verdict (#2373)
hyctl dispatch --kind extraction "return only JSON with vendor and total: ..." | jq .total
hyctl dispatch --json --kind summary "summarise these meeting notes" | jq -r .verdict

# Preview the routing/fallback chain without executing
hyctl dispatch --dry-run --enum STANDARD "add pagination"

# Force local-only (no API calls)
hyctl dispatch --local "write unit tests"

# With a handoff
hyctl dispatch --enum MODERATE "add auth" --handoff logs/last_handoff.json

# Fan-out to multiple heads (swarm) and judge the best
hyctl dispatch --swarm --swarm-mode best "implement rate limiter"

# Route to a target confidence of correctness (SPRT optimal-stopping ensemble)
hyctl dispatch --confidence 0.95 "is this migration safe for prod?"

# Blast-radius aware: --file raises the confidence bar by the code graph
hyctl graph blast internal/auth/token.go
hyctl dispatch --confidence 0.90 --file internal/auth/token.go "rotate signing key"

# Deprecated in 1.11.0 (#2594): estimated number of agents for these files
hyctl graph parallel internal/a.go internal/b.go
# Handoffs (last_handoff.json) now carry a vector clock for causal ordering.

# Answer checking: calibration, defect-cost, run stats, and the LLR ledger
hyctl trust calibration ; hyctl trust record --source ollama/qwen3:4b --domain go --said-correct --outcome correct
# Train every source that voted in a past run, the only path that measures specificity (#771)
hyctl trust outcome <task_hash> --outcome incorrect
# Is the confidence number itself honest? Reads run-log verdicts, needs `hyctl trace score` first
hyctl trust reliability ; hyctl trust reliability --json
# The same audit for every decision source, per domain, against verdicts on your own work
hyctl trust reliability --source <head> ; hyctl trust reliability --source <head> --json
# Two heads side by side on one kind of work, from the record: pass rate, 95% lower bound,
# record since any change. Names one ahead only when the intervals do not overlap
hyctl compare claude-sonnet ollama/qwen3:4b --kind summary ; hyctl compare a b --kind extraction --json
# Rerun stored tasks on both: same tasks for both heads, worst case printed and confirmed first
hyctl compare claude-sonnet ollama/qwen3:4b --kind summary --replay 20 [--yes] [--max-cost 1]
# Per kind of work, how often each check and each pair passed an answer later found wrong,
# and when a check's rate changed (its rate and bound since)
hyctl trust joint ; hyctl trust joint --domain go --json
# Close the loop in one command: verify the answer, score the span, train every voter
# Verify an answer by applying it: `hyctl edit` validates the file it just wrote.
# `hyctl dispatch --verify` is refused, a dispatch writes nothing, so its verifier
# would judge the repository rather than the answer (#982). `--check ground` reads
# the answer itself, so a dispatch can run it.
hyctl dispatch --check ground --source-file report.txt "summarise this"
# Fetch every cited link (ledger-gated, the URL alone leaves); dead link or misquote fails
hyctl dispatch --kind answer --check links "what did the regulator decide? cite your sources"
# Certified or not verified, with the reason: bounds the chance of accepting a wrong answer, per task
hyctl dispatch --certify 0.05 --check match:labels=labels.txt "label this ticket: ..."
# Or per kind of work, no flag: policy.yaml rule `when: {task_type: extraction}` `apply: {certify_alpha: 0.05}`
# Gate a script on it: 0 passed, 1 a check failed, 2 a check could not run
hyctl dispatch --check ground --require-pass --source-file report.txt "summarise this"
# Reply only from the fenced docs: every sentence checked, else "the documents given do not cover this", exit 1
hyctl dispatch --kind writing.support --source-only --source-file policy.txt "reply to this customer: ..."
hyctl edit --file "$PWD/internal/auth/token.go" --enum MODERATE --prompt "rotate signing key"
hyctl trust defect --pii --production ; hyctl trust stats ; hyctl trust explain <task_hash>

# Add a model at runtime (no rebuild), merges into ~/.hydra/models.json overlay
hyctl models add kimi-k3 --name "Kimi K3" --provider moonshot --cap-score 85

# Obtain a model, from Ollama's library or a HuggingFace GGUF repo. The only
# command in hyctl that downloads weights, and only when you run it.
hyctl models pull qwen3:8b
hyctl models pull hf.co/Qwen/Qwen2.5-0.5B-Instruct-GGUF
hyctl models list ; hyctl models remove kimi-k3 ; hyctl models sync   # import OpenRouter catalog

# Route between individual OpenRouter models. A key alone is one head, one model;
# naming models makes each its own head. Nothing changes until you name some.
#   ~/.hydra/config.toml:  [openrouter]
#                          models = ["anthropic/claude-sonnet-4.5", "google/gemini-2.5-pro"]
hyctl probe            # lists one head per model, and "2 of 423 enabled"

# What each kind of work may try: model, samples, checks, stop rule
hyctl recipe list ; hyctl recipe list --kind extraction

# Multi-step task, each step routed on its own (triage cheap, fix strong)
hyctl workflow run --task "fix the flaky test" \
  --step "list the failing tests" --enum SIMPLE \
  --step "write the fix" --enum EXPERT
# Steps 2 and 3 need only step 1, so they run at the same time
hyctl workflow run --task "answer the support tickets" \
  --step "pull out the product and complaint" --enum SIMPLE --needs "" \
  --step "summarise the top issues" --enum MODERATE --needs 1 \
  --step "draft a reply for each" --enum STANDARD --needs 1
hyctl workflow list ; hyctl workflow show <id> ; hyctl workflow resume <id>
# show marks each done step "done, checked" or "done, not checked" and counts them

# Review a diff: rules and file selection from open-code-review, Heads from Hydra.
# Needs `npm install -g @alibaba-group/open-code-review`; exits 3 on a blocking
# finding and 4 when no file was reviewed at all, since reviewing nothing is not a pass.
hyctl vet                                  # staged + unstaged + untracked
hyctl vet --from main --to HEAD ; hyctl vet --commit <sha>
hyctl vet --confidence 0.8                 # as many models per file as its blast radius warrants
hyctl vet --dry-run                        # what would be reviewed, nothing dispatched
hyctl vet --local --json                   # local Heads only, machine-readable

# Expose the router as an OpenAI-compatible endpoint. The model field routes:
# `hydra`, `hydra/<enum>`, `hydra/t<N>`, or a head id. Loopback unless --token.
# Host must be the bound address; Origin only from --allow-origin; POST needs
# Content-Type: application/json; policy max_cost_usd caps every request; 429 over
# --max-inflight / --rate.
hyctl serve ; hyctl serve --enum SIMPLE --local
# Opt-in routing by objective (quality becomes the default in v2.0.0; until then an
# implicit-default `hydra` request gets RFC 9745 Deprecation + Link and one stderr line)
hyctl serve --objective quality ; hyctl serve --objective cost   # or X-Hydra-Objective per request
# Each request is its own run, keyed to its chat (system + first user message, or X-Hydra-Conversation)
# X-Hydra-Harness names the client's loop (else a Codex or opencode User-Agent, else unknown); judged answers keep it
# Per request: X-Hydra-Check: ground (or match:pattern=<re>, gen); the verdict comes back in
# X-Hydra-Check-Result passed|failed|not_checked and X-Hydra-Check-Detail
# Check an answer you already have, no model: {passed, checked, detail, unsupported}
curl -s localhost:8788/v1/check -H 'Content-Type: application/json' -d '{"check":"ground","answer":"...","source":"..."}'
hyctl serve --addr 0.0.0.0:8788 --token "$HYDRA_SERVE_TOKEN"
# Typed decisions on the same server; X-Hydra-Domain picks the calibration domain
hyctl serve --confidence 0.9   # POST /v1/decisions or /v1/systemone
# The same checks as an MCP tool, hydra_check, for any harness that speaks MCP (stdio)
hyctl mcp serve
OCR_LLM_URL=http://127.0.0.1:8787/v1 OCR_LLM_MODEL=hydra ocr review   # any OpenAI client

# The thin agent loop through serve (HYDRA_SERVE_URL, else one started on loopback and stopped)
hyctl run --agent "make the tests in ./pkg pass" --check 'cmd:go test ./pkg' --local
hyctl run --agent "fix the parser" --check 'cmd:go test ./parser' --protect 'parser/*_test.go'   # edited tests are not a pass
hyctl run --agent --kind summary "summarise the reports in ./q3" --dir ./q3   # read-only tools

# Tasks parked waiting on a human (ledger `ask` verdict)
hyctl ask list ; hyctl ask answer <task-id> "go ahead" ; hyctl ask decline <task-id> "not prod"

# Routing propensity: every dispatch row carries act_prob (probability the router
# chose its first pick, first_head; fallback_step says how far down the chain the
# answer came from) and keep_prob (probability the row was retained). Both are
# always written - an absent propensity is unusable and a zero one divides by
# zero. `explore_rate` in config.toml (default 0 = pure argmax) is what gives
# non-chosen heads a non-zero probability at all; without it, counterfactual
# "what would another head have done" questions are unidentifiable, not merely
# hard (#605).

# Latency percentiles from mergeable sketches, not a full rescan of cost.jsonl
hyctl stats --latency ; hyctl stats --latency --json

# Oracle-verified examples, the labelled corpus, never pruned
hyctl oracle verify --candidate out.go --domain go -- go test ./...
hyctl oracle verify --candidate out.go --domain go --enum SIMPLE -- go test ./...
hyctl eval stats ; hyctl eval list --failed ; hyctl eval readiness
# Per model, harness, edit format and kind of work: n, pass rate, 95% Wilson lower bound; under 10 is thin
hyctl eval stats --by harness ; hyctl eval stats --by harness --json
# Whether a prompt classifier could be fitted: vectors per embedding model, never summed
hyctl eval training ; hyctl eval training --json
# Does similarity to past work predict whether an enum passes? Leave-one-out,
# scored against a permutation null, so resolution from noise is not a finding.
hyctl eval classify ; hyctl eval classify --json

# A run as a waterfall of spans, then drill into one span's prompt and response
hyctl trace view ; hyctl trace view <run-id> --span <id> ; hyctl trace view --json

# One request's record: each part's model, task type, cost and check, its routing, totals
hyctl trace request --last ; hyctl trace request <run-id> --json

# Was the answer right? A verdict on a span, appended after the fact
hyctl trace score --span <id> --name tests --value 1 --comment "suite passed"
hyctl oracle verify --span <id> --domain go -- go test ./...   # attributes its own verdict
# Exit 0 grounded, 1 unsupported, 2 not checked (no fence, or nothing checkable)
hyctl oracle ground --prompt prompt.txt --candidate summary.txt --span <id>
# Each sentence with the lines that back it: supported [report L12-14] / NOT SUPPORTED / nothing to check
hyctl oracle ground --by-sentence --json --source-file report.txt --candidate summary.txt

# Fold old run logs into compressed monthly segments (lossless; readers unaffected)
hyctl trace seal --dry-run ; hyctl trace seal --older-than 168h

# The opt-in payload store (off unless chosen at init)
hyctl trace payloads ; hyctl trace payloads --json

# What a policy you did not run would have cost, and how often it passed, from the log alone
hyctl trace evaluate --policy local ; hyctl trace evaluate --policy tier:8 --json

# Dispatches as OpenTelemetry spans. Nothing is sent without --otlp.
hyctl trace export --limit 100 ; hyctl trace export --otlp http://localhost:4318/v1/traces
# A hosted collector needs auth; HYDRA_OTLP_HEADERS is "k=v,k=v", as OTEL_EXPORTER_OTLP_HEADERS is.
HYDRA_OTLP_HEADERS="Authorization=Basic $(printf '%s:%s' "$PK" "$SK" | base64)" \
  hyctl trace export --otlp https://cloud.langfuse.com/api/public/otel/v1/traces

# System state / discovered heads / spend
# `hyctl status` shows the rate-aware claude_pct governor (first-passage risk toward 80%).
hyctl status ; hyctl probe ; hyctl cost ; hyctl stats
```
