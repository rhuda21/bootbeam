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
  the ISO (with Range support) and single files taken out of it.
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
  read-only. Only managed fixed VHD disks can be resized; dynamic formats and
  linked images keep their size. Differencing disks with a parent, VHDX images
  with an unflushed log, and unsupported metadata or block/sector sizes are
  rejected with an error instead of being read incorrectly.
  Assign a disk to a computer in Computers to make it that computer's default
  SAN boot target and attach it to WinPE when starting a Windows installer;
  the iPXE SAN connection is preserved for WinPE to take over.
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

Status: **Tested** or **Not supported**.

| Image | How it boots | Status |
|---|---|---|
| Ubuntu / Ubuntu Server / Mint | Read from Bootbeam's NFS share by default; choose SMB per image, nothing copied into RAM. Ubuntu / Mint before 20 (18.04, Mint 19...) use the compatibility hook instead | Tested |
| Debian Live, Kali Live | NFS when available (`netboot=nfs`), otherwise squashfs downloaded into RAM (`fetch=`) | Tested |
| Fedora / AlmaLinux / RHEL family live | NFS when available (`root=live:nfs://...`), otherwise the ISO is downloaded into RAM | Tested |
| Fedora / RHEL family installers (including Silverblue and other ostree installers) | `inst.repo=` reads from the ISO; NFS when available (stage2 image not copied into RAM), HTTP fallback otherwise | Tested |
| Arch Linux | `archiso_http_srv` (image downloaded into RAM) | Tested |
| Manjaro (Miso-based Arch live) | NFS when available without copying the live filesystems into RAM, otherwise downloads them over HTTP into RAM | Tested |
| ArchBang | Initrd hook mounts NFS when available, otherwise downloads only the root filesystem image into RAM (NIC must be supported by ArchBang's initramfs) | Tested |
| Alpine Linux | HTTP; runs from RAM (virtio-net only) | Tested |
| NixOS live ISOs | NFS; needs virtio-net or vmxnet3 | Tested |
| openSUSE Live | NFS; with NFS off, downloads the whole ISO into RAM (needs about 4 GB) | Tested |
| Windows Vista and later install media, WinPE | `wimboot` starts `boot.wim`: Windows PE / Setup | Tested |
| Windows 2000 / XP / 2003 Setup | Windows PE from another installer image runs the media's own `winnt32.exe`, which copies the files to the hard disk (nothing in RAM, no SMB1, no RIS server) | Tested |
| Debian / Kali installer | Shown as not supported yet | Not supported |
| Anything else | iPXE `sanboot` (may fail) | Not supported |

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
installed Windows installer image** (pick it on the image card; by default a
32-bit Windows 8/8.1 Windows PE, which is the newest one that can still run
`winnt32`) and injects an `install.bat` that

1. connects to the ISO's share and maps it to a drive letter,
2. prepares the first hard disk with `diskpart` (clean, primary partition,
   NTFS, active, `C:`),
3. runs the media's own `winnt32.exe` with `/syspart:C: /tempdrive:C:
   /makelocalsource /noreboot`.

`winnt32` copies `$WIN_NT$.~BT` and the whole `i386` tree to the disk and makes
it bootable, so text-mode Setup runs from the disk: neither the ISO nor the
installed system is read over the network, and nothing is loaded into RAM. This
is the same flow as installing XP from a USB stick. **The first hard disk is
erased**, so choose the computer in the dashboard rather than leaving the image
as the default for every machine. If the disk already has a prepared or
installed Windows, the batch refuses to copy again and just restarts.

Text-mode Setup still needs a driver for the disk it installs to. Unmodified XP
media only know IDE/ATA, so give that computer an **IDE disk** (as a Windows XP
VM profile does); a SATA/AHCI/SCSI/RAID disk needs an XP ISO with those
mass-storage drivers slipstreamed (nLite/DPMS). The network card never matters,
because Setup reads from the disk from the first text-mode boot on.

**Windows (Vista and later):** `wimboot` starts Windows PE from the ISO's `boot.wim`. Bootbeam also
injects `winpeshl.ini` and `install.bat` into WinPE; they connect to the ISO's
SMB share and run `setup.exe` from it, so Setup finds `install.wim` and can
install Windows normally. By default that share is Bootbeam's **built-in SMB2
server**, which serves the ISO's files read-only without extracting them. It
accepts only the share user and password Bootbeam shows for that image (verified
with NTLMv2), so a wrong password fails with the usual Windows error 1326.

Windows Setup normally asks for a language, a disk, an edition and a product
key. **Automatic install** on a Windows image writes an `unattend.xml` that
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
changed, and the helper disappears with the live session. The picture comes
from the X server (Xorg, or the Xwayland most Wayland desktops run). On GNOME
with Wayland (Fedora, AlmaLinux, Rocky and Ubuntu live images) the helper asks
GNOME's own screen-cast and remote-input interface instead, which a program in
the user's own session may use without a permission prompt: it needs `python3`
with PyGObject and `gst-launch-1.0` with its PipeWire plugin in the live system,
and GNOME shows its screen-sharing icon while the dashboard is watching. Other
Wayland desktops (KDE, Sway) are not covered yet; commands still run as root in
the live system there.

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

WinPE needs a network driver for the target computer's network card. Windows
Vista and Windows 7 media are old; if `net use` or the share mount fails in
WinPE, add the driver to `boot.wim` (or use newer Windows media). The generated `install.bat` (including an external share's
password) is served from the same unauthenticated LAN endpoint as the ISO, so use
a dedicated read-only account for an external share.

**Linux without copying the ISO into RAM:** Ubuntu, Ubuntu Server and Mint
images boot straight from Bootbeam's read-only NFS share by default. Each image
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
  Debian installer ISOs themselves are still reported as not network-bootable
  by Bootbeam, so this is useful with a d-i image that Bootbeam can boot.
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
  They are loaded into Windows PE and added to the installed Windows through
  the answer file. 32-bit and 64-bit media are detected.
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
  remote screen, Ubuntu, Mint, Debian Live, Kali Live, Fedora Live and
  Silverblue, AlmaLinux Live, Arch Linux, Manjaro, ArchBang (NFS and HTTP
  fallback), NixOS, Alpine Linux, openSUSE Live, menus, the web UI and
  remember-me boot choices. Also tested without a client: ISO/UDF reading, DHCP and TFTP packets,
  per-connection sockets on Linux, the hook's download script, the cpio archive
  format, and the SMB2 share against the real Windows SMB client (NTLMv2 login,
  wrong password rejected, directory listing, attributes, and reading
  `install.wim` in 64 KB/1 MB chunks). **Not tested:** physical machines,
  multiple connections on Windows and macOS, and the Windows file-sharing mode
  end to end (its mount and share commands have not yet been exercised against
  a real ISO). Please try it in a VM network first.
- The WinPE helper has been exercised inside the tested Windows PE / Setup
  sessions (Vista, 7, 10 and the Windows 2000/XP/2003 flow) and on a normal
  Windows 10 desktop. The embedded helper is built with Go 1.10.8, the last
  release that runs in Windows Vista / XP based PE (a Go 1.11+ helper needs
  Windows 7 and a Go 1.21+ helper needs Windows 10), and a 32-bit helper is
  included for 32-bit PE.
- The Linux live helper was tested against a virtual X server (screen, clicks,
  typing and commands), against a rootless Xwayland (where it keeps working
  for commands and reports that the picture is unavailable), and in VM live
  sessions. The GNOME Wayland remote screen is new and lightly tested. On a
  purely Wayland desktop without the GNOME path, expect commands only.
- Secure Boot works only with the signed loader (Settings), and not for Linux kernels.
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
