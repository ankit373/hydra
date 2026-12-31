// SPDX-License-Identifier: MIT

package runlog

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/ankit373/hydra/internal/util"
)

// One file per run is right while a run is live and wrong once it is not.
// Measured on a real machine: 65 runs holding 27,835 bytes of events occupied
// 245,760 bytes, because a filesystem charges a whole 4 KiB block for a 344-byte
// file. Sealing recovers that before a single byte is compressed.
//
// A sealed segment is one zstd frame per run, concatenated, plus a sidecar
// index. Frames concatenate legally in zstd, so one run can be read back by
// seeking to its offset and decoding a single frame, the alternative, one
// frame for the whole month, would mean decompressing a month to read a minute.

// SegDir is where sealed segments live.
func SegDir() string { return filepath.Join(Dir(), "seg") }

func segPath(month string) string { return filepath.Join(SegDir(), month+".zst") }
func idxPath(month string) string { return filepath.Join(SegDir(), month+".idx") }

// IndexEntry locates one run inside a segment.
type IndexEntry struct {
	RunID  string `json:"run_id"`
	Off    int64  `json:"off"`
	Len    int64  `json:"len"`
	Events int    `json:"events"`
}

// SealResult reports what one Seal call did.
type SealResult struct {
	Runs        int   `json:"runs"`
	Events      int   `json:"events"`
	BytesBefore int64 `json:"bytes_before"` // on-disk, including block overhead
	BytesAfter  int64 `json:"bytes_after"`
	Months      int   `json:"months"`
}

// monthOf derives the segment a run belongs to from its ID, which is
// timestamp-prefixed (see internal/runid). Falling back to file mtime would be
// wrong: a run copied between machines keeps its ID but not its mtime.
func monthOf(runID string) string {
	if len(runID) < 6 {
		return ""
	}
	y, m := runID[:4], runID[4:6]
	if !isDigits(y) || !isDigits(m) {
		return ""
	}
	return y + "-" + m
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return len(s) > 0
}

// Seal folds every run older than age into its month's segment and removes the
// loose file.
//
// Idempotent, and deliberately conservative: a run already present in an index
// is skipped rather than appended twice, and a run whose ID carries no parseable
// month is left alone rather than filed somewhere arbitrary.
func Seal(age time.Duration) (SealResult, error) {
	var res SealResult
	candidates, err := SealCandidates(age)
	if err != nil {
		return res, err
	}

	byMonth := map[string][]string{}
	for _, runID := range candidates {
		m := monthOf(runID)
		byMonth[m] = append(byMonth[m], runID)
	}
	if len(byMonth) == 0 {
		return res, nil
	}
	if err := os.MkdirAll(SegDir(), 0o700); err != nil {
		return res, err
	}
	// One seal at a time across processes: every offset in an index is only
	// right while nobody else is appending to its segment (#2344).
	lock, err := util.Lock(util.LockPath(SegDir()))
	if err != nil {
		return res, err
	}
	defer lock.Unlock()

	months := make([]string, 0, len(byMonth))
	for m := range byMonth {
		months = append(months, m)
	}
	sort.Strings(months)

	// A run that cannot be sealed safely keeps its log and is named; the rest
	// are still sealed.
	var kept []error
	for _, m := range months {
		n, err := sealMonth(m, byMonth[m], &res, &kept)
		if err != nil {
			return res, errors.Join(append(kept, err)...)
		}
		if n > 0 {
			res.Months++
		}
	}
	return res, errors.Join(kept...)
}

func sealMonth(month string, runIDs []string, res *SealResult, kept *[]error) (int, error) {
	existing, err := LoadIndex(month)
	if err != nil {
		return 0, err
	}
	already := map[string]IndexEntry{}
	for _, e := range existing {
		if _, ok := already[e.RunID]; !ok {
			already[e.RunID] = e // the first entry is the one loadSealed reads
		}
	}

	seg, err := os.OpenFile(segPath(month), os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return 0, err
	}
	defer seg.Close()
	idx, err := openIndex(month)
	if err != nil {
		return 0, err
	}
	defer idx.Close()
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBestCompression), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return 0, err
	}
	defer enc.Close()

	sort.Strings(runIDs)
	sealed := 0
	for _, runID := range runIDs {
		entry, ok := already[runID]
		if !ok {
			raw, err := os.ReadFile(Path(runID))
			if err != nil {
				continue // vanished under us; nothing to seal
			}
			before := onDiskSize(Path(runID))
			if entry, err = appendRun(enc, seg, idx, runID, raw); err != nil {
				return sealed, err
			}
			res.Runs++
			res.Events += entry.Events
			res.BytesBefore += before
			res.BytesAfter += entry.Len
			sealed++
		}
		// Also where a log that outlived a crashed seal is cleaned up.
		if err := dropLoose(seg, entry); err != nil {
			*kept = append(*kept, err)
		}
	}
	return sealed, nil
}

// openIndex opens a month's index for appending, first ending a line a crash
// cut short so the next entry is not glued to it.
func openIndex(month string) (*os.File, error) {
	raw, err := os.ReadFile(idxPath(month))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	idx, err := os.OpenFile(idxPath(month), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if len(raw) > 0 && raw[len(raw)-1] != '\n' {
		if _, err := idx.WriteString("\n"); err != nil {
			idx.Close()
			return nil, err
		}
	}
	return idx, nil
}

// appendRun writes one run's frame, then its index entry, each durable before
// the next step: an entry must never name bytes a crash could still lose.
func appendRun(enc *zstd.Encoder, seg, idx *os.File, runID string, raw []byte) (IndexEntry, error) {
	frame := enc.EncodeAll(raw, nil)
	off, err := seg.Seek(0, io.SeekEnd)
	if err != nil {
		return IndexEntry{}, err
	}
	if _, err := seg.Write(frame); err != nil {
		return IndexEntry{}, err
	}
	if err := seg.Sync(); err != nil {
		return IndexEntry{}, err
	}
	entry := IndexEntry{RunID: runID, Off: off, Len: int64(len(frame)), Events: countLines(raw)}
	line, err := json.Marshal(entry)
	if err != nil {
		return IndexEntry{}, err
	}
	if _, err := fmt.Fprintln(idx, string(line)); err != nil {
		return IndexEntry{}, err
	}
	return entry, idx.Sync()
}

// dropLoose removes a sealed run's loose files, once its frame reads back from
// disk as exactly the log about to be deleted.
func dropLoose(seg io.ReaderAt, e IndexEntry) error {
	loose, err := os.ReadFile(Path(e.RunID))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	sealed, err := readFrame(seg, e)
	if err != nil {
		return fmt.Errorf("run %s: sealed copy is unreadable, kept its log: %w", e.RunID, err)
	}
	if !bytes.Equal(sealed, loose) {
		return fmt.Errorf("run %s: sealed copy differs from its log, kept %s", e.RunID, Path(e.RunID))
	}
	_ = os.Remove(Path(e.RunID))
	_ = os.RemoveAll(EditsDir(e.RunID))
	return nil
}

// readFrame decodes the one frame an index entry points at.
func readFrame(seg io.ReaderAt, e IndexEntry) ([]byte, error) {
	dec, err := zstd.NewReader(io.NewSectionReader(seg, e.Off, e.Len))
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	return io.ReadAll(dec)
}

func countLines(raw []byte) int {
	n := 0
	for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

// onDiskSize reports blocks actually charged, not the logical length, the
// whole point of sealing is the gap between them.
func onDiskSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return util.DiskBytes(info)
}

// LoadIndex reads one month's index. A missing index is not an error.
func LoadIndex(month string) ([]IndexEntry, error) {
	f, err := os.Open(idxPath(month))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	var out []IndexEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e IndexEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			continue
		}
		out = append(out, e)
	}
	return out, sc.Err()
}

// Months lists sealed segments, newest first.
func Months() ([]string, error) {
	entries, err := os.ReadDir(SegDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".idx") {
			out = append(out, strings.TrimSuffix(e.Name(), ".idx"))
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(out)))
	return out, nil
}

// loadSealed returns a sealed run's events, or false if no segment holds it.
func loadSealed(runID string) ([]Event, bool, error) {
	m := monthOf(runID)
	if m == "" {
		return nil, false, nil
	}
	idx, err := LoadIndex(m)
	if err != nil {
		return nil, false, err
	}
	for _, e := range idx {
		if e.RunID != runID {
			continue
		}
		f, err := os.Open(segPath(m))
		if err != nil {
			return nil, false, err
		}
		defer f.Close()
		raw, err := readFrame(f, e)
		if err != nil {
			return nil, false, err
		}
		events, _, err := parseEvents(raw)
		return events, true, err
	}
	return nil, false, nil
}

// SealCandidates lists loose runs older than age. Seal calls it to choose what
// to fold in, so `--dry-run` reporting the same list is the same code, not a
// mirror of it that could drift.
//
// Not to be confused with LiveRuns in heartbeat.go, which reports runs that are
// currently *active*; these are the opposite, the ones old enough to archive.
func SealCandidates(age time.Duration) ([]string, error) {
	entries, err := os.ReadDir(Dir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	cutoff := time.Now().Add(-age)
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".jsonl")
		if monthOf(id) == "" {
			continue
		}
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}
