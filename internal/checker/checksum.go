package checker

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/charmbracelet/log"
)

// FetchChecksum tries common URL patterns (.sha256, .sha512, .checksum) sibling
// to downloadURL and returns the first hash that parses cleanly.
func FetchChecksum(ctx context.Context, downloadURL string) (hash, algorithm string, err error) {
	patterns := []struct {
		suffix    string
		algorithm string
		validator func(string) bool
	}{
		{".sha256", "sha256", IsValidSHA256},
		{".sha512", "sha512", IsValidSHA512},
		{".checksum", "", nil},
	}
	for _, p := range patterns {
		u := downloadURL + p.suffix
		log.Debug("Trying checksum URL", "url", u)
		if h, a, err := fetchAndParse(ctx, u, filepath.Base(downloadURL), p.algorithm, p.validator); err == nil {
			return h, a, nil
		}
	}
	return "", "", fmt.Errorf("no checksum found")
}

// FetchChecksumFromURL fetches an explicit checksum URL and extracts the hash
// for targetFile. When hashPattern is set, its first capture group identifies
// the digest; otherwise common checksum-file formats are parsed.
func FetchChecksumFromURL(ctx context.Context, hashURL, targetFile, hashPattern string) (hash, algorithm string, err error) {
	log.Debug("Fetching checksum", "url", hashURL)
	body, err := httpReadAll(ctx, hashURL)
	if err != nil {
		return "", "", err
	}
	var validator func(string) bool
	urlLower := strings.ToLower(hashURL)
	switch {
	case strings.Contains(urlLower, "sha256"):
		algorithm = "sha256"
		validator = IsValidSHA256
	case strings.Contains(urlLower, "sha512"):
		algorithm = "sha512"
		validator = IsValidSHA512
	}
	if hashPattern != "" {
		hash, detected, err := ParseChecksumPattern(body, hashPattern)
		if err != nil {
			return "", "", err
		}
		if algorithm != "" && algorithm != detected {
			return "", "", fmt.Errorf("hash-pattern returned %s digest for %s URL", detected, algorithm)
		}
		return hash, detected, nil
	}
	return ParseChecksumFile(body, targetFile, algorithm, validator)
}

// ParseChecksumPattern extracts and validates the digest in the first capture
// group of pattern. SHA-256 and SHA-512 are inferred from the captured value.
func ParseChecksumPattern(content, pattern string) (string, string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", "", fmt.Errorf("invalid hash-pattern: %w", err)
	}
	m := re.FindStringSubmatch(content)
	if len(m) < 2 {
		return "", "", fmt.Errorf("hash-pattern did not match with a capture group")
	}
	hash, algorithm, err := normalizeDigest(m[1])
	if err != nil {
		return "", "", fmt.Errorf("hash-pattern captured %w", err)
	}
	return hash, algorithm, nil
}

// normalizeDigest turns a SHA-256 or SHA-512 digest in hex or base64 into the
// lowercase hex bunny stores, naming its algorithm.
func normalizeDigest(s string) (string, string, error) {
	// Electron update feeds encode the digest in base64 rather than hex, so
	// try that first: base64 is case-sensitive and the lowercasing below
	// would destroy it.
	if hash, algorithm, ok := decodeBase64Digest(s); ok {
		return hash, algorithm, nil
	}
	hash := strings.ToLower(s)
	switch {
	case IsValidSHA256(hash):
		return hash, "sha256", nil
	case IsValidSHA512(hash):
		return hash, "sha512", nil
	default:
		return "", "", fmt.Errorf("an invalid SHA-256/SHA-512 digest")
	}
}

// decodeBase64Digest converts a base64-encoded SHA-256 or SHA-512 digest to
// the lowercase hex the rest of bunny stores. The decoded byte count is what
// identifies the algorithm; anything else is not a digest we understand.
func decodeBase64Digest(s string) (hash, algorithm string, ok bool) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return "", "", false
	}
	switch len(raw) {
	case 32:
		return hex.EncodeToString(raw), "sha256", true
	case 64:
		return hex.EncodeToString(raw), "sha512", true
	default:
		return "", "", false
	}
}

// FetchFileSize returns the size of the file at url from a HEAD request, or
// from a one-byte ranged GET when HEAD carries no Content-Length. It is 0
// when the server reports neither.
func FetchFileSize(ctx context.Context, url string) (int64, error) {
	resp, err := doRequest(ctx, http.MethodHead, url)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > 0 {
		return resp.ContentLength, nil
	}
	return fetchRangedSize(ctx, url)
}

// fetchRangedSize asks for the first byte of url and reads the file's size
// from the Content-Range total, for servers such as the npm registry that
// answer HEAD without a Content-Length. It returns 0 when the server does not
// say either way.
func fetchRangedSize(ctx context.Context, url string) (int64, error) {
	resp, err := doRequestWithClient(ctx, httpClient, http.MethodGet, url, http.Header{"Range": {"bytes=0-0"}})
	if err != nil {
		return 0, err
	}
	// Closing without reading the body: a server that ignores the range and
	// starts the whole file must not be downloaded just to learn its size.
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusPartialContent:
		_, total, _ := strings.Cut(resp.Header.Get("Content-Range"), "/")
		size, err := strconv.ParseInt(total, 10, 64)
		if err != nil {
			return 0, nil
		}
		return size, nil
	case http.StatusOK:
		return max(resp.ContentLength, 0), nil
	case http.StatusRequestedRangeNotSatisfiable:
		// bytes=0-0 is unsatisfiable only when the representation is empty,
		// which is a size of 0, not a failure to report one.
		return 0, nil
	default:
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
}

// ParseChecksumFile extracts a hash for targetFile from common checksum-file
// formats: bare hash; `<hash> <file>`; or `<hash> *<file>` (BSD).
func ParseChecksumFile(content, targetFile, algorithm string, validator func(string) bool) (string, string, error) {
	return parseChecksumFile(content, targetFile, algorithm, validator, true)
}

// parseChecksumList is ParseChecksumFile for a release-wide list (SHA256SUMS,
// checksums.txt): the target must be named, since a list's one line describes
// some other artifact when the target is missing from it.
func parseChecksumList(content, targetFile, algorithm string, validator func(string) bool) (string, string, error) {
	return parseChecksumFile(content, targetFile, algorithm, validator, false)
}

func parseChecksumFile(content, targetFile, algorithm string, validator func(string) bool, lastResort bool) (string, string, error) {
	content = strings.TrimSpace(content)
	lines := strings.Split(content, "\n")
	validate := func(h string) (bool, string) {
		if validator != nil {
			return validator(h), algorithm
		}
		if IsValidSHA256(h) {
			return true, "sha256"
		}
		if IsValidSHA512(h) {
			return true, "sha512"
		}
		return false, ""
	}

	// Single bare hash, only where the file itself is the checksum of this
	// artifact. A release-wide list must still name the target below.
	if lastResort && len(lines) == 1 && !strings.Contains(content, " ") {
		if ok, algo := validate(content); ok {
			return strings.ToLower(content), algo, nil
		}
	}
	// `<hash> <filename>` lines.
	for _, line := range lines {
		parts := strings.Fields(strings.TrimSpace(line))
		if len(parts) < 2 {
			continue
		}
		hash := parts[0]
		fname := strings.TrimPrefix(strings.Join(parts[1:], " "), "*")
		if ok, algo := validate(hash); ok {
			if fname == targetFile || filepath.Base(fname) == targetFile {
				return strings.ToLower(hash), algo, nil
			}
		}
	}
	if !lastResort {
		return "", "", fmt.Errorf("checksum list does not name %q", targetFile)
	}
	// Last resort, for a per-file checksum that names the file differently:
	// its one hash. A file listing several has an entry per artifact, and
	// picking one when none names the target is picking another file's hash.
	var only, onlyAlgo string
	for _, line := range lines {
		parts := strings.Fields(strings.TrimSpace(line))
		if len(parts) == 0 {
			continue
		}
		ok, algo := validate(parts[0])
		if !ok {
			continue
		}
		hash := strings.ToLower(parts[0])
		if only != "" && hash != only {
			return "", "", fmt.Errorf("checksum file lists several files but none named %q", targetFile)
		}
		only, onlyAlgo = hash, algo
	}
	if only != "" {
		return only, onlyAlgo, nil
	}
	return "", "", fmt.Errorf("could not parse checksum")
}

// IsValidSHA256 returns true for a 64-char lowercase/uppercase hex string.
func IsValidSHA256(s string) bool { return isHexN(s, 64) }

// IsValidSHA512 returns true for a 128-char hex string.
func IsValidSHA512(s string) bool { return isHexN(s, 128) }

func isHexN(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func fetchAndParse(ctx context.Context, url, targetFile, algorithm string, validator func(string) bool) (string, string, error) {
	body, err := httpReadAll(ctx, url)
	if err != nil {
		return "", "", err
	}
	return ParseChecksumFile(body, targetFile, algorithm, validator)
}

func httpReadAll(ctx context.Context, url string) (string, error) {
	resp, err := doRequest(ctx, http.MethodGet, url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := readBodyLimited(resp.Body)
	if err != nil {
		return "", err
	}
	return string(body), nil
}
