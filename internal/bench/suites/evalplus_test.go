// SPDX-License-Identifier: MIT

package suites

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ankit373/hydra/internal/bench"
)

// The fixture task adds two numbers; the base inputs are all non-negative and
// the plus inputs are not, so an answer can pass base and fail plus.
var evalplusFixture = []map[string]any{{
	"task_id": "Fixture/0", "entry_point": "add", "atol": 0,
	"prompt":             "def add(a, b):\n    \"\"\"Return a + b.\"\"\"\n",
	"canonical_solution": "    return a + b\n",
	"base_input":         [][]int{{1, 2}, {3, 4}},
	"plus_input":         [][]int{{-1, 1}, {-5, -7}},
}}

// evalplusDataset writes records as the pinned gzip file and returns its lock entry.
func evalplusDataset(t *testing.T, root string, records []map[string]any) bench.Dataset {
	t.Helper()
	var buf bytes.Buffer
	for _, r := range records {
		if err := json.NewEncoder(&buf).Encode(r); err != nil {
			t.Fatal(err)
		}
	}
	return evalplusFile(t, root, "humanevalplus", buf.String())
}

// evalplusFile writes JSON lines, as given, as suite's pinned gzip file.
func evalplusFile(t *testing.T, root, suite, lines string) bench.Dataset {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write([]byte(lines))
	zw.Close()
	dir, file := bench.DataDir(root, suite), Registry()[suite]().(*evalplus).file
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return bench.Dataset{Revision: "fixture", Files: []bench.LockEntry{{Name: file,
		URL: "http://fixture/x", SHA256: hex.EncodeToString(sum[:])}}}
}

func loadEvalPlus(t *testing.T) (*evalplus, bench.Item) {
	t.Helper()
	root := t.TempDir()
	s, items := loadSuite(t, root, "humanevalplus", evalplusDataset(t, root, evalplusFixture))
	return s, items[0]
}

func loadSuite(t *testing.T, root, suite string, ds bench.Dataset) (*evalplus, []bench.Item) {
	t.Helper()
	bdir := t.TempDir()
	if _, err := GenerateSplits(map[string]bench.Dataset{suite: ds}, root, bdir); err != nil {
		t.Fatal(err)
	}
	s := Registry()[suite]().(*evalplus)
	items, err := bench.Load(s, ds, bench.DataDir(root, suite), filepath.Join(bdir, "splits", suite+".tsv"))
	if err != nil || len(items) == 0 {
		t.Fatalf("%d items, %v", len(items), err)
	}
	return s, items
}

// mbppFixture is three MBPP+ tasks: tuple inputs stored as lists, a set-equality
// oracle, and Python's bare Infinity, which also sits in a prompt string.
const mbppFixture = `{"task_id": "Mbpp/116", "entry_point": "tuple_to_int", "atol": 0, "prompt": "\"\"\"\nWrite a function to convert a tuple of digits into an int.\nassert tuple_to_int((1,2,3))==123\n\"\"\"\n", "canonical_solution": "def tuple_to_int(nums):\n    return int(''.join(map(str, nums)))\n", "base_input": [[[1, 2, 3]]], "plus_input": [[[4, 0]]]}
{"task_id": "Mbpp/2", "entry_point": "similar_elements", "atol": 0, "prompt": "\"\"\"\nWrite a function to find the shared elements.\n\"\"\"\n", "canonical_solution": "def similar_elements(a, b):\n    return tuple(set(a) & set(b))\n", "base_input": [[[3, 4, 5, 6], [5, 7, 4, 10]]], "plus_input": [[[1, 2, 3, 9], [9, 3, 2]]]}
{"task_id": "Mbpp/404", "entry_point": "minimum", "atol": 0, "prompt": "\"\"\"\nWrite a function to find the minimum of two numbers. Infinity counts.\n\"\"\"\n", "canonical_solution": "def minimum(a, b):\n    return min(a, b)\n", "base_input": [[1, 2]], "plus_input": [[-Infinity, Infinity], [3, -5]]}
`

func loadMbpp(t *testing.T) (*evalplus, map[string]bench.Item) {
	t.Helper()
	root := t.TempDir()
	s, items := loadSuite(t, root, "mbppplus", evalplusFile(t, root, "mbppplus", mbppFixture))
	byID := map[string]bench.Item{}
	for _, it := range items {
		byID[it.ID] = it
	}
	return s, byID
}

func TestEvalPlus_MbppRowsAndPrompt(t *testing.T) {
	s, items := loadMbpp(t)
	it := items["Mbpp/404"]
	if len(items) != 3 || it.Class != "code.mbppplus" || !strings.Contains(s.tasks[it.ID].Prompt, "Infinity counts.") {
		t.Fatalf("items %v, task %+v", items, s.tasks[it.ID])
	}
	req, err := s.Prompt(it)
	if err != nil || !strings.Contains(req.System, "Write the Python function minimum ") || !strings.HasPrefix(req.Prompt, "\"\"\"") {
		t.Fatalf("prompt %+v, %v", req, err)
	}
	if got := string(finite([]byte(`[-Infinity, "Infinity \" Infinity", Infinity]`))); got != `[-1e999, "Infinity \" Infinity", 1e999]` {
		t.Errorf("finite: %s", got)
	}
}

func TestEvalPlus_RowsAndPrompt(t *testing.T) {
	s, it := loadEvalPlus(t)
	if it.ID != "Fixture/0" || it.Class != "code.humanevalplus" {
		t.Fatalf("item %+v", it)
	}
	req, err := s.Prompt(it)
	if err != nil || !strings.HasPrefix(req.Prompt, "def add(a, b):") || *req.Temperature != 0 || req.MaxTokens != evalplusAnswerTokens {
		t.Fatalf("prompt %+v, %v", req, err)
	}
	if _, err := s.Prompt(bench.Item{ID: "x", Input: []byte("{")}); err == nil || s.Labels() != nil {
		t.Error("a malformed input built a prompt, or a code suite claimed labels")
	}
	if got := solution("```python\ndef add(a, b):\n    return b + a\n```\nDone.", s.tasks[it.ID]); got != "def add(a, b):\n    return b + a\n" {
		t.Errorf("code block not taken: %q", got)
	}
	if got := solution("    return a + b\n", s.tasks[it.ID]); !strings.HasPrefix(got, "def add(a, b):") {
		t.Errorf("a bare body was not put under the stub: %q", got)
	}
}

func TestEvalPlus_RowsRefuseWhatTheyCannotTrust(t *testing.T) {
	root := t.TempDir()
	dup := append(append([]map[string]any{}, evalplusFixture...), evalplusFixture...)
	if _, err := Registry()["humanevalplus"]().Rows(evalplusDataset(t, root, dup), bench.DataDir(root, "humanevalplus")); err == nil {
		t.Error("a task id twice was accepted")
	}
	ds := rehash(t, evalplusDataset(t, root, evalplusFixture), bench.DataDir(root, "humanevalplus"), "HumanEvalPlus.jsonl.gz", "not gzip")
	if _, err := Registry()["humanevalplus"]().Rows(ds, bench.DataDir(root, "humanevalplus")); err == nil {
		t.Error("a file that is not gzip was read")
	}
	var bad bytes.Buffer
	zw := gzip.NewWriter(&bad)
	zw.Write([]byte(`{"task_id": "x", "entry_point": "f"}` + "\n{"))
	zw.Close()
	ds = rehash(t, evalplusDataset(t, root, evalplusFixture), bench.DataDir(root, "humanevalplus"), "HumanEvalPlus.jsonl.gz", bad.String())
	if _, err := Registry()["humanevalplus"]().Rows(ds, bench.DataDir(root, "humanevalplus")); err == nil {
		t.Error("a truncated record was read")
	}
	if _, err := Registry()["humanevalplus"]().Grade(t.Context(), bench.Item{ID: "Fixture/0"}, "x"); err == nil {
		t.Error("graded before it loaded")
	}
}
