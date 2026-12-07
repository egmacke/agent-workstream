#!/bin/sh
#
# Installs or upgrades agent-workstream from a published release.
#
#   curl -fsSL https://raw.githubusercontent.com/egmacke/agent-workstream/master/install.sh | sh
#
# Options are passed on to the installer in the archive (scripts/install.sh):
#
#   curl -fsSL .../install.sh | sh -s -- --no-lan
#
# Environment:
#   AGENT_WORKSTREAM_VERSION   tag to install, e.g. v0.2.0 (default: the latest release)
#
# The archive is checked against the release's own checksums.txt before it is
# unpacked. Nothing is installed that could not be verified, and root is never
# needed: everything goes under your home directory and runs as a systemd user
# service.

set -eu

REPO="egmacke/agent-workstream"
NAME="agent-workstream"

log() { printf '%s\n' "$*" >&2; }
die() { printf 'install.sh: %s\n' "$*" >&2; exit 1; }

if command -v curl >/dev/null 2>&1; then
	fetch_file() { curl -fsSL "$1" -o "$2"; }
	# The redirect on /releases/latest names the tag without using the REST
	# API, which allows unauthenticated callers sixty requests an hour.
	resolve_latest() { curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$REPO/releases/latest"; }
elif command -v wget >/dev/null 2>&1; then
	fetch_file() { wget -qO "$2" "$1"; }
	resolve_latest() {
		wget -q -S -O /dev/null "https://github.com/$REPO/releases/latest" 2>&1 \
			| awk '/^[ \t]*Location:/ { print $2 }' | tail -n 1
	}
else
	die "neither curl nor wget is installed"
fi

detect_platform() {
	os=$(uname -s | tr '[:upper:]' '[:lower:]')
	arch=$(uname -m)
	case "$os" in
		linux) ;;
		*) die "the installer supports Linux (including WSL) with systemd; on $os build from source" ;;
	esac
	case "$arch" in
		x86_64|amd64) arch=amd64 ;;
		aarch64|arm64) arch=arm64 ;;
		*) die "unsupported architecture: $arch (releases ship amd64 and arm64)" ;;
	esac
	printf '%s_%s' "$os" "$arch"
}

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d' ' -f1
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | cut -d' ' -f1
	elif command -v openssl >/dev/null 2>&1; then
		openssl dgst -sha256 "$1" | awk '{ print $NF }'
	else
		die "no sha256 tool found; refusing to install an unverified build"
	fi
}

# verify FILE SUMS NAME. POSIX sh has no local variables, so this reads its
# arguments directly rather than assigning names the caller also uses.
verify() {
	expected=$(awk -v want="$3" '$2 == want || $2 == "*" want { print $1 }' "$2" | head -n 1)
	[ -n "$expected" ] || die "$3 is not listed in checksums.txt; refusing to install"
	actual=$(sha256 "$1")
	[ "$expected" = "$actual" ] || die "checksum mismatch for $3
  expected $expected
  actual   $actual
The download is corrupt or has been tampered with. Nothing was installed."
}

command -v systemctl >/dev/null 2>&1 || die "systemd is required (on WSL, set systemd=true under [boot] in /etc/wsl.conf and restart WSL)"
command -v bash >/dev/null 2>&1 || die "bash is required"

platform=$(detect_platform)
version="${AGENT_WORKSTREAM_VERSION:-}"
if [ -z "$version" ]; then
	log "Resolving the latest release..."
	url=$(resolve_latest) || die "could not reach github.com"
	version=${url##*/}
	case "$version" in
		v*) ;;
		*) die "could not determine the latest version (got '$version'); is there a published release?" ;;
	esac
fi

archive="${NAME}_${version}_${platform}.tar.gz"
base="https://github.com/$REPO/releases/download/$version"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT INT TERM

log "Downloading $NAME $version ($platform)..."
fetch_file "$base/$archive" "$tmp/$archive" || die "could not download $base/$archive"
fetch_file "$base/checksums.txt" "$tmp/checksums.txt" || die "could not download the checksums for $version; refusing to install an unverified build"
log "Verifying checksum..."
verify "$tmp/$archive" "$tmp/checksums.txt" "$archive"

mkdir "$tmp/pkg"
tar -xzf "$tmp/$archive" -C "$tmp/pkg" || die "could not unpack $archive"
[ -f "$tmp/pkg/$NAME" ] && [ -f "$tmp/pkg/scripts/install.sh" ] || die "$archive is incomplete"

# Read the terminal for the network password prompt even when piped into sh.
if [ ! -t 0 ] && (: </dev/tty) 2>/dev/null; then
	bash "$tmp/pkg/scripts/install.sh" "$@" </dev/tty
else
	bash "$tmp/pkg/scripts/install.sh" "$@"
fi
