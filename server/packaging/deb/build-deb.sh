#!/bin/sh
# Builds familysync_<version>_<arch>.deb for one Debian architecture.
#   packaging/deb/build-deb.sh <version> <arm64|armhf|amd64> [output dir]
# Run from the server/ directory. Needs Go and dpkg-deb.
set -eu
VERSION=$1
ARCH=$2
OUT=${3:-dist}
case "$ARCH" in
    arm64) GOARCH=arm64 ;;
    armhf) GOARCH=arm GOARM=6 ;;   # ARMv6 runs on every Raspberry Pi, including Zero and Pi 1
    amd64) GOARCH=amd64 ;;
    *) echo "unknown arch $ARCH" >&2; exit 1 ;;
esac
export GOARCH GOARM="${GOARM:-}" GOOS=linux CGO_ENABLED=0

HERE=$(dirname "$0")
ROOT=$(mktemp -d)
chmod 755 "$ROOT"
trap 'rm -rf "$ROOT"' EXIT

mkdir -p "$ROOT/DEBIAN" "$ROOT/usr/bin" "$ROOT/lib/systemd/system" "$ROOT/etc/default" "$ROOT/usr/share/doc/familysync"
go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$ROOT/usr/bin/familysync" .
install -m 644 "$HERE/familysync.service" "$ROOT/lib/systemd/system/familysync.service"
install -m 644 "$HERE/familysync.default" "$ROOT/etc/default/familysync"
install -m 644 README.md "$ROOT/usr/share/doc/familysync/README.md"
for s in postinst prerm postrm; do install -m 755 "$HERE/$s" "$ROOT/DEBIAN/$s"; done
echo /etc/default/familysync > "$ROOT/DEBIAN/conffiles"
cat > "$ROOT/DEBIAN/control" <<CONTROL
Package: familysync
Version: $VERSION
Architecture: $ARCH
Maintainer: Mahood family <noreply@users.noreply.github.com>
Section: net
Priority: optional
Depends: adduser
Installed-Size: $(du -sk "$ROOT/usr" | cut -f1)
Homepage: https://github.com/timmahood/mahoodfamily
Description: Self-hosted sync server for the Mahood family app
 An encrypted mailbox the family's phones swap changes through, with instant
 updates. It never has the family key, so it cannot read what it stores.
CONTROL
mkdir -p "$OUT"
dpkg-deb --root-owner-group --build "$ROOT" "$OUT/familysync_${VERSION}_${ARCH}.deb"
