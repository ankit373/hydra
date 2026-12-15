# executor testdata

Fixtures for the CLI output parsers. None is captured from a real run, since
that would be a paid call. Each is written from the tool's own documentation.

- `claude-print-json.json`, `claude-print-json-error.json`: `claude --print --output-format json`. Built field by field from `SDKResultMessage`, `ModelUsage` and `Usage` in https://code.claude.com/docs/en/agent-sdk/typescript#sdkresultmessage (the docs show no sample output). The values are made up.
- `codex-exec-json.jsonl`: `codex exec --json`. The sample stream from https://learn.chatgpt.com/docs/non-interactive-mode#make-output-machine-readable: its events, ids and numbers, with the field order of the last two lines not checked against the page.
- `codex-exec-json-edits.jsonl`: `codex exec --json` over two turns with a command and a file change. Built from the event and item types on the same page, with the `command_execution` and `file_change` fields from the official SDK's types (https://github.com/openai/codex/blob/main/sdk/typescript/src/items.ts). The values are made up.
- `gemini-json.json`, `gemini-json-error.json`: `gemini --output-format json`. Built field by field from `JsonOutput`, `JsonError` and `SessionMetrics` in google-gemini/gemini-cli v0.73.0 (`packages/core/src/output/types.ts`, `packages/core/src/telemetry/uiTelemetry.ts`), since `docs/cli/headless.md` names only the top-level fields. Each model's `total` is `prompt + candidates + tool + thoughts` and `input` is `prompt - cached`, as the CLI computes them. The values are made up.
