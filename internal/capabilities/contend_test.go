// SPDX-License-Identifier: MIT

package capabilities

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/testutil"
)

// Two processes add models while two others remove some (#2543).
func TestModelsChangedByOtherProcessesAreKept(t *testing.T) {
	const rounds = 25
	id := func(who, i int) string { return fmt.Sprintf("%d-%d", who, i) }
	if testutil.Contend(t, 4, func() {
		var old []Entry
		for i := range rounds {
			old = append(old, Entry{ID: "old-" + id(2, i)}, Entry{ID: "old-" + id(3, i)})
		}
		if err := SaveOverlay(DefaultOverlayPath(), old); err != nil {
			t.Fatal(err)
		}
	}, func(who int) {
		for i := range rounds {
			if who < 2 {
				if _, err := AddModel(DefaultOverlayPath(), Entry{ID: id(who, i)}); err != nil {
					t.Fatal(err)
				}
			} else if removed, err := RemoveModel(DefaultOverlayPath(), "old-"+id(who, i)); err != nil || !removed {
				t.Fatalf("removed %v, %v", removed, err)
			}
		}
	}) {
		return
	}
	entries, err := LoadOverlay(DefaultOverlayPath())
	if err != nil {
		t.Fatal(err)
	}
	added, back := 0, 0
	for _, e := range entries {
		if strings.HasPrefix(e.ID, "old-") {
			back++
		} else {
			added++
		}
	}
	if added != 2*rounds || back != 0 {
		t.Errorf("%d of %d added models left, and %d removed ones are back", added, 2*rounds, back)
	}
}
