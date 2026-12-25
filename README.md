<p align="center"><img src="docs/bootbeam-logo.png" alt="Bootbeam" width="360"></p>

<p align="center"><b>Drop an ISO on a web page, then boot any computer on your network from it.</b><br>
One program. No installer, no config files, no dependencies.</p>

<p align="center">
<a href="https://github.com/rhuda21/bootbeam/releases/latest">Download</a> ·
<a href="docs/DETAILS.md">Details</a> ·
<a href="docs/ISCSI.md">iSCSI</a> ·
<a href="LICENSE">GPL-3.0</a>
</p>

## Contents

- [Quick start](#quick-start)
- [Supported systems](#supported-systems)
- [Features](#features)
- [Settings and options](#settings-and-options)
- [Security](#security)
- [Known limits](#known-limits)
- [Building from source](#building-from-source)
- [Licence](#licence)

## Quick start

1. Download the file for your computer from the [latest release](https://github.com/rhuda21/bootbeam/releases/latest) and run it (Windows: as Administrator; Linux and macOS: with `sudo`).
2. The dashboard opens at <http://localhost:8080>. Drop an ISO on the **Images** page. An unpacked installer works too: type its folder path in **Add by path**.
3. Switch the server on.
4. On the other computer, open the boot menu (often F12) and choose **Network / PXE boot**.

Allow Bootbeam through the firewall if asked. Images and settings are kept in a `pxe-data` folder next to the program, so run it from a folder you can write to. To quit, use **Settings → Quit Bootbeam** or press Ctrl+C.

## Supported systems

**Computers that can run Bootbeam**

| System | Build |
|---|---|
| Windows 10 / 11 (and 8 / Server 2012+) | `bootbeam-windows-amd64.exe`, `-arm64.exe` |
| Linux | `bootbeam-linux-amd64`, `-arm64`, `-arm` |
| macOS | `bootbeam-darwin-amd64`, `-arm64` |

**Systems you can boot** (BIOS and UEFI; x64, and ARM64 for UEFI)

Status: **Tested** or **Not supported**.

| Image family | How it boots | Status |
|---|---|---|
| Windows Vista and later install media, WinPE | wimboot, Setup reads the ISO over Bootbeam's built-in SMB2 share | Tested |
| Windows 2000 / XP / 2003 Setup | WinPE of another image (a Windows 7 image of the same bitness is recommended) runs the media's own `winnt32` | Tested |
| Ubuntu family live media (casper; tested: Ubuntu, Ubuntu Server, Mint, Bodhi) | Read from the NFS share (or SMB); nothing copied to RAM | Tested |
| Debian live-boot family (tested: Debian Live, Kali Live, BunsenLabs, Q4OS, Clonezilla Live, GParted Live) | NFS, otherwise squashfs into RAM | Tested |
| Fedora / RHEL family live (tested: Fedora, AlmaLinux) | NFS, otherwise the ISO is downloaded into RAM | Tested |
| Fedora / RHEL family installers (Anaconda; tested: Fedora, Silverblue, Rocky) | `inst.repo=` from the ISO, NFS when available | Tested |
| Arch Linux family — archiso (tested: Arch Linux, CachyOS) | NFS or HTTP (archiso) | Tested |
| Arch Linux family — Miso (tested: Manjaro) | NFS or HTTP (Miso) | Tested |
| ArchBang | Initrd hook; NFS, otherwise only the root filesystem image into RAM (virtio-net only) | Tested |
| Alpine Linux | HTTP; runs from RAM (virtio-net only) | Tested |
| NixOS live ISOs | NFS; needs virtio-net or vmxnet3 | Tested |
| MX Linux (tested: MX 25.4 Xfce; antiX uses the same layout) | NFS; Bootbeam adds the network drivers | Tested |
| Puppy Linux (tested: TrixiePup64 Wayland 2606) | NFS; Bootbeam adds the network drivers | Tested |
| Slax (tested: 2026.13) | HTTP, read on demand; Bootbeam adds network drivers for virtual machines | Tested |
| openSUSE Live | NFS; with NFS off, downloads the whole ISO into RAM (needs about 4 GB) | Tested |
| openSUSE installer DVD (YaST; tested: Tumbleweed) | `install=` over NFS when available, otherwise HTTP | Tested |
| Proxmox VE installer (tested: Proxmox VE 9.3) | NFS when available, otherwise the whole ISO into RAM; amd64 only | Tested |
| Debian / Kali installer | Initrd helper attaches the ISO as a network block device (`/dev/nbd0`); blocks are read from Bootbeam over HTTP Range requests; amd64 only | Tested |
| Anything else | iPXE `sanboot`; optionally **Load ISO into RAM** (Syslinux memdisk, BIOS only) | Not supported |

**Remote screen** (view, click, type, run commands from the dashboard):

| Booted system | Works through |
|---|---|
| Windows PE / Setup (Vista and later) | Built-in helper |
| Ubuntu, Mint (X11 sessions) | Helper added by the initrd hook; Xorg screen and input |
| GNOME on Wayland (Fedora, AlmaLinux, Ubuntu) | GNOME's screen-cast interface; needs `python3` + PyGObject and `gst-launch-1.0` + PipeWire in the live system |
| GNOME Kiosk (openSUSE Leap 16 installer) | The kiosk's own screenshot service for the picture and `/dev/uinput` for input; no extra packages |
| KDE Plasma on Wayland | Plasma 6: Spectacle or the desktop portal for the picture and `/dev/uinput` for input; older Plasma: desktop portal and KDE fake input; no extra packages |
| Sway, Hyprland and other wlroots Wayland desktops | wlroots screen-copy and virtual pointer/keyboard protocols; no extra packages |
| Other Linux live systems | Helper started by a systemd unit on the kernel line (systemd 256+, with `curl` or `wget`) |
| Other Wayland desktops | Tries Spectacle, `grim`, `gnome-screenshot` or the desktop portal, with input through `/dev/uinput`; otherwise commands only (input through Xwayland where available) and no picture |

## Features

| Area | What you get |
|---|---|
| **Network** | proxyDHCP (your router stays in charge) or a full DHCP server with its own pool, gateway and DNS; TFTP and HTTP (including ISO byte ranges for Debian installer NBD network disks); several network connections at once |
| **Boot menu** | Real OS names read from the media (`Windows 10 x64 Version 1809`), rename and drag to reorder, graphical background, auto-refreshing |
| **Boot choices** | **Boot next** (once), **Boot…** per computer, or **Remember** a computer by MAC address |
| **Windows installs** | Built-in read-only SMB2 share (no extracting), or Windows' own file sharing, or an external share; unattended install with answer files |
| **Linux installs** | Autoinstall, cloud-init, preseed or kickstart answer files, picked automatically |
| **Disks** | iSCSI targets: read-only ISOs, managed VHD / VHDX disks, per-computer copy-on-write overlays you can save back or discard |
| **Drivers** | Add network or storage drivers to Windows PE; Vista and later installers also get them in Setup; 32-bit and 64-bit Windows 2000/XP/2003 ISOs can unpack their own drivers into Windows PE |
| **Capture** | Copy a computer's disk to a VHD on the server (new, lightly tested) |
| **Secure Boot** | Optional Microsoft-signed loader for UEFI computers with Secure Boot on |
| **Updates** | Settings → Updates checks GitHub for a newer release; nothing installs automatically |

How each part works is in [docs/DETAILS.md](docs/DETAILS.md).

## Settings and options

| Option | Default | Effect |
|---|---|---|
| `-http` | `:8080` | Dashboard and boot file address |
| `-data` | `pxe-data` | Where images, disks and settings are stored |
| `-no-browser` | off | Do not open the dashboard window |
| `-smb` | `:445` | Built-in Windows install share (`off` disables it) |
| `-iscsi` | `:3260` | iSCSI targets (`off` disables them) |
| `-version` | | Print the version |

| Port | Used for |
|---|---|
| UDP 67, 4011 | DHCP / proxyDHCP |
| UDP 69 | TFTP |
| TCP 8080 | Dashboard and HTTP boot |
| TCP 445 | Built-in SMB share (on Windows, stop file sharing first; Bootbeam offers a button) |
| TCP 2049, 111 | NFS |
| TCP 3260 | iSCSI |

Ports below 1024 need Administrator or root. To reach the dashboard from another device, use the link with `?token=...` printed at start-up.

**Reset Bootbeam:** in **Settings → Reset Bootbeam**, the red button stops the services, erases the images, disks, overlays, drivers and settings in the data folder, recreates the empty folder layout and stops Bootbeam. It needs two confirmations and the typed word `RESET`. Linked ISOs and disks stored outside the data folder are kept; start Bootbeam again for a fresh setup.

**Secure Boot:** in **Settings → UEFI Secure Boot**, tick *Use the Secure Boot compatible loader*. Windows setup works; Linux kernels (including Proxmox VE) cannot start under Secure Boot, so the menu greys them out. VMware works; Hyper-V's templates do not trust the right certificates for Windows images.

**Menu background on BIOS:** BIOS computers need a graphical iPXE build to show the picture (UEFI works with the official one). Build it with `scripts/build-ipxe.sh`; see [docs/DETAILS.md](docs/DETAILS.md).

## Security

Bootbeam is made for a lab or home network you control. **Do not use it on a network with strangers on it.**

| Risk | Why |
|---|---|
| No login for boot clients | iSCSI, NFS and the SMB share have no authentication |
| Helper key is public on the LAN | Anyone who can PXE boot from Bootbeam can get the key and view or control booted computers |
| Answer files are unauthenticated | `/auto/` and `/winpe/` are served without the dashboard token; preseed and kickstart files hold the install password |
| `pxe-data/state.json` | Holds the agent key and dashboard token; keep it private |

Never expose the ports to the internet, and tick only the network connection your boot clients use.

## Known limits

- Tested in virtual machines (VMware, VirtualBox, QEMU), not on physical hardware. Try a VM network first.
- IPv4 only.
- Not for networks that already run another PXE server.
- Windows 2000 / XP / 2003 installs erase the first hard disk; XP needs an IDE disk unless its ISO has storage drivers. These images start Windows PE from another installer image; a Windows 7 PE of the same bitness is the best choice for old hardware (Windows 8/8.1 PE also runs `winnt32`, Windows 10/11 PE does not). Driver folders chosen with **Use drivers** load into that Windows PE only, not into the XP/2003 installation itself, so slipstream storage drivers into the XP ISO for text-mode Setup. On a Windows 2000/XP/2003 image, **Load the ISO's own drivers** has the server pack the ISO's network and storage drivers into a small cabinet that starts with Windows PE; Windows PE unpacks it and tries them with `drvload` before the network starts, so it works even when the PE has no working network driver for that computer (about 30 MB of PE RAM during startup; experimental). This works for 32-bit `I386` media and 64-bit `AMD64` media (Windows XP Professional x64 / Server 2003 x64); on 64-bit media, 64-bit Windows PE still requires signed 64-bit drivers. The drivers stay in Windows PE only. Windows Vista and Windows 7 media are old; if `net use` or the share mount fails in WinPE, add a network driver on the Drivers page (Bootbeam also tries the network and storage drivers in the PE's own driver store) or use newer Windows media.
- Alpine Linux and ArchBang need a virtio-net network card; their initrds have no other drivers. NixOS needs the NFS share and a virtio-net or vmxnet3 card. openSUSE reads over NFS; with NFS off it downloads the whole ISO into RAM (needs about 4 GB). Proxmox VE reads over NFS; with NFS off it loads the whole ISO and the installer initrd into RAM (needs about 6 GB, or 8 GB with UEFI). It is amd64 only, has no SMB or automatic-install mode, and is not available with Secure Boot.
- Debian / Kali installers are amd64 only. Their installer kernel has no NFS client, so they read the ISO through an NBD network disk; other Linux images keep using NFS when it is available. The installer's own network configuration is disabled while it reads the NBD disk; if it asks for the CD-ROM module and device, choose `none` and `/dev/nbd0`.
- Capture mode and the remote screen's Wayland support are new and lightly tested. KDE Plasma 6's screenshot-tool/portal plus `/dev/uinput` path is new and lightly tested; Sway and other wlroots desktops are covered by protocol simulations but have not yet been tested on a real desktop session. GNOME on Wayland still needs `python3` + PyGObject and `gst-launch-1.0` + PipeWire.

## Building from source

Needs Go 1.21 or newer.

```sh
go build -o bootbeam .     # this computer only
./scripts/build.sh                 # every platform, into dist/
```

`scripts/build.sh` also builds the Windows PE helpers, which **must** use Go 1.10.8 (the last release that runs on Vista / XP based WinPE). Set `GO_OLD` to a Go 1.10.8 `go` binary. On Windows without it, `scripts/build-linux-agent.cmd` rebuilds only the Linux helper. Details are in [docs/DETAILS.md](docs/DETAILS.md).

Releases: push a tag like `v1.0.0` and the **release** workflow builds every platform and publishes the files with a `checksums.txt`.

## Licence

Bootbeam is released under the GNU General Public License v3.0 (see [LICENSE](LICENSE)). It serves iPXE, wimboot, Syslinux `memdisk` and the iPXE-signed shim as separate, unmodified programs; their licences are their own and their source is at the projects' sites. Windows, Ubuntu and the other systems you serve belong to their vendors.
