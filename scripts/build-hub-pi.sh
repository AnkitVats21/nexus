#!/bin/sh
# Builds nexus-hub for the Pi (Alpine, aarch64, musl) on this machine.
#
# The hub needs cgo (Opus, pkg/hub/opus.go), so it is built with zig as the
# C compiler, against the Pi's own libopus (copied from the Pi once and kept
# in bin/pi-sysroot) and this machine's Opus headers (opus-devel).
#
#   scripts/build-hub-pi.sh            ->  bin/nexus-hub-linux-arm64
#   PI_HOST=otherpi scripts/build-hub-pi.sh
#
# Deploy: ssh pi 'cat > /tmp/nexus-hub.new' < bin/nexus-hub-linux-arm64, then
# install it as /opt/nexus-hub/nexus-hub and restart the nexus-hub service.
set -eu

cd "$(dirname "$0")/.."
PI_HOST=${PI_HOST:-pizero2w}
SYSROOT=$PWD/bin/pi-sysroot
OUT=bin/nexus-hub-linux-arm64

command -v zig >/dev/null || { echo "zig is needed (dnf install zig)" >&2; exit 1; }
[ -f /usr/include/opus/opus.h ] || { echo "Opus headers are needed (dnf install opus-devel)" >&2; exit 1; }

if [ ! -f "$SYSROOT/lib/libopus.so" ]; then
	echo "Copying libopus from $PI_HOST"
	mkdir -p "$SYSROOT/lib/pkgconfig" "$SYSROOT/include"
	lib=$(ssh "$PI_HOST" 'readlink -f /usr/lib/libopus.so.0')
	ssh "$PI_HOST" "cat $lib" > "$SYSROOT/lib/libopus.so.0.tmp"
	mv "$SYSROOT/lib/libopus.so.0.tmp" "$SYSROOT/lib/libopus.so.0"
	ln -sf libopus.so.0 "$SYSROOT/lib/libopus.so"
fi
rm -rf "$SYSROOT/include/opus"
cp -r /usr/include/opus "$SYSROOT/include/"
cat > "$SYSROOT/lib/pkgconfig/opus.pc" <<EOF
Name: opus
Description: Opus (the Pi's library)
Version: 1.5
Libs: -L$SYSROOT/lib -lopus
Cflags: -I$SYSROOT/include/opus
EOF

mkdir -p bin
CGO_ENABLED=1 GOOS=linux GOARCH=arm64 \
	CC="zig cc -target aarch64-linux-musl" CXX="zig c++ -target aarch64-linux-musl" \
	PKG_CONFIG_PATH="$SYSROOT/lib/pkgconfig" PKG_CONFIG_LIBDIR="$SYSROOT/lib/pkgconfig" \
	go build -trimpath -ldflags="-s -w" -o "$OUT" ./cmd/nexus-hub
ls -l "$OUT"
