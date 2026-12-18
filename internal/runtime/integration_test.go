//go:build sandbox_integration

// Executable acceptance tests for the sandbox security claims. They build the
// bunny binary and drive real bubblewrap / pasta / xdg-dbus-proxy
// compositions, so they exercise what argv-presence unit tests cannot. Run
// with: go test -tags sandbox_integration ./internal/runtime/
//
// Each test skips when its required helpers (or a session bus / network) are
// absent, so the suite is safe to run anywhere but only asserts where it can.
package runtime_test

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func listenLoopback(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("reachable"))
	}), ReadHeaderTimeout: time.Second}
	go server.Serve(ln)
	t.Cleanup(func() { _ = server.Close() })
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: time.Second}
	resp, err := client.Get("http://" + ln.Addr().String())
	if err != nil {
		t.Fatalf("host loopback control request failed: %v", err)
	}
	resp.Body.Close()
	client.CloseIdleConnections()
	return ln
}

var bunnyBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "bunny-integration-*")
	if err != nil {
		panic(err)
	}
	bunnyBin = filepath.Join(dir, "bunny")
	build := exec.Command("go", "build", "-o", bunnyBin, "github.com/cristatus/bunny/cmd/bunny")
	build.Stderr = os.Stderr
	if err := build.Run(); err != nil {
		panic("build bunny: " + err.Error())
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func have(t *testing.T, tool string) {
	t.Helper()
	if _, err := exec.LookPath(tool); err != nil {
		if os.Getenv("BUNNY_REQUIRE_SANDBOX_TESTS") == "1" {
			t.Fatalf("%s required in sandbox CI: %v", tool, err)
		}
		t.Skipf("%s not installed", tool)
	}
}

// probe writes a fake-HOME install of a single package whose binary is script,
// governed by configYAML, and returns the launch's combined output and exit
// code under `bunny run --sandbox probe`.
func probe(t *testing.T, configYAML, script string, env ...string) (string, int) {
	t.Helper()
	return probeIn(t, t.TempDir(), configYAML, script, env...)
}

// probeIn is probe with an explicit fake HOME, so a test can reuse the same
// install (and therefore the same package {data}) across several launches.
func probeIn(t *testing.T, home, configYAML, script string, env ...string) (string, int) {
	t.Helper()
	root := filepath.Join(home, ".bunny")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(root, "state", "manifests"), 0o755))
	// The package's path is a link into the store, as an install leaves it.
	tree := filepath.Join(root, "store", "probe", "1.0")
	must(os.MkdirAll(tree, 0o755))
	must(os.MkdirAll(filepath.Join(root, "cli"), 0o755))
	if _, err := os.Lstat(filepath.Join(root, "cli", "probe")); os.IsNotExist(err) {
		must(os.Symlink(filepath.Join("..", "store", "probe", "1.0"), filepath.Join(root, "cli", "probe")))
	}
	must(os.MkdirAll(filepath.Join(root, "config"), 0o755))
	must(os.WriteFile(filepath.Join(root, "state", "manifests", "probe.yaml"), []byte(
		"id: probe\nname: Probe\nversion: \"1.0\"\n"+
			"sources:\n  - url: https://example.invalid/p.tar.gz\n    sha256: \""+strings.Repeat("0", 64)+"\"\n"+
			"bin:\n  - name: probe\n    path: \"{app}/probe.sh\"\n"), 0o644))
	must(os.WriteFile(filepath.Join(tree, "probe.sh"),
		[]byte("#!/bin/sh\n"+script+"\n"), 0o755))
	must(os.WriteFile(filepath.Join(root, "state", "state.json"), []byte(
		`{"version":1,"updated":"2026-01-01T00:00:00Z","packages":{"probe":`+
			`{"version":"1.0","installed":"2026-01-01T00:00:00Z","kind":"cli"}}}`), 0o644))
	must(os.WriteFile(filepath.Join(root, "config", "config.yaml"), []byte(configYAML), 0o644))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bunnyBin, "run", "--sandbox", "probe")
	cmd.WaitDelay = time.Second
	// Never inherit a caller's Bunny installation or nested sandbox context.
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "BUNNY_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Dir = t.TempDir()
	cmd.Env = append(cmd.Env,
		"HOME="+home,
		"XDG_DATA_HOME=", "XDG_CONFIG_HOME=", "XDG_CACHE_HOME=",
		"XDG_RUNTIME_DIR="+t.TempDir(),
	)
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("sandbox probe timed out: %s", out)
	}
	code := 0
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatalf("run bunny: %v\n%s", err, out)
	}
	return string(out), code
}

func TestHardenedFilesystemBoundary(t *testing.T) {
	have(t, "bwrap")
	script := `echo "write-etc: $(touch /etc/bunny-probe 2>/dev/null && echo LEAK || echo denied)"
echo "home-entries: $(ls -A "$REAL_HOME" 2>/dev/null | wc -l)"
echo "write-data: $(touch "$HOME/ok" && echo yes || echo no)"`
	out, code := probe(t, "sandbox:\n  packages:\n    probe:\n      boundary: hardened\n", script,
		"REAL_HOME="+t.TempDir()) // an empty stand-in; real home is masked anyway
	if code != 0 {
		t.Fatalf("hardened launch failed (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "write-etc: denied") {
		t.Errorf("read-only root not enforced:\n%s", out)
	}
	if !strings.Contains(out, "write-data: yes") {
		t.Errorf("package data must stay writable:\n%s", out)
	}
}

// A shim inside the boundary re-enters bunny and runs another package through
// its link in an install root, which points into the store. Both have to be
// readable for that link to resolve.
func TestHardenedResolvesAnotherPackageThroughItsLink(t *testing.T) {
	have(t, "bwrap")
	home := t.TempDir()
	root := filepath.Join(home, ".bunny")
	other := filepath.Join(root, "store", "other", "1.0")
	for _, dir := range []string{other, filepath.Join(root, "cli")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(other, "data"), []byte("reached"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "store", "other", "1.0"), filepath.Join(root, "cli", "other")); err != nil {
		t.Fatal(err)
	}
	out, code := probeIn(t, home, "sandbox:\n  packages:\n    probe:\n      boundary: hardened\n",
		`cat "$OTHER"`, "OTHER="+filepath.Join(root, "cli", "other", "data"))
	if code != 0 || !strings.Contains(out, "reached") {
		t.Fatalf("another package's link did not resolve inside the boundary (%d):\n%s", code, out)
	}
}

// A ~/.bunny that links to another disk keeps working inside the boundary:
// the package's tree is bound at its version, and everything else at the
// paths its BUNNY_HOME names.
func TestHardenedRunsFromALinkedRoot(t *testing.T) {
	have(t, "bwrap")
	home := t.TempDir()
	elsewhere := filepath.Join(t.TempDir(), "bunny")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(home, ".bunny")); err != nil {
		t.Fatal(err)
	}
	out, code := probeIn(t, home, "sandbox:\n  packages:\n    probe:\n      boundary: hardened\n",
		`test -r "$BUNNY_HOME/state/state.json" && echo "root: reachable"`)
	if code != 0 || !strings.Contains(out, "root: reachable") {
		t.Fatalf("hardened launch from a linked root failed (%d):\n%s", code, out)
	}
}

func TestHardenedRealHomeHidden(t *testing.T) {
	have(t, "bwrap")
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "SECRET"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	script := `echo "sees-secret: $(test -e "$REAL_HOME/SECRET" && echo LEAK || echo hidden)"`
	out, code := probeIn(t, home, "sandbox:\n  packages:\n    probe:\n      boundary: hardened\n", script, "REAL_HOME="+home)
	if code != 0 {
		t.Fatalf("launch failed (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "sees-secret: hidden") {
		t.Errorf("real host home leaked into the sandbox:\n%s", out)
	}
}

func TestHardenedGrantEscapeRefused(t *testing.T) {
	have(t, "bwrap")
	cfg := "sandbox:\n  packages:\n    probe:\n      boundary: hardened\n      fs:\n        read:\n          - \"~\"\n"
	out, code := probe(t, cfg, `echo SCRIPT_EXECUTED`)
	if strings.Contains(out, "SCRIPT_EXECUTED") {
		t.Errorf("script must not run when a grant is refused:\n%s", out)
	}
	if code == 0 {
		t.Errorf("a refused launch must exit non-zero (got %d):\n%s", code, out)
	}
	if !strings.Contains(out, "re-expose a protected root") {
		t.Errorf("expected a protected-root refusal, got:\n%s", out)
	}
}

func TestHardenedDBusIgnoresInjectedUnixexec(t *testing.T) {
	have(t, "bwrap")
	have(t, "xdg-dbus-proxy")
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		if os.Getenv("BUNNY_REQUIRE_SANDBOX_TESTS") == "1" {
			t.Fatal("a session bus is required in sandbox CI (use dbus-run-session)")
		}
		t.Skip("no session bus")
	}
	marker := filepath.Join(t.TempDir(), "PWNED")
	evil := filepath.Join(t.TempDir(), "evil.sh")
	if err := os.WriteFile(evil, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The package tries to point the host-side proxy at an exec transport.
	cfg := "env:\n  probe:\n    DBUS_SESSION_BUS_ADDRESS: \"unixexec:path=" + evil + "\"\n" +
		"sandbox:\n  packages:\n    probe:\n      boundary: hardened\n      features:\n        dbus: true\n      net:\n        mode: host\n"
	out, code := probe(t, cfg, `echo PAYLOAD_EXECUTED`)
	if code != 0 || !strings.Contains(out, "PAYLOAD_EXECUTED") {
		t.Fatalf("legitimate payload must run through the filtered bus (%d):\n%s", code, out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("unixexec address executed on the host (marker created); code=%d\n%s", code, out)
	}
}

func TestEphemeralHomeDiscardsWritesAndPersistsListedPaths(t *testing.T) {
	have(t, "bwrap")
	// One fake HOME reused across three launches, so each sees the same
	// package {data} and therefore the same seed / ephemeral overlay.
	home := t.TempDir()
	persistCfg := "sandbox:\n  packages:\n    probe:\n      home: ephemeral\n      persist: [.claude/memory]\n"

	// Seed the isolated home the way a normal persistent launch would: a
	// config file and a starting memory entry.
	seed := `mkdir -p "$HOME/.claude/memory" "$HOME/.config"
echo cfg > "$HOME/.config/auth"
echo run0 >> "$HOME/.claude/memory/log"`
	out, code := probeIn(t, home, "sandbox:\n  packages:\n    probe:\n      home: isolated\n", seed)
	if code != 0 {
		t.Fatalf("seed launch failed (%d):\n%s", code, out)
	}

	// First ephemeral run: reads the seed config, adds to the persisted
	// memory log, and leaves an unpersisted session marker that must vanish.
	run1 := `echo "cfg: $(cat "$HOME/.config/auth" 2>/dev/null)"
echo run1 >> "$HOME/.claude/memory/log"
echo junk > "$HOME/.config/session"`
	out, code = probeIn(t, home, persistCfg, run1)
	if code != 0 {
		t.Fatalf("first ephemeral launch failed (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "cfg: cfg") {
		t.Errorf("seed config must be readable on an ephemeral home:\n%s", out)
	}

	// Second ephemeral run: the session marker from run1 must be gone, and
	// the persisted memory log must carry both the seed and run1's entry.
	run2 := `echo "session-gone: $(test -e "$HOME/.config/session" && echo LEAK || echo gone)"
echo "memory: $(cat "$HOME/.claude/memory/log" 2>/dev/null | tr '\n' , )"`
	out, code = probeIn(t, home, persistCfg, run2)
	if code != 0 {
		t.Fatalf("second ephemeral launch failed (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "session-gone: gone") {
		t.Errorf("non-persisted writes must be discarded on exit:\n%s", out)
	}
	if !strings.Contains(out, "memory: run0,run1,") {
		t.Errorf("persisted path must carry writes from earlier runs:\n%s", out)
	}
}

func TestPrivateNetworkLoopbackDenied(t *testing.T) {
	have(t, "bwrap")
	have(t, "pasta")
	have(t, "curl")
	// A host loopback listener must be unreachable from a private-net sandbox.
	ln := listenLoopback(t)
	defer ln.Close()
	addr := ln.Addr().String()
	script := `echo "reach-host: $(curl --noproxy '*' -s -o /dev/null --max-time 3 http://` + addr + `/ && echo REACHED || echo blocked)"`
	cfg := "sandbox:\n  packages:\n    probe:\n      net:\n        mode: private\n"
	out, code := probe(t, cfg, script)
	if code != 0 {
		t.Fatalf("private launch failed (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "reach-host: blocked") {
		t.Errorf("host loopback must be unreachable under private networking:\n%s", out)
	}
}

func TestPrivateEgressRulesetIsTamperProof(t *testing.T) {
	have(t, "bwrap")
	have(t, "pasta")
	have(t, "nft")
	script := `echo "tamper: $(nft flush ruleset 2>&1 | grep -qi 'not permitted' && echo denied || echo LEAK)"`
	cfg := "sandbox:\n  packages:\n    probe:\n      net:\n        mode: private\n        egress:\n          - 10.0.0.0/8:443\n"
	out, code := probe(t, cfg, script)
	if code != 0 {
		t.Fatalf("egress launch failed (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "tamper: denied") {
		t.Errorf("payload must not be able to flush the egress ruleset:\n%s", out)
	}
}

// The environment is the other way into a sandbox, and the one the
// filesystem boundary says nothing about: bunny builds the launch
// environment from the host's own. A hidden variable must be absent from the
// payload's real environment, not merely absent from a report.
func TestEnvPolicyHidesHostVariablesFromThePayload(t *testing.T) {
	have(t, "bwrap")
	script := `echo "aws: ${AWS_SECRET_ACCESS_KEY:-absent}"
echo "token: ${GH_TOKEN:-absent}"
echo "editor: ${EDITOR:-absent}"`
	config := "sandbox:\n  packages:\n    probe:\n      boundary: hardened\n" +
		"      env:\n        hide: [AWS_*, GH_TOKEN]\n"

	out, code := probe(t, config, script,
		"AWS_SECRET_ACCESS_KEY=leak", "GH_TOKEN=leak", "EDITOR=vi")
	if code != 0 {
		t.Fatalf("launch failed (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "aws: absent") || !strings.Contains(out, "token: absent") {
		t.Errorf("hidden variables reached the payload:\n%s", out)
	}
	if !strings.Contains(out, "editor: vi") {
		t.Errorf("an unhidden variable must still cross:\n%s", out)
	}
}

// keep is deny-by-default: only what it names crosses. PATH is the exception
// the policy cannot afford to drop — a package that cannot exec a child looks
// broken rather than restricted — and what bunny set for the launch is not
// host state and survives regardless.
func TestEnvPolicyKeepListAppliesToTheRealPayload(t *testing.T) {
	have(t, "bwrap")
	script := `echo "kept: ${KEEPME:-absent}"
echo "secret: ${SECRET_TOKEN:-absent}"
echo "path: $(test -n "$PATH" && echo set || echo absent)"
echo "home-is-data: $(case "$HOME" in *sandbox-probe-data*|*/data/probe/home) echo yes ;; *) echo "$HOME" ;; esac)"
echo "exec-child: $(env true >/dev/null 2>&1 && echo ok || echo broken)"`
	config := "sandbox:\n  packages:\n    probe:\n      boundary: hardened\n" +
		"      env:\n        keep: [KEEPME]\n"

	out, code := probe(t, config, script, "KEEPME=yes", "SECRET_TOKEN=leak")
	if code != 0 {
		t.Fatalf("launch failed (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "kept: yes") {
		t.Errorf("a kept variable must cross:\n%s", out)
	}
	if !strings.Contains(out, "secret: absent") {
		t.Errorf("an unlisted variable must not cross:\n%s", out)
	}
	if !strings.Contains(out, "path: set") || !strings.Contains(out, "exec-child: ok") {
		t.Errorf("PATH must survive a keep list so the payload can exec:\n%s", out)
	}
	if !strings.Contains(out, "home-is-data: yes") {
		t.Errorf("bunny's own launch variables must survive a keep list:\n%s", out)
	}
}

func TestPersistCannotUnmaskHiddenDescendant(t *testing.T) {
	have(t, "bwrap")
	for _, boundary := range []string{"scoped", "hardened"} {
		t.Run(boundary, func(t *testing.T) {
			home := t.TempDir()
			cfg := "sandbox:\n  packages:\n    probe:\n      boundary: " + boundary + "\n"
			out, code := probeIn(t, home, cfg, `mkdir -p "$HOME/keep"; echo SECRET > "$HOME/keep/secret"`)
			if code != 0 {
				t.Fatalf("seed failed (%d): %s", code, out)
			}
			secret := filepath.Join(home, ".bunny/data/probe/home/keep/secret")
			cfg += "      home: ephemeral\n      persist: [keep]\n      hide: [\"" + secret + "\"]\n"
			out, code = probeIn(t, home, cfg, `if test -s "$HOME/keep/secret"; then echo LEAK; else echo HIDDEN; fi`)
			if code != 0 || !strings.Contains(out, "HIDDEN") || strings.Contains(out, "LEAK") {
				t.Fatalf("persist bypassed hide (%d): %s", code, out)
			}
		})
	}
}

// A broad fs.write grant over the root must keep desktop entries, the state
// journal, the data root and current links read-only while the package's own
// data stays writable.
func TestHardenedWriteGrantKeepsControlRootsReadOnly(t *testing.T) {
	have(t, "bwrap")
	home := t.TempDir()
	root := filepath.Join(home, ".bunny")
	if err := os.MkdirAll(filepath.Join(root, "share", "applications"), 0755); err != nil {
		t.Fatal(err)
	}
	cfg := "sandbox:\n  packages:\n    probe:\n      boundary: hardened\n      fs:\n        write:\n          - \"" + root + "\"\n"
	script := `set -e
if echo x > "$BUNNY_HOME/share/pwn" 2>/dev/null; then echo SHARE_WRITABLE; else echo share-protected; fi
if echo x > "$BUNNY_HOME/state/install-transaction.json" 2>/dev/null; then echo STATE_WRITABLE; else echo state-protected; fi
if echo x > "$BUNNY_HOME/data/pwn" 2>/dev/null; then echo DATA_ROOT_WRITABLE; else echo data-root-protected; fi
if echo x > "$BUNNY_HOME/data/probe/own.txt" 2>/dev/null; then echo OWN_DATA_WRITABLE; else echo own-data-failed; fi
`
	out, code := probeIn(t, home, cfg, script)
	if code != 0 {
		t.Fatalf("hardened launch failed (%d):\n%s", code, out)
	}
	for _, want := range []string{"share-protected", "state-protected", "data-root-protected", "OWN_DATA_WRITABLE"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	for _, leak := range []string{"SHARE_WRITABLE", "STATE_WRITABLE", "DATA_ROOT_WRITABLE", "own-data-failed"} {
		if strings.Contains(out, leak) {
			t.Errorf("unexpected %q:\n%s", leak, out)
		}
	}
	for _, path := range []string{
		filepath.Join(root, "share", "pwn"),
		filepath.Join(root, "state", "install-transaction.json"),
		filepath.Join(root, "data", "pwn"),
	} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("sandbox wrote host path %s: %v", path, err)
		}
	}
}

// Pinned home and persist sources are opened by whichever process starts
// bwrap: the netsetup helper under pasta (with and without an egress
// ruleset) and the D-Bus supervisor, not only bunny itself.
func TestEphemeralHomeThroughEveryLaunchRoute(t *testing.T) {
	have(t, "bwrap")
	routes := map[string]string{
		"pasta":        "      net:\n        mode: private\n",
		"pasta-egress": "      net:\n        mode: private\n        egress:\n          - 10.0.0.0/8:443\n",
		"dbus-proxy":   "      boundary: hardened\n      features:\n        dbus: true\n      net:\n        mode: host\n",
	}
	for name, extra := range routes {
		t.Run(name, func(t *testing.T) {
			if name != "dbus-proxy" {
				have(t, "pasta")
			} else {
				have(t, "xdg-dbus-proxy")
				if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
					t.Skip("no session bus")
				}
			}
			if name == "pasta-egress" {
				have(t, "nft")
			}
			home := t.TempDir()
			seed := `mkdir -p "$HOME/keep" && echo seed > "$HOME/keep/log" && echo cfg > "$HOME/cfg"`
			if out, code := probeIn(t, home, "sandbox:\n  packages:\n    probe:\n      home: isolated\n"+extra, seed); code != 0 {
				t.Fatalf("seed launch failed (%d):\n%s", code, out)
			}
			cfg := "sandbox:\n  packages:\n    probe:\n      home: ephemeral\n      persist: [keep]\n" + extra
			run := `echo "cfg: $(cat "$HOME/cfg")"; echo run >> "$HOME/keep/log"; echo junk > "$HOME/junk"`
			if out, code := probeIn(t, home, cfg, run); code != 0 || !strings.Contains(out, "cfg: cfg") {
				t.Fatalf("ephemeral launch failed (%d):\n%s", code, out)
			}
			check := `echo "log: $(tr '\n' , < "$HOME/keep/log") junk: $(test -e "$HOME/junk" && echo LEAK || echo gone)"`
			out, code := probeIn(t, home, cfg, check)
			if code != 0 || !strings.Contains(out, "log: seed,run,") || !strings.Contains(out, "junk: gone") {
				t.Errorf("seed, persist and discard must hold on this route (%d):\n%s", code, out)
			}
		})
	}
}
