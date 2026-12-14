// SPDX-License-Identifier: MIT

package serve

import (
	"net/http"
	"strings"
	"testing"
)

// The header is the client's to write, so what reaches the run log is cleaned
// and capped; a header with nothing usable left falls back to the User-Agent.
func TestChat_HarnessHeaderIsCleanedBeforeItIsKept(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header http.Header
		want   string
	}{
		{"named", http.Header{HarnessHeader: {"Claude Code"}}, "claude-code"},
		{"control bytes", http.Header{HarnessHeader: {"aider\x1b[31m\x07"}}, "aider31m"},
		{"long", http.Header{HarnessHeader: {strings.Repeat("x", 500)}}, strings.Repeat("x", 32)},
		{"nothing usable", http.Header{HarnessHeader: {"\x1b\x07"}, "User-Agent": {"opencode/latest/1.2.3/cli"}}, "opencode"},
		{"header wins", http.Header{HarnessHeader: {"goose"}, "User-Agent": {"codex_cli_rs/0.46.0"}}, "goose"},
		{"codex exec", http.Header{"User-Agent": {"codex_exec/0.46.0 (Mac OS 15.0; arm64) iTerm.app"}}, "codex"},
		{"unknown client", http.Header{"User-Agent": {"curl/8.7.1"}}, "unknown"},
		{"nothing sent", nil, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &stubRouter{answer: Answer{Output: "ok"}}
			if w := postWith(t, s, tc.header, oneTurn); w.Code != http.StatusOK {
				t.Fatalf("status %d, want 200", w.Code)
			}
			if s.got.Harness != tc.want {
				t.Errorf("harness %q, want %q", s.got.Harness, tc.want)
			}
		})
	}
}
