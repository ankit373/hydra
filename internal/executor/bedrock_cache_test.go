// SPDX-License-Identifier: MIT

package executor

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/provider"
)

func cacheRequest(model string, cache bool) Request {
	return Request{
		Head:        provider.Head{ID: "bedrock", Provider: "bedrock", Meta: map[string]string{"model": model}},
		Messages:    bedrockTurns(),
		PromptCache: cache,
		Tools: []ToolDef{
			{Type: "function", Function: ToolFunction{Name: "write"}},
			{Type: "function", Function: ToolFunction{Name: "read"}},
		},
	}
}

func bedrockJSON(t *testing.T, req Request) string {
	t.Helper()
	body, err := bedrockBody(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

const cachePoint = `{"cachePoint":{"type":"default"}}`

func TestBedrockBody_CachePointAfterSystem(t *testing.T) {
	got := bedrockJSON(t, cacheRequest("us.anthropic.claude-sonnet-4-6", true))
	if !strings.Contains(got, `"system":[{"text":"be terse"},`+cachePoint+`]`) {
		t.Errorf("no cache point after the system block: %s", got)
	}
	// Sorted by name, so the cached prefix does not depend on caller order.
	if !strings.Contains(got, `"name":"read"`) || !strings.Contains(got, `"name":"write"`+`,"inputSchema":{"json":{"type":"object","properties":{}}}}},`+cachePoint+`]`) {
		t.Errorf("tools not sorted and closed with a cache point: %s", got)
	}
	if strings.Index(got, `"name":"read"`) > strings.Index(got, `"name":"write"`) {
		t.Errorf("tools not sorted by name: %s", got)
	}
}

func TestBedrockBody_NoCachePointWhenOff(t *testing.T) {
	if got := bedrockJSON(t, cacheRequest("anthropic.claude-sonnet-4-6", false)); strings.Contains(got, "cachePoint") {
		t.Errorf("caching off still sent a cache point: %s", got)
	}
}

// Nova takes cache points in system only; older Claude and other vendors take
// none, so their request is exactly what it was with caching off.
func TestBedrockBody_UnsupportedModelSendsNoCachePoint(t *testing.T) {
	nova := bedrockJSON(t, cacheRequest("amazon.nova-pro-v1:0", true))
	if strings.Count(nova, "cachePoint") != 1 || !strings.Contains(nova, `"text":"be terse"},`+cachePoint) {
		t.Errorf("nova wants one cache point, after system: %s", nova)
	}
	for _, model := range []string{"anthropic.claude-3-haiku-20240307-v1:0", "meta.llama3-70b-instruct-v1:0", "openai.gpt-6-sol"} {
		on, off := bedrockJSON(t, cacheRequest(model, true)), bedrockJSON(t, cacheRequest(model, false))
		if on != off {
			t.Errorf("%s: caching changed the request:\n on  %s\n off %s", model, on, off)
		}
	}
}
