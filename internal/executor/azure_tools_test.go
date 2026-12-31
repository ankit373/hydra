// SPDX-License-Identifier: MIT

package executor

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/ankit373/hydra/internal/testutil"
)

func azureRequest(t *testing.T) Request {
	t.Helper()
	s := testutil.NewSandbox(t)
	s.SetKey(t, "AZURE_OPENAI_API_KEY", "k")
	t.Setenv("AZURE_OPENAI_ENDPOINT", "https://r.openai.azure.com")
	t.Setenv("AZURE_OPENAI_DEPLOYMENT", "d")
	return Request{Prompt: "what is the weather in Pune", Head: head("azure")}
}

const weatherCall = `{"id":"c1","type":"function","index":0,"function":{"name":"get_weather","arguments":"{\"city\":\"Pune\"}"}}`

const azureCallReply = `{"model":"gpt-test","choices":[{"message":{"tool_calls":[` + weatherCall + `]},"finish_reason":"tool_calls"}]}`

const azureCallStream = `data: {"model":"gpt-test","choices":[{"delta":{"tool_calls":[` + weatherCall + `]}}]}

data: {"model":"gpt-test","choices":[{"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

`

// A buffered request used to leave the tools out, so the model answered in prose
// and nothing said why (#2460).
func TestAzure_SendsToolsAndReturnsCallsOnBothPaths(t *testing.T) {
	req := azureRequest(t)
	temp := 0.2
	req.Temperature, req.MaxTokens = &temp, 64
	req.Tools, req.ToolChoice = []ToolDef{weatherTool}, json.RawMessage(`"required"`)
	want := []ToolCall{{ID: "c1", Type: "function",
		Function: ToolCallFunction{Name: "get_weather", Arguments: `{"city":"Pune"}`}}}

	bodies := map[string]map[string]any{}
	for name, reply := range map[string]string{"buffered": azureCallReply, "streamed": azureCallStream} {
		t.Run(name, func(t *testing.T) {
			srv, got := serve(t, 200, reply)
			ex := redirect(srv)
			var resp *Response
			var err error
			if name == "streamed" {
				resp, err = ex.ExecuteStream(context.Background(), req, func(string) {})
			} else {
				resp, err = ex.Execute(context.Background(), req)
			}
			if err != nil {
				t.Fatal(err)
			}
			if tools, _ := got.body["tools"].([]any); len(tools) != 1 || got.body["tool_choice"] != "required" {
				t.Errorf("sent tools %v, tool_choice %v", got.body["tools"], got.body["tool_choice"])
			}
			if !reflect.DeepEqual(resp.ToolCalls, want) || resp.FinishReason != "tool_calls" {
				t.Errorf("returned %+v, finish %q, want %+v", resp.ToolCalls, resp.FinishReason, want)
			}
			bodies[name] = got.body
		})
	}

	for _, streamOnly := range []string{"stream", "stream_options"} {
		delete(bodies["buffered"], streamOnly)
		delete(bodies["streamed"], streamOnly)
	}
	if !reflect.DeepEqual(bodies["buffered"], bodies["streamed"]) {
		t.Errorf("the two paths ask for different things:\n  %v\n  %v", bodies["buffered"], bodies["streamed"])
	}
}

// Azure names no model in the request, and a reply may leave it out too.
func TestExecuteAzure_FallsBackToTheDeploymentName(t *testing.T) {
	req := azureRequest(t)
	srv, _ := serve(t, 200, `{"choices":[{"message":{"content":"hi"}}]}`)
	resp, err := redirect(srv).Execute(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Model != "d" {
		t.Errorf("Model = %q, want the deployment name", resp.Model)
	}
}

// The streamed request used to leave this out, so thinking stayed on.
func TestHTTPStream_SendsTheReasoningEffort(t *testing.T) {
	req := azureRequest(t)
	req.Head.Meta = map[string]string{"reasoning_effort": "none"}
	srv, got := serve(t, 200, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	if _, err := redirect(srv).ExecuteStream(context.Background(), req, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if got.body["reasoning_effort"] != "none" {
		t.Errorf("reasoning_effort = %v, want none", got.body["reasoning_effort"])
	}
}
