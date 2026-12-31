// SPDX-License-Identifier: MIT

package testutil

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestContend_RunsEveryProcessOnOneSeededHome(t *testing.T) {
	file := func(name string) string { return filepath.Join(os.Getenv("HYDRA_HOME"), name) }
	if Contend(t, 3, func() {
		if err := os.WriteFile(file("seed"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}, func(who int) {
		if err := os.Link(file("seed"), file(strconv.Itoa(who))); err != nil {
			t.Fatal(err)
		}
	}) {
		return
	}
	if left, err := os.ReadDir(os.Getenv("HYDRA_HOME")); err != nil || len(left) != 4 {
		t.Errorf("the home holds %v, %v, want the seed and one file per process", left, err)
	}
}
