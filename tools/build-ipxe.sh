#!/bin/sh
# Optional: build your own iPXE loaders with the graphical menu features
# switched on. Bootbeam works without this: it downloads the official loaders
# on first start. Files you put in pxe-data/ipxe/ are never overwritten, so
# copying the results there is all it takes, and deleting them brings the
# official ones back on the next start.
#
# Needs: git, make, gcc, perl, binutils, liblzma headers. Linux or WSL.
#   sh tools/build-ipxe.sh [output-dir]      (default: ./pxe-data/ipxe)
set -eu
out="${1:-pxe-data/ipxe}"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
git clone --depth 1 https://github.com/ipxe/ipxe.git "$work/ipxe"
cd "$work/ipxe/src"

# Console picture, colours and PNG support (all on by default in current
# iPXE; stated here so an old checkout still gets them), plus the VESA
# graphics console that BIOS computers need.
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

mkdir -p "$out"
make -j"$(nproc 2>/dev/null || echo 2)" NO_WERROR=1 bin/undionly.kpxe bin-x86_64-efi/ipxe.efi
cp bin/undionly.kpxe bin-x86_64-efi/ipxe.efi "$out"/
# 64-bit ARM needs a cross compiler (aarch64-linux-gnu-gcc); skip if missing.
if command -v aarch64-linux-gnu-gcc >/dev/null 2>&1; then
  make -j2 NO_WERROR=1 CROSS=aarch64-linux-gnu- bin-arm64-efi/snponly.efi &&
    cp bin-arm64-efi/snponly.efi "$out/snponly-arm64.efi"
fi
echo "Built into $out. Restart Bootbeam; it uses these instead of downloading."
