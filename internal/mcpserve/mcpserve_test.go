// SPDX-License-Identifier: MIT

package mcpserve

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/checks"
)

func localCheck(ctx context.Context, c Call) (checks.Verdict, error) {
	return checks.Run(ctx, c.Check, c.Answer, checks.SourcePrompt(c.Source), checks.Options{})
}

const metaJSON = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`

type reply struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// exchange sends lines to one server and returns its replies in order.
func exchange(t *testing.T, lines ...string) []reply {
	t.Helper()
	var out bytes.Buffer
	s := &Server{Check: localCheck, Version: "test"}
	if err := s.Serve(context.Background(), strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	var got []reply
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var r reply
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatalf("stdout line %q is not JSON-RPC: %v", l, err)
		}
		got = append(got, r)
	}
	return got
}

type toolResult struct {
	ResultType        string `json:"resultType"`
	Content           []struct{ Text string }
	StructuredContent checks.Verdict `json:"structuredContent"`
	IsError           bool           `json:"isError"`
}

func callTool(t *testing.T, args string) toolResult {
	t.Helper()
	r := exchange(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hydra_check","arguments":`+args+`,`+metaJSON+`}}`)
	if len(r) != 1 || r[0].Error != nil {
		t.Fatalf("replies %+v, want one result", r)
	}
	var res toolResult
	if err := json.Unmarshal(r[0].Result, &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func TestMCPServe_ListsHydraCheck(t *testing.T) {
	r := exchange(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{`+metaJSON+`}}`)
	var res struct {
		ResultType string `json:"resultType"`
		Tools      []struct {
			Name        string
			InputSchema struct{ Required []string } `json:"inputSchema"`
		}
	}
	if err := json.Unmarshal(r[0].Result, &res); err != nil || res.ResultType != "complete" || len(res.Tools) != 1 ||
		res.Tools[0].Name != ToolName || strings.Join(res.Tools[0].InputSchema.Required, ",") != "check,answer" {
		t.Errorf("tools/list = %s (%v), want hydra_check needing check and answer", r[0].Result, err)
	}
}

func TestMCPServe_GroundVerdict(t *testing.T) {
	res := callTool(t, `{"check":"ground","answer":"The total is 450 dollars.","source":"The invoice total is 120 dollars."}`)
	v := res.StructuredContent
	if res.IsError || res.ResultType != "complete" || !v.Checked || v.Passed || len(v.Unsupported) != 1 || v.Unsupported[0].Text != "450" {
		t.Fatalf("result %+v, want a failed grounding naming 450", res)
	}
	if len(res.Content) != 2 || !strings.HasPrefix(res.Content[0].Text, "failed (verifier:grounding)") ||
		!strings.Contains(res.Content[1].Text, `"passed":false`) {
		t.Errorf("content %+v, want the verdict as a line and as JSON", res.Content)
	}
}

func TestMCPServe_OnlyAnswerChecks(t *testing.T) {
	labels := filepath.Join(t.TempDir(), "labels.txt")
	if err := os.WriteFile(labels, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, spec := range []string{"cmd:touch {file}", "match:labels=" + labels, "links", "citations"} {
		args, err := json.Marshal(map[string]string{"check": spec, "answer": "secret http://127.0.0.1:9/"})
		if err != nil {
			t.Fatal(err)
		}
		if res := callTool(t, string(args)); !res.IsError || !strings.Contains(res.Content[0].Text, "unknown check") {
			t.Errorf("%s: result %+v, want a tool error refusing it", spec, res)
		}
	}
	if res := callTool(t, `{"check":"sum:total=a,b","answer":"{\"total\":3,\"a\":1,\"b\":2}"}`); res.IsError || !res.StructuredContent.Checked {
		t.Errorf("sum: result %+v, want a check that ran", res)
	}
}

func TestMCPServe_BadArgumentsIsToolError(t *testing.T) {
	for _, args := range []string{`{"check":"ground"}`, `{"check":"spellcheck","answer":"x"}`, `"not an object"`} {
		if res := callTool(t, args); !res.IsError || len(res.Content) != 1 {
			t.Errorf("%s: result %+v, want a tool error", args, res)
		}
	}
}

// A legacy client opens with initialize, and every later request may omit _meta.
func TestMCPServe_LegacyInitialize(t *testing.T) {
	r := exchange(t,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"claude-code","version":"2"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if len(r) != 2 || r[1].Error != nil || r[1].ID != 2 {
		t.Fatalf("replies %+v, want initialize and tools/list answered, the notification not", r)
	}
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct{ Name string }
	}
	if err := json.Unmarshal(r[0].Result, &init); err != nil || init.ProtocolVersion != "2025-06-18" || init.ServerInfo.Name != "hydra" {
		t.Errorf("initialize = %s, want 2025-06-18 echoed by hydra", r[0].Result)
	}
	// A revision this server does not know gets its newest legacy one, for the client to accept or refuse.
	r = exchange(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2099-01-01"}}`)
	if err := json.Unmarshal(r[0].Result, &init); err != nil || init.ProtocolVersion != Legacy[0] {
		t.Errorf("initialize = %s, want %s", r[0].Result, Legacy[0])
	}
}

func TestMCPServe_ModernNeedsMeta(t *testing.T) {
	r := exchange(t,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2099-01-01","io.modelcontextprotocol/clientCapabilities":{}}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"server/discover","params":{`+metaJSON+`}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"other",`+metaJSON+`}}`,
		`{"jsonrpc":"2.0","id":5,"method":"resources/list","params":{`+metaJSON+`}}`,
		`not json`)
	want := []int{codeInvalidParams, codeUnsupported, 0, codeInvalidParams, codeNoMethod, codeParse}
	for i, w := range want {
		got := 0
		if r[i].Error != nil {
			got = r[i].Error.Code
		}
		if got != w {
			t.Errorf("reply %d: code %d, want %d (%s)", i+1, got, w, r[i].Result)
		}
	}
	if !strings.Contains(string(r[2].Result), `"supportedVersions":["2026-07-28"]`) {
		t.Errorf("discover = %s, want the modern revision", r[2].Result)
	}
}

// DiscoverResult and ListToolsResult extend CacheableResult, whose two fields are
// required; Codex's client refuses a discover reply without them.
func TestMCPServe_CacheableResults(t *testing.T) {
	r := exchange(t,
		`{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{`+metaJSON+`}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{`+metaJSON+`}}`)
	for i, x := range r {
		var c struct {
			TTL   *int   `json:"ttlMs"`
			Scope string `json:"cacheScope"`
		}
		if err := json.Unmarshal(x.Result, &c); err != nil || c.TTL == nil || c.Scope != "public" {
			t.Errorf("reply %d = %s, want ttlMs and cacheScope", i+1, x.Result)
		}
	}
}
