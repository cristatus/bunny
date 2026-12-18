package doctor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/cristatus/bunny/internal/paths"
)

// DesktopSession reports whether bunny runs inside a graphical session, the
// only place the session env matters: the desktop finds bunny's entries and
// icons through XDG_DATA_DIRS.
func DesktopSession() bool {
	for _, name := range []string{"XDG_CURRENT_DESKTOP", "WAYLAND_DISPLAY", "DISPLAY"} {
		if os.Getenv(name) != "" {
			return true
		}
	}
	return false
}

// desktopSession is DesktopSession, a var so tests can drive both branches.
var desktopSession = DesktopSession

// sessionDataDirs returns XDG_DATA_DIRS as the systemd user manager exports
// it to the graphical session, and false when there is no manager to ask. The
// shell's own value proves nothing: `bunny init` sets it there whether or not
// the desktop ever saw it. A var so tests can drive every branch.
var sessionDataDirs = func() (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "--user", "show-environment").Output()
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if value, ok := strings.CutPrefix(line, "XDG_DATA_DIRS="); ok {
			return value, true
		}
	}
	return "", true
}

// SessionDataDirs is sessionDataDirs for callers outside doctor: setup asks
// it whether a systemd user manager is there to read environment.d.
func SessionDataDirs() (string, bool) { return sessionDataDirs() }

// BunnyInitRe matches a `bunny init` invocation in a shell rc or profile, in
// any spelling setup or a user might have written.
var BunnyInitRe = regexp.MustCompile(`bunny['"]?\s+init\b`)

// SessionEnvContent is the environment.d file bunny writes: the system data
// dirs are spelled out as the fallback because an unset XDG_DATA_DIRS means
// them, and a value naming only bunny's share dir would hide every other
// application.
func SessionEnvContent(p *paths.Paths) string {
	content := "# managed by bunny — do not edit\n"
	if !p.DefaultRoot() {
		content += fmt.Sprintf("%s=%s\n", paths.EnvHome, systemdEnvValue(p.Root))
	}
	content += fmt.Sprintf("XDG_DATA_DIRS=%s:${XDG_DATA_DIRS:-/usr/local/share:/usr/share}\n", systemdEnvValue(p.Share()))
	content += fmt.Sprintf("PATH=%s:${PATH}\n", systemdEnvValue(p.Bin()))
	return content
}

// systemdEnvValue escapes a literal path for environment.d: backslashes are
// consumed as escapes and '$' introduces variable expansion, so both need
// doubling (environment.d(5)).
func systemdEnvValue(s string) string {
	return strings.NewReplacer(`\`, `\\`, `$`, `$$`).Replace(s)
}

// profileInitWord matches the executable word immediately before `init` in a
// profile line, including fish backslash-escaped quotes.
var profileInitWord = regexp.MustCompile(`(?:^|[\s(])((?:[^\s'"()|;\\]|\\.|'([^'\\]|\\.)*'|"([^"\\]|\\.)*")+)\s+init\b`)

// profileRunsInit reports whether ~/.profile runs `bunny init` for this
// installation, which is how setup reaches a desktop session that has no
// systemd user manager. A line commented out runs nothing, and a line for
// another root or executable is stale, not current.
func profileRunsInit(p *paths.Paths) bool {
	profile, err := paths.ProfileFile()
	if err != nil {
		return false
	}
	data, err := os.ReadFile(profile)
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || !BunnyInitRe.MatchString(line) {
			continue
		}
		if initLineCurrent(line, p) {
			return true
		}
	}
	return false
}

var initRootAssign = regexp.MustCompile(`(?:^|\s)` + regexp.QuoteMeta(paths.EnvHome) + `=((?:[^\s'"()|;\\]|\\.|'(?:[^'\\]|\\.)*'|"(?:[^"\\]|\\.)*")+)`)

func initLineCurrent(line string, p *paths.Paths) bool {
	pinned := strings.Contains(line, paths.EnvHome+"=")
	if p.DefaultRoot() {
		if pinned {
			return false
		}
	} else {
		match := initRootAssign.FindStringSubmatch(line)
		if match == nil || unquoteInitWord(match[1]) != p.Root {
			return false
		}
	}
	match := profileInitWord.FindStringSubmatch(line)
	if match == nil {
		return false
	}
	word := unquoteInitWord(match[1])
	if !strings.Contains(word, "/") {
		return true // Reaches bunny through PATH.
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		switch {
		case word == "~":
			word = home
		case strings.HasPrefix(word, "~/"):
			word = filepath.Join(home, word[2:])
		case word == "$HOME":
			word = home
		case strings.HasPrefix(word, "$HOME/"):
			word = filepath.Join(home, word[len("$HOME/"):])
		}
	}
	return filepath.Clean(word) == filepath.Clean(p.BunnyBinary())
}

func unquoteInitWord(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		switch s[i] {
		case '\'':
			i++
			for i < len(s) && s[i] != '\'' {
				if s[i] == '\\' && i+1 < len(s) && (s[i+1] == '\'' || s[i+1] == '\\') {
					b.WriteByte(s[i+1])
					i += 2
					continue
				}
				b.WriteByte(s[i])
				i++
			}
			i++
		case '"':
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' && i+1 < len(s) {
					next := s[i+1]
					if strings.ContainsRune("\\\"$`", rune(next)) {
						b.WriteByte(next)
						i += 2
						continue
					}
				}
				b.WriteByte(s[i])
				i++
			}
			i++
		default:
			if s[i] == '\\' && i+1 < len(s) {
				b.WriteByte(s[i+1])
				i += 2
				continue
			}
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String()
}

// hasDesktopEntries reports whether dir holds any .desktop file. Other files
// there, like the mimeinfo.cache update-desktop-database leaves behind after
// the last application is uninstalled, give the desktop nothing to show.
func hasDesktopEntries(dir string) bool {
	entries, _ := os.ReadDir(dir)
	return slices.ContainsFunc(entries, func(e os.DirEntry) bool {
		return strings.HasSuffix(e.Name(), ".desktop")
	})
}

// SessionCheck reports whether the desktop session finds bunny's applications,
// which it does through XDG_DATA_DIRS once `bunny setup` has run and the user
// has logged in again. It says nothing on a headless machine or before any
// package has installed a desktop entry, where there is nothing to find.
func SessionCheck(p *paths.Paths) []Result {
	const name = "desktop"
	if !desktopSession() {
		return nil
	}
	if !hasDesktopEntries(p.Desktop()) {
		return nil
	}
	dirs, known := sessionDataDirs()
	if !known {
		// Without a manager to ask, ~/.profile running `bunny init` is the
		// best evidence there is; whether the session read it shows only on
		// the desktop itself.
		if profileRunsInit(p) {
			return []Result{{Name: name, Detail: "~/.profile sets the session env; log out and back in once if applications are missing", Severity: OK}}
		}
		return []Result{{
			Name:     name,
			Detail:   "nothing puts " + tilde(p.Share()) + " on the session's XDG_DATA_DIRS, so the desktop does not show bunny's applications",
			Severity: Warn,
			Fix:      "bunny setup",
		}}
	}
	if slices.ContainsFunc(filepath.SplitList(dirs), func(dir string) bool {
		return dir != "" && filepath.Clean(dir) == p.Share()
	}) {
		return []Result{{Name: name, Detail: "session finds applications in " + tilde(p.Share()), Severity: OK}}
	}
	fix := "log out and back in once"
	if file, err := paths.SessionEnvFile(); err == nil {
		data, readErr := os.ReadFile(file)
		if readErr != nil || string(data) != SessionEnvContent(p) {
			fix = "bunny setup"
		}
	} else {
		fix = "bunny setup"
	}
	return []Result{{
		Name:     name,
		Detail:   "the session's XDG_DATA_DIRS lacks " + tilde(p.Share()) + ", so the desktop does not show bunny's applications",
		Severity: Warn,
		Fix:      fix,
	}}
}
