package main

import (
	"fmt"
	"strings"

	"github.com/cristatus/bunny/internal/paths"
)

// InitCmd prints the shell snippet that puts bunny's shim dir first on PATH,
// adds its share dir to XDG_DATA_DIRS and its man pages to MANPATH, plus
// $fpath for zsh completions. A root other than ~/.bunny is re-exported as
// $BUNNY_HOME so it survives into shells that never ran setup. It must be pure
// (no side effects): `bunny setup` wires it into the rc as an eval, so it runs
// on every shell start.
type InitCmd struct {
	Shell string `arg:"" optional:"" enum:"bash,zsh,fish,sh" default:"bash" help:"Shell type (bash, zsh, fish, or sh for ~/.profile)"`
}

func (c *InitCmd) Run(a *App) error {
	fmt.Print(initSnippet(a.Paths, c.Shell))
	return nil
}

// initSnippet returns the dedup-guarded shell setup for shell. Each prepend is
// guarded so re-evaluation (or values already inherited from the session, e.g.
// environment.d) does not stack duplicates.
func initSnippet(p *paths.Paths, shell string) string {
	switch shell {
	case "fish":
		return rootExport(p, "test -n \"$%[1]s\"; or set -gx %[1]s %[2]s\n", fishWord(p.Root)) +
			fmt.Sprintf("contains -- %[1]s $PATH; or set -gx PATH %[1]s $PATH\n", fishWord(p.Bin())) +
			fmt.Sprintf(`set -q XDG_DATA_DIRS[1]; or set -gx XDG_DATA_DIRS /usr/local/share:/usr/share
if not string match -q -- "*:%[1]s:*" ":$XDG_DATA_DIRS:"
    set -gx XDG_DATA_DIRS %[2]s:$XDG_DATA_DIRS
end
`, fishDQ(p.Share()), fishWord(p.Share())) +
			// fish lists vendor completion dirs from XDG_DATA_DIRS before
			// config.fish runs, so a shell that gets it only from this
			// snippet needs bunny's added by hand.
			fmt.Sprintf("contains -- %[1]s $fish_complete_path; or set -ga fish_complete_path %[1]s\n", fishWord(p.FishCompletions())) +
			fishManGuard(p)
	case "zsh":
		// Add bunny's completions dir to fpath. If compinit already ran (say
		// oh-my-zsh ran it before this snippet), register that dir's files the
		// way compinit does, honoring each #compdef or #autoload tag. Re-running
		// compinit instead would see an fpath that differs from the one its
		// dump was written for and rebuild ~/.zcompdump on every shell start,
		// twice: once in the rc's own compinit, once here.
		// Through an argument: zsh keeps a quoted word's quotes inside the
		// (Ie) subscript, so a path that needs quoting never matched, and
		// each re-source prepended it again. The function ends with return 0
		// so a prompt showing $? reports no error when compinit has not run.
		return posixGuards(p) +
			fmt.Sprintf("() {\n%s} %s\n", zshCompletionsBody, shellWord(p.ZshCompletions()))
	default:
		return posixGuards(p)
	}
}

// zshCompletionsBody is the anonymous function the zsh snippet runs with
// bunny's completions dir as $1. The glob and the tag handling mirror
// compinit's own scan of $fpath, except that bunny's definitions replace
// existing ones, as they would if its dir had been on $fpath first.
const zshCompletionsBody = `  emulate -L zsh -o extendedglob
  (( ${fpath[(Ie)$1]} )) || fpath=($1 $fpath)
  (( $+functions[compdef] )) || return 0
  local f
  local -a tag
  for f in $1/^([^_]*|*[\;\|\&]*|*~|*.zwc)(N); do
    IFS=$' \t' read -rA tag < $f
    case $tag[1] in
    ('#compdef')
      if [[ $tag[2] = -[kK](n|) ]]; then
        compdef ${tag[2]}na ${f:t} "${(@)tag[3,-1]}"
      elif [[ $tag[2] = -[pP](n|) ]]; then
        compdef ${tag[2]}a ${f:t} "${(@)tag[3,-1]}"
      else
        compdef -a ${f:t} "${(@)tag[2,-1]}"
      fi ;;
    ('#autoload') autoload -rUz "${(@)tag[2,-1]}" ${f:t} ;;
    esac
  done
  return 0
`

// posixGuards is the bash/zsh-shared dedup-guarded PATH and XDG_DATA_DIRS
// prepends, plus the $BUNNY_HOME re-export a custom root needs to resolve. The
// share dir goes first so a package installed through bunny wins over the
// distro's entry with the same desktop id.
func posixGuards(p *paths.Paths) string {
	// Not "${BUNNY_HOME:-<root>}": bash reads a ' inside a double-quoted
	// ${…:-word} as a quote, so a root with an apostrophe never closes.
	return rootExport(p, "[ -n \"${%[1]s:-}\" ] || export %[1]s=%[2]s\n", shellWord(p.Root)) +
		fmt.Sprintf(`case ":$PATH:" in
    *":%[1]s:"*) ;;
    *) export PATH="%[1]s:$PATH" ;;
esac
`, dqEscape(p.Bin())) +
		fmt.Sprintf(`case ":${XDG_DATA_DIRS:-}:" in
    *":%[1]s:"*) ;;
    *) export XDG_DATA_DIRS="%[1]s:${XDG_DATA_DIRS:-/usr/local/share:/usr/share}" ;;
esac
`, dqEscape(p.Share())) +
		posixManGuard(p)
}

// posixManGuard prepends bunny's man root to $MANPATH, in bash/zsh. man(1)
// treats a MANPATH that begins or ends with a colon (or was unset, since
// ${MANPATH:-} then expands to "") as "also search the system defaults here",
// so this never hides pages outside bunny's own — unlike XDG_DATA_DIRS, man
// implementations do not search the XDG data dirs on their own, MANPATH is
// the only lever.
func posixManGuard(p *paths.Paths) string {
	return fmt.Sprintf(`case ":${MANPATH:-}:" in
    *":%[1]s:"*) ;;
    *) export MANPATH="%[1]s:${MANPATH:-}" ;;
esac
`, dqEscape(p.ManPages()))
}

// fishManGuard is posixManGuard's fish equivalent. fish treats MANPATH as a
// path variable it joins with ':' on export, so appending "" as the final
// element reproduces the trailing-colon-means-defaults form when MANPATH was
// previously unset.
func fishManGuard(p *paths.Paths) string {
	return fmt.Sprintf(`if set -q MANPATH[1]
    contains -- %[1]s $MANPATH; or set -gx MANPATH %[1]s $MANPATH
else
    set -gx MANPATH %[1]s ""
end
`, fishWord(p.ManPages()))
}

// rootExport formats the assignment that re-establishes $BUNNY_HOME, given a
// shell-specific template taking the variable name as %[1]s and the root,
// already quoted for that shell, as %[2]s, or "" for ~/.bunny. Every
// invocation resolves the root from this variable, shims included, so a custom
// root that only put its bin dir on PATH would leave those shims reading
// ~/.bunny instead. The template assigns only when the variable is unset or
// empty, matching what paths.Resolve treats as absent and leaving a deliberate
// override in place.
func rootExport(p *paths.Paths, template, root string) string {
	if p.DefaultRoot() {
		return ""
	}
	return fmt.Sprintf(template, paths.EnvHome, root)
}

// The snippet is shell code, so a path in it has to survive the shell's
// parsing: a HOME or $BUNNY_HOME with a space or a quote in it otherwise
// splits PATH or breaks the eval. Each helper leaves a plain path as it is.

// dqEscape escapes s for use inside POSIX double quotes.
func dqEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`").Replace(s)
}

// shellWord renders s as one POSIX shell word, quoting it only if it needs it.
func shellWord(s string) string {
	if plainWord(s) {
		return s
	}
	return shellQuote(s)
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// fishWord renders s as one fish word, quoting it only if it needs it.
func fishWord(s string) string {
	if plainWord(s) {
		return s
	}
	return fishQuote(s)
}

// fishQuote single-quotes s for fish, where only \ and ' are special inside.
func fishQuote(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, "'", `\'`).Replace(s) + "'"
}

// fishDQ escapes s for use inside fish double quotes.
func fishDQ(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`).Replace(s)
}

func plainWord(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._+-:@%,=", r)) {
			return false
		}
	}
	return true
}
