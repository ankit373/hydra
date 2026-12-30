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

// Sync fetches the latest version of every server in the official MCP
// registry (paginated) and writes it to the local cache. Returns the number of
// servers written. onProgress, if non-nil, is called after every page.
//
// If a page still fails after its retries, or the page cap is hit, the servers
// fetched so far are written with Partial set, and Sync returns their count
// with the error. Nothing is written when no page succeeded, or when that
// would replace a complete cache.
func Sync(ctx context.Context, onProgress func(page, serversSoFar int)) (int, error) {
	var servers []ServerRecord
	var syncErr error
	cursor := ""

	for page := 1; ; page++ {
		if page > maxPages {
			syncErr = fmt.Errorf("mcp registry: stopped at the %d-page cap", maxPages)
			break
		}
		resp, err := fetchPageWithRetry(ctx, pageURL(cursor))
		if err != nil {
			syncErr = err
			break
		}
		for _, item := range resp.Servers {
			srv := item.Server
			srv.IsLatest = item.Meta.Official.IsLatest
			servers = append(servers, srv)
		}
		if onProgress != nil {
			onProgress(page, len(servers))
		}
		if resp.Metadata.NextCursor == "" {
			break
		}
		cursor = resp.Metadata.NextCursor
	}

	if syncErr != nil && len(servers) == 0 {
		return 0, syncErr
	}
	partial := syncErr != nil
	if partial && hasCompleteCache() {
		return 0, fmt.Errorf("mcp registry sync stopped after %d servers, kept the last complete cache: %w",
			len(servers), syncErr)
	}
	if err := writeCache(&registryCache{FetchedAt: time.Now().UTC(), Servers: servers, Partial: partial}); err != nil {
		return 0, err
	}
	if partial {
		return len(servers), fmt.Errorf("mcp registry sync stopped after %d servers: %w", len(servers), syncErr)
	}
	return len(servers), nil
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

func writeCache(c *registryCache) error {
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	path := cachePath()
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
