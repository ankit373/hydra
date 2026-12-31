// SPDX-License-Identifier: MIT

package parallel

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

var askedMarkers = regexp.MustCompile(`(<<<[^\n]+>>>)\n\(new content here\)\n(<<<[^\n]+>>>)`)

// A file holding the batch's old fixed markers used to end its own answer, and
// everything after them was lost with status ok (#2415).
func TestEdit_FileHoldingMarkersIsKeptWhole(t *testing.T) {
	const content = "a\n<<<HYDRA_FILE_START>>>\nb\n<<<HYDRA_FILE_END>>>\nc\n"
	repo := editSandbox(t, "unused")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Content []struct{ Text string } }
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("request: %v\n%s", err, raw)
			return
		}
		var prompt string
		for _, msg := range req.Messages {
			for _, c := range msg.Content {
				prompt += c.Text
			}
		}
		m := askedMarkers.FindStringSubmatch(prompt)
		if m == nil {
			t.Error("the prompt names no markers")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "m", "stop_reason": "end_turn",
			"content": []map[string]string{{"type": "text", "text": m[1] + "\n" + content + "d\n" + m[2]}},
		})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	t.Setenv("ANTHROPIC_API_KEY", "test-key")

	file := filepath.Join(repo, "a.txt")
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	got := runEdit(t, Task{Label: "x", Enum: "EXPERT", File: file, Prompt: "add d"})
	if raw, _ := os.ReadFile(file); got.Status != "ok" || string(raw) != content+"d\n" {
		t.Errorf("file = %q, want %q (%+v)", raw, content+"d\n", got)
	}
}
