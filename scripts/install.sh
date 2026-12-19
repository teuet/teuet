#!/bin/sh
# Install teuet (and its runtime adapters) from a GitHub release into
# ~/.local/bin, with no sudo. See docs/RELEASE.md for the release this
# downloads from, and `make release` for how the tarball is built.
#
# Usage:
#   ./install.sh [--version vX.Y.Z] [--repo owner/name] [--prefix DIR]
#
# Defaults: latest release, repo teuet/teuet, prefix $HOME/.local/bin.
#
# Test hooks (not for normal use):
#   --print-platform            print "<os>/<arch>" and exit, skipping install
#   TEUET_INSTALL_UNAME_S/_M    override `uname -s`/`uname -m` for mapping
#   TEUET_INSTALL_SOURCE_DIR    read the tarball + SHA256SUMS from this local
#                                dir instead of downloading them
set -eu

REPO="teuet/teuet"
VERSION=""
PREFIX="$HOME/.local/bin"

detect_os() {
	u="${TEUET_INSTALL_UNAME_S:-$(uname -s)}"
	case "$u" in
	Linux) echo linux ;;
	Darwin) echo darwin ;;
	*)
		echo "install.sh: unsupported OS '$u'" >&2
		return 1
		;;
	esac
}

detect_arch() {
	m="${TEUET_INSTALL_UNAME_M:-$(uname -m)}"
	case "$m" in
	x86_64 | amd64) echo amd64 ;;
	arm64 | aarch64) echo arm64 ;;
	*)
		echo "install.sh: unsupported architecture '$m'" >&2
		return 1
		;;
	esac
}

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | awk '{print $1}'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | awk '{print $1}'
	else
		echo "install.sh: need sha256sum or shasum to verify the download" >&2
		return 1
	fi
}

# --print-platform is a test hook: resolve and print before touching argv
# meant for the real install flags.
if [ "${1:-}" = "--print-platform" ]; then
	os=$(detect_os)
	arch=$(detect_arch)
	echo "$os/$arch"
	exit 0
fi

while [ $# -gt 0 ]; do
	case "$1" in
	--version)
		VERSION="$2"
		shift 2
		;;
	--repo)
		REPO="$2"
		shift 2
		;;
	--prefix)
		PREFIX="$2"
		shift 2
		;;
	*)
		echo "install.sh: unknown argument '$1'" >&2
		exit 1
		;;
	esac
done

os=$(detect_os)
arch=$(detect_arch)

# Resolve "latest" to a concrete tag up front so the asset filename (which
# embeds the version) is known before any download.
if [ -z "$VERSION" ]; then
	if [ -n "${TEUET_INSTALL_SOURCE_DIR:-}" ]; then
		echo "install.sh: --version is required with TEUET_INSTALL_SOURCE_DIR" >&2
		exit 1
	fi
	api="https://api.github.com/repos/$REPO/releases/latest"
	VERSION=$(curl -fsSL "$api" | grep '"tag_name"' | head -1 | sed -E 's/.*"tag_name": *"([^"]+)".*/\1/')
	if [ -z "$VERSION" ]; then
		echo "install.sh: could not resolve latest release tag from $api" >&2
		exit 1
	fi
fi

asset="teuet-$VERSION-$os-$arch.tar.gz"
tmpdir=$(mktemp -d)
trap 'rm -rf "$tmpdir"' EXIT

if [ -n "${TEUET_INSTALL_SOURCE_DIR:-}" ]; then
	cp "$TEUET_INSTALL_SOURCE_DIR/$asset" "$tmpdir/$asset"
	cp "$TEUET_INSTALL_SOURCE_DIR/SHA256SUMS" "$tmpdir/SHA256SUMS"
else
	base="https://github.com/$REPO/releases/download/$VERSION"
	echo "install.sh: downloading $base/$asset"
	curl -fsSL -o "$tmpdir/$asset" "$base/$asset"
	curl -fsSL -o "$tmpdir/SHA256SUMS" "$base/SHA256SUMS"
fi

expected=$(grep " $asset\$" "$tmpdir/SHA256SUMS" | awk '{print $1}')
if [ -z "$expected" ]; then
	echo "install.sh: no checksum entry for $asset in SHA256SUMS" >&2
	exit 1
fi
actual=$(sha256_of "$tmpdir/$asset")
if [ "$expected" != "$actual" ]; then
	echo "install.sh: checksum mismatch for $asset (expected $expected, got $actual)" >&2
	exit 1
fi

tar -xzf "$tmpdir/$asset" -C "$tmpdir"
mkdir -p "$PREFIX"
installed=""
for f in "$tmpdir"/teuet "$tmpdir"/teuet-runtime-*; do
	[ -e "$f" ] || continue
	name=$(basename "$f")
	cp "$f" "$PREFIX/$name"
	chmod 755 "$PREFIX/$name"
	installed="$installed $name"
done

echo "install.sh: installed$installed to $PREFIX"
case ":$PATH:" in
*":$PREFIX:"*) ;;
*) echo "install.sh: add $PREFIX to your PATH, e.g. export PATH=\"$PREFIX:\$PATH\"" ;;
esac
echo "Next: run 'teuet init --owner <you>' to set up a local ledger (see README.md Quickstart)."
