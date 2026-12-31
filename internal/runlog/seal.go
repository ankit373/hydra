// SPDX-License-Identifier: MIT

package runlog

import (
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

// IndexEntry locates one run inside a segment. A run can have several: one that
// grew after it was sealed is sealed again, whole, and the last entry wins.
type IndexEntry struct {
	RunID  string `json:"run_id"`
	Off    int64  `json:"off"`
	Len    int64  `json:"len"`
	Events int    `json:"events"`

	// EditsOff and EditsLen locate the frame holding the run's edit snapshots;
	// EditsLen is 0 when it has none.
	EditsOff int64 `json:"edits_off,omitempty"`
	EditsLen int64 `json:"edits_len,omitempty"`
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

// Seal folds every run older than age into its month's segment, edit snapshots
// included, and removes the loose files.
//
// Idempotent: a run already sealed is appended again only when its log has
// something new. A run whose ID carries no parseable month is left alone.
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
		already[e.RunID] = e
	}
	seg, err := openSegment(month)
	if err != nil {
		return 0, err
	}
	defer seg.close()

	sort.Strings(runIDs)
	sealed := 0
	for _, runID := range runIDs {
		prev, before := already[runID], looseSize(runID)
		entry, err := seg.appendRun(runID, prev)
		if seg.writeErr != nil {
			return sealed, seg.writeErr
		}
		if err == nil && entry.RunID != "" { // empty: vanished under us
			err = seg.dropLoose(entry)
		}
		if err != nil {
			*kept = append(*kept, fmt.Errorf("run %s: kept its log: %w", runID, err))
		}
		if entry == prev {
			continue // nothing new to seal, or it could not be read
		}
		res.Runs++
		res.Events += entry.Events - prev.Events
		res.BytesBefore += before
		res.BytesAfter += entry.Len
		if entry.EditsOff != prev.EditsOff {
			res.BytesAfter += entry.EditsLen
		}
		sealed++
	}
	return sealed, nil
}

// segment is one month's files, open for appending.
type segment struct {
	data, idx *os.File
	enc       *zstd.Encoder

	// writeErr is a failed write to either file, which stops the seal. Any
	// other error concerns one run.
	writeErr error
}

func openSegment(month string) (*segment, error) {
	raw, err := os.ReadFile(idxPath(month))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	data, err := os.OpenFile(segPath(month), os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	idx, err := os.OpenFile(idxPath(month), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		data.Close()
		return nil, err
	}
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBestCompression), zstd.WithEncoderConcurrency(1))
	if err == nil && len(raw) > 0 && raw[len(raw)-1] != '\n' {
		// A crash cut the last line short. End it, so the next is not glued on.
		_, err = idx.WriteString("\n")
	}
	s := &segment{data: data, idx: idx, enc: enc}
	if err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

func (s *segment) close() {
	if s.enc != nil {
		s.enc.Close()
	}
	s.idx.Close()
	s.data.Close()
}

// Write appends to the segment file, remembering a failure.
func (s *segment) Write(p []byte) (int, error) {
	n, err := s.data.Write(p)
	if err != nil {
		s.writeErr = err
	}
	return n, err
}

// frame appends one zstd frame holding what fill writes, and says where it is.
func (s *segment) frame(fill func(io.Writer) error) (off, size int64, err error) {
	if off, err = s.data.Seek(0, io.SeekEnd); err != nil {
		return 0, 0, err
	}
	s.enc.Reset(s)
	if err = errors.Join(fill(s.enc), s.enc.Close()); err != nil {
		return 0, 0, err
	}
	end, err := s.data.Seek(0, io.SeekEnd)
	return off, end - off, err
}

// appendRun seals what a run has on disk on top of prev, its last entry, and
// returns prev when there is nothing new. The frames are durable before the
// entry is written, so an entry never names bytes a crash could lose.
func (s *segment) appendRun(runID string, prev IndexEntry) (IndexEntry, error) {
	log, err := os.ReadFile(Path(runID))
	if err != nil {
		if os.IsNotExist(err) {
			return prev, nil
		}
		return prev, err
	}
	next := prev
	next.RunID = runID
	var had []byte
	if prev.RunID != "" {
		if had, err = readLog(s.data, prev); err != nil {
			return prev, err
		}
		log = joinLogs(had, log)
	}
	if prev.RunID == "" || len(log) > len(had) {
		next.Events = countLines(log)
		next.Off, next.Len, err = s.frame(func(w io.Writer) error {
			_, err := w.Write(log)
			return err
		})
		if err != nil {
			return prev, err
		}
	}
	if next.EditsOff, next.EditsLen, err = s.appendEdits(prev, runID); err != nil {
		return prev, err
	}
	if next == prev {
		return prev, nil
	}
	line, err := json.Marshal(next)
	if err != nil {
		return prev, err
	}
	if s.writeErr = s.data.Sync(); s.writeErr == nil {
		_, s.writeErr = fmt.Fprintln(s.idx, string(line))
	}
	if s.writeErr == nil {
		s.writeErr = s.idx.Sync()
	}
	return next, s.writeErr
}

// dropLoose removes a run's loose files once the segment, read back from disk,
// holds what is in them. A log that grew meanwhile stays for the next seal.
func (s *segment) dropLoose(e IndexEntry) error {
	sealed, err := readLog(s.data, e)
	if err != nil {
		return err
	}
	if err := s.dropEdits(e); err != nil {
		return err
	}
	lock, err := util.Lock(util.LockPath(Dir())) // against AppendScore
	if err != nil {
		return err
	}
	defer lock.Unlock()
	loose, err := os.ReadFile(Path(e.RunID))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !bytes.Equal(joinLogs(sealed, loose), sealed) {
		return nil
	}
	return os.Remove(Path(e.RunID))
}

// readFrame decodes the frame at off.
func readFrame(data io.ReaderAt, off, size int64, read func(io.Reader) error) error {
	dec, err := zstd.NewReader(io.NewSectionReader(data, off, size), zstd.WithDecoderConcurrency(1))
	if err != nil {
		return err
	}
	defer dec.Close()
	return read(dec)
}

// readLog reads the log an index entry points at. Two seals at once used to
// leave entries pointing at another run's frame, so whose log it is is checked.
func readLog(data io.ReaderAt, e IndexEntry) ([]byte, error) {
	var raw []byte
	err := readFrame(data, e.Off, e.Len, func(r io.Reader) (err error) {
		raw, err = io.ReadAll(r)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("sealed copy is unreadable: %w", err)
	}
	var first Event
	line, _, _ := bytes.Cut(raw, []byte("\n"))
	if json.Unmarshal(line, &first) == nil && first.RunID != "" && first.RunID != e.RunID {
		return nil, fmt.Errorf("sealed copy holds run %s instead", first.RunID)
	}
	return raw, nil
}

// joinLogs is a sealed log followed by what the loose one adds. The loose log
// may repeat the end of the sealed one, or all of it, after a crashed seal.
func joinLogs(sealed, loose []byte) []byte {
	at := 0
	for line := range bytes.Lines(sealed) {
		if bytes.HasPrefix(loose, sealed[at:]) {
			return append(sealed[:at:at], loose...)
		}
		at += len(line)
	}
	if len(loose) == 0 || at == 0 {
		return append(sealed[:at:at], loose...)
	}
	if sealed[at-1] != '\n' {
		sealed = append(sealed[:at:at], '\n') // a write a crash cut short
	}
	return append(sealed[:len(sealed):len(sealed)], loose...)
}

// looseSize is what a run's log and edit snapshots take on disk.
func looseSize(runID string) int64 {
	total := onDiskSize(Path(runID))
	entries, _ := os.ReadDir(EditsDir(runID))
	for _, e := range entries {
		total += onDiskSize(filepath.Join(EditsDir(runID), e.Name()))
	}
	return total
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
	raw, err := os.ReadFile(idxPath(month))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []IndexEntry
	for line := range bytes.Lines(raw) {
		var e IndexEntry
		if json.Unmarshal(line, &e) == nil {
			out = append(out, e)
		}
	}
	return out, nil
}

// findEntry is a run's last index entry. Load asks for every run, sealed or
// not, so only lines naming the run are decoded.
func findEntry(runID string) (hit IndexEntry, ok bool, err error) {
	m := monthOf(runID)
	if m == "" {
		return hit, false, nil
	}
	raw, err := os.ReadFile(idxPath(m))
	if err != nil {
		if os.IsNotExist(err) {
			err = nil
		}
		return hit, false, err
	}
	for line := range bytes.Lines(raw) {
		var e IndexEntry
		if bytes.Contains(line, []byte(runID)) && json.Unmarshal(line, &e) == nil && e.RunID == runID {
			hit, ok = e, true
		}
	}
	return hit, ok, nil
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

// loadSealed returns a sealed run's log, or false if no segment holds it.
func loadSealed(runID string) ([]byte, bool, error) {
	e, ok, err := findEntry(runID)
	if err != nil || !ok {
		return nil, false, err
	}
	f, err := os.Open(segPath(monthOf(runID)))
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	raw, err := readLog(f, e)
	if err != nil {
		return nil, false, fmt.Errorf("run %s: %w", runID, err)
	}
	return raw, true, nil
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
