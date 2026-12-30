// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// scripts/ci-scope.sh decides which PRs skip the heavy CI jobs. It must say
// full for anything that is not plainly docs, and for no files at all (#1940).
func TestCIScope_OnlyDocsSkipTheHeavyJobs(t *testing.T) {
	script, err := filepath.Abs("../../scripts/ci-scope.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		files []string
		want  string
	}{
		{"docs pages", []string{"docs/index.html", "docs/docs.html", "docs/llms.txt"}, "full=false"},
		{"markdown anywhere", []string{"README.md", "bench/aver/RESULTS.md", "CLAUDE.md"}, "full=false"},
		{"registry yaml", []string{"registry/models.yaml"}, "full=false"},
		{"docs and Go", []string{"docs/docs.html", "cmd/hydra/main.go"}, "full=true"},
		{"Go only", []string{"internal/decide/cascade.go"}, "full=true"},
		{"a workflow", []string{".github/workflows/ci.yml"}, "full=true"},
		{"desktop code", []string{"desktop/api/app.go"}, "full=true"},
		{"registry Go file", []string{"registry/registry.go"}, "full=true"},
		{"a nested yaml", []string{"registry/sub/x.yaml"}, "full=true"},
		{"no files", nil, "full=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("bash", script)
			cmd.Stdin = strings.NewReader(strings.Join(tc.files, "\n") + "\n")
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("ci-scope.sh: %v", err)
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Errorf("%v: got %q, want %q", tc.files, got, tc.want)
			}
		})
	}
}

// The merge queue and every non-main base keep the full matrix, and each heavy
// job waits on the scope job rather than deciding for itself.
func TestCIScope_QueueAndOtherBranchesRunEverything(t *testing.T) {
	body := workflowFile(t, "ci.yml")
	for _, want := range []string{"mergify/merge-queue/*", `"$BASE_REF" != main`, "needs: changes"} {
		if !strings.Contains(body, want) {
			t.Errorf("ci.yml no longer carries %q, so the scope rule can skip a build it should run", want)
		}
	}
}

// Hosted macOS runners are scarce, so a PR into main leaves them to the merge queue.
// release-please's PR has no queue run of its own and must keep them (#2329).
func TestCIMacOS_OnlyPlainPRsIntoMainLeaveItToTheQueue(t *testing.T) {
	script, err := filepath.Abs("../../scripts/ci-macos.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, base, head, want string }{
		{"feature PR", "main", "feat/1482-usage-fold", "macos=false"},
		{"dependabot PR", "main", "dependabot/go_modules/x", "macos=false"},
		{"hotfix, tested on a queue draft", "main", "hotfix/x", "macos=false"},
		{"a branch that only mentions the queue", "main", "fix/mergify/merge-queue/x", "macos=false"},
		{"merge queue draft", "main", "mergify/merge-queue/a-b-c", "macos=true"},
		{"release-please", "main", "release-please--branches--main", "macos=true"},
		{"release branch", "release/v1.11", "fix/x", "macos=true"},
		{"develop", "develop", "feat/x", "macos=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := exec.Command("bash", script, tc.base, tc.head).Output()
			if err != nil {
				t.Fatalf("ci-macos.sh: %v", err)
			}
			if got := strings.TrimSpace(string(out)); got != tc.want {
				t.Errorf("base %s, head %s: got %q, want %q", tc.base, tc.head, got, tc.want)
			}
		})
	}
}

// A macOS leg that reported success without running would let a PR merge untested if
// Mergify ever checked it in place, so the legs must be absent, not skipped.
func TestCIMacOS_LegsAreLeftOutNotSkipped(t *testing.T) {
	w := loadWorkflow(t, "ci.yml")
	for _, id := range []string{"go", "desktop"} {
		ex, _ := w.Jobs[id].Strategy.Matrix["exclude"].(string)
		if !strings.Contains(ex, "needs.changes.outputs.macos") || !strings.Contains(ex, `{"os":"macos-latest"}`) {
			t.Errorf("job %s: matrix exclude %q does not drop macOS on the macos output", id, ex)
		}
	}
	if cond := w.Jobs["release-desktop-macos"].If; !strings.Contains(cond, "needs.changes.outputs.macos == 'true'") {
		t.Errorf("release-desktop-macos runs on %q, not on the macos output", cond)
	}
}

// ci.yml splits the desktop targets in two, and publish.yml ships desktop-build.yml's default.
func TestCIMacOS_SplitTargetsMatchWhatPublishBuilds(t *testing.T) {
	targets := func(v any) map[string]any {
		t.Helper()
		var list []map[string]any
		s, _ := v.(string)
		if err := json.Unmarshal([]byte(s), &list); err != nil {
			t.Fatalf("targets %q: %v", s, err)
		}
		out := map[string]any{}
		for _, e := range list {
			out[e["platform"].(string)] = e
		}
		return out
	}
	ci := loadWorkflow(t, "ci.yml")
	got := targets(ci.Jobs["release-desktop"].With["targets"])
	for k, v := range targets(ci.Jobs["release-desktop-macos"].With["targets"]) {
		if _, dup := got[k]; dup {
			t.Errorf("%s is built twice", k)
		}
		got[k] = v
	}
	want := targets(loadWorkflow(t, "desktop-build.yml").Inputs["targets"].Default)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ci.yml builds %v, publish.yml builds %v", got, want)
	}
}
