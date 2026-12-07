package checker

import (
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cristatus/bunny/internal/manifest"
)

// An API publishing its version as a JSON number decoded it to float64, so
// 3.10 came out as "3.1", compared below the installed 3.9, and the update
// was missed.
func TestJSONCheckerKeepsANumericVersionsText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"releases": [{"stable": 1, "version": 3.10}]}`)
	}))
	defer srv.Close()

	cfg := &manifest.UpdateConfig{Type: "json", URL: srv.URL, VersionQuery: "releases[?(@.stable==1)].version"}
	r, err := (&JSON{}).Check(context.Background(), cfg, "3.9", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.LatestVersion != "3.10" || !r.HasUpdate {
		t.Errorf("got %q (update %v), want 3.10 as an update over 3.9", r.LatestVersion, r.HasUpdate)
	}
}

func TestJSONCheckerRefusesATagPatternMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"link": "https://example.com/ideaIU-2026.3.tar.gz"}`)
	}))
	defer srv.Close()
	cfg := &manifest.UpdateConfig{Type: "json", URL: srv.URL, VersionQuery: "link", TagPattern: `idea-([0-9.]+)\.tar\.gz`}
	if _, err := (&JSON{}).Check(context.Background(), cfg, "2026.2", ""); err == nil {
		t.Error("a tag-pattern that stops matching must fail, not report the raw value")
	}
}

func TestJSONCheckerNormalizesHashQuery(t *testing.T) {
	sum := sha512.Sum512([]byte("x"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"version": "2", "url": "https://example.com/a.tar.gz", "sha512": %q}`,
			base64.StdEncoding.EncodeToString(sum[:]))
	}))
	defer srv.Close()
	cfg := &manifest.UpdateConfig{Type: "json", URL: srv.URL, VersionQuery: "version", URLQuery: "url", HashQuery: "sha512"}
	r, err := (&JSON{}).Check(context.Background(), cfg, "1", "")
	if err != nil {
		t.Fatal(err)
	}
	if r.Hash != hex.EncodeToString(sum[:]) || r.HashAlgorithm != "sha512" {
		t.Errorf("hash = %q (%s), want the hex sha512", r.Hash, r.HashAlgorithm)
	}
}
