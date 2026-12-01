#!/bin/sh
# install.sh installs the go-agent binary from GitHub Releases on Linux and
# macOS. It resolves the latest release (or the version given with --version),
# downloads the matching archive, verifies it against the release's
# checksums.txt, and installs the binary into ~/.local/bin by default.
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/Miku0139oao/go-agent/master/install.sh | sh
#   sh install.sh --version v0.1.0 --dir "$HOME/bin"
set -eu

REPO="Miku0139oao/go-agent"
BINARY="go-agent"
VERSION=""
INSTALL_DIR=""

usage() {
	cat <<'EOF'
Install go-agent from GitHub Releases.

Usage: install.sh [options]

Options:
  --version VERSION   release to install, with or without the leading "v"
                      (default: the latest release)
  --dir DIR           install directory (default: ~/.local/bin)
  -h, --help          show this help

Supported platforms: linux/amd64, linux/arm64, darwin/arm64.
EOF
}

fail() {
	echo "install.sh: $*" >&2
	exit 1
}

while [ "$#" -gt 0 ]; do
	case "$1" in
	--version)
		[ "$#" -ge 2 ] || fail "--version needs a value"
		VERSION="$2"
		shift 2
		;;
	--version=*)
		VERSION="${1#*=}"
		shift
		;;
	--dir)
		[ "$#" -ge 2 ] || fail "--dir needs a value"
		INSTALL_DIR="$2"
		shift 2
		;;
	--dir=*)
		INSTALL_DIR="${1#*=}"
		shift
		;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		echo "install.sh: unknown option: $1" >&2
		usage >&2
		exit 2
		;;
	esac
done

# --- platform detection -----------------------------------------------------
os="$(uname -s)"
case "$os" in
Linux) os="linux" ;;
Darwin) os="darwin" ;;
*) fail "unsupported operating system: $os (use install.ps1 on Windows)" ;;
esac

arch="$(uname -m)"
case "$arch" in
x86_64 | amd64) arch="amd64" ;;
aarch64 | arm64) arch="arm64" ;;
*) fail "unsupported architecture: $arch" ;;
esac

if [ "$os" = "darwin" ] && [ "$arch" = "amd64" ]; then
	fail "no darwin/amd64 builds are published; use an Apple Silicon Mac or go install"
fi

# --- downloader -------------------------------------------------------------
fetch() {
	# fetch URL DEST
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL --proto '=https' --tlsv1.2 --retry 3 --retry-delay 2 -o "$2" "$1"
	elif command -v wget >/dev/null 2>&1; then
		wget -q -O "$2" "$1"
	else
		fail "curl or wget is required"
	fi
}

latest_tag() {
	# The /releases/latest redirect ends at .../releases/tag/vX.Y.Z, which
	# needs no API token or rate-limit budget.
	if command -v curl >/dev/null 2>&1; then
		effective="$(curl -fsSLI -o /dev/null -w '%{url_effective}' \
			"https://github.com/$REPO/releases/latest")" || return 1
		case "$effective" in
		*/releases/tag/*) printf '%s\n' "${effective##*/}" ;;
		*) return 1 ;;
		esac
		return 0
	fi
	body="$(wget -qO- "https://api.github.com/repos/$REPO/releases/latest")" || return 1
	printf '%s\n' "$body" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1
}

# --- resolve version --------------------------------------------------------
if [ -z "$VERSION" ]; then
	VERSION="$(latest_tag)" || fail "could not determine the latest release"
	[ -n "$VERSION" ] || fail "could not determine the latest release"
fi
case "$VERSION" in
[vV]*) tag="v${VERSION#?}" ;;
*) tag="v$VERSION" ;;
esac
ver="${tag#v}"

asset="${BINARY}_${ver}_${os}_${arch}.tar.gz"
base_url="https://github.com/$REPO/releases/download/$tag"

# --- download and verify ----------------------------------------------------
tmp="$(mktemp -d "${TMPDIR:-/tmp}/go-agent-install.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

echo "Downloading $asset ..."
fetch "$base_url/$asset" "$tmp/$asset"
fetch "$base_url/checksums.txt" "$tmp/checksums.txt"

expected="$(awk -v f="$asset" '$2 == f { print $1; exit }' "$tmp/checksums.txt")"
[ -n "$expected" ] || fail "checksums.txt has no entry for $asset"

if command -v sha256sum >/dev/null 2>&1; then
	actual="$(sha256sum "$tmp/$asset" | awk '{ print $1 }')"
elif command -v shasum >/dev/null 2>&1; then
	actual="$(shasum -a 256 "$tmp/$asset" | awk '{ print $1 }')"
else
	fail "sha256sum or shasum is required to verify the download"
fi
[ "$actual" = "$expected" ] || fail "checksum mismatch for $asset (expected $expected, got $actual)"

tar -xzf "$tmp/$asset" -C "$tmp"
[ -f "$tmp/$BINARY" ] || fail "archive does not contain $BINARY"

# --- install ----------------------------------------------------------------
if [ -z "$INSTALL_DIR" ]; then
	INSTALL_DIR="$HOME/.local/bin"
fi
mkdir -p "$INSTALL_DIR" || fail "cannot create $INSTALL_DIR"

staged="$INSTALL_DIR/.$BINARY.$$"
cp "$tmp/$BINARY" "$staged"
chmod 0755 "$staged"
mv -f "$staged" "$INSTALL_DIR/$BINARY"

installed_version="$("$INSTALL_DIR/$BINARY" --version)" || fail "installed binary at $INSTALL_DIR/$BINARY cannot run"
echo "Installed $installed_version to $INSTALL_DIR/$BINARY"

case ":$PATH:" in
*":$INSTALL_DIR:"*) ;;
*)
	echo
	echo "Add this directory to your PATH (then restart your shell):"
	echo "  export PATH=\"$INSTALL_DIR:\$PATH\""
	;;
esac
