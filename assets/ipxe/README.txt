The iPXE loaders and wimboot are put here by scripts/build.sh (scripts/fetch-ipxe.sh)
and embedded into Bootbeam, so the finished program works offline from its
first start. Expected file names:

  undionly.kpxe       BIOS loader (sent over TFTP)
  ipxe.efi            64-bit UEFI loader
  snponly-arm64.efi   64-bit ARM UEFI loader
  wimboot             Windows boot helper

Files already in this folder are kept by the build, so you can drop in your
own (for example the graphical BIOS loader from scripts/build-ipxe.sh). If a
file is missing at build time, Bootbeam downloads it on first start instead.

Secure Boot (optional): sb/x86_64 and sb/arm64 each hold the Microsoft-signed
shim (saved as ipxe-shim.efi) and the signed ipxe.efi it loads. They come from
the iPXE release bundle (https://ipxe.org/secboot) and are used only when the
"UEFI Secure Boot" setting is on. If they are not built in, Bootbeam downloads
them when that setting is first turned on.
