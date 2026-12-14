# executor testdata

Fixtures for the CLI output parsers. None is captured from a real run, since
that would be a paid call. Each is written from the tool's own documentation.

- `claude-print-json.json`, `claude-print-json-error.json`: `claude --print --output-format json`. Built field by field from `SDKResultMessage`, `ModelUsage` and `Usage` in https://code.claude.com/docs/en/agent-sdk/typescript#sdkresultmessage (the docs show no sample output). The values are made up.
