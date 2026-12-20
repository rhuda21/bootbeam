#!/bin/sh
# Fetches the official iPXE loaders and wimboot into assets/ipxe/ so build.sh
# can embed them. Files that are already there are kept (drop in your own
# build, e.g. from scripts/build-ipxe.sh, to use it instead). A failed download
# is only a warning: bootbeam then downloads that file on first start.
#   sh scripts/fetch-ipxe.sh [dir]        (default: assets/ipxe)
set -u
dir="${1:-assets/ipxe}"
mkdir -p "$dir"

get() {
  name=$1; shift
  if [ -s "$dir/$name" ]; then echo "keeping $name (already in $dir)"; return 0; fi
  for url in "$@"; do
    if curl -fsSL --retry 2 --connect-timeout 15 -o "$dir/$name.part" "$url" 2>/dev/null &&
       [ "$(wc -c < "$dir/$name.part" | tr -d ' ')" -ge 4096 ] &&
       ! head -c 16 "$dir/$name.part" | grep -qi '^[[:space:]]*<'; then
      mv "$dir/$name.part" "$dir/$name"
      echo "fetched $name"
      return 0
    fi
    rm -f "$dir/$name.part"
  done
  echo "warning: could not fetch $name; bootbeam will download it at run time" >&2
}

get undionly.kpxe https://boot.ipxe.org/x86_64-pcbios/ipxe.pxe https://boot.ipxe.org/x86_64-pcbios/undionly.kpxe https://boot.ipxe.org/undionly.kpxe
get ipxe.efi https://boot.ipxe.org/x86_64-efi/snponly.efi https://boot.ipxe.org/x86_64-efi/ipxe.efi
get snponly-arm64.efi https://boot.ipxe.org/arm64-efi/snponly.efi https://boot.ipxe.org/arm64-efi/ipxe.efi
get wimboot https://github.com/ipxe/wimboot/releases/latest/download/wimboot

# (snponly.efi is saved as ipxe.efi: the shim loads that name.)
# Signed UEFI Secure Boot loaders (the Secure Boot setting). The iPXE release
# bundle holds the Microsoft-signed shim and a matching iPXE for each of
# x86_64 and arm64. Only four named regular files are taken from it (never the
# symlinks inside) and installed as sb/<arch>/ipxe-shim.efi and ipxe.efi.
sbfetch() {
  need=0
  for a in x86_64 arm64; do
    for n in ipxe-shim.efi ipxe.efi; do [ -s "$dir/sb/$a/$n" ] || need=1; done
  done
  if [ "$need" = 0 ]; then echo "keeping Secure Boot loaders (already in $dir/sb)"; return 0; fi
  tmp=$(mktemp -d 2>/dev/null) || { echo "warning: no temp folder; skipping Secure Boot loaders" >&2; return 0; }
  if curl -fsSL --retry 2 --connect-timeout 15 -o "$tmp/b.tgz" "${IPXE_SB_URL:-https://github.com/ipxe/ipxe/releases/latest/download/ipxeboot.tar.gz}" 2>/dev/null &&
     tar -xzf "$tmp/b.tgz" -C "$tmp" ipxeboot/x86_64-sb/snponly.efi ipxeboot/x86_64-sb/shimx64.efi ipxeboot/arm64-sb/snponly.efi ipxeboot/arm64-sb/shimaa64.efi 2>/dev/null; then
    ok=1
    for pair in "x86_64:shimx64.efi" "arm64:shimaa64.efi"; do
      a=${pair%%:*}; shim=${pair##*:}
      for f in "$tmp/ipxeboot/$a-sb/$shim" "$tmp/ipxeboot/$a-sb/snponly.efi"; do
        if [ -L "$f" ] || [ ! -f "$f" ] || [ "$(wc -c < "$f" | tr -d ' ')" -lt 4096 ] || [ "$(head -c 2 "$f")" != "MZ" ]; then ok=0; fi
      done
    done
    if [ "$ok" = 1 ]; then
      for pair in "x86_64:shimx64.efi" "arm64:shimaa64.efi"; do
        a=${pair%%:*}; shim=${pair##*:}
        mkdir -p "$dir/sb/$a"
        [ -s "$dir/sb/$a/ipxe-shim.efi" ] || cp "$tmp/ipxeboot/$a-sb/$shim" "$dir/sb/$a/ipxe-shim.efi"
        [ -s "$dir/sb/$a/ipxe.efi" ] || cp "$tmp/ipxeboot/$a-sb/snponly.efi" "$dir/sb/$a/ipxe.efi"
      done
      echo "fetched Secure Boot loaders"
    else
      echo "warning: the Secure Boot bundle looked wrong; bootbeam will download it when the setting is turned on" >&2
    fi
  else
    echo "warning: could not fetch the Secure Boot loaders; bootbeam will download them when the setting is turned on" >&2
  fi
  rm -rf "$tmp"
}
sbfetch
exit 0
