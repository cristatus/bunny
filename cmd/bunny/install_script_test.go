package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func shellQuoteForTest(s string) string {
	if s != "" && strings.Trim(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_./-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func TestInstallScriptUsesReleaseLayout(t *testing.T) {
	for _, tc := range []struct {
		version, latest, release, customRoot, binDir string
	}{
		{version: "v0.8.0", release: "0.8.0", binDir: ".local/bin"},
		{version: "0.7.1", release: "0.7.1", binDir: ".local/bin"},
		{version: "latest", latest: "v0.8.0", release: "0.8.0", binDir: ".local/bin"},
		{version: "latest", latest: "v0.9.0", release: "0.9.0", binDir: ".bunny/bin"},
		{version: "v0.8.0", release: "0.8.0", customRoot: "custom", binDir: "custom/bin"},
		{version: "v0.8.0", release: "0.8.0", customRoot: "custom root", binDir: "custom root/bin"},
		{version: "v0.8.0", release: "0.8.0", customRoot: "it's root", binDir: "it's root/bin"},
	} {
		t.Run(tc.version+"/"+tc.binDir, func(t *testing.T) {
			fixture := t.TempDir()
			tarball := "bunny_" + tc.release + "_linux_amd64.tar.gz"
			if err := os.WriteFile(filepath.Join(fixture, "bunny"), []byte("fixture"), 0755); err != nil {
				t.Fatal(err)
			}
			archive := exec.Command("tar", "-czf", tarball, "bunny")
			archive.Dir = fixture
			if out, err := archive.CombinedOutput(); err != nil {
				t.Fatalf("create archive: %v\n%s", err, out)
			}
			checksum := exec.Command("sha256sum", tarball)
			checksum.Dir = fixture
			out, err := checksum.Output()
			if err != nil {
				t.Fatal(err)
			}
			for name, content := range map[string]string{
				"checksums.txt": string(out),
				"uname":         "#!/bin/sh\ncase \"$1\" in -s) echo Linux ;; -m) echo x86_64 ;; esac\n",
				"curl": `#!/bin/sh
set -eu
case "$1" in
-fsSLI) printf '%s' "https://github.com/cristatus/bunny/releases/tag/$TEST_LATEST" ;;
-fsSL) cp "$TEST_RELEASE_FILES/${2##*/}" "$4" ;;
*) exit 1 ;;
esac
`,
			} {
				if err := os.WriteFile(filepath.Join(fixture, name), []byte(content), 0755); err != nil {
					t.Fatal(err)
				}
			}

			home := t.TempDir()
			root := ""
			if tc.customRoot != "" {
				root = filepath.Join(home, tc.customRoot)
			}
			cmd := exec.CommandContext(t.Context(), "sh", "../../install.sh")
			cmd.Env = append(os.Environ(), "HOME="+home, "BUNNY_VERSION="+tc.version,
				"BUNNY_HOME="+root, "PATH="+fixture+":"+os.Getenv("PATH"),
				"TEST_LATEST="+tc.latest, "TEST_RELEASE_FILES="+fixture)
			out, err = cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("install.sh: %v\n%s", err, out)
			}
			binary := filepath.Join(home, tc.binDir, "bunny")
			if data, err := os.ReadFile(binary); err != nil || string(data) != "fixture" {
				t.Fatalf("installed binary at %s = %q, %v", binary, data, err)
			}
			setup := shellQuoteForTest(binary) + " setup"
			if root != "" {
				setup = "BUNNY_HOME=" + shellQuoteForTest(root) + " " + setup
			}
			if !strings.Contains(string(out), "\n  "+setup+"\n") {
				t.Errorf("expected setup command %q in %s", setup, out)
			}
		})
	}
}
