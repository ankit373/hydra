// SPDX-License-Identifier: MIT

package mcpregistry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/ankit373/hydra/internal/build"
	"github.com/ankit373/hydra/internal/util"
)

// registryServersURL is a var so tests can override it with httptest.Server.
var registryServersURL = "https://registry.modelcontextprotocol.io/v0/servers"

var httpClient = &http.Client{Timeout: 15 * time.Second}

// maxResponseBytes caps a single page's response body.
const maxResponseBytes = 10 << 20

// maxPages bounds a sync run so a misbehaving server (an infinite cursor
// loop) can't hang hyctl forever. 5000 pages is 500k servers; on 2026-12-16
// the registry was 949 pages (94,857 servers) with version=latest.
const maxPages = 5000

// pageAttempts is how many times one page is tried before the sync stops.
const pageAttempts = 3

// retryBackoff is the wait before the second attempt, doubled before the
// third. A var so tests can zero it.
var retryBackoff = 2 * time.Second

type serverListItem struct {
	Server ServerRecord `json:"server"`
	Meta   struct {
		Official struct {
			IsLatest bool `json:"isLatest"`
		} `json:"io.modelcontextprotocol.registry/official"`
	} `json:"_meta"`
}

type serverListResponse struct {
	Servers  []serverListItem `json:"servers"`
	Metadata struct {
		NextCursor string `json:"nextCursor"`
	} `json:"metadata"`
}

// resumeMaxAge drops a stopped sync older than this and starts over, so a
// listing is never stitched together from pages fetched weeks apart.
const resumeMaxAge = 7 * 24 * time.Hour

// Sync fetches the latest version of every server in the official MCP
// registry (paginated) and writes it to the local cache. Returns the number of
// servers fetched. onProgress, if non-nil, is called after every page with the
// page number and server count, both counted from the start of the walk.
//
// A full walk takes longer than some callers wait. If a page still fails after
// its retries, ctx ends, or the page cap is hit, the walk is saved and the next
// Sync continues from the page that failed. What it has is also written to the
// cache with Partial set, unless that would replace a complete cache.
func Sync(ctx context.Context, onProgress func(page, serversSoFar int)) (int, error) {
	st := loadResume()
	resumed := st.Cursor != ""
	var syncErr error

	for {
		if st.Pages >= maxPages {
			syncErr = fmt.Errorf("mcp registry: stopped at the %d-page cap", maxPages)
			break
		}
		resp, err := fetchPageWithRetry(ctx, pageURL(st.Cursor))
		if err != nil && resumed && !retryable(err) {
			// The registry no longer takes the saved cursor: start the walk again.
			st, resumed = syncResume{StartedAt: time.Now().UTC()}, false
			continue
		}
		if err != nil {
			syncErr = err
			break
		}
		resumed = false
		for _, item := range resp.Servers {
			srv := item.Server
			srv.IsLatest = item.Meta.Official.IsLatest
			st.Servers = append(st.Servers, srv)
		}
		st.Pages++
		if onProgress != nil {
			onProgress(st.Pages, len(st.Servers))
		}
		if resp.Metadata.NextCursor == "" {
			st.Cursor = ""
			break
		}
		st.Cursor = resp.Metadata.NextCursor
	}

	n := len(st.Servers)
	if syncErr == nil {
		if err := writeCache(&registryCache{FetchedAt: time.Now().UTC(), Servers: st.Servers}); err != nil {
			return 0, err
		}
		_ = os.Remove(resumePath())
		return n, nil
	}
	if n == 0 {
		return 0, syncErr
	}
	if err := writeFileJSON(resumePath(), &st); err != nil {
		return 0, err
	}
	stopped := fmt.Sprintf("mcp registry sync stopped after %d servers (page %d), run sync again to continue from there", n, st.Pages)
	if hasCompleteCache() {
		return n, fmt.Errorf("%s; kept the last complete cache until then: %w", stopped, syncErr)
	}
	if err := writeCache(&registryCache{FetchedAt: time.Now().UTC(), Servers: st.Servers, Partial: true}); err != nil {
		return 0, err
	}
	return n, fmt.Errorf("%s: %w", stopped, syncErr)
}

// loadResume returns the stopped walk to continue, or a fresh one when there
// is none, it cannot be read, or it is older than resumeMaxAge.
func loadResume() syncResume {
	fresh := syncResume{StartedAt: time.Now().UTC()}
	raw, err := os.ReadFile(resumePath())
	if err != nil {
		return fresh
	}
	var st syncResume
	if json.Unmarshal(raw, &st) != nil || st.Cursor == "" || time.Since(st.StartedAt) > resumeMaxAge {
		return fresh
	}
	return st
}

func hasCompleteCache() bool {
	c, err := loadCache()
	return err == nil && !c.Partial
}

func pageURL(cursor string) string {
	q := url.Values{"limit": {"100"}, "version": {"latest"}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	return registryServersURL + "?" + q.Encode()
}

func fetchPageWithRetry(ctx context.Context, pageURL string) (*serverListResponse, error) {
	wait := retryBackoff
	for attempt := 1; ; attempt++ {
		resp, err := fetchPage(ctx, pageURL)
		if err == nil || attempt == pageAttempts || ctx.Err() != nil || !retryable(err) {
			return resp, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(wait):
		}
		wait *= 2
	}
}

// statusError is a non-200 reply from the registry.
type statusError int

func (e statusError) Error() string { return fmt.Sprintf("mcp registry fetch: HTTP %d", int(e)) }

// retryable is false for 4xx other than 429, which the same request will hit
// again. A per-request timeout is retried: only the caller's ctx ends the sync.
func retryable(err error) bool {
	var code statusError
	if errors.As(err, &code) {
		return code == http.StatusTooManyRequests || code >= 500
	}
	return true
}

func fetchPage(ctx context.Context, pageURL string) (*serverListResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", build.UserAgent())

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("mcp registry fetch: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp.StatusCode)
	}

	limited := io.LimitReader(resp.Body, maxResponseBytes+1)
	var out serverListResponse
	if err := json.NewDecoder(limited).Decode(&out); err != nil {
		return nil, fmt.Errorf("mcp registry parse: %w", err)
	}
	return &out, nil
}

// Synced reports whether `hyctl mcp registry sync` has written a cache.
func Synced() bool {
	_, err := os.Stat(cachePath())
	return err == nil
}

// LoadCache reads the local sync cache. Returns an error wrapping
// os.ErrNotExist-checkable state when sync has never run.
func loadCache() (*registryCache, error) {
	raw, err := os.ReadFile(cachePath())
	if err != nil {
		return nil, err
	}
	var c registryCache
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("mcp registry cache corrupt: %w", err)
	}
	c.Servers = latestPerName(c.Servers)
	return &c, nil
}

// latestPerName keeps one record per server name, in first-seen order. The
// registry lists every published version unless asked for version=latest,
// sorted by version as text, so "0.2.9" comes after "0.2.18".
func latestPerName(servers []ServerRecord) []ServerRecord {
	pos := make(map[string]int, len(servers))
	var out []ServerRecord
	for _, srv := range servers {
		i, seen := pos[srv.Name]
		if !seen {
			pos[srv.Name] = len(out)
			out = append(out, srv)
		} else if newerRecord(srv, out[i]) {
			out[i] = srv
		}
	}
	return out
}

// newerRecord follows the registry's own rule: its isLatest flag first, then
// semver, and a semver version beats a non-semver one. The registry orders two
// non-semver versions by publish time, which the cache does not keep, so the
// last fallback is a fixed text order.
func newerRecord(a, b ServerRecord) bool {
	if a.IsLatest != b.IsLatest {
		return a.IsLatest
	}
	aSem, bSem := util.IsSemver(a.Version), util.IsSemver(b.Version)
	if aSem != bSem {
		return aSem
	}
	if aSem {
		if util.SemverGT(a.Version, b.Version) {
			return true
		}
		if util.SemverGT(b.Version, a.Version) {
			return false
		}
	}
	return a.Version > b.Version
}

func writeCache(c *registryCache) error { return writeFileJSON(cachePath(), c) }

func writeFileJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	defer func() { _ = os.Remove(tmp) }()

	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return os.WriteFile(path, raw, 0o600)
	}
	return nil
}
