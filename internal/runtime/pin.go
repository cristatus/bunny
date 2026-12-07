package runtime

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

// Pinned mounts. The isolated home and its persist entries live in the
// package's data directory, which a running instance of the same package can
// write. bwrap resolves mount sources by path when it starts, so a path
// checked while planning could be swapped for a symlink to the host home
// before then. A pinned source is opened just before bwrap starts, checked on
// the open descriptor, and handed over as /proc/self/fd/N, so what bwrap
// mounts is what was checked.
//
// The plan records a pin as a marker in the bwrap argv, rewritten by
// pinSources in whichever process execs bwrap last: bunny itself, the D-Bus
// supervisor, or the netsetup helper under pasta, which closes inherited
// descriptors. Markers carry a per-launch nonce and travel beside the argv
// (sandboxPlan.pin, netsetup --pin), never read back out of it, so no
// environment value or argument a package controls can be mistaken for one.
//
//	<marker>-overlay HOME          → --overlay-src /proc/self/fd/N
//	<marker>-bind HOME REL DEST    → --bind /proc/self/fd/N DEST

const pinPrefix = "--bunny-pin-"

func newPinMarker() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return pinPrefix + hex.EncodeToString(b)
}

// pinSources opens the sources marker names in argv and rewrites the markers
// into plain bwrap options naming the descriptors. They are raw descriptors,
// opened without close-on-exec: bwrap inherits them under the same numbers,
// and no *os.File finalizer can close one before the exec. A caller that does
// not exec closes them once bwrap has started.
func pinSources(argv []string, marker string) ([]string, []int, error) {
	if marker == "" {
		return argv, nil, nil
	}
	out := make([]string, 0, len(argv))
	var fds []int
	fail := func(err error) ([]string, []int, error) {
		closeFDs(fds)
		return nil, nil, err
	}
	for i := 0; i < len(argv); i++ {
		switch argv[i] {
		case marker + "-overlay":
			if i+1 >= len(argv) {
				return fail(fmt.Errorf("malformed pinned overlay"))
			}
			fd, err := openHome(argv[i+1])
			if err != nil {
				return fail(err)
			}
			fds = append(fds, fd)
			out = append(out, "--overlay-src", fdPath(fd))
			i++
		case marker + "-bind":
			if i+3 >= len(argv) {
				return fail(fmt.Errorf("malformed pinned bind"))
			}
			fd, err := openPersist(argv[i+1], argv[i+2])
			if err != nil {
				return fail(err)
			}
			fds = append(fds, fd)
			out = append(out, "--bind", fdPath(fd), argv[i+3])
			i += 3
		default:
			out = append(out, argv[i])
		}
	}
	return out, fds, nil
}

func closeFDs(fds []int) {
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
}

func fdPath(n int) string { return "/proc/self/fd/" + strconv.Itoa(n) }

// openHome opens the isolated home itself, refusing a symlink in its place.
func openHome(home string) (int, error) {
	fd, err := unix.Open(home, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, fmt.Errorf("sandbox home %s is not a directory (a symlink or file left in the package's data); remove it and launch again: %w", home, err)
	}
	return fd, nil
}

// openPersist opens home/rel without leaving home: symlinks inside it are
// followed only while they stay beneath it.
func openPersist(home, rel string) (int, error) {
	dir, err := openHome(home)
	if err != nil {
		return -1, err
	}
	defer unix.Close(dir)
	fd, err := unix.Openat2(dir, rel, &unix.OpenHow{
		Flags:   unix.O_PATH,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		path := filepath.Join(home, rel)
		return -1, fmt.Errorf("sandbox persist path %s: cannot open it inside the isolated home: %w", path, err)
	}
	return fd, nil
}

// pinned reports whether the plan's argv carries pin markers.
func (plan sandboxPlan) pinned() bool {
	for _, arg := range plan.args {
		if arg == plan.pin+"-overlay" || arg == plan.pin+"-bind" {
			return true
		}
	}
	return false
}
