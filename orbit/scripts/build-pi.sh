#!/bin/sh
# Builds Orbit for the Pi (64-bit ARM): one static musl binary, libopus
# inside, nothing to install there. Needs zig (the C compiler and linker for
# ARM) and the Rust target aarch64-unknown-linux-musl.
#
#   scripts/build-pi.sh    ->  target/aarch64-unknown-linux-musl/release/orbit
set -eu

cd "$(dirname "$0")/.."
TARGET=aarch64-unknown-linux-musl
ZIG_TARGET=aarch64-linux-musl
OPUS=opus-1.5.2
OPUS_SHA256=65c1d2f78b9f2fb20082c38cbe47c951ad5839345876e46941612ee87f9a7ce1
WORK=$PWD/target/pi

mkdir -p "$WORK/bin"
# zig as cc, ar and linker, through small wrappers (cargo and the cc crate
# want a single program name).
# The cc crate adds --target=<rust triple>, which zig doesn't read: dropped.
cat > "$WORK/bin/cc" <<CC
#!/bin/sh
for arg do
    shift
    case "\$arg" in --target=*) ;; *) set -- "\$@" "\$arg" ;; esac
done
exec zig cc -target $ZIG_TARGET "\$@"
CC
printf '#!/bin/sh\nexec zig ar "$@"\n' > "$WORK/bin/ar"
printf '#!/bin/sh\nexec zig ranlib "$@"\n' > "$WORK/bin/ranlib"
chmod +x "$WORK/bin/cc" "$WORK/bin/ar" "$WORK/bin/ranlib"

# libopus, static, built once.
if [ ! -f "$WORK/opus/lib/libopus.a" ]; then
    cd "$WORK"
    if [ ! -f "$OPUS.tar.gz" ]; then
        curl -sSfLO "https://downloads.xiph.org/releases/opus/$OPUS.tar.gz"
    fi
    echo "$OPUS_SHA256  $OPUS.tar.gz" | sha256sum -c -
    rm -rf "$OPUS" && tar xzf "$OPUS.tar.gz"
    cd "$OPUS"
    ./configure --host=aarch64-linux-musl --prefix="$WORK/opus" \
        --enable-static --disable-shared --disable-doc --disable-extra-programs \
        CC="$WORK/bin/cc" AR="$WORK/bin/ar" RANLIB="$WORK/bin/ranlib" CFLAGS="-O2" >/dev/null
    make -j"$(nproc)" >/dev/null
    make install >/dev/null
    cd ../../..
fi

export OPUS_LIB_DIR="$WORK/opus/lib"
export CC_aarch64_unknown_linux_musl="$WORK/bin/cc"
export AR_aarch64_unknown_linux_musl="$WORK/bin/ar"
export CARGO_TARGET_AARCH64_UNKNOWN_LINUX_MUSL_LINKER="$WORK/bin/cc"
# zig brings musl (its start files and libc); Rust is not to add its own.
export CARGO_TARGET_AARCH64_UNKNOWN_LINUX_MUSL_RUSTFLAGS="-C link-self-contained=no"
cargo build --release --target "$TARGET"
ls -l "target/$TARGET/release/orbit"
