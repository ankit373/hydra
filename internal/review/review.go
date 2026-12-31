// SPDX-License-Identifier: MIT

// Package review provides the review surface for files edited by Hydra.
// It is the Go port of dispatch/review.sh.
package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ankit373/hydra/internal/config"
	"github.com/ankit373/hydra/internal/diff"
	"github.com/ankit373/hydra/internal/dispatch"
	"github.com/ankit373/hydra/internal/evalset"
	"github.com/ankit373/hydra/internal/policy"
	"github.com/ankit373/hydra/internal/trust"
	"github.com/ankit373/hydra/internal/workspace"
)

// FileEntry is one file's review state.
type FileEntry struct {
	File      string `json:"file"`
	Workspace string `json:"workspace"`
	GitRoot   string `json:"git_root"`
	// Head is who wrote it. Hydra recorded this all along and no review surface
	// showed it, so the reviewer deciding whether to approve could not see
	// which head produced the change (#1032).
	Head    string `json:"head,omitempty"`
	Added   int    `json:"lines_added"`
	Removed int    `json:"lines_removed"`
	Status  string `json:"status"` // modified | new | unchanged | no_baseline | missing
}

// SummaryResult is the JSON output of Summary.
type SummaryResult struct {
	Files  []FileEntry   `json:"files"`
	Totals SummaryTotals `json:"totals"`
}

// SummaryTotals aggregates counts across all files.
type SummaryTotals struct {
	Count   int `json:"count"`
	Added   int `json:"added"`
	Removed int `json:"removed"`
}

// ApproveResult is the JSON output of Approve.
type ApproveResult struct {
	Status string `json:"status"`
	File   string `json:"file"`
}

// RejectResult is the JSON output of Reject.
type RejectResult struct {
	Status string `json:"status"`
	File   string `json:"file"`
	Method string `json:"method"` // git_checkout | rm_untracked | backup_restore
}

// QAResult is the JSON output of QA.
type QAResult struct {
	Status       string `json:"status"`
	File         string `json:"file"`
	ReviewerTier int    `json:"reviewer_tier"`
	Verdict      string `json:"verdict"`
}

// Summary returns diff stats for one or more files.
// If files is empty it reads file paths from logs/last_parallel.json and logs/last_edit.json.
func Summary(files []string) (*SummaryResult, error) {
	if len(files) == 0 {
		files = filesFromLogs()
	}

	reg, _ := workspace.Load(config.ScriptHome())

	var entries []FileEntry
	for _, f := range files {
		if !filepath.IsAbs(f) {
			continue
		}
		ws := ""
		if reg != nil {
			ws, _ = reg.Check(f)
		}
		resolved := workspace.Resolved{}
		if reg != nil {
			resolved, _ = reg.Resolve(f)
		}

		added, removed, status := numstat(f, resolved.GitRoot)
		entries = append(entries, FileEntry{
			File:      f,
			Workspace: ws,
			GitRoot:   resolved.GitRoot,
			Head:      headIDForFile(f),
			Added:     added,
			Removed:   removed,
			Status:    status,
		})
	}

	totals := SummaryTotals{Count: len(entries)}
	for _, e := range entries {
		totals.Added += e.Added
		totals.Removed += e.Removed
	}

	return &SummaryResult{Files: entries, Totals: totals}, nil
}

// Diff prints a unified diff for a file to stdout.
// Returns non-nil error if no diff is available.
func Diff(file string) (string, error) {
	if !filepath.IsAbs(file) {
		return "", fmt.Errorf("path must be absolute: %s", file)
	}
	reg, _ := workspace.Load(config.ScriptHome())
	resolved := workspace.Resolved{}
	if reg != nil {
		resolved, _ = reg.Resolve(file)
	}

	if gitUsable(resolved.GitRoot) {
		// git diff on a pathspec it doesn't track exits 0 with empty output,
		// identical to a real "no changes" result. Distinguish them before
		// asking git, the same guard the backup branch below applies (#260).
		tracked := exec.Command("git", "-C", resolved.GitRoot, "ls-files", "--error-unmatch", file).Run() == nil
		if !tracked {
			if fileExists(file) {
				return "", fmt.Errorf("no diff available for %s (untracked by git, no baseline to compare against)", file)
			}
			return "", fmt.Errorf("no diff available for %s (not tracked by git and the file does not exist)", file)
		}
		out, err := exec.Command("git", "-C", resolved.GitRoot, "diff", "--", file).Output()
		if err != nil {
			return "", fmt.Errorf("git diff failed: %w", err)
		}
		return string(out), nil
	}

	backup := file + ".hydra-bak"
	if fileExists(backup) {
		// Both reads must succeed. This used to shell out to diff(1) and
		// discard the error, so a missing binary or an unreadable file
		// produced ("", nil), a blank diff a reviewer would read as "no
		// changes" and approve (#260).
		before, err := os.ReadFile(backup)
		if err != nil {
			return "", fmt.Errorf("reading backup for %s: %w", file, err)
		}
		after, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("reading %s: %w", file, err)
		}
		return diff.Unified(backup, file, before, after), nil
	}

	return "", fmt.Errorf("no diff available for %s (no git root, no backup)", file)
}

// Approve accepts changes for a file.
// For git workspaces: no-op (leaves diff in working tree).
// For non-git workspaces: removes .hydra-bak.
func Approve(file string) (*ApproveResult, error) {
	if !filepath.IsAbs(file) {
		return nil, fmt.Errorf("path must be absolute: %s", file)
	}
	if err := scopeCheck(file); err != nil {
		return nil, err
	}
	// scopeCheck only proves the path is glob-legal; it never stats the file,
	// so approving a nonexistent path used to still report "approved" (#449).
	if !fileExists(file) {
		return nil, fmt.Errorf("cannot approve %s: file does not exist", file)
	}

	reg, _ := workspace.Load(config.ScriptHome())
	resolved := workspace.Resolved{}
	if reg != nil {
		resolved, _ = reg.Resolve(file)
	}

	if !gitUsable(resolved.GitRoot) {
		backup := file + ".hydra-bak"
		if fileExists(backup) {
			_ = os.Remove(backup)
		}
	}

	recordReviewOutcome(file, contentHash(file), true)
	return &ApproveResult{Status: "approved", File: file}, nil
}

// Reject rolls back a file to its pre-edit state.
func Reject(file string) (*RejectResult, error) {
	if !filepath.IsAbs(file) {
		return nil, fmt.Errorf("path must be absolute: %s", file)
	}
	if err := scopeCheck(file); err != nil {
		return nil, err
	}

	// Hashed before the rollback below replaces what is being judged.
	judged := contentHash(file)

	reg, _ := workspace.Load(config.ScriptHome())
	resolved := workspace.Resolved{}
	if reg != nil {
		resolved, _ = reg.Resolve(file)
	}

	var result *RejectResult
	gitRoot := resolved.GitRoot
	if gitUsable(gitRoot) {
		err := exec.Command("git", "-C", gitRoot, "ls-files", "--error-unmatch", file).Run()
		if err == nil {
			if err := exec.Command("git", "-C", gitRoot, "checkout", "--", file).Run(); err != nil {
				return nil, fmt.Errorf("git checkout failed: %w", err)
			}
			result = &RejectResult{Status: "rejected", File: file, Method: "git_checkout"}
		} else {
			// Only a clean exit status of 1 means "this path is not tracked". Any
			// other failure, git missing, .git present but not a repository, a
			// permissions error, means we do not know, and deleting a file we
			// cannot prove is disposable is unrecoverable data loss. Before this,
			// every one of those took the branch below and removed the file.
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 && fileExists(file) {
				_ = os.Remove(file)
				result = &RejectResult{Status: "rejected", File: file, Method: "rm_untracked"}
			}
		}
	}

	if result == nil {
		backup := file + ".hydra-bak"
		if fileExists(backup) {
			if err := os.Rename(backup, file); err != nil {
				return nil, fmt.Errorf("backup restore failed: %w", err)
			}
			result = &RejectResult{Status: "rejected", File: file, Method: "backup_restore"}
		}
	}

	if result == nil {
		return nil, fmt.Errorf("nothing to roll back for %s", file)
	}
	recordReviewOutcome(file, judged, false)
	return result, nil
}

// QA sends a file's diff to a Hydra Head for LLM review.
func QA(ctx context.Context, file string, tier int) (*QAResult, error) {
	if !filepath.IsAbs(file) {
		return nil, fmt.Errorf("path must be absolute: %s", file)
	}
	if err := scopeCheck(file); err != nil {
		return nil, err
	}

	diffText, err := Diff(file)
	if err != nil || strings.TrimSpace(diffText) == "" {
		return nil, fmt.Errorf("no diff to review for %s", file)
	}

	qaPrompt := fmt.Sprintf(`You are a code reviewer. Review the following diff for: bugs, security issues,
broken invariants, style violations, and missing edge cases. Be concise.

File: %s

Diff:
%s

Output exactly one of:
APPROVED <one-line reason>
CONCERNS <bullet list of issues>`, file, diffText)

	fp, err := policy.ForPrompt(config.ScriptHome(), qaPrompt)
	if err != nil {
		return nil, err
	}
	d, err := dispatch.New(ctx)
	if err != nil {
		return nil, fmt.Errorf("dispatcher init: %w", err)
	}
	defer d.Close()
	result, err := d.Dispatch(ctx, qaPrompt, dispatch.Options{
		TierHint:    strconv.Itoa(tier),
		PromptCache: fp.PromptCache,
	})
	if err != nil {
		return nil, fmt.Errorf("dispatch failed: %w", err)
	}

	return &QAResult{
		Status:       "reviewed",
		File:         file,
		ReviewerTier: tier,
		Verdict:      result.Output,
	}, nil
}

// ── helpers ───────────────────────────────────────────────────────────────────

// gitUsable reports whether git can actually operate on root.
//
// workspace.GitRoot only stats for a ".git" entry, so it happily reports a root
// for a stray marker, a broken checkout, or a machine with no git installed.
// Every caller here then ran a git command and read its failure as a fact about
// the file rather than about git, which, in Reject, meant deleting it.
func gitUsable(root string) bool {
	if root == "" {
		return false
	}
	return exec.Command("git", "-C", root, "rev-parse", "--git-dir").Run() == nil
}

func scopeCheck(file string) error {
	reg, err := workspace.Load(config.ScriptHome())
	if err != nil {
		return fmt.Errorf("workspace load failed: %w", err)
	}
	if _, err := reg.Check(file); err != nil {
		return fmt.Errorf("scope_rejected: %w", err)
	}
	return nil
}

// numstat returns (added, removed, statusString) for a file.
func numstat(file, gitRoot string) (added, removed int, status string) {
	if gitUsable(gitRoot) {
		if err := exec.Command("git", "-C", gitRoot, "ls-files", "--error-unmatch", file).Run(); err == nil {
			out, _ := exec.Command("git", "-C", gitRoot, "diff", "--numstat", "--", file).Output()
			line := strings.TrimSpace(string(out))
			if line == "" {
				return 0, 0, "unchanged"
			}
			fmt.Sscanf(line, "%d\t%d", &added, &removed)
			return added, removed, "modified"
		}
		// Untracked / new
		if fileExists(file) {
			data, _ := os.ReadFile(file)
			return strings.Count(string(data), "\n"), 0, "new"
		}
		return 0, 0, "missing"
	}

	backup := file + ".hydra-bak"
	if fileExists(backup) {
		// Counted from the edit script rather than by re-parsing diff(1)'s
		// text. Without diff(1) on PATH the old code counted zero lines in an
		// empty output and reported a modified file as 0/0 (#260).
		before, errBefore := os.ReadFile(backup)
		after, errAfter := os.ReadFile(file)
		if errBefore != nil || errAfter != nil {
			return 0, 0, "no_baseline"
		}
		added, removed = diff.Stats(before, after)
		return added, removed, "modified"
	}

	if fileExists(file) {
		return 0, 0, "no_baseline"
	}
	return 0, 0, "missing"
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// filesFromLogs reads file paths from logs/last_parallel.json and logs/last_edit.json.
func filesFromLogs() []string {
	logDir := filepath.Join(config.Dir(), "logs")
	var files []string

	// last_parallel.json: array of { mode: "edit", file: "..." }
	if raw, err := os.ReadFile(filepath.Join(logDir, "last_parallel.json")); err == nil {
		var rows []struct {
			Mode string `json:"mode"`
			File string `json:"file"`
		}
		if json.Unmarshal(raw, &rows) == nil {
			for _, r := range rows {
				if r.Mode == "edit" && r.File != "" {
					files = append(files, r.File)
				}
			}
		}
	}

	// Fallback to last_edit.json
	if len(files) == 0 {
		if raw, err := os.ReadFile(filepath.Join(logDir, "last_edit.json")); err == nil {
			var e struct {
				File string `json:"file"`
			}
			if json.Unmarshal(raw, &e) == nil && e.File != "" {
				files = append(files, e.File)
			}
		}
	}

	return files
}

// headIDForFile returns the head that produced file's last edit, from both edit
// logs. last_edit.json has a single slot and `hyctl parallel` never writes it,
// so reading only that one credited no head to every file a batch touched, and
// a human's approve or reject trained nothing (#1032).
//
// Newest log first: one file can appear in both, and the run that wrote it last
// is the one whose head produced what is on disk. Each reader matches on the
// path, so a file in neither yields "" rather than someone else's head.
func headIDForFile(file string) string {
	logDir := filepath.Join(config.Dir(), "logs")
	batch := filepath.Join(logDir, "last_parallel.json")
	single := filepath.Join(logDir, "last_edit.json")

	readers := []func() string{
		func() string { return headFromBatchLog(batch, file) },
		func() string { return headFromEditLog(single, file) },
	}
	if modTime(single).After(modTime(batch)) {
		readers[0], readers[1] = readers[1], readers[0]
	}
	for _, read := range readers {
		if id := read(); id != "" {
			return id
		}
	}
	return ""
}

func modTime(path string) time.Time {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

func headFromBatchLog(path, file string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var rows []struct {
		Mode string `json:"mode"`
		File string `json:"file"`
		Head string `json:"head"`
	}
	if json.Unmarshal(raw, &rows) != nil {
		return ""
	}
	for _, r := range rows {
		if r.Mode == "edit" && r.File == file {
			return r.Head
		}
	}
	return ""
}

func headFromEditLog(path, file string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var e struct {
		File   string `json:"file"`
		HeadID string `json:"head_id"`
	}
	if json.Unmarshal(raw, &e) != nil || e.File != file {
		return ""
	}
	return e.HeadID
}

// recordReviewOutcome files a human's approve/reject, stronger ground truth than
// the editor's own syntax-check, to the verdict log and calibration. Best effort.
func recordReviewOutcome(file, candidateHash string, correct bool) {
	if candidateHash != "" {
		outcome := evalset.OutcomeIncorrect
		if correct {
			outcome = evalset.OutcomeCorrect
		}
		_ = evalset.AddTruth(evalset.VerdictsPath(), evalset.Truth{
			CandidateHash: candidateHash, Outcome: outcome, Source: "review",
		})
	}
	headID := headIDForFile(file)
	if headID == "" {
		return
	}
	cal, err := trust.New(trust.DefaultPath())
	if err != nil {
		return
	}
	outcome := trust.OutcomeFor(correct)
	_ = cal.Update(headID, trust.DomainForFile(file), true, outcome)
}

// contentHash keys the file's current bytes the way the edit validator keyed
// them, or is empty when there is nothing to read.
func contentHash(file string) string {
	raw, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	return evalset.Hash(string(raw))
}
