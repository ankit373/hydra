// SPDX-License-Identifier: MIT

package editor

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/ankit373/hydra/internal/provider/env"
)

// anthropicReply makes the Anthropic API head answer every edit with text and
// stop reason stop.
func anthropicReply(t *testing.T, text, stop string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"model": "m", "stop_reason": stop,
		"content": []map[string]string{{"type": "text", "text": text}},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, string(body))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
}

// A cut-off answer must leave the file alone, whether the end marker is missing
// or the provider says the length limit stopped it (#2341).
func TestEdit_CutOffAnswerIsRefused(t *testing.T) {
	const original = "line1\nline2\nline3\nline4\n"
	m := markersFor(original)
	for _, tc := range []struct{ name, reply, stop string }{
		{"no end marker", m.start + "\nline1\nline2\nli", "end_turn"},
		{"length limit, no end marker", m.start + "\nline1\nline2\nli", "max_tokens"},
		{"length limit after the end marker", marked(original, "line1"), "max_tokens"},
		{"context window full", marked(original, "line1"), "model_context_window_exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := editSandbox(t, "unused")
			anthropicReply(t, tc.reply, tc.stop)
			file := filepath.Join(repo, "a.txt")
			if err := os.WriteFile(file, []byte(original), 0o644); err != nil {
				t.Fatal(err)
			}

			res, err := Edit(context.Background(), Request{File: file, Enum: "EXPERT", Prompt: "x", Validate: true})
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != "fail" || res.Error != CutOff || res.Head != "env/anthropic" {
				t.Errorf("result = %+v, want env/anthropic refused as cut off", res)
			}
			if got := readBack(t, file); got != original {
				t.Errorf("the file was modified: %q", got)
			}
		})
	}
}
