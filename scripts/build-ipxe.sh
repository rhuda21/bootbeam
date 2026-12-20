#!/bin/sh
# Build custom iPXE loaders for Bootbeam.
#
# Features:
#   - Console command
#   - Colour command
#   - PNG support
#   - Framebuffer console
#   - Automatic BootbeamCustom DHCP user class
#
# Usage:
#   sh scripts/build-ipxe.sh
#   sh scripts/build-ipxe.sh ./pxe-data/ipxe
#
# Requirements:
#   git, make, gcc, perl, binutils, liblzma headers
#
# Optional ARM64:
#   aarch64-linux-gnu-gcc

set -eu

# Resolve output directory before changing directories.
out="${1:-pxe-data/ipxe}"
case "$out" in
    /*) ;;
    *) out="$(pwd)/$out" ;;
esac

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

echo "Cloning iPXE..."
git clone --depth 1 https://github.com/ipxe/ipxe.git "$work/ipxe"

cd "$work/ipxe/src"

# Enable graphical menu features.
mkdir -p config/local

cat > config/local/general.h <<'CFG'
#define CONSOLE_CMD
#define IMAGE_PNG
#define COLOUR_CMD
#define IMAGE_TRUST_CMD
CFG

cat > config/local/console.h <<'CFG'
#define CONSOLE_FRAMEBUFFER
CFG

# Embedded startup script.
# This runs on the custom iPXE loader, not the firmware iPXE.
cat > bootbeam.ipxe <<'IPXE'
#!ipxe

echo Starting Bootbeam custom iPXE...

set user-class BootbeamCustom

dhcp || exit

autoboot
IPXE

mkdir -p "$out"

JOBS="$(nproc 2>/dev/null || echo 2)"

echo "Building BIOS and x86_64 UEFI loaders..."

make -j"$JOBS" NO_WERROR=1 \
    EMBED=bootbeam.ipxe \
    bin/undionly.kpxe \
    bin-x86_64-efi/ipxe.efi

cp bin/undionly.kpxe "$out/undionly.kpxe"
cp bin-x86_64-efi/ipxe.efi "$out/ipxe.efi"

# Optional ARM64 UEFI loader.
if command -v aarch64-linux-gnu-gcc >/dev/null 2>&1; then
    echo "Building ARM64 UEFI loader..."

    make -j"$JOBS" NO_WERROR=1 \
        CROSS=aarch64-linux-gnu- \
        EMBED=bootbeam.ipxe \
        bin-arm64-efi/snponly.efi

    cp bin-arm64-efi/snponly.efi "$out/snponly-arm64.efi"
else
    echo "ARM64 cross-compiler not found; skipping ARM64."
fi

echo ""
echo "Build complete."
echo "Output directory: $out"
echo ""
echo "Built loaders:"
ls -lh "$out"/undionly.kpxe "$out"/ipxe.efi

if [ -f "$out/snponly-arm64.efi" ]; then
    ls -lh "$out/snponly-arm64.efi"
fi

echo ""
echo "Restart Bootbeam to use the new loaders."
