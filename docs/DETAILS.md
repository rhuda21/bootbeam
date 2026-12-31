# Bootbeam in detail

The long version: how each part works and every setting. The short version is in the [README](../README.md).

## Building and running

Needs Go 1.21+ to build (users of the finished program need nothing):

    go build -o bootbeam .        # or ./scripts/build.sh for every platform
    sudo ./bootbeam               # Windows: run bootbeam.exe as Administrator

`bootbeam.exe` embeds the WinPE helper, so rebuild that first when its code
changes (a prebuilt copy is already in `assets/` for a plain `go build`). The
helper **must** be built with Go 1.10.8, the last release that runs on Windows
Vista / XP based Windows PE (Vista Setup media boots WinPE 2.0). Go 1.11+ needs
Windows 7 and Go 1.21+ needs Windows 10, so a newer helper will not start on
old Setup media. Both bitnesses are embedded so 32-bit Windows PE works too:

    for arch in amd64 386; do
      (cd agent && GO111MODULE=off CGO_ENABLED=0 GOOS=windows GOARCH=$arch \
        "$GO_OLD" build -ldflags "-s -w" -o "../assets/winpeagent-$arch.exe" .)
    done

where `GO_OLD` points at a Go 1.10.8 `go` binary (Go 1.10 predates modules and
`-trimpath`). `./scripts/build.sh` uses `GO_OLD` as well and stops with an error if it
is not set.

The Linux live helper (`agent/linux/`) is built too by `./scripts/build.sh`, for amd64
and arm64. It is ordinary cgo-free Go and needs no version pinning; a prebuilt
copy is in `assets/` for a plain `go build`.

It opens the dashboard at http://localhost:8080 — on Windows in a plain app
window (Edge or Chrome, no tabs or extensions, own profile) so it looks like
part of Bootbeam. Then:

1. Drop an ISO on the page.
2. Flip the switch to **Server on**.
3. On the other computer: open the boot menu (often F12) -> Network / PXE boot.

To exit Bootbeam, use **Settings → Quit Bootbeam** or press Ctrl+C in its console.
On Windows, closing the console with **X** also requests a graceful shutdown.
The dashboard browser window may remain open and can be closed separately.

Ports 67, 69 and 4011 (UDP) need Administrator/root. Allow Bootbeam through the
firewall if asked. The iPXE loader files and `wimboot` are built into
`bootbeam`; the first start copies them into `pxe-data/ipxe/`, so nothing needs
downloading and the one program is all you run. (If you built without them,
`FETCH_IPXE=0`, or a file is missing, the first start downloads it from
boot.ipxe.org / GitHub instead; offline, copy `undionly.kpxe`, `ipxe.efi`,
`snponly-arm64.efi` and `wimboot` into that folder yourself.)

Options: `-http :8080`  `-data pxe-data`  `-no-browser`  `-smb :445` (`-smb off` disables the Windows install share)  `-iscsi :3260` (`-iscsi off` disables iSCSI targets)


## How it works

- **proxyDHCP / full DHCP** (dhcp.go, dhcp_config.go): proxyDHCP is the
  default: your router keeps handing out IP addresses and Bootbeam only answers
  PXE clients with the boot file. The separate **DHCP** page can switch to a
  full DHCP server and optionally customise the pool, gateway, DNS servers,
  lease time and domain (empty fields keep the automatic values from each
  selected connection; `none` for gateway or DNS omits that option). It does
  not route internet traffic, so disable other DHCP servers on those networks
  before enabling full DHCP.
- **TFTP** (tftp.go): hands the iPXE loader to the PC's firmware.
- **HTTP** (httpd.go): everything after that. Generates the iPXE menu, serves
  the ISO (with Range support, also used by the Debian installer's NBD network
  disk), single files taken out of it and a gzip copy of the Proxmox VE
  installer initrd. The dashboard has its own **HTTP** page with the live
  service state, traffic counters and NBD network disks.
- **ISO reader** (iso.go, udf.go): reads the ISO without mounting it (ISO9660,
  and UDF as a fallback, which Windows media needs), recognises the distro and
  picks kernel, initrd and boot arguments.
- **Windows product names** (wim.go): reads the XML metadata inside
  `install.wim`/`install.esd`, so images are called `Windows 10 x64 Version
  1809` instead of their DVD labels.
- **SMB2 share** (smb.go, ntlm.go): a small read-only SMB2 server exposing each
  Windows ISO's tree directly to WinPE, so Setup can read `install.wim` without
  extracting anything. It speaks SMB 2.0.1 and 2.0.2 (including the SMB 2.0
  dialect used by Windows Vista RTM) and answers Setup's file-lock requests, so
  Windows Vista and later can use it. Logins are checked with NTLMv2 against the
  share user and password, and the server answers SMB2 message signing (Windows
  verifies it during negotiation).
- **iSCSI targets** (iscsi.go): registered ISO files are read-only optical
  LUNs. The Disks page creates managed fixed VHD, dynamic VHD or dynamic VHDX
  disks, or links an existing fixed/dynamic VHD or fixed/dynamic VHDX image as
  a read-only external base. iPXE gives each client a persistent writable
  overlay when it SAN boots the shared base. Overlays are sparse files on
  Windows, so only changed 64 KB blocks take disk space, and an overlay with no
  changes is removed when its client disconnects. The Disks page lists each
  client overlay and can **Save to image** (copy its changed blocks into a
  managed base VHD or VHDX and remove the overlay, so the next boot starts from
  the updated image) or **Discard** it. Saving requires all iSCSI clients on
  that disk to be disconnected, and is disabled for linked images, which stay
  read-only. **Prepare for this computer** (nicprep.go) adds a computer's
  network card to the Windows on the disk, in that computer's overlay only.
  Windows that starts from iSCSI needs a working card before it can read its
  disk, so it cannot set up a new one itself. The first boot script
  (`/boot.ipxe`) reports the card's PCI identity to `/nic.ipxe`; the button
  then copies the registry records of a card Windows already knows, or uses
  another driver kept in the driver store. The registry is edited directly
  (regf.go) through a small NTFS writer (ntfsvol.go), so no Windows tools are
  needed. It refuses disks that use BitLocker, are hibernated or were not shut
  down normally. The method was boot-tested with Vista only; Windows 7 to 11
  use the same method but are untested. Only managed fixed VHD disks can be resized; dynamic formats and
  linked images keep their size. Differencing disks with a parent, VHDX images
  with an unflushed log, and unsupported metadata or block/sector sizes are
  rejected with an error instead of being read incorrectly.
  Assign a disk to a computer in Computers to make it that computer's default
  SAN boot target and attach it to WinPE when starting a Windows installer;
  the iPXE SAN connection is preserved for WinPE to take over.
  Fedora and RHEL family installers (Anaconda) get the disk the same way: iPXE
  leaves its details in memory (iBFT) and `rd.iscsi.firmware=1` makes the
  installer log in to it. With an assigned disk, an automatic (kickstart)
  install uses only that disk, whatever disk name is set on the image, and stops
  if it is not connected. Not yet tested with a full install; Linux connecting
  to the disk and writing to it was tested in BIOS and UEFI virtual machines.
  Windows SAN boot depends on the Windows edition and network adapter; disk
  assignments are not access control because the target has no authentication.
- **Several networks** (bind*.go): each ticked connection gets its own DHCP and
  TFTP sockets, so every PC is answered with the address of the network it is on.
- **Compatibility hook** (hook.go, hook/): see below.
- **UI** (web/): plain HTML, CSS and JS. Live updates through Server-Sent Events.
  The dashboard and the settings page are separate tabs of the same window.
- **WinPE agent** (agent/, agent_server.go): a small helper embedded into
  bootbeam, injected next to `install.bat`. It sends the WinPE/Setup screen to
  the dashboard, performs clicks and keys, and runs commands. It uses only
  Windows' own graphics and input calls and is built before bootbeam itself.
- **Linux live helper** (agent/linux/): the same idea for Ubuntu and Mint live
  systems, using the X server directly (screen capture and the XTEST extension
  for clicks and keys), so it needs no libraries inside the live system. The
  initrd hook installs it in the live system's writable overlay before the
  desktop starts; the ISO is not changed.

## Supported images

### Debian installer discs

A Debian installer disc (Debian, Kali and similar: `install*/` plus `pool/` and `dists/`) can be started over the network and installs from the ISO with nothing copied into RAM. Debian and Kali installer discs are tested; only amd64 is supported.

The installer expects to find a disc, and its kernel has no NFS client, so NFS cannot be used for this one media type; other Linux images keep using NFS when it is available. Bootbeam adds one initrd layer that:

1. loads the `nbd` module and the driver of the computer's network card from the disc's own kernel packages (every card driver in them is carried; the right one is picked from the hardware's modalias);
2. gives the card the address iPXE got;
3. starts a small background service that gives the kernel a network block device, `/dev/nbd0`, and answers its reads with HTTP range requests to Bootbeam's web server (`/iso/<id>.iso`).

The kernel line presets the installer's CD-ROM questions (module `none`, device `/dev/nbd0`). If it still asks, answer exactly that. Network configuration is switched off in the installer (`netcfg/enable=false`) so it does not take down the card the ISO is read through; the hostname questions still appear. Netinst discs work the same way but then need a mirror.

If it stops, the helper prints `Bootbeam:` lines on the installer's console. In the installer shell (Alt+F2), `dmesg | grep Bootbeam` shows them.

### Proxmox VE installer

Proxmox VE 9.3 is tested (amd64 only). The boot script loads the ISO's own `boot/linux26` kernel. The installer's init looks for its ISO at `/proxmox.iso` in the initramfs, and Bootbeam provides it in one of two ways:

- **NFS share on (default).** The kernel gets the ISO's own `boot/initrd.img` plus a Bootbeam initrd layer (about 33 MB). The installer's initrd has no network drivers and an NFS client without its `sunrpc` module, so the layer carries the wired network drivers and the NFS modules for the same kernel, read from the ISO's `pve-installer.squashfs`. The layer brings up the network card, mounts the image's export and links its `.bootbeam-image.iso` to `/proxmox.iso`. The ISO is read on demand and not copied into RAM. Wi-Fi is not supported. If something fails, `Bootbeam:` lines on the console say what.
- **NFS share off.** The ISO's initrd is zstd compressed, which iPXE cannot combine with the ISO, so Bootbeam serves a gzip copy at `/pve/<id>/initrd.img` (made on first use and kept in the data folder's `cache`). The whole ISO follows as a second initrd named `proxmox.iso`. The ISO (about 1.8 GB for 9.3) and the initrd are loaded into RAM and then unpacked there, so allow at least 6 GB of memory, or 8 GB with UEFI, where the loader and the kernel each hold a copy for a moment.

There is no SMB mode, no folder support, and the Proxmox installer's automatic-install answer file is not generated by Bootbeam. The image is available in BIOS and UEFI without Secure Boot; like other Linux kernels it cannot start under Secure Boot.

### Folders instead of ISOs

**Add by path** also accepts a folder, for example a Windows DVD copied to
`D:\Win10` or an unpacked Linux live tree. Bootbeam reads the folder the same
way it reads an ISO, so the HTTP files, the built-in SMB share, the NFS export
and the Windows Setup code all work on it. The folder is never copied or
changed, and removing the image only makes Bootbeam forget it. On a computer
that shares through Windows file sharing the folder is shared directly, with no
ISO to mount.

A folder cannot be used where the ISO has to be one file: iSCSI targets, memdisk
and sanboot images, NixOS (its initrd attaches the ISO as a disk), Proxmox VE
(its installer mounts the ISO file) and Linux images that only boot by downloading
the ISO into RAM. Bootbeam refuses these
when you add them and says why. Linux images that read their files over NFS or
SMB work, so keep those services on; the "Copy ISO into RAM" option is not
offered for a folder. The folder's size is added up once when it is added, and
file names are matched without regard to case, as install media expects.

Status: **Tested** or **Not supported**.

| Image family | How it boots | Status |
|---|---|---|
| Ubuntu family live media (casper; tested: Ubuntu, Ubuntu Server, Mint, Bodhi) | Read from Bootbeam's NFS share by default; choose SMB per image, nothing copied into RAM. Ubuntu / Mint before 20 (18.04, Mint 19...) use the compatibility hook instead | Tested |
| Debian live-boot family (tested: Debian Live, Kali Live, BunsenLabs, Q4OS, Clonezilla Live, GParted Live) | NFS when available (`netboot=nfs`), otherwise squashfs downloaded into RAM (`fetch=`) | Tested |
| Fedora / RHEL family live (tested: Fedora, AlmaLinux) | NFS when available (`root=live:nfs://...`), otherwise the ISO is downloaded into RAM | Tested |
| Fedora / RHEL family installers (Anaconda; tested: Fedora, Silverblue, Rocky) | `inst.repo=` reads from the ISO; NFS when available (stage2 image not copied into RAM), HTTP fallback otherwise | Tested |
| Arch Linux family — archiso (tested: Arch Linux, CachyOS) | `archiso_http_srv` (image downloaded into RAM); CachyOS is recognized without per-image changes | Tested |
| Arch Linux family — Miso (tested: Manjaro) | NFS when available without copying the live filesystems into RAM, otherwise downloads them over HTTP into RAM | Tested |
| ArchBang | Initrd hook mounts NFS when available, otherwise downloads only the root filesystem image into RAM (NIC must be supported by ArchBang's initramfs) | Tested |
| Alpine Linux | HTTP; runs from RAM (virtio-net only) | Tested |
| NixOS live ISOs | NFS; needs virtio-net or vmxnet3 | Tested |
| MX Linux (tested: MX 25.4 Xfce; antiX uses the same layout) | NFS; a Bootbeam initrd layer adds the network drivers and attaches the ISO as a disk | Tested |
| Puppy Linux (tested: TrixiePup64 Wayland 2606) | NFS; a Bootbeam initrd layer adds the network drivers and attaches the ISO as a disk | Tested |
| Slax (tested: 2026.13) | ISO read on demand over HTTP | Tested |
| openSUSE Live | NFS; with NFS off, downloads the whole ISO into RAM (needs about 4 GB) | Tested |
| openSUSE installer DVD (YaST; tested: Tumbleweed) | `install=` over NFS when available, otherwise HTTP; the ISO is never downloaded whole | Tested |
| Proxmox VE installer (tested: Proxmox VE 9.3) | NFS when available (a Bootbeam initrd layer adds the network drivers and NFS modules), otherwise the whole ISO into RAM as `proxmox.iso`; amd64 only | Tested |
| Windows Vista and later install media, WinPE | `wimboot` starts `boot.wim`: Windows PE / Setup | Tested |
| Windows 2000 / XP / 2003 Setup | Windows PE from another installer image runs the media's own `winnt32.exe`, which copies the files to the hard disk (nothing in RAM, no SMB1, no RIS server) | Tested |
| Debian / Kali installer | Initrd helper attaches the ISO as `/dev/nbd0`; reads come over HTTP Range requests from `/iso/<id>.iso`; amd64 only | Tested |
| Anything else | iPXE `sanboot`; optionally **Load ISO into RAM** (Syslinux memdisk, BIOS only) | Not supported |

Recognition rules live in `detect()` in iso.go; adding a distro is a few lines.

**Choosing what to boot:** the PXE menu lists every image by its real
operating system name, which Bootbeam reads from the media itself (for example
`Windows 10 x64 Version 1809`, `Windows 7 x64 SP1`). To skip the menu, press
**Boot next** on an image — the next computer that network boots starts it — or
**Boot...** on a computer in the list to choose for that machine only. A choice
is used once, then the normal menu comes back. The **Next boot** panel shows
what is waiting and can cancel it.

While the iPXE menu is waiting it reloads itself every five seconds, so changes
made in Bootbeam appear without rebooting the computer. **Tools > Reload menu
(pick up Bootbeam changes)** reloads it immediately; menu entries can be booted
after the countdown as before.

Each image can be renamed with **Settings → Rename** on its card. The new name is
used on the dashboard and in the boot menu, and Bootbeam keeps it when it reads
the media again. Leave it empty to go back to the detected name. Renaming never
changes how an image boots.

On the **Images** page, drag a card by its handle or use the up/down arrows to
change the boot-menu order; the order is saved immediately and survives a
restart. The search box and the **Type** and **Source** filters narrow the list
without changing that order.

For a computer that should always start the same image, tick **Remember** in
its **Boot...** dialog. Bootbeam stores the choice against that computer's MAC
address, so it skips the menu on every boot, even after a restart of Bootbeam.
The computer card shows **Always starts** and a **forget** link. Remembered
computers are also listed in **Settings**, where they can be forgotten while
offline. A one-time **Boot...** choice still overrides a remembered image for a
single boot.

**Live settings:** **Automatic install** on Windows and Linux images is saved
immediately, and the scripts, boot arguments and answer files are generated
when a client boots, so edits apply to the next boot without restarting the
server. The **Boot...** dialog links to those settings for the selected image.

**Windows 2000 / XP / 2003:** these media have no Windows PE of their own, and
their `setup.exe` only starts from a bootable CD whose no-emulation El Torito
catalog a network boot cannot provide. They also speak only SMB1, which the
built-in share does not. Bootbeam therefore boots the **Windows PE of another
installed Windows installer image** (pick it on the image card; by default the
best same-bitness Windows PE, preferring **Windows 7** because it still
translates older NDIS 5.x network drivers and its 32-bit edition can load many
old unsigned 32-bit drivers; Windows 8/8.1 PE also runs `winnt32`, Windows
10/11 PE does not) and injects an `install.bat` that

1. connects to the ISO's share and maps it to a drive letter,
2. prepares the first hard disk with `diskpart` (clean, primary partition,
   NTFS, active, `C:`),
3. runs the media's own `winnt32.exe` with `/syspart:C: /tempdrive:C:
   /makelocalsource /noreboot`.

`winnt32` copies `$WIN_NT$.~BT` and the whole Setup tree (`I386` or `AMD64`)
to the disk and makes it bootable, so text-mode Setup runs from the disk:
neither the ISO nor the
installed system is read over the network, and nothing is loaded into RAM. This
is the same flow as installing XP from a USB stick. **The first hard disk is
erased**, so choose the computer in the dashboard rather than leaving the image
as the default for every machine. If the disk already has a prepared or
installed Windows, the batch refuses to copy again and just restarts.

Text-mode Setup still needs a driver for the disk it installs to. Unmodified XP
media only know IDE/ATA, so give that computer an **IDE disk** (as a Windows XP
VM profile does); a SATA/AHCI/SCSI/RAID disk needs an XP ISO with those
mass-storage drivers slipstreamed (nLite/DPMS). The network card never matters,
because Setup reads from the disk from the first text-mode boot on. Driver
folders with **Use drivers** on an XP/2003 image are injected into the Windows
PE that runs `winnt32` (so the PE can reach the share and see disks); they are
**not** copied into the XP installation: Bootbeam does not generate a
Windows 2000/XP/2003 answer file or copy these folders into the XP setup tree,
so they are only loaded into the Windows PE that runs `winnt32`. Put any
storage drivers XP's text-mode Setup needs into the XP ISO (slipstreamed).

A Windows 2000 / XP / 2003 image also has a **Load the ISO's own drivers**
option. Bootbeam reads the ISO on the server: it finds the network and storage
INFs in the media's Setup folder (`I386` for 32-bit media, `AMD64` for Windows
XP Professional x64 and Server 2003 x64) in `*.in_` and `*.inf` whose class is
`Net`, `SCSIAdapter` or `HDC`, takes the `.sys` files their `ServiceBinary`
lines name from `SP*.CAB` (newer names win), `DRIVER.CAB` and loose
`*.sy_`/`*.sys`, and packs the INFs and SYS files into one small uncompressed
cabinet (`bootbeam-xpd.cab`, about 14 MB for Windows XP SP3). `wimboot`
injects that cabinet into Windows PE before Windows PE starts. `install.bat`
calls `:loadxpd` before `wpeinit`: it uses Windows PE's own `expand.exe` to
unpack the cabinet into a fresh `X:\bootbeam-xpd` folder on the PE RAM disk,
deletes the cabinet, and runs `drvload` on each INF whose class is `Net`,
`SCSIAdapter` or `HDC`. Because the cabinet arrives before the network starts,
Windows PE gets the ISO's drivers even when its own driver store has no working
network driver for the computer. This uses about 30 MB of Windows PE memory
during startup and loads the drivers into Windows PE only, not into the Windows
that `winnt32` copies to disk. The option is experimental and has not yet been
verified in a live Windows PE; the server-side extraction and the generated
cabinet were checked against Windows XP SP3 media with Windows' `expand.exe`.
64-bit XP/2003 media get 64-bit drivers, but 64-bit Windows PE rejects unsigned
64-bit kernel drivers, so only signed drivers load there (the same rule as the
Drivers page). 32-bit XP/2003 media must use a 32-bit Windows PE and 64-bit
media a 64-bit one, because `winnt32.exe` must match the PE.

**Windows (Vista and later):** `wimboot` starts Windows PE from the ISO's `boot.wim`. Bootbeam also
injects `winpeshl.ini` and `install.bat` into WinPE; they connect to the ISO's
SMB share and run `setup.exe` from it, so Setup finds `install.wim` and can
install Windows normally. By default that share is Bootbeam's **built-in SMB2
server**, which serves the ISO's files read-only without extracting them. It
accepts only the share user and password Bootbeam shows for that image (verified
with NTLMv2), so a wrong password fails with the usual Windows error 1326.

**Bypass Windows 11 checks** in a Windows 11 image's settings (off by default)
makes Setup skip its TPM 2.0, Secure Boot, memory, processor and disk size
checks: before starting Setup, `install.bat` adds the `BypassTPMCheck`,
`BypassSecureBootCheck`, `BypassRAMCheck`, `BypassCPUCheck` and
`BypassStorageCheck` values to `HKLM\SYSTEM\Setup\LabConfig` in Windows PE. It
is for new installs. Windows 11 24H2 and later still cannot run on processors
without SSE4.2 and POPCNT.

Windows Setup normally asks for a language, a disk, an edition and a product
key. A blank key on a retail Windows 10 or 11 image is replaced with
Microsoft's generic key for the chosen edition, which does not activate it.
**Current system** as region or time zone uses the settings of the computer
Bootbeam runs on (region, first keyboard layout, time zone), looked up when the
answer file is served; on Linux and macOS servers only the region is known. The
display language is always one the ISO has, because Setup stops at its language
page otherwise. **Automatic install** on a Windows image writes an `unattend.xml` that
wimboot injects, and `install.bat` starts `setup.exe /unattend:` with the file
matching the firmware (BIOS and UEFI need different partition layouts). Fill in
what you care about; empty fields stay with Setup's own choice. Turning on
**Wipe disk 0** lets Setup partition and erase the first disk by itself -
without it, Setup fills in the answers but still stops at its disk page. If
Setup rejects the answer file, the batch retries with the normal screens.

While WinPE runs, the built-in helper shows its screen in the dashboard: open
the computer's **Remote screen**, click the picture to click there, type text,
or run a command (for example `wpeutil reboot`). The helper speaks to
`/agent/` with a random key that changes with `pxe-data/state.json`, and is
started by the injected `install.bat`. Both a 64-bit and a 32-bit helper are
injected; `install.bat` starts the one matching Windows PE. They are built with
Go 1.10.8 (the last release that runs in Windows Vista / XP based PE, which also
covers Windows 7 media), so the remote screen also works on old Vista and
Windows 7 Setup media. Windows 2000/XP/2003 images get the same helper: they
start the Windows PE of another installer image, and its `install.bat` is the
`winnt32.exe` script described above.

Syslinux `memdisk` is still available for images that were added with it: it
emulates a CD-ROM from the whole ISO in RAM, which is the fallback if no Windows
PE is installed.

The same **Remote screen** works for Ubuntu and Mint live systems. When such an
image boots, Bootbeam's initrd hook adds a small script to the distro's own
initramfs; casper runs it at its `casper-bottom` stage, after the live system's
writable overlay is mounted, downloads the helper for the PC's architecture
into that overlay and enables a systemd service. Nothing inside the ISO is
changed, and the helper disappears with the live session. On an X11 session the
picture and input come from the X server. On a native Wayland session the helper
never presents Xwayland's root window as the desktop picture: it checks for a
live Wayland socket in the desktop user's runtime directory and picks a native
Wayland path instead. Xwayland input is only a last fallback for X11 apps when
no native capture path exists, and X11 capture is used only on X11 sessions.

On GNOME with Wayland (Fedora, AlmaLinux, Rocky and Ubuntu live images) the
helper asks GNOME's own screen-cast and remote-input interface, which a program
in the user's own session may use without a permission prompt; it needs
`python3` with PyGObject and `gst-launch-1.0` with its PipeWire plugin in the
live system, and GNOME shows its screen-sharing icon while the dashboard is
watching.

Other Wayland desktops use a generic backend built into the same helper binary,
with no libraries, Python or other packages needed in the live system:

- **KDE Plasma** captures through the desktop portal's `Screenshot` interface
  (non-interactive) and sends input through KDE's fake-input protocol. A small
  pure-Go D-Bus client talks to the session bus; the portal's temporary PNG is
  removed after it is converted to the dashboard JPEG.
- **KDE Plasma 6 and other desktops that offer programs no capture or input
  protocol** (Plasma does not advertise its fake-input protocol to ordinary
  programs): the picture comes from the desktop's own screenshot tool run as
  the desktop user (Spectacle, `grim` or `gnome-screenshot`, whichever exists,
  then the desktop portal), and typing and clicks go through a virtual keyboard
  and a virtual absolute pointer made with `/dev/uinput`, which the root helper
  may use. The compositor sees them as ordinary attached hardware. If the live
  system has no uinput driver the picture still shows and the dashboard
  reports that input is unavailable.
- **Sway, Hyprland and other wlroots-based compositors** capture with
  `wlr-screencopy` and send input through the wlroots virtual-pointer and
  virtual-keyboard protocols. A small pure-Go Wayland wire client speaks the
  protocols directly; the US keyboard map is embedded in the helper.

The Wayland backend has to run as the desktop user to open that user's Wayland
socket and session bus, so the root helper starts a child copy of itself with
the desktop user's UID and talks to it over stdin/stdout JSON; frames are written
atomically to one shared JPEG file. Output positions from `xdg-output` define
the logical desktop, multiple monitors are composed into one picture, and
dashboard clicks are mapped to those coordinates. The generic backend is tried
after GNOME's interface and before any Xwayland fallback.

Other Linux live images (Fedora, Arch Linux, Manjaro, openSUSE and anything else
that is not casper or live-boot) get the same helper without any initramfs change:
Bootbeam puts a small systemd unit on the kernel command line
(`systemd.set_credential_binary=systemd.extra-unit...` plus `systemd.wants=`), which
downloads the helper into `/run` once the live system starts. That needs systemd 256
or newer and `curl` or `wget` in the live system; older systemd and systems without
systemd ignore the options and boot as before. The helper only appears in the
dashboard once the live system has network access to Bootbeam.

The built-in share listens on TCP 445. On Windows that port is normally owned by
the "Server" service (file and printer sharing), so Bootbeam cannot start it while
that service is running. The page will say so and offers **Free port 445**, which
stops Windows file sharing for you — the "Server" service *and* the SMB server
drivers beneath it (`srv`, `srv2`, `srvnet`). Stopping only the service is not
enough: the drivers keep the kernel's port 445 listener. The Computer Browser
service is a dependent of the Server service, so it is stopped first (and
Bootbeam waits for every service to reach Stopped before asking the next one).
If a stop fails before anything is left pending, Bootbeam starts the services
again; if one is still stopping it does not restart the others (that wedges
them), and says so instead. On some Windows 11 builds the Computer Browser
service itself stays in `STOP_PENDING`; Bootbeam does not force or kill it, and
asks for a Windows restart. A service already stuck in `STOP_PENDING` from an
earlier failure clears only with a Windows restart. If a clean start is needed
without that step, disable the Computer Browser service before restarting
Windows (`sc.exe config Browser start= disabled`).
Never use `net stop Browser` for this: `net.exe` also matches display names, and
the `bowser` SMB client driver is displayed as "Browser", so it can stop that
driver and bugcheck Windows with `0xD4` (`bowser.sys`). Bootbeam uses `sc.exe`
with exact service names instead. Bootbeam must be running as Administrator to
manage services. A **Turn file sharing back on** link appears when the Bootbeam
server is off, so you can restore it. You can also do it by hand (Administrator PowerShell): run
`sc.exe stop Browser`, `sc.exe stop LanmanServer`, `sc.exe stop srv`,
`sc.exe stop srv2`, `sc.exe stop srvnet` in that order, checking
`sc.exe queryex <name>` for `STATE : 1 STOPPED` before each next command. The
waits matter because `sc.exe stop` returns before a service has actually
stopped. Start it all again with `sc.exe start srvnet`, `srv2`, `srv`, and
`LanmanServer` in that order.

or click **Install share** on the Windows image and give an existing share
(`\\server\share`, plus a user name and password). Bootbeam then injects that
share instead. On Linux/macOS port 445 needs root. Works for legacy and UEFI
clients; Secure Boot clients need Secure Boot off.

**Windows' own file sharing:** on Windows, Settings has **Use Windows' own file
sharing for Windows installs**. In that mode Windows owns port 445, so Bootbeam
keeps its built-in share off and uses the system's SMB server instead. When a
Windows or Linux image boots, Bootbeam mounts its ISO with `Mount-DiskImage`, creates a
read-only share named `Bootbeam-<image>` (for example `\\192.168.1.5\Bootbeam-win10`),
and manages the local account `Bootbeam-smb` that clients log in with. The
password is generated once and stored in `pxe-data/state.json`; deleting an
image removes its share and dismounts the ISO Bootbeam mounted. The first
operation that needs administrator rights asks Windows for approval once and
starts a hidden elevated helper that serves the rest of the run (it exits with
Bootbeam or after two idle hours; if Bootbeam is already run as Administrator no
helper is needed). The switch restarts Bootbeam's network services (a running
install loses its connection) and enables the `FPS-SMB-In-TCP` firewall rules
so WinPE can reach the share. Turning the mode off removes those shares and stops the
file-sharing stack again if Bootbeam started it, so the built-in share can take
port 445 back. Nothing is extracted from the ISO in either mode. Windows-sharing
mode needs Windows 8 / Server 2012 or newer on the computer running Bootbeam (it
uses the `SmbShare` PowerShell module); the built-in share works on any Windows.

WinPE needs a network driver for the target computer's network card. The
generated `install.bat` injects the selected driver folders before `wpeinit`,
and after a few failed share attempts it scans the PE's own
`DriverStore\FileRepository` INFs and runs `drvload` on the network and storage
classes (`Net`, `SCSIAdapter`, `HDC`; from the broad `System` class it loads
only `net*.inf` network drivers) in both 32-bit and 64-bit
Windows PE. For a Windows 2000/XP/2003 image with **Load the ISO's own
drivers** on, the ISO's network and storage drivers are packed into a cabinet
that starts with Windows PE, and `install.bat` unpacks and loads them before
`wpeinit` (see above). Windows Vista and Windows 7 media are
old; if `net use` or the share
mount still fails, add the driver on the Drivers page (or use newer Windows
media). The generated `install.bat` (including an external share's
password) is served from the same unauthenticated LAN endpoint as the ISO, so use
a dedicated read-only account for an external share.

**Linux without copying the ISO into RAM:** Ubuntu-family live media (casper;
tested with Ubuntu, Ubuntu Server, Mint and Bodhi) boot straight from
Bootbeam's read-only NFS share by default. Each image
can instead be set to use the SMB share. casper (their initrd's live-system
helper) mounts the selected share with `netboot=nfs` or `netboot=cifs` and runs
from the squashfs file on the server, so a 4 GB ISO needs a few hundred MB of
memory instead of the ISO size plus 2 GB. For SMB boots,
the client mounts the share itself; Bootbeam's compatibility hook supplies the
mount options (casper reads those from `NFSOPTS`, which it never fills in from
the command line). The kernel command line carries the SMB share password, so
use a dedicated read-only account and keep the server on a trusted LAN. With
Windows' own file sharing turned on, SMB-selected images use that share
(`Bootbeam-<image>`); if no SMB share is available, the ISO falls back to RAM
using casper's own `url=` or the compatibility hook below.

**openSUSE Live (Tumbleweed, Leap, Aeon):** recognised from the ISO's volume
label. With the NFS share on, Bootbeam appends a small initrd layer: it swaps
KIWI's `kiwi-live-root` step for one that mounts the NFS export (the openSUSE
initrd already has the NFS client) and builds the live system from it, so
nothing is copied into RAM. With NFS off, the documented KIWI network boot is
used instead, `root=live:<ISO url> rd.neednet=1 ip=dhcp`, which downloads the
whole ISO into a RAM disk (allow at least 4 GB). `rd.kiwi.live.pxe` (the AoE
mode) is not used: it failed with an empty RAM disk.

**openSUSE installer (Tumbleweed DVD, and other media with the same layout):**
recognised by its `boot/x86_64/loader` kernel, the YaST system in
`boot/x86_64/root` and the package repository in `repodata`. It does not use
KIWI: `linuxrc` starts the network and YaST, with `install=nfs://<server>/<id>`
or `install=http://<server>/f/<id>/`. Its initrd has the network drivers and
the NFS client, so no layer is added. The package tool (libzypp) also mounts the
server's top folder `/` to look for signing keys, so Bootbeam's NFS server offers
it read-only, with one folder per shared image. The initrd is about 375 MB, so the first
part of the boot takes a while. The remote-screen helper and automatic install
(it would need AutoYaST) are not available. The small network-install ISO has
no packages and is not recognised.

**MX Linux and antiX:** recognised by `antiX/linuxfs`. Their live init is their
own, looks for that file on every disk and has no network code. Bootbeam adds an
initrd layer with a script in the init's extension point
(`/live/custom/<distro>/3.sh`), and the wired network drivers and NFS client for
the booting kernel, read from `linuxfs` on the ISO. The script mounts the NFS
export and attaches the ISO as a loop disk, so nothing is copied into RAM. The
NFS share is required. The ISO's default entry (sysvinit) is used, so the remote
screen is not available, and neither is automatic install. `linuxfs` can use
gzip, xz (not yet tried with a real ISO) or zstd compression.

**Puppy Linux:** recognised by `vmlinuz`, `initrd.gz` and `puppy_*.sfs` in the
top folder. It gets the same kind of layer as MX Linux: the init sources
`/BOOT_SPECS`, and the drivers come from the ISO's `zdrv_*.sfs`, so an ISO
without that file is not supported. The NFS share is required. With enough memory (tested with 3 GB) Puppy copies its files
into RAM, and Bootbeam then detaches the ISO. **Copy to RAM** in the image's
settings turns that off (`pfix=nocopy`). With less (tested with 1.2 and
1.9 GB) it keeps reading them over NFS. In that case the boot card is hidden
from Puppy's connection manager and the firewall script lets the share through
before it blocks other traffic, because either would cut the system off from its
own files. The ISO's `pfix=fsck` options are left out, so local disks are not
repaired. No remote screen and no automatic install.

**Slax:** its initrd mounts an ISO over HTTP by itself (`from=http://...`) and
reads only what it needs. `BOOTIF=` selects the network card the computer booted
from. Saving changes to a local disk is off. The initrd has no virtio, vmxnet3,
Hyper-V or Xen network drivers, so Bootbeam adds a small layer with those, read
from `slax/modules/01-core.sb` on the ISO. If they cannot be read, Slax still
starts on the cards it knows, and the log says why. No automatic install.

**NixOS (graphical and minimal live ISOs):** NixOS's systemd
initrd waits for a disk with the ISO's volume label and then loop-mounts
`nix-store.squashfs` from it, but has no DHCP client and no NFS or CIFS client.
Bootbeam reads the first boot entry from `EFI/BOOT/grub.cfg` and adds an initrd
layer that does the missing part before that wait: a systemd unit runs the
Linux helper in `nixboot` mode, which loads the NFS client modules (Bootbeam
reads them from the booting kernel's own modules directory inside
`nix-store.squashfs`, so they always match), gives the network card the
address iPXE already obtained (passed on the kernel line as `bootbeam.ip`,
`bootbeam.mask`, `bootbeam.gw` and `bootbeam.mac`), mounts Bootbeam's NFS
export and attaches the hidden file `.bootbeam-image.iso` inside it (the ISO
itself) as a read-only loop device. udev then creates the by-label link and
NixOS carries on as from a CD. Nothing is copied into RAM. It needs the NFS
share, and only network cards that NixOS's initrd has drivers for (virtio-net
and vmxnet3). The helper binary must be rebuilt (`scripts/build-linux-agent.cmd` on Windows, `scripts/build-linux-agent.sh` elsewhere) because
it gained this mode.

**Fedora Live and ArchBang over NFS:** Fedora Live reads `LiveOS/squashfs.img`
from the NFS export via dracut's `livenet` (`root=live:nfs://...`), without
copying the image into RAM; if the NFS share is off it falls back to
downloading the ISO into RAM. Fedora 45 Live no longer has `images/pxeboot`, so
its `boot/x86_64/loader/linux` and `boot/x86_64/loader/initrd` layout is also
recognized. ArchBang's initramfs lacks the archiso PXE hooks entirely, so
Bootbeam appends its own small initrd hook (`archiso_nfs`): it brings up DHCP,
mounts the read-only NFS export at `/run/archiso/bootmnt` and lets ArchBang's
normal `archiso` hook loop-mount `airootfs.sfs` from there with
`copytoram=n` (nothing copied into RAM). If NFS is off or fails, the hook
downloads only `airootfs.sfs` (about 1.3 GB) into a tmpfs instead of the whole
ISO. ArchBang's own initramfs only carries `virtio_net` and a few server
network drivers; machines with other network cards cannot use either network
path until those drivers are added to the image. ArchBang needs the helper
built from `agent/linux` (the same static binary used by the live agent).

**Automatic Linux install:** **Automatic install** on a Linux image serves a
generated answer file from `/auto/<image>/` and adds the matching option to the
image's kernel line, without extracting the ISO or adding a RAM copy.

- **Ubuntu autoinstall** serves NoCloud `user-data` and `meta-data` and passes
  `autoinstall ds=nocloud-net;s=http://.../auto/<image>/`. It needs a
  subiquity-based image (Ubuntu Server, or Ubuntu Desktop 23.04 and later);
  flavors that use Calamares (for example Lubuntu) ignore autoinstall. The
  account password is hashed with SHA-512 crypt (`$6$...`) inside Bootbeam.
- **Cloud-init** serves `user-data` and `meta-data` through the same NoCloud
  network seed. It only does something on an image that runs cloud-init when
  it boots; a normal live desktop usually does not.
- **Preseed** serves `preseed.cfg` and passes `auto=true
  priority=critical preseed/url=...` for Debian/Ubuntu debian-installer media.
  Debian installer discs boot through the NBD network-disk path above; preseed
  is still useful with other d-i based images that Bootbeam can boot.
- **Kickstart** serves `ks.cfg` and passes `inst.ks=...` for Anaconda
  (Fedora / RHEL-family) installers. Their existing `inst.repo=` boot line
  continues to read packages from the ISO.

The method can be chosen explicitly or left on **Automatic**: Bootbeam picks
autoinstall for Ubuntu/Mint (casper) images, kickstart for Fedora/RHEL-family
installers, preseed for Debian installers, and cloud-init otherwise. Host
name, user, password, SSH public key, locale, keyboard, time zone, disk,
extra packages, preseed mirror and reboot/power-off are available. Empty
fields default to `bootbeam`, `en_US.UTF-8`, `us`, `UTC` and reboot; an empty
disk means the largest disk for autoinstall and `/dev/sda` for
preseed/kickstart. **The selected disk is erased.** Preseed and kickstart
files contain the password in plain text (autoinstall and cloud-init contain
the hash), and `/auto/` is served without the dashboard token like the ISO and
Windows answer files, so use Bootbeam only on a trusted LAN.

**Compatibility hook:** available for older releases, and whenever an image has
**Copy ISO into RAM** ticked. Bootbeam appends a
tiny extra initrd that starts early, brings the network up with the distro's own
tools, downloads the ISO into RAM and attaches it as `/dev/loop7`, where casper
looks for its medium. The PC then needs about the ISO size plus 2 GB of RAM.
It needs an initramfs-tools initrd that contains `wget` or `curl` and `losetup`.
If the PC drops to a `(initramfs)` prompt, the on-screen `Bootbeam:` lines say
how far it got.

**Several networks:** tick every connection you want served. If one can't start
(port in use, no permission) the others keep working and the page says which.
macOS and Windows use different socket tricks than Linux for this (see bind_*.go).

## Remote access and safety

The UI API works from this computer only. For another device use the link with
`?token=...` printed at startup. PXE clients can only reach the boot endpoints.

## Security: trusted networks only

Bootbeam is built for a lab or home network you control. It is **not** safe on a
network with strangers on it:

- iSCSI, NFS and the built-in SMB share have no authentication for boot clients.
- The WinPE and Linux helpers authenticate with a key that is written into the
  `install.bat` / hook that any PXE client downloads over plain HTTP. Anyone who
  can boot a computer from Bootbeam can obtain the key, and the helpers can show
  and control the screen of a booted computer and run commands in it.
- The generated Linux answer files under `/auto/<image>/` (and `/winpe/`) are
  served without the dashboard token. Preseed and kickstart files contain the
  install password; keep Bootbeam on a trusted network.
- Do not expose the ports to the internet, and tick only the network
  connection your boot clients use (Settings).
- `pxe-data/state.json` holds the agent key and dashboard token; keep it private.

## Drivers, capture and the boot menu

- **Drivers:** put each driver in its own folder inside `pxe-data/drivers/`,
  pick them on the Drivers page and tick **Use drivers** on a Windows image.
  For Windows Vista and later (`wimboot`) images they are loaded into Windows
  PE and added to the installed Windows through the answer file. For Windows
  2000 / XP / 2003 (`winnt32`) images they are loaded into the Windows PE that
  runs `winnt32` only, not into the installed XP/2003 system. 32-bit and 64-bit
  media are detected; keep 32-bit and 64-bit drivers in separate folders because
  the selected folders are sent to every image that uses drivers. In 32-bit
  Windows PE many unsigned 32-bit drivers load directly; 64-bit Windows PE
  requires signed drivers and Bootbeam does not enable `testsigning`.
  On Windows 2000 / XP / 2003 image cards, **Load the ISO's own drivers**
  packs the ISO's network and storage INFs and `.sys` files (from `I386` or
  `AMD64`) on the server into a small cabinet that starts with Windows PE, and
  `install.bat` unpacks it and runs `drvload` on them before `wpeinit` (about
  30 MB of PE memory during startup; loaded into Windows PE only; experimental;
  64-bit Windows PE still requires signed 64-bit drivers).
- **Capture:** each Windows image has a Capture entry in the boot menu
  (Tools > Capture a computer's disk). It starts Windows PE without Setup;
  then choose the disk in the computer's page and press **Capture disk** to
  copy it to a new fixed VHD on the server. New and lightly tested: untested on
  physical hardware. Shut Windows down fully first and turn BitLocker off.
- **Menu look:** the colours work everywhere. The logo background needs a
  graphical iPXE: UEFI works with the official loader; for BIOS build your own
  with `scripts/build-ipxe.sh` and copy `undionly.kpxe` into `assets/ipxe/`
  before `build.sh` (it is then built in), or into `pxe-data/ipxe/` of an
  existing install. Loaders already in `pxe-data/ipxe/` are never
  overwritten; delete one to get the built-in copy back.
- **Updates:** Settings > Updates can check GitHub for a newer release (a
  button, and once at start-up unless you untick it). It only reads the
  version number; nothing is downloaded or installed automatically.

## UEFI Secure Boot

Computers with Secure Boot turned on refuse the normal `ipxe.efi`. In
**Settings > UEFI Secure Boot**, tick *Use the Secure Boot compatible loader*
and 64-bit UEFI computers (x64 and ARM64) are sent the Microsoft-signed shim
from the iPXE project instead (see https://ipxe.org/secboot). BIOS computers
are not affected, and if the signed files are not there yet the normal loader
is still offered.

- The signed files live in `pxe-data/ipxe/sb/<arch>/`. `scripts/fetch-ipxe.sh`
  embeds them in the build; otherwise Bootbeam downloads the iPXE release bundle
  once when the setting is first turned on.
- Windows setup and WinPE work (wimboot is Microsoft-signed). Linux kernels,
  memdisk and unsupported types cannot start under Secure Boot, so the boot
  menu shows them as greyed lines that cannot be picked. The menu detects
  Secure Boot on the computer itself, so one server serves both kinds.
- The signed iPXE has fewer features than the normal build, and you cannot
  build your own signed copy.

## Licence

Bootbeam is released under the GNU General Public License v3.0 (see `LICENSE`).
It embeds Syslinux `memdisk` (GPLv2), iPXE and wimboot (GPLv2 / UBDL) and, for
Secure Boot, the iPXE-signed shim (BSD-2-Clause) as
separate, unmodified programs that it serves to PCs; their licences are their
own and their source is at the projects' sites. Windows, Ubuntu and
other operating systems you serve belong to their vendors.

## Testing status and limits

- Tested in virtual machines (VMware, VirtualBox, QEMU), not on physical
  hardware. Boot-tested: Windows Vista, 7 and 10 Setup through wimboot, Windows
  Setup reading `install.wim` from the built-in SMB2 share, Windows
  2000/XP/2003 Setup through another image's Windows PE, the WinPE helper's
  remote screen, Ubuntu, Mint, Bodhi, Debian Live, Kali Live, BunsenLabs, Q4OS, Debian and
  Kali installers, Fedora Live, Silverblue and Rocky, AlmaLinux Live, Arch Linux, CachyOS,
  Manjaro, ArchBang (NFS and HTTP fallback), NixOS, Alpine Linux, openSUSE Live, menus,
  the web UI and remember-me boot choices. Also tested without a client: ISO/UDF reading, DHCP and TFTP packets,
  the Proxmox VE boot script and gzip initrd conversion against a real Proxmox VE 9.3 ISO,
  per-connection sockets on Linux, the hook's download script, the cpio archive
  format, and the SMB2 share against the real Windows SMB client (NTLMv2 login,
  wrong password rejected, directory listing, attributes, and reading
  `install.wim` in 64 KB/1 MB chunks). **Not tested:** physical machines,
  multiple connections on Windows and macOS, and the Windows file-sharing mode
  end to end (its mount and share commands have not yet been exercised against
  a real ISO). The DriverStore class scan and driver folders on Windows
  2000/XP/2003 images still need a live Windows PE test. The XP ISO driver
  loader batch was checked against a real XP SP3 ISO with Windows 7 PE's
  `expand.exe` and a logging stand-in for `drvload` (127 INFs loaded, about
  73 MB unpacked), not inside Windows PE yet. Please try it in a VM network
  first.
- The WinPE helper has been exercised inside the tested Windows PE / Setup
  sessions (Vista, 7, 10 and the Windows 2000/XP/2003 flow) and on a normal
  Windows 10 desktop. The embedded helper is built with Go 1.10.8, the last
  release that runs in Windows Vista / XP based PE (a Go 1.11+ helper needs
  Windows 7 and a Go 1.21+ helper needs Windows 10), and a 32-bit helper is
  included for 32-bit PE.
- The Linux live helper was tested against a virtual X server (screen, clicks,
  typing and commands), against a rootless Xwayland (where it keeps working
  for commands and reports that the picture is unavailable), and in VM live
  sessions. The GNOME Wayland remote screen and the KDE Plasma 6
  screenshot/uinput path are new and lightly tested. The generic Wayland
  backend is covered by protocol tests against fake Wayland compositors and a
  fake session bus (screen-copy, virtual pointer and keyboard, KDE fake input,
  screenshot-tool and portal capture, portal reconnect, multi-output
  composition, and the parent/child helper protocol); the wlroots path has not
  yet been tested on a real Sway or Hyprland desktop session. On a Wayland
  desktop whose compositor offers none of these interfaces and has no usable
  screenshot tool or portal, expect commands only, with input reaching X11
  apps through Xwayland where available and no picture.
- The remote screen for GNOME Kiosk (openSUSE Leap 16's installer) was tested
  with the Leap 16.1 installer in a virtual machine (picture, mouse and keyboard).
- Secure Boot works only with the signed loader (Settings), and not for Linux kernels (including Proxmox VE).
- Windows: the built-in install share needs TCP 445 free. On Windows the page's
  **Free port 445** button stops the "Server" service and its SMB drivers (and
  anything that depends on them) until you turn file sharing back on;
  alternatively turn on **Use Windows' own file sharing** or set an external
  share on the image.
- The compatibility hook only supports initramfs-tools (Ubuntu, Mint, Debian
  family), not dracut or mkinitcpio initrds.
- Only IPv4.
- Not for networks that already run a PXE server (they will conflict).

iPXE and wimboot are GPLv2 programs that `scripts/build.sh` fetches from their projects and embeds; this repository does not contain them.

## Loaders and QEMU

**Which iPXE is used:** the loaders built into the program are copied into `pxe-data/ipxe/` on first start, and a file that is already there is never replaced. The official ones are downloaded from boot.ipxe.org only when the build carries no copy. To ship your own, build with `scripts/build-ipxe.sh` and put the results in `assets/ipxe/` before `scripts/build.sh` (it keeps files already there). To switch an existing install, delete the old files in `pxe-data/ipxe/`.

**Custom loader handshake:** the loaders from `scripts/build-ipxe.sh` set the DHCP user class `BootbeamCustom`, and Bootbeam answers that class with the menu address. A stock iPXE, such as the one built into QEMU, is first sent Bootbeam's own loader file to chain into. If the loader it chains into is not the custom build (so it still says plain `iPXE`), Bootbeam sends the menu on the second request instead of the loader again.

**QEMU / libvirt inside WSL2:** `scripts/Setup-Bootbeam-WSL.ps1` (run as Administrator) lets virtual machines in WSL reach Bootbeam on Windows. It detects the WSL distribution, the Windows WSL adapter and its address, the WSL uplink and the libvirt network, adds the routes, NAT and forwarding rules, and checks `http://<host>:8080/boot.ipxe`. Run it again after `wsl --shutdown` or a reboot. Parameters override any guess: `-Distro`, `-BootbeamHost`, `-BootbeamPort`, `-GuestIP`, `-LibvirtNetwork`, `-WslUplink`, `-LibvirtBridge`. It needs WSL in NAT mode.
