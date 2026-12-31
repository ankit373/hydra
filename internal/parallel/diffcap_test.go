// SPDX-License-Identifier: MIT

package parallel

import (
	"os"
	"path/filepath"
	"testing"
)

// Only this edit counts towards the cap, not what changed since an older
// baseline (#2343).
func TestEdit_CapIgnoresEarlierEdits(t *testing.T) {
	repo := editSandbox(t, marked("new 1\nnew 2\nnew 3\nnew 4\nend\n", "new 1\nnew 2, edited\nnew 3\nnew 4\nend"))
	writeWorkspaceYAML(t, repo, "")
	writePolicyYAML(t, 90)
	file := filepath.Join(repo, "notes.txt")
	for path, content := range map[string]string{
		file:                "new 1\nnew 2\nnew 3\nnew 4\nend\n",
		file + ".hydra-bak": "old 1\nold 2\nold 3\nold 4\nend\n",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	got := runEdit(t, Task{Label: "x", Enum: "MODERATE", File: file, Prompt: "edit line 2"})
	if got.Status != "ok" || got.LinesAdded != 1 || got.LinesRemoved != 1 {
		t.Errorf("result = %+v, want ok with +1/-1", got)
	}
}
