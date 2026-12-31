// SPDX-License-Identifier: MIT

package security

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/provider"
	"github.com/ankit373/hydra/internal/store"
)

// Change detection for head binaries, not provenance: it makes a rug-pull
// visible, it cannot tell an upgrade from a swap. Both limits are stated in
// supplyChainCheck's own wording rather than implied away.

// binaryStorePath is where head fingerprints persist.
func binaryStorePath() string {
	return filepath.Join(config.Dir(), "head_binaries.json")
}

// binaryRecord is one head binary as last observed.
type binaryRecord struct {
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	ModTime   string `json:"modTime"`
	FirstSeen string `json:"firstSeen"`
}

// HeadBinary is one CLI head's binary and whether it moved since it was accepted.
type HeadBinary struct {
	HeadID string `json:"headId"`
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
	// New is a binary with no recorded fingerprint: not a finding, but a change
	// to it cannot be seen until Record saves one.
	New bool `json:"new,omitempty"`
	// Changed means the content hash differs from the accepted one. It stays
	// set until AcceptHead.
	Changed bool `json:"changed,omitempty"`
	// Previous is the hash this replaced, when Changed.
	Previous  string `json:"previous,omitempty"`
	FirstSeen string `json:"firstSeen,omitempty"`
}

// SupplyChain is the fingerprint state of every CLI head binary.
type SupplyChain struct {
	Binaries []HeadBinary `json:"binaries,omitempty"`
	New      int          `json:"new"`
	Changed  int          `json:"changed"`
	// Unfingerprintable counts heads whose binary could not be read at all.
	Unfingerprintable int `json:"unfingerprintable,omitempty"`
}

// modelKey namespaces a model's stored digest so it cannot collide with a
// filesystem path in the same store.
func modelKey(headID string) string { return "model:" + headID }

// acceptCommand is what a person runs once they know a change was an upgrade.
func acceptCommand(headID string) string { return "hyctl security accept " + headID }

// fingerprint reads what answers for h right now: a CLI agent's binary, or the
// digest a local model server reports, since a model has no file of its own.
// ok is false when the head has nothing local to fingerprint.
func fingerprint(h provider.Head, store map[string]binaryRecord) (key string, rec binaryRecord, ok bool, err error) {
	if h.Executable == "" {
		digest := h.Meta["model_digest"]
		return modelKey(h.ID), binaryRecord{SHA256: digest}, digest != "", nil
	}
	info, err := os.Stat(h.Executable)
	if err != nil {
		return "", rec, true, err
	}
	if info.IsDir() {
		return "", rec, true, fmt.Errorf("%s is a directory", h.Executable)
	}
	rec = binaryRecord{Size: info.Size(), ModTime: info.ModTime().UTC().Format(time.RFC3339)}
	// The cheap fingerprint matched, so the content is taken to be unchanged and
	// not re-read. This is the documented limit above.
	prev := store[h.Executable]
	if prev.Size == rec.Size && prev.ModTime == rec.ModTime && prev.SHA256 != "" {
		rec.SHA256 = prev.SHA256
		return h.Executable, rec, true, nil
	}
	rec.SHA256, err = hashOnce(h.Executable, rec)
	return h.Executable, rec, true, err
}

// hashed remembers each binary's hash for this process. A changed binary is not
// saved until it is accepted, and a view that polls must not re-read it each time.
var hashed sync.Map // hashKey -> string

type hashKey struct {
	path, modTime string
	size          int64
}

func hashOnce(path string, rec binaryRecord) (string, error) {
	key := hashKey{path, rec.ModTime, rec.Size}
	if sum, ok := hashed.Load(key); ok {
		return sum.(string), nil
	}
	sum, err := hashFile(path)
	if err == nil {
		hashed.Store(key, sum)
	}
	return sum, err
}

// FingerprintHeads compares each CLI head's binary and each local model's digest
// with the accepted fingerprint. It saves nothing, so a change is reported every
// time until someone accepts it. Heads with no local artifact are skipped.
func FingerprintHeads(heads []provider.Head) SupplyChain {
	sc, _ := compareHeads(heads, loadBinaryStore(binaryStorePath()))
	return sc
}

// compareHeads also returns what was read, keyed as the store keys it.
func compareHeads(heads []provider.Head, store map[string]binaryRecord) (SupplyChain, map[string]binaryRecord) {
	var sc SupplyChain
	seen := map[string]binaryRecord{}
	for _, h := range heads {
		key, rec, ok, err := fingerprint(h, store)
		if !ok {
			continue
		}
		if err != nil {
			sc.Unfingerprintable++
			continue
		}
		hb := HeadBinary{HeadID: h.ID, Path: h.Executable, SHA256: rec.SHA256, Size: rec.Size}
		if hb.Path == "" {
			// A model has no path, and a blank one reads as unknown.
			hb.Path = h.Endpoint
		}
		prev, known := store[key]
		hb.FirstSeen = prev.FirstSeen
		switch {
		case !known:
			hb.New = true
			sc.New++
		case prev.SHA256 != rec.SHA256:
			hb.Changed, hb.Previous = true, prev.SHA256
			sc.Changed++
		}
		seen[key] = rec
		sc.Binaries = append(sc.Binaries, hb)
	}
	sort.Slice(sc.Binaries, func(i, j int) bool { return sc.Binaries[i].HeadID < sc.Binaries[j].HeadID })
	return sc, seen
}

// RecordHeads saves a fingerprint for every head that has none and says how
// many. A changed one is left alone: only AcceptHead replaces a fingerprint.
func RecordHeads(heads []provider.Head) (int, error) {
	known := loadBinaryStore(binaryStorePath())
	_, seen := compareHeads(heads, known) // hashes outside the lock
	maps.DeleteFunc(seen, func(key string, _ binaryRecord) bool { _, ok := known[key]; return ok })
	if len(seen) == 0 {
		return 0, nil
	}
	added := 0
	err := updateBinaryStore(func(records map[string]binaryRecord) error {
		now := time.Now().UTC().Format(time.RFC3339)
		for key, rec := range seen {
			if _, ok := records[key]; !ok { // another process may have been first
				rec.FirstSeen = now
				records[key] = rec
				added++
			}
		}
		return nil
	})
	return added, err
}

// AcceptHead makes what answers for the head now the fingerprint later changes
// are measured against, and returns what it replaced.
func AcceptHead(heads []provider.Head, headID string) (HeadBinary, error) {
	i := slices.IndexFunc(heads, func(h provider.Head) bool { return h.ID == headID })
	if i < 0 {
		return HeadBinary{}, fmt.Errorf("no model %q found on this machine, see `hyctl probe`", headID)
	}
	var replaced HeadBinary
	err := updateBinaryStore(func(records map[string]binaryRecord) error {
		sc, seen := compareHeads(heads[i:i+1], records)
		if len(sc.Binaries) == 0 {
			return fmt.Errorf("%s has no binary or model digest to accept", headID)
		}
		replaced = sc.Binaries[0]
		for key, rec := range seen {
			rec.FirstSeen = time.Now().UTC().Format(time.RFC3339)
			records[key] = rec
		}
		return nil
	})
	return replaced, err
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// loadBinaryStore reads the fingerprint store; anything unreadable yields an
// empty store, which re-baselines rather than failing the report.
func loadBinaryStore(path string) map[string]binaryRecord {
	raw, _ := os.ReadFile(path)
	return parseBinaryStore(raw)
}

func parseBinaryStore(raw []byte) map[string]binaryRecord {
	var out map[string]binaryRecord
	if json.Unmarshal(raw, &out) != nil || out == nil {
		return map[string]binaryRecord{}
	}
	return out
}

func updateBinaryStore(edit func(map[string]binaryRecord) error) error {
	return store.Update(binaryStorePath(), func(old []byte) ([]byte, error) {
		records := parseBinaryStore(old)
		if err := edit(records); err != nil {
			return nil, err
		}
		return json.Marshal(records)
	})
}

// supplyChainCheck reports head-binary integrity.
func supplyChainCheck(sc SupplyChain) Check {
	const name = "Head binary integrity"
	if len(sc.Binaries) == 0 {
		return Check{Name: name, Status: "no local binaries",
			Detail: "no CLI-sourced head was discovered, so there is no local artifact to fingerprint"}
	}
	const unrecorded = "a change to a binary with no recorded fingerprint cannot be seen; run `hyctl security record`"
	if sc.Changed > 0 {
		names := changedBinaries(sc)
		return Check{Name: name, Status: fmt.Sprintf("%d binary(ies) CHANGED", sc.Changed),
			Detail: strings.Join(names, ", ") + ", an agent binary was replaced since it was accepted; " +
				"an upgrade looks identical to a swap here, so confirm it was one, then run `" +
				acceptCommand(strings.Join(names, " ")) + "`"}
	}
	if sc.New == len(sc.Binaries) {
		return Check{Name: name, Status: fmt.Sprintf("%d not recorded", sc.New), Detail: unrecorded}
	}
	status := fmt.Sprintf("%d unchanged", len(sc.Binaries)-sc.New)
	if sc.New > 0 {
		return Check{Name: name, Status: fmt.Sprintf("%s, %d not recorded", status, sc.New), Detail: unrecorded}
	}
	return Check{Name: name, Status: status,
		Detail: "no head binary has changed since its fingerprint was recorded; two limits on that claim, " +
			"a replacement preserving both size and mtime would not be re-hashed, and the stored baseline " +
			"is a plain file, so anything able to write ~/.hydra can forge this result"}
}

func changedBinaries(sc SupplyChain) []string {
	var names []string
	for _, b := range sc.Binaries {
		if b.Changed {
			names = append(names, b.HeadID)
		}
	}
	return names // Binaries is already sorted by head
}
