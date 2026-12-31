// SPDX-License-Identifier: MIT

package mcpregistry

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func withFakeRegistry(t *testing.T, pages [][]ServerRecord) {
	t.Helper()
	page := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if page >= len(pages) {
			_ = json.NewEncoder(w).Encode(serverListResponse{})
			return
		}
		items := make([]serverListItem, len(pages[page]))
		for i, s := range pages[page] {
			items[i] = serverListItem{Server: s}
		}
		resp := serverListResponse{Servers: items}
		page++
		if page < len(pages) {
			resp.Metadata.NextCursor = "next"
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)

	origURL := registryServersURL
	registryServersURL = srv.URL
	t.Cleanup(func() { registryServersURL = origURL })
}

func withTempHydraHome(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HYDRA_HOME", dir)
}

func TestSync_SinglePage(t *testing.T) {
	withTempHydraHome(t)
	withFakeRegistry(t, [][]ServerRecord{
		{{Name: "io.github.foo/bar", Packages: []Package{{RegistryType: "npm", Identifier: "bar-mcp"}}}},
	})

	n, err := Sync(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("Sync() = %d, want 1", n)
	}

	cache, err := loadCache()
	if err != nil {
		t.Fatal(err)
	}
	if len(cache.Servers) != 1 || cache.Servers[0].Name != "io.github.foo/bar" {
		t.Errorf("unexpected cache contents: %+v", cache.Servers)
	}
}

func TestSync_FollowsPagination(t *testing.T) {
	withTempHydraHome(t)
	withFakeRegistry(t, [][]ServerRecord{
		{{Name: "a"}},
		{{Name: "b"}},
		{{Name: "c"}},
	})

	n, err := Sync(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("Sync() = %d, want 3 (pagination should be followed to the end)", n)
	}
}

func TestSync_ReportsProgressPerPage(t *testing.T) {
	withTempHydraHome(t)
	withFakeRegistry(t, [][]ServerRecord{
		{{Name: "a"}},
		{{Name: "b"}, {Name: "c"}},
	})

	var pages []int
	var counts []int
	_, err := Sync(context.Background(), func(page, soFar int) {
		pages = append(pages, page)
		counts = append(counts, soFar)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 2 || pages[0] != 1 || pages[1] != 2 {
		t.Errorf("pages = %v, want [1 2]", pages)
	}
	if len(counts) != 2 || counts[0] != 1 || counts[1] != 3 {
		t.Errorf("counts = %v, want [1 3] (cumulative)", counts)
	}
}

func TestSync_HTTPErrorPropagates(t *testing.T) {
	withTempHydraHome(t)
	noRetryWait(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	origURL := registryServersURL
	registryServersURL = srv.URL
	defer func() { registryServersURL = origURL }()

	if _, err := Sync(context.Background(), nil); err == nil {
		t.Fatal("expected an error from a 500 response")
	}
}

func TestWriteCache_CreatesParentDir(t *testing.T) {
	withTempHydraHome(t)
	if err := writeCache(&registryCache{Servers: []ServerRecord{{Name: "x"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := loadCache(); err != nil {
		t.Fatalf("loadCache after writeCache: %v", err)
	}
}

func TestCachePath_IsUnderHydraHome(t *testing.T) {
	withTempHydraHome(t)
	got := cachePath()
	want := "mcp_registry_cache.json"
	if filepath.Base(got) != want {
		t.Errorf("cachePath() base = %q, want %q", filepath.Base(got), want)
	}
}

func TestSync_IsLatestComesFromRegistryMetaNotServerJSON(t *testing.T) {
	withTempHydraHome(t)
	body := `{"servers":[
		{"server":{"name":"a","version":"1.0.0","isLatest":true},
		 "_meta":{"io.modelcontextprotocol.registry/official":{"isLatest":false}}},
		{"server":{"name":"b","version":"1.0.0"},
		 "_meta":{"io.modelcontextprotocol.registry/official":{"isLatest":true}}}
	],"metadata":{}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	origURL := registryServersURL
	registryServersURL = srv.URL
	t.Cleanup(func() { registryServersURL = origURL })

	if _, err := Sync(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	cache, err := loadCache()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, s := range cache.Servers {
		got[s.Name] = s.IsLatest
	}
	if got["a"] || !got["b"] {
		t.Errorf("IsLatest = %v, want a=false (server.json claim ignored), b=true", got)
	}
}

func TestLatestPerName(t *testing.T) {
	cases := []struct {
		name     string
		versions []ServerRecord
		want     string
	}{
		{"semver, not text order", []ServerRecord{
			{Version: "0.2.0"}, {Version: "0.2.18"}, {Version: "0.2.9"},
		}, "0.2.18"},
		{"registry flag wins over semver", []ServerRecord{
			{Version: "0.3.0"}, {Version: "0.2.0", IsLatest: true},
		}, "0.2.0"},
		{"semver beats non-semver", []ServerRecord{
			{Version: "2024-12-01"}, {Version: "0.0.1"}, {Version: "zzz"},
		}, "0.0.1"},
		{"two-part version is not semver", []ServerRecord{
			{Version: "9.9"}, {Version: "1.0.0"},
		}, "1.0.0"},
		{"release beats its prerelease", []ServerRecord{
			{Version: "1.0.0"}, {Version: "1.0.0-rc.1"},
		}, "1.0.0"},
		{"non-semver falls back to a fixed order", []ServerRecord{
			{Version: "2024-12-01"}, {Version: "2025-01-02"},
		}, "2025-01-02"},
	}
	for _, tc := range cases {
		for _, order := range [][]ServerRecord{tc.versions, reversed(tc.versions)} {
			in := make([]ServerRecord, len(order))
			for i, r := range order {
				r.Name = "x"
				in[i] = r
			}
			got := latestPerName(in)
			if len(got) != 1 || got[0].Version != tc.want {
				t.Errorf("%s: got %+v, want one record at %s", tc.name, got, tc.want)
			}
		}
	}
}

func TestLatestPerName_KeepsFirstSeenOrderAcrossNames(t *testing.T) {
	got := latestPerName([]ServerRecord{
		{Name: "b", Version: "1.0.0"}, {Name: "a", Version: "1.0.0"}, {Name: "b", Version: "1.1.0"},
	})
	if len(got) != 2 || got[0].Name != "b" || got[0].Version != "1.1.0" || got[1].Name != "a" {
		t.Errorf("got %+v", got)
	}
}

func reversed(in []ServerRecord) []ServerRecord {
	out := make([]ServerRecord, len(in))
	for i, r := range in {
		out[len(in)-1-i] = r
	}
	return out
}

func noRetryWait(t *testing.T) {
	t.Helper()
	orig := retryBackoff
	retryBackoff = 0
	t.Cleanup(func() { retryBackoff = orig })
}

// withScriptedRegistry serves page i of pages for cursor "c<i>". fail(page, attempt)
// returning a status other than 200 makes that attempt fail with it.
func withScriptedRegistry(t *testing.T, pages [][]ServerRecord, fail func(page, attempt int) int) *[]string {
	t.Helper()
	var queries []string
	attempts := map[int]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		page := 0
		if c := r.URL.Query().Get("cursor"); c != "" {
			page = int(c[len(c)-1] - '0')
		}
		attempts[page]++
		if code := fail(page, attempts[page]); code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		items := make([]serverListItem, len(pages[page]))
		for i, s := range pages[page] {
			items[i] = serverListItem{Server: s}
		}
		resp := serverListResponse{Servers: items}
		if page+1 < len(pages) {
			resp.Metadata.NextCursor = "c" + string(rune('0'+page+1))
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	origURL := registryServersURL
	registryServersURL = srv.URL
	t.Cleanup(func() { registryServersURL = origURL })
	return &queries
}

func TestSync_AsksForLatestOnlyAndEncodesTheCursor(t *testing.T) {
	withTempHydraHome(t)
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		got = append(got, q.Get("limit")+" "+q.Get("version")+" "+q.Get("cursor"))
		resp := serverListResponse{Servers: []serverListItem{{Server: ServerRecord{Name: "a"}}}}
		if q.Get("cursor") == "" {
			resp.Metadata.NextCursor = "io.x/y:1.0.0+build.1&z"
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	origURL := registryServersURL
	registryServersURL = srv.URL
	t.Cleanup(func() { registryServersURL = origURL })

	if _, err := Sync(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	want := []string{"100 latest ", "100 latest io.x/y:1.0.0+build.1&z"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("queries = %q, want %q (cursor must arrive exactly as returned)", got, want)
	}
}

func TestSync_RetriesATransientPageFailure(t *testing.T) {
	withTempHydraHome(t)
	noRetryWait(t)
	withScriptedRegistry(t, [][]ServerRecord{{{Name: "a"}}, {{Name: "b"}}}, func(page, attempt int) int {
		if page == 1 && attempt < pageAttempts {
			return http.StatusBadGateway
		}
		return http.StatusOK
	})

	n, err := Sync(context.Background(), nil)
	if err != nil || n != 2 {
		t.Fatalf("Sync() = %d, %v; want 2, nil after retrying page 2", n, err)
	}
	cache, err := loadCache()
	if err != nil {
		t.Fatal(err)
	}
	if cache.Partial {
		t.Error("a sync that finished is marked partial")
	}
}

func TestSync_KeepsWhatWasFetchedWhenAPageKeepsFailing(t *testing.T) {
	withTempHydraHome(t)
	noRetryWait(t)
	withScriptedRegistry(t, [][]ServerRecord{{{Name: "a"}, {Name: "b"}}, {{Name: "c"}}}, func(page, _ int) int {
		if page == 1 {
			return http.StatusServiceUnavailable
		}
		return http.StatusOK
	})

	n, err := Sync(context.Background(), nil)
	if err == nil || n != 2 {
		t.Fatalf("Sync() = %d, %v; want 2 and an error", n, err)
	}
	cache, err := loadCache()
	if err != nil {
		t.Fatalf("partial cache not written: %v", err)
	}
	if !cache.Partial || len(cache.Servers) != 2 {
		t.Errorf("cache = partial %v with %d servers, want partial with 2", cache.Partial, len(cache.Servers))
	}
}

func TestSync_WritesNothingWhenTheFirstPageFails(t *testing.T) {
	withTempHydraHome(t)
	noRetryWait(t)
	withScriptedRegistry(t, [][]ServerRecord{{{Name: "a"}}}, func(int, int) int {
		return http.StatusInternalServerError
	})

	if n, err := Sync(context.Background(), nil); err == nil || n != 0 {
		t.Fatalf("Sync() = %d, %v; want 0 and an error", n, err)
	}
	if Synced() {
		t.Error("a sync that fetched nothing wrote a cache")
	}
}

func TestSync_DoesNotRetryAClientError(t *testing.T) {
	withTempHydraHome(t)
	noRetryWait(t)
	queries := withScriptedRegistry(t, [][]ServerRecord{{{Name: "a"}}}, func(int, int) int {
		return http.StatusBadRequest
	})

	if _, err := Sync(context.Background(), nil); err == nil {
		t.Fatal("expected an error from a 400")
	}
	if len(*queries) != 1 {
		t.Errorf("a 400 was tried %d times, want 1", len(*queries))
	}
}

func TestSync_RetriesTooManyRequests(t *testing.T) {
	withTempHydraHome(t)
	noRetryWait(t)
	queries := withScriptedRegistry(t, [][]ServerRecord{{{Name: "a"}}}, func(int, int) int {
		return http.StatusTooManyRequests
	})

	if _, err := Sync(context.Background(), nil); err == nil {
		t.Fatal("expected an error")
	}
	if len(*queries) != pageAttempts {
		t.Errorf("a 429 was tried %d times, want %d", len(*queries), pageAttempts)
	}
}

func TestSync_CancelStopsRetrying(t *testing.T) {
	withTempHydraHome(t)
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		cancel()
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)
	origURL := registryServersURL
	registryServersURL = srv.URL
	t.Cleanup(func() { registryServersURL = origURL })

	if _, err := Sync(ctx, nil); err == nil {
		t.Fatal("expected an error")
	}
	if calls.Load() != 1 {
		t.Errorf("page tried %d times after cancel, want 1", calls.Load())
	}
}

func TestSync_PartialNeverReplacesACompleteCache(t *testing.T) {
	withTempHydraHome(t)
	noRetryWait(t)
	complete := []ServerRecord{{Name: "a"}, {Name: "b"}, {Name: "c"}}
	if err := writeCache(&registryCache{Servers: complete}); err != nil {
		t.Fatal(err)
	}
	withScriptedRegistry(t, [][]ServerRecord{{{Name: "a"}}, {{Name: "b"}}}, func(page, _ int) int {
		if page == 1 {
			return http.StatusBadGateway
		}
		return http.StatusOK
	})

	if n, err := Sync(context.Background(), nil); err == nil || n != 1 {
		t.Fatalf("Sync() = %d, %v; want 1 saved toward the next sync, and an error", n, err)
	}
	cache, err := loadCache()
	if err != nil {
		t.Fatal(err)
	}
	if cache.Partial || len(cache.Servers) != len(complete) {
		t.Errorf("complete cache replaced: partial %v, %d servers", cache.Partial, len(cache.Servers))
	}
}

func TestSync_PartialReplacesAPartialCache(t *testing.T) {
	withTempHydraHome(t)
	noRetryWait(t)
	if err := writeCache(&registryCache{Servers: []ServerRecord{{Name: "old"}}, Partial: true}); err != nil {
		t.Fatal(err)
	}
	withScriptedRegistry(t, [][]ServerRecord{{{Name: "a"}, {Name: "b"}}, {{Name: "c"}}}, func(page, _ int) int {
		if page == 1 {
			return http.StatusBadGateway
		}
		return http.StatusOK
	})

	if n, err := Sync(context.Background(), nil); err == nil || n != 2 {
		t.Fatalf("Sync() = %d, %v; want 2 and an error", n, err)
	}
	cache, err := loadCache()
	if err != nil {
		t.Fatal(err)
	}
	if !cache.Partial || len(cache.Servers) != 2 || cache.Servers[0].Name != "a" {
		t.Errorf("cache = partial %v %+v, want the 2 fresh servers", cache.Partial, cache.Servers)
	}
}

// A walk longer than one run (the desktop app gives a sync 5 minutes, the
// registry takes about 25) must finish across several runs (#2216).
func TestSync_ContinuesFromThePageThatFailed(t *testing.T) {
	withTempHydraHome(t)
	noRetryWait(t)
	down := true
	queries := withScriptedRegistry(t, [][]ServerRecord{{{Name: "a"}}, {{Name: "b"}}, {{Name: "c"}}}, func(page, _ int) int {
		if page == 1 && down {
			return http.StatusBadGateway
		}
		return http.StatusOK
	})
	if _, err := Sync(context.Background(), nil); err == nil {
		t.Fatal("expected the first run to stop at page 2")
	}

	down = false
	*queries = nil
	var pages []int
	n, err := Sync(context.Background(), func(page, _ int) { pages = append(pages, page) })
	if err != nil || n != 3 {
		t.Fatalf("Sync() = %d, %v; want 3, nil", n, err)
	}
	if len(*queries) != 2 || !strings.Contains((*queries)[0], "cursor=c1") {
		t.Errorf("second run asked %q, want to start at cursor c1", *queries)
	}
	if len(pages) != 2 || pages[0] != 2 || pages[1] != 3 {
		t.Errorf("progress pages = %v, want [2 3]", pages)
	}
	cache, err := loadCache()
	if err != nil {
		t.Fatal(err)
	}
	if cache.Partial || len(cache.Servers) != 3 {
		t.Errorf("cache = partial %v with %d servers, want complete with 3", cache.Partial, len(cache.Servers))
	}
	if _, err := os.Stat(resumePath()); !os.IsNotExist(err) {
		t.Errorf("a finished walk left its resume file behind: %v", err)
	}
}

// A refresh over a complete cache keeps that cache for audits while it is
// part way, and still gets to the end.
func TestSync_RefreshResumesWithoutTouchingTheCompleteCache(t *testing.T) {
	withTempHydraHome(t)
	noRetryWait(t)
	if err := writeCache(&registryCache{Servers: []ServerRecord{{Name: "old1"}, {Name: "old2"}, {Name: "old3"}}}); err != nil {
		t.Fatal(err)
	}
	down := true
	withScriptedRegistry(t, [][]ServerRecord{{{Name: "a"}}, {{Name: "b"}}}, func(page, _ int) int {
		if page == 1 && down {
			return http.StatusBadGateway
		}
		return http.StatusOK
	})
	if _, err := Sync(context.Background(), nil); err == nil {
		t.Fatal("expected the first run to stop")
	}
	if cache, _ := loadCache(); cache == nil || len(cache.Servers) != 3 || cache.Partial {
		t.Fatalf("complete cache replaced mid-refresh: %+v", cache)
	}

	down = false
	if n, err := Sync(context.Background(), nil); err != nil || n != 2 {
		t.Fatalf("Sync() = %d, %v; want 2, nil", n, err)
	}
	cache, err := loadCache()
	if err != nil {
		t.Fatal(err)
	}
	if cache.Partial || len(cache.Servers) != 2 || cache.Servers[0].Name != "a" {
		t.Errorf("cache = partial %v %+v, want the 2 fresh servers", cache.Partial, cache.Servers)
	}
}

func TestSync_StartsOverWhenTheSavedCursorIsRefused(t *testing.T) {
	withTempHydraHome(t)
	noRetryWait(t)
	stale := syncResume{StartedAt: time.Now().UTC(), Cursor: "c1", Pages: 1, Servers: []ServerRecord{{Name: "gone"}}}
	if err := writeFileJSON(resumePath(), &stale); err != nil {
		t.Fatal(err)
	}
	withScriptedRegistry(t, [][]ServerRecord{{{Name: "a"}}, {{Name: "b"}}}, func(page, attempt int) int {
		if page == 1 && attempt == 1 {
			return http.StatusBadRequest
		}
		return http.StatusOK
	})
	n, err := Sync(context.Background(), nil)
	if err != nil || n != 2 {
		t.Fatalf("Sync() = %d, %v; want 2, nil", n, err)
	}
	cache, err := loadCache()
	if err != nil {
		t.Fatal(err)
	}
	if len(cache.Servers) != 2 || cache.Servers[0].Name != "a" {
		t.Errorf("cache = %+v, want a and b with nothing from the refused walk", cache.Servers)
	}
}

func TestSync_IgnoresAWalkOlderThanAWeek(t *testing.T) {
	withTempHydraHome(t)
	old := syncResume{StartedAt: time.Now().Add(-resumeMaxAge - time.Hour), Cursor: "c1", Pages: 1, Servers: []ServerRecord{{Name: "old"}}}
	if err := writeFileJSON(resumePath(), &old); err != nil {
		t.Fatal(err)
	}
	queries := withScriptedRegistry(t, [][]ServerRecord{{{Name: "a"}}, {{Name: "b"}}}, func(int, int) int { return http.StatusOK })
	if n, err := Sync(context.Background(), nil); err != nil || n != 2 {
		t.Fatalf("Sync() = %d, %v; want 2, nil", n, err)
	}
	if strings.Contains((*queries)[0], "cursor=") {
		t.Errorf("first query %q resumed a week-old walk", (*queries)[0])
	}
}
