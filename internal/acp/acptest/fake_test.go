// SPDX-License-Identifier: MIT

package acptest

import (
	"bytes"
	"strings"
	"testing"
)

const (
	initLine   = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1}}`
	newLine    = `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w","mcpServers":[]}}`
	promptLine = `{"jsonrpc":"2.0","id":3,"method":"session/prompt","params":{"sessionId":"sess-1","prompt":[]}}`
)

func serve(t *testing.T, mode string, lines ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := Serve(mode, strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestServe_Scripts(t *testing.T) {
	cases := []struct {
		mode  string
		input []string
		want  []string
	}{
		{Basic, []string{initLine, newLine, promptLine,
			`{"jsonrpc":"2.0","id":900,"result":{"outcome":{"outcome":"selected","optionId":"yes"}}}`},
			[]string{`"protocolVersion":1`, `"sessionId":"sess-1"`, `"tool_call"`, `session/request_permission`,
				`[selected:yes]`, `"stopReason":"end_turn"`}},
		{CancelOK, []string{initLine, newLine, promptLine, `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"sess-1"}}`},
			[]string{`"stopReason":"cancelled"`}},
		{CancelIgnore, []string{initLine, newLine, promptLine, `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"sess-1"}}`},
			[]string{`working`}},
		{Malformed, []string{initLine, newLine, promptLine}, []string{"this is not json"}},
		{AsksFS, []string{initLine, newLine, promptLine, `{"jsonrpc":"2.0","id":901,"error":{"code":-32601,"message":"no"}}`},
			[]string{`fs/read_text_file`, `-32601`, `"stopReason":"end_turn"`}},
	}
	for _, c := range cases {
		t.Run(c.mode, func(t *testing.T) {
			out := serve(t, c.mode, c.input...)
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("output lacks %s:\n%s", w, out)
				}
			}
		})
	}
	if out := serve(t, CancelIgnore, initLine, newLine, promptLine); strings.Contains(out, "stopReason") {
		t.Errorf("CancelIgnore ended the turn on its own:\n%s", out)
	}
}

// Main returns when the binary was not started as the agent, so the tests run.
func TestMain_ReturnsForANormalRun(t *testing.T) { Main() }
