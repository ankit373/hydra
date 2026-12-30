// SPDX-License-Identifier: MIT

package parallel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/ankit373/hydra/internal/editor"

	_ "github.com/ankit373/hydra/internal/provider/env"
)

// An answer the provider stopped on its length limit is refused even with both
// markers in it, the same as `hyctl edit` (#2341).
func TestEdit_LengthStoppedAnswerIsRefused(t *testing.T) {
	repo := editSandbox(t, "unused")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "m", "stop_reason": "max_tokens",
			"content": []map[string]string{{"type": "text", "text": marked("line1")}},
		})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	t.Setenv("ANTHROPIC_API_KEY", "test-key")

	file := filepath.Join(repo, "a.txt")
	original := "line1\nline2\n"
	if err := os.WriteFile(file, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	got := runEdit(t, Task{Label: "cut", Enum: "EXPERT", File: file, Prompt: "x"})
	if got.Status != "fail" || got.Error != editor.CutOff {
		t.Errorf("result = %+v, want it refused as cut off", got)
	}
	if raw, _ := os.ReadFile(file); string(raw) != original {
		t.Errorf("the file was modified: %q", raw)
	}
}
