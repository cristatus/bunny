#!/bin/sh
# Install bunny — portable application manager for Linux.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/cristatus/bunny/main/install.sh | sh
#
# Environment:
#   BUNNY_VERSION   Specific version to install (e.g. v0.9.0). Defaults to latest.
#   BUNNY_HOME      Bunny's root, as an absolute path. The binary lands at
#                   $BUNNY_HOME/bin/bunny. If unset, uses the release's default.

set -eu

REPO="cristatus/bunny"
VERSION="${BUNNY_VERSION:-latest}"

die() {
  printf 'error: %s\n' "$*" >&2
  exit 1
}

need() {
  command -v "$1" >/dev/null 2>&1 || die "missing required tool: $1"
}

if [ -n "${BUNNY_HOME:-}" ]; then
  # bunny requires an absolute root, a relative one moving the whole install as
  # the user cd's around. Refuse here rather than install into a directory the
  # binary would then refuse to use.
  case "$BUNNY_HOME" in
  /*) ;;
  *) die "BUNNY_HOME must be an absolute path (got: $BUNNY_HOME)" ;;
  esac
  INSTALL_DIR="$BUNNY_HOME/bin"
fi

need curl
need tar
need sha256sum
need uname

os="$(uname -s | tr '[:upper:]' '[:lower:]')"
[ "$os" = "linux" ] || die "bunny only supports Linux (detected: $os)"

case "$(uname -m)" in
x86_64 | amd64) arch=amd64 ;;
*) die "bunny currently supports only Linux x86_64/amd64 (detected: $(uname -m))" ;;
esac

# Resolve "latest" via the GitHub release-redirect — works without auth.
if [ "$VERSION" = "latest" ]; then
  VERSION=$(curl -fsSLI -o /dev/null -w '%{url_effective}' \
    "https://github.com/$REPO/releases/latest" | sed 's|.*/||')
  [ -n "$VERSION" ] || die "could not resolve latest release"
fi

# Normalise: tag is v<X.Y.Z>, archive uses bare <X.Y.Z>.
case "$VERSION" in
v*)
  tag="$VERSION"
  num="${VERSION#v}"
  ;;
*)
  tag="v$VERSION"
  num="$VERSION"
  ;;
esac

if [ -z "${BUNNY_HOME:-}" ]; then
  # Releases through v0.8 use the XDG layout when BUNNY_HOME is unset.
  case "$num" in
  0.[0-8].*) INSTALL_DIR="$HOME/.local/bin" ;;
  *) INSTALL_DIR="$HOME/.bunny/bin" ;;
  esac
fi

tarball="bunny_${num}_linux_${arch}.tar.gz"
base="https://github.com/$REPO/releases/download/$tag"

tmp=$(mktemp -d)
stage="$INSTALL_DIR/.bunny-install.$$"
trap 'rm -rf "$tmp"; rm -f "$stage"' EXIT

printf 'Downloading %s ...\n' "$tarball"
curl -fsSL "$base/$tarball" -o "$tmp/$tarball"
curl -fsSL "$base/checksums.txt" -o "$tmp/checksums.txt"

expected=$(awk -v f="$tarball" '$2 == f { print $1 }' "$tmp/checksums.txt")
[ -n "$expected" ] || die "checksum not found for $tarball in checksums.txt"
got=$(sha256sum "$tmp/$tarball" | awk '{ print $1 }')
[ "$expected" = "$got" ] || die "checksum mismatch for $tarball"

mkdir -p "$INSTALL_DIR"
tar -C "$tmp" -xzf "$tmp/$tarball" bunny
cp "$tmp/bunny" "$stage"
chmod +x "$stage"
# stage and final live in the same directory, so this replacement is atomic.
mv -f "$stage" "$INSTALL_DIR/bunny"

printf '\nInstalled bunny %s to %s\n' "$tag" "$INSTALL_DIR/bunny"

# setup resolves the root from the environment it runs in, so a BUNNY_HOME
# passed as a prefix to this script (set for this command only) has to be
# repeated. Without it setup would wire up ~/.bunny while the binary sits under
# the custom root. setup then persists the value itself.
shq() {
  case "$1" in
  *[!A-Za-z0-9_./-]* | "")
    printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\\\''/g")"
    ;;
  *) printf '%s' "$1" ;;
  esac
}

setup="$(shq "$INSTALL_DIR/bunny") setup"
if [ -n "${BUNNY_HOME:-}" ]; then
  setup="BUNNY_HOME=$(shq "$BUNNY_HOME") $setup"
fi

cat <<EOF

Next steps:
  $setup
  exec \$SHELL
  bunny doctor
EOF
