// SPDX-License-Identifier: MIT

package mcpregistry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
// loop) can't hang hyctl forever. At 100/page this covers 500k servers,
// several times the entire known registry.
const maxPages = 5000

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

// Sync fetches the full official MCP registry (paginated) and writes it to
// the local cache. Returns the number of servers written. onProgress, if
// non-nil, is called after every page, the full registry is thousands of
// servers over dozens of sequential requests, easily a minute or two, and a
// caller driving a CLI needs that to show something rather than sit silent.
func Sync(ctx context.Context, onProgress func(page, serversSoFar int)) (int, error) {
	var servers []ServerRecord
	cursor := ""

	for page := 1; page <= maxPages; page++ {
		url := registryServersURL + "?limit=100"
		if cursor != "" {
			url += "&cursor=" + cursor
		}

		resp, err := fetchPage(ctx, url)
		if err != nil {
			return 0, err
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

	if err := writeCache(&registryCache{FetchedAt: time.Now().UTC(), Servers: servers}); err != nil {
		return 0, err
	}
	return len(servers), nil
}

func fetchPage(ctx context.Context, url string) (*serverListResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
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
		return nil, fmt.Errorf("mcp registry fetch: HTTP %d", resp.StatusCode)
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
