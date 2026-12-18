package catalog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// seedIndex writes a cached index as the remote's own cacheIndex would,
// recording the URL it came from.
func seedIndex(t *testing.T, r *Remote, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(r.IndexPath()), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.IndexPath(), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.sourcePath(), []byte(r.baseURL), 0644); err != nil {
		t.Fatal(err)
	}
}

// seedStaleIndex seeds a cached index and backdates it past the TTL, so the
// next read takes the revalidation path.
func seedStaleIndex(t *testing.T, r *Remote, body string) {
	t.Helper()
	seedIndex(t, r, body)
	stale := time.Now().Add(-indexTTL - time.Hour)
	if err := os.Chtimes(r.IndexPath(), stale, stale); err != nil {
		t.Fatal(err)
	}
}

// fakeHTTP returns an HTTPGet that serves a fixed map of url → body, ignoring
// any query string (Refresh cache-busts index.json with one).
func fakeHTTP(bodies map[string]string) HTTPGet {
	return func(url string) (*http.Response, error) {
		if i := strings.IndexByte(url, '?'); i >= 0 {
			url = url[:i]
		}
		body, ok := bodies[url]
		if !ok {
			return &http.Response{
				StatusCode: 404,
				Body:       io.NopCloser(strings.NewReader("not found")),
			}, nil
		}
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(bytes.NewReader([]byte(body))),
		}, nil
	}
}

const testIndex = `{
  "version": 1,
  "updated": "2026-01-01T00:00:00Z",
  "packages": {
    "rg": {"name": "ripgrep", "version": "14.1.0", "path": "packages/rg", "tags": ["cli"], "description": "fast grep", "provides": "search", "requires": ["jdk>=17"]},
    "code": {"name": "VS Code", "version": "1.98.2", "path": "packages/code", "tags": ["editor"], "description": "editor"}
  }
}`

const remoteManifest = `id: rg
name: ripgrep
version: "14.1.0"
sources:
  - url: https://example.com/rg.tar.gz
    sha256: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
bin:
  - name: rg
    path: "{app}/rg"
`

func TestRemoteListAndLoad(t *testing.T) {
	cache := t.TempDir()
	r := NewRemote("https://x", cache)
	r.WithHTTPGet(fakeHTTP(map[string]string{
		"https://x/index.json":                testIndex,
		"https://x/packages/rg/manifest.yaml": remoteManifest,
	}))

	pkgs, err := r.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 2 {
		t.Errorf("expected 2 pkgs, got %d", len(pkgs))
	}
	for _, pkg := range pkgs {
		if pkg.ID == "rg" && (pkg.Provides != "search" || len(pkg.Requires) != 1 || pkg.Requires[0] != "jdk>=17") {
			t.Errorf("rg capability metadata = provides %q, requires %v", pkg.Provides, pkg.Requires)
		}
	}

	m, err := r.Load("rg")
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != "14.1.0" {
		t.Errorf("version=%q", m.Version)
	}
}

func TestRemoteLoadFileSafeRelPath(t *testing.T) {
	r := NewRemote("https://x", t.TempDir())
	r.WithHTTPGet(fakeHTTP(map[string]string{
		"https://x/index.json":           testIndex,
		"https://x/packages/rg/build.sh": "#!/bin/sh\n",
	}))

	data, err := r.LoadFile("rg", "build.sh")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "#!/bin/sh\n" {
		t.Errorf("got %q", data)
	}

	if _, err := r.LoadFile("rg", "../../passwd"); err == nil {
		t.Error("traversal should be rejected")
	}
	if _, err := r.LoadFile("../rg", "build.sh"); err == nil {
		t.Error("invalid package id should be rejected")
	}
}

// Every index failure leaves the catalog unable to answer: a 404 on index.json
// means the root is wrong, which says nothing about whether a package exists.
func TestRemoteIndexFailuresAreUnavailable(t *testing.T) {
	cases := []struct {
		name string
		get  HTTPGet
	}{
		{"HTTP 404", fakeHTTP(nil)},
		{"HTTP 500", func(string) (*http.Response, error) {
			return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(""))}, nil
		}},
		{"network error", func(string) (*http.Response, error) {
			return nil, fmt.Errorf("dial tcp: lookup x: no such host")
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := NewRemote("https://x", t.TempDir()).WithHTTPGet(c.get)
			_, err := r.List()
			if !errors.Is(err, ErrUnavailable) {
				t.Errorf("got %v, want ErrUnavailable", err)
			}
			if errors.Is(err, ErrNotFound) {
				t.Errorf("an unreachable catalog must not claim a package is absent: %v", err)
			}
		})
	}
}

// A manifest missing from a catalog whose index is fine is the one case that
// means "not carried here", so resolution may move to the next catalog.
func TestRemoteMissingManifestIsNotFound(t *testing.T) {
	r := NewRemote("https://x", t.TempDir()).WithHTTPGet(fakeHTTP(map[string]string{
		"https://x/index.json": testIndex,
	}))
	_, err := r.Load("rg") // in the index, absent from the fake server
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound", err)
	}
	if errors.Is(err, ErrUnavailable) {
		t.Errorf("a reachable catalog that lacks the manifest is not unavailable: %v", err)
	}
}

func TestRemoteCachesIndex(t *testing.T) {
	cache := t.TempDir()
	calls := 0
	r := NewRemote("https://x", cache)
	r.WithHTTPGet(func(url string) (*http.Response, error) {
		calls++
		if url == "https://x/index.json" {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(testIndex))}, nil
		}
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
	})

	if _, err := r.List(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.List(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("expected 1 HTTP call (in-memory cache), got %d", calls)
	}

	calls = 0
	r2 := NewRemote("https://x", cache)
	r2.WithHTTPGet(func(url string) (*http.Response, error) {
		calls++
		return nil, fmt.Errorf("should not be called")
	})
	if _, err := r2.List(); err != nil {
		t.Fatalf("expected on-disk cache to satisfy: %v", err)
	}
	if calls != 0 {
		t.Errorf("expected 0 HTTP calls, got %d", calls)
	}
}

// Refresh (what `bunny update` calls) must not be answered from the in-memory
// index and must cache-bust the request: raw.githubusercontent.com fronts
// index.json with a CDN that keeps serving a pre-push copy for several
// minutes, and a plain re-request to the same URL would just hit that edge
// cache again instead of the origin's latest copy.
func TestRemoteRefreshBypassesCacheAndBustsCDN(t *testing.T) {
	cache := t.TempDir()
	var urls []string
	served := testIndex
	r := NewRemote("https://x", cache).WithHTTPGet(func(url string) (*http.Response, error) {
		urls = append(urls, url)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(served))}, nil
	})

	if _, err := r.List(); err != nil { // primes the in-memory + on-disk cache
		t.Fatal(err)
	}
	if err := r.Refresh(); err != nil {
		t.Fatal(err)
	}
	if len(urls) != 2 {
		t.Fatalf("expected 2 HTTP calls (initial load + forced refresh), got %d: %v", len(urls), urls)
	}
	refreshed := urls[1]
	if !strings.HasPrefix(refreshed, "https://x/index.json?") {
		t.Errorf("Refresh url = %q, want a cache-busted https://x/index.json?...", refreshed)
	}
	if refreshed == urls[0] {
		t.Errorf("Refresh reused the plain index url %q; want a distinct cache-busting query", refreshed)
	}
}

// A remote caches inside the directory it is given, and nowhere else: that is
// what lets the caller hand each catalog its own and keep two from colliding.
func TestRemoteCachesInsideItsOwnDirectory(t *testing.T) {
	dir := t.TempDir()
	r := NewRemote("https://x", dir).WithHTTPGet(fakeHTTP(map[string]string{
		"https://x/index.json": testIndex,
	}))
	if _, err := r.List(); err != nil {
		t.Fatal(err)
	}
	if got := r.IndexPath(); filepath.Dir(got) != dir {
		t.Errorf("cached to %s, want a file directly under %s", got, dir)
	}
	if _, err := os.Stat(r.IndexPath()); err != nil {
		t.Errorf("index not cached: %v", err)
	}
}

func TestRemoteRefreshesExpiredIndexAndFallsBackWhenOffline(t *testing.T) {
	cache := t.TempDir()
	freshIndex := strings.Replace(testIndex, `"version": "14.1.0"`, `"version": "15.0.0"`, 1)
	r := NewRemote("https://x", cache).WithHTTPGet(fakeHTTP(map[string]string{
		"https://x/index.json": freshIndex,
	}))
	indexPath := r.IndexPath()
	seedStaleIndex(t, r, testIndex)
	pkgs, err := r.List()
	if err != nil {
		t.Fatal(err)
	}
	var refreshed bool
	for _, pkg := range pkgs {
		if pkg.ID == "rg" && pkg.Version == "15.0.0" {
			refreshed = true
			break
		}
	}
	if !refreshed {
		t.Fatalf("stale index was not refreshed: %+v", pkgs)
	}

	stale := time.Now().Add(-indexTTL - time.Hour)
	if err := os.Chtimes(indexPath, stale, stale); err != nil {
		t.Fatal(err)
	}
	offline := NewRemote("https://x", cache).WithHTTPGet(func(string) (*http.Response, error) {
		return nil, errors.New("offline")
	})
	if _, err := offline.List(); err != nil {
		t.Fatalf("stale cache should remain usable offline: %v", err)
	}
}

// TestRemoteStaleIndexDoesNotBlockOnSlowFetch pins #10: a stale index must be
// served immediately when the revalidation fetch is slow, rather than stalling
// the command for the full HTTP timeout. The in-flight fetch still refreshes
// the on-disk cache in the background.
func TestRemoteStaleIndexDoesNotBlockOnSlowFetch(t *testing.T) {
	cache := t.TempDir()
	freshIndex := strings.Replace(testIndex, `"version": "14.1.0"`, `"version": "15.0.0"`, 1)
	release := make(chan struct{})
	r := NewRemote("https://x", cache).WithHTTPGet(func(url string) (*http.Response, error) {
		<-release // simulate a slow/flaky link
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader(freshIndex)),
		}, nil
	})
	r.revalidateTimeout = 20 * time.Millisecond
	indexPath := r.IndexPath()
	seedStaleIndex(t, r, testIndex)

	start := time.Now()
	pkgs, err := r.List()
	elapsed := time.Since(start)
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	if elapsed > 2*time.Second {
		close(release)
		t.Fatalf("List blocked on slow fetch for %v; should serve stale immediately", elapsed)
	}
	// Served the stale cache (rg is still 14.1.0, not the fresh 15.0.0).
	for _, pkg := range pkgs {
		if pkg.ID == "rg" && pkg.Version != "14.1.0" {
			t.Fatalf("expected stale rg 14.1.0, got %s", pkg.Version)
		}
	}

	// Let the background revalidation finish; it must refresh the on-disk cache.
	close(release)
	r.Wait()
	data, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "15.0.0") {
		t.Fatalf("background revalidation did not refresh the cache: %s", data)
	}
}

func TestListCached(t *testing.T) {
	dir := t.TempDir()
	idx := `{"version":1,"packages":{"jdk-21":{"name":"JDK 21","version":"21","path":"packages/jdk-21","description":"d"}}}`
	// A get func that fails — proves ListCached never touches the network.
	r := NewRemote("https://example.invalid", dir).WithHTTPGet(func(string) (*http.Response, error) {
		return nil, fmt.Errorf("network must not be used")
	})
	seedIndex(t, r, idx)
	pkgs, err := r.ListCached()
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 || pkgs[0].ID != "jdk-21" {
		t.Fatalf("got %+v", pkgs)
	}

	// No cache file → error (caller treats as empty), still no network.
	r2 := NewRemote("https://example.invalid", t.TempDir()).WithHTTPGet(func(string) (*http.Response, error) {
		return nil, fmt.Errorf("network must not be used")
	})
	if _, err := r2.ListCached(); err == nil {
		t.Error("expected error when no cache present")
	}
}

// A remote that can reach neither the network nor a cache must say so with
// ErrUnavailable, not ErrNotFound: Composite falls through either way, but
// only ErrUnavailable is honest about a catalog that might carry the package.
func TestRemoteReportsUnavailableWithoutIndex(t *testing.T) {
	r := NewRemote("https://x", t.TempDir()).WithHTTPGet(func(string) (*http.Response, error) {
		return nil, errors.New("offline")
	})
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"Lookup", func() error { _, err := r.Lookup("rg"); return err }()},
		{"List", func() error { _, err := r.List(); return err }()},
		{"Load", func() error { _, err := r.Load("rg"); return err }()},
		{"LoadFile", func() error { _, err := r.LoadFile("rg", "prepare.sh"); return err }()},
	} {
		if !errors.Is(tc.err, ErrUnavailable) {
			t.Errorf("%s: got %v, want ErrUnavailable", tc.name, tc.err)
		}
		if errors.Is(tc.err, ErrNotFound) {
			t.Errorf("%s: an unreachable catalog must not report ErrNotFound: %v", tc.name, tc.err)
		}
	}
}

// Lookup answers from the index, and must agree with what List reports.
func TestRemoteLookup(t *testing.T) {
	r := NewRemote("https://x", t.TempDir()).WithHTTPGet(fakeHTTP(map[string]string{
		"https://x/index.json": testIndex,
	}))
	info, err := r.Lookup("rg")
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != "rg" || info.Version != "14.1.0" {
		t.Errorf("Lookup = %+v", info)
	}
	if _, err := r.Lookup("nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("absent package: got %v, want ErrNotFound", err)
	}
}

// refreshRemote abandons a slow refresh and carries on reading the catalog, so a
// Remote outlives the goroutine refreshing it and both touch its cached index.
func TestRemoteRefreshIsSafeWhileReading(t *testing.T) {
	r := NewRemote("https://x", t.TempDir()).WithHTTPGet(fakeHTTP(map[string]string{
		"https://x/index.json": testIndex,
	}))
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = r.Refresh()
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = r.List()
			_, _ = r.Lookup("rg")
			_, _ = r.ListCached()
		}()
	}
	wg.Wait()
}

// Refresh busts the CDN for the index; the manifest it then loads has to come
// from the same catalog state, or the index lists X+1 while the edge still
// serves the manifest at X. Package files are keyed to the index's updated
// time, which changes exactly when the catalog does.
func TestRemotePackageFilesAreKeyedToTheIndex(t *testing.T) {
	var urls []string
	bodies := map[string]string{
		"https://x/index.json":                testIndex,
		"https://x/packages/rg/manifest.yaml": remoteManifest,
	}
	serve := fakeHTTP(bodies)
	r := NewRemote("https://x", t.TempDir()).WithHTTPGet(func(url string) (*http.Response, error) {
		urls = append(urls, url)
		return serve(url)
	})
	if _, err := r.Load("rg"); err != nil {
		t.Fatal(err)
	}
	updated, _ := time.Parse(time.RFC3339, "2026-01-01T00:00:00Z")
	want := fmt.Sprintf("https://x/packages/rg/manifest.yaml?v=%d", updated.Unix())
	if !slices.Contains(urls, want) {
		t.Errorf("requests = %v, want the manifest keyed as %s", urls, want)
	}
}

// A stale-while-revalidate fetch goes through the CDN and may still be in
// flight when `bunny update` runs a cache-busted Refresh. Finishing last, it
// replaced the fresh index with the edge's older copy, and stamped that copy
// fresh on disk for the next indexTTL.
func TestRemoteSlowRevalidationDoesNotReplaceANewerRefresh(t *testing.T) {
	newer := strings.Replace(testIndex, `"updated": "2026-01-01T00:00:00Z"`, `"updated": "2026-02-01T00:00:00Z"`, 1)
	release := make(chan struct{})
	r := NewRemote("https://x", t.TempDir()).WithHTTPGet(func(url string) (*http.Response, error) {
		body := newer
		if !strings.Contains(url, "?") { // the plain URL the CDN serves stale
			<-release
			body = testIndex
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	r.revalidateTimeout = 20 * time.Millisecond
	seedStaleIndex(t, r, testIndex)

	if _, err := r.List(); err != nil { // starts the revalidation, serves stale
		t.Fatal(err)
	}
	if err := r.Refresh(); err != nil {
		t.Fatal(err)
	}
	close(release)
	r.Wait()

	want, _ := time.Parse(time.RFC3339, "2026-02-01T00:00:00Z")
	if got := r.cached(); got == nil || !got.Updated.Equal(want) {
		t.Errorf("in-memory index = %v, want the refreshed one from %v", got, want)
	}
	onDisk, err := r.loadCachedIndex()
	if err != nil || !onDisk.Updated.Equal(want) {
		t.Errorf("on-disk index = %v, %v; want the refreshed one", onDisk, err)
	}
}

func TestLegacyIndexCacheWithoutSourceWorksOffline(t *testing.T) {
	cache := t.TempDir()
	r := NewRemote("https://x", cache)
	if err := os.MkdirAll(filepath.Dir(r.IndexPath()), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.IndexPath(), []byte(testIndex), 0644); err != nil {
		t.Fatal(err)
	}
	offline := NewRemote("https://x", cache).WithHTTPGet(func(string) (*http.Response, error) {
		return nil, errors.New("offline")
	})
	pkgs, err := offline.List()
	if err != nil {
		t.Fatalf("legacy cache without a source stamp must remain usable offline: %v", err)
	}
	if len(pkgs) != 2 {
		t.Errorf("legacy cache returned %d packages, want 2", len(pkgs))
	}
	if pkgs, err := offline.ListCached(); err != nil || len(pkgs) != 2 {
		t.Errorf("ListCached on legacy cache = %d, %v", len(pkgs), err)
	}
}

func TestCachedIndexFromAnotherURLIsAMiss(t *testing.T) {
	cache := t.TempDir()
	old := NewRemote("https://old", cache)
	seedIndex(t, old, testIndex)
	moved := strings.Replace(testIndex, `"version": "14.1.0"`, `"version": "15.0.0"`, 1)
	r := NewRemote("https://new", cache).WithHTTPGet(fakeHTTP(map[string]string{
		"https://new/index.json": moved,
	}))
	idx, err := r.loadIndex()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fmt.Sprint(idx.Packages), "15.0.0") {
		t.Errorf("a changed remote URL must refetch, got %+v", idx.Packages)
	}
}
