// SPDX-License-Identifier: MIT

package mcpregistry

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ankit373/hydra/internal/testutil"
)

func TestServersClearedByOtherProcessesStayCleared(t *testing.T) {
	const procs, rounds = 4, 25
	name := func(who, i int) string { return fmt.Sprintf("io.x/%d-%d", who, i) }
	if testutil.Contend(t, procs, func() {
		states := map[string]ServerState{}
		for i := range procs * rounds {
			states[name(i%procs, i/procs)] = ServerState{State: StateQuarantined}
		}
		if err := SaveStates(states); err != nil {
			t.Fatal(err)
		}
	}, func(who int) {
		for i := range rounds {
			if _, err := Clear(name(who, i), time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}) {
		return
	}
	states, err := LoadStates()
	if err != nil {
		t.Fatal(err)
	}
	back := 0
	for _, st := range states {
		if st.State == StateQuarantined {
			back++
		}
	}
	if back != 0 || len(states) != procs*rounds {
		t.Errorf("%d of %d cleared servers are quarantined again", back, len(states))
	}
}

// An audit asks the network about every server, which takes seconds. What
// another process saves meanwhile must be there afterwards (#2543).
func TestAudit_KeepsWhatWasSavedWhileItRan(t *testing.T) {
	withTempHydraHome(t)
	withStubbedScoringDeps(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	audited, other := t.TempDir(), t.TempDir()
	writeJSON(t, filepath.Join(audited, ".cursor", "mcp.json"),
		`{"mcpServers": {"fetch": {"type":"stdio","command":"uvx","args":["mcp-server-fetch"]}}}`)
	writeJSON(t, filepath.Join(other, ".cursor", "mcp.json"),
		`{"mcpServers": {"other": {"type":"stdio","command":"uvx","args":["not-in-the-registry"]}}}`)
	srv := ServerRecord{Name: "io.x/fetch", Packages: []Package{{RegistryType: "pypi", Identifier: "mcp-server-fetch"}}}
	if err := writeCache(&registryCache{FetchedAt: time.Now().UTC(), Servers: []ServerRecord{srv}}); err != nil {
		t.Fatal(err)
	}
	quarantined := ServerState{State: StateQuarantined, ManifestHash: ManifestHash(srv)}
	if err := SaveStates(map[string]ServerState{"io.x/fetch": quarantined, "io.x/elsewhere": quarantined}); err != nil {
		t.Fatal(err)
	}

	var once sync.Once
	osv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() {
			for _, name := range []string{"io.x/fetch", "io.x/elsewhere"} {
				if _, err := Clear(name, time.Now()); err != nil {
					t.Error(err)
				}
			}
			if _, err := Audit(context.Background(), other); err != nil {
				t.Error(err)
			}
		})
		_, _ = w.Write([]byte(`{}`))
	}))
	defer osv.Close()
	osvQueryURL = osv.URL // restored by withStubbedScoringDeps

	report, err := Audit(context.Background(), audited)
	if err != nil {
		t.Fatal(err)
	}
	if got := report.Entries[0].LifecycleState; got != StateProvisional {
		t.Errorf("the report says %q, want %q", got, StateProvisional)
	}
	states, err := LoadStates()
	if err != nil {
		t.Fatal(err)
	}
	for name, st := range states {
		if st.State != StateProvisional {
			t.Errorf("%s is %q again after it was cleared", name, st.State)
		}
	}
	aliases, err := LoadAliases()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := aliases["other"]; !ok || len(aliases) != 2 {
		t.Errorf("aliases = %v, want fetch and other", aliases)
	}
}
