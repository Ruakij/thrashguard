#!/bin/sh
# Installs thrashguard as a systemd service, or removes it. See usage() or -h.
set -eu

REPO=Ruakij/thrashguard
BIN=/usr/local/bin/thrashguard
UNIT=/etc/systemd/system/thrashguard.service
DEFAULTS=/etc/default/thrashguard

binary=
version=latest
uninstall=0

usage() {
	cat <<'USAGE'
Installs thrashguard as a systemd service, or removes it with --uninstall.

  install.sh [--binary PATH] [--version X.Y.Z]
  install.sh --uninstall

Without --binary the archive of the release for this machine is downloaded from
https://github.com/Ruakij/thrashguard/releases, latest unless --version is given, and checked against
checksums.txt. With --binary the unit comes from packaging/ next to this script.
USAGE
}

die() {
	echo "install.sh: $*" >&2
	exit 1
}

while [ $# -gt 0 ]; do
	case "$1" in
	--binary) [ $# -ge 2 ] || die "--binary needs a path"; binary=$2; shift 2 ;;
	--version) [ $# -ge 2 ] || die "--version needs a version"; version=${2#v}; shift 2 ;;
	--uninstall) uninstall=1; shift ;;
	-h | --help) usage; exit 0 ;;
	*) die "unknown argument $1" ;;
	esac
done

[ "$(id -u)" -eq 0 ] || die "run as root"
command -v systemctl >/dev/null 2>&1 || die "systemd is required"

if [ "$uninstall" -eq 1 ]; then
	systemctl disable --now thrashguard.service 2>/dev/null || true
	rm -f "$UNIT" "$BIN"
	systemctl daemon-reload
	echo "Removed the service and the binary. $DEFAULTS is kept."
	exit 0
fi

fetch() {
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL -o "$2" "$1"
	elif command -v wget >/dev/null 2>&1; then
		wget -q -O "$2" "$1"
	else
		die "curl or wget is required"
	fi
}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
trap 'exit 1' INT TERM

if [ -n "$binary" ]; then
	[ -f "$binary" ] || die "$binary does not exist"
	unit_src=$(dirname "$0")/packaging/thrashguard.service
	[ -f "$unit_src" ] || die "$unit_src not found, run the script from a checkout"
	defaults_src=$(dirname "$0")/packaging/thrashguard.default
	bin_src=$binary
else
	case "$(uname -m)" in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) die "no release for $(uname -m)" ;;
	esac
	asset=thrashguard_linux_$arch.tar.gz
	if [ "$version" = latest ]; then
		base=https://github.com/$REPO/releases/latest/download
	else
		base=https://github.com/$REPO/releases/download/v$version
	fi
	fetch "$base/$asset" "$tmp/$asset"
	fetch "$base/checksums.txt" "$tmp/checksums.txt"
	if command -v sha256sum >/dev/null 2>&1; then
		(cd "$tmp" && grep " $asset\$" checksums.txt | sha256sum -c -) || die "checksum mismatch for $asset"
	else
		echo "install.sh: sha256sum not found, checksum not verified" >&2
	fi
	tar -xzf "$tmp/$asset" -C "$tmp" thrashguard thrashguard.service thrashguard.default
	bin_src=$tmp/thrashguard
	unit_src=$tmp/thrashguard.service
	defaults_src=$tmp/thrashguard.default
fi

install -m 0755 "$bin_src" "$BIN"
install -m 0644 "$unit_src" "$UNIT"
[ -e "$DEFAULTS" ] || install -m 0644 "$defaults_src" "$DEFAULTS"

systemctl daemon-reload
systemctl enable --now thrashguard.service
systemctl restart thrashguard.service

cat <<EOF2
thrashguard kills cgroups that thrash inside their memory limit and logs every decision.

  journalctl -u thrashguard -f

To only log what it would kill, set THRASHGUARD_ARGS=-kill=false in $DEFAULTS and run
  systemctl restart thrashguard
To see the cgroups with the highest stall and reread for tuning:
  $BIN -once
EOF2
