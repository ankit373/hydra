// SPDX-License-Identifier: MIT

package dispatch

import (
	"testing"

	"github.com/ankit373/hydra/internal/cache"
	"github.com/ankit373/hydra/internal/evalset"
	"github.com/ankit373/hydra/internal/provider"
)

func TestHarness_FromTheHeadThenTheClient(t *testing.T) {
	cli := provider.Head{ID: "codex", Source: "cli"}
	agy := provider.Head{ID: "gemini-3-pro", Source: "registry"}
	api := provider.Head{ID: "ollama/qwen2.5:7b", Source: "port"}
	for _, tc := range []struct {
		head   provider.Head
		served string
		want   string
	}{
		{cli, "", "codex"},
		{cli, "opencode", "codex"},
		{agy, "opencode", "agy"},
		{api, "opencode", "opencode"},
		{api, evalset.HarnessUnknown, evalset.HarnessUnknown},
		{api, "", evalset.HarnessDirect},
	} {
		if got := Harness(tc.head, tc.served); got != tc.want {
			t.Errorf("Harness(%s %s, %q) = %q, want %q", tc.head.Source, tc.head.ID, tc.served, got, tc.want)
		}
	}
}

func TestTaskMeta_NamesTheHarnessAndEditFormatOnlyWhenKnown(t *testing.T) {
	m := taskMeta(Options{Harness: "opencode", EditFormat: evalset.EditFormatWhole})
	if m[MetaHarness] != "opencode" || m[MetaEditFormat] != evalset.EditFormatWhole {
		t.Errorf("task meta %v, want harness opencode and edit format whole", m)
	}
	m = taskMeta(Options{})
	if _, ok := m[MetaHarness]; ok {
		t.Errorf("task meta %v names a harness no client sent", m)
	}
	if _, ok := m[MetaEditFormat]; ok {
		t.Errorf("task meta %v names an edit format for a dispatch that writes no file", m)
	}
	if got := attemptMeta(0, 1, nil, "", "codex")[MetaHarness]; got != "codex" {
		t.Errorf("attempt meta harness %v, want codex", got)
	}
}

// A cached answer keeps its head's id but not the loop it ran in.
func TestHarness_CachedAnswerIsUnknown(t *testing.T) {
	if got := cacheResult(&cache.Hit{Entry: cache.Entry{Head: "codex"}}).Harness; got != evalset.HarnessUnknown {
		t.Errorf("cached answer harness %q, want unknown", got)
	}
}
