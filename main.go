// Bootbeam - drop an ISO, boot it over the network.
// Standard library only: no dependencies, builds offline.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Config struct {
	IP        string       `json:"ip,omitempty"` // old single-connection setting, migrated to IPs
	IPs       []string     `json:"ips"`
	DHCPMode  string       `json:"dhcpMode,omitempty"`
	DHCP      DHCPSettings `json:"dhcp,omitempty"`
	AutoStart bool         `json:"autoStart"`
	Token     string       `json:"token"`
	SMBUser   string       `json:"smbUser,omitempty"` // built-in Windows install share
	SMBPass   string       `json:"smbPass,omitempty"`
	// AgentKey is the password the WinPE agent uses. It travels inside the
	// install.bat that wimboot injects, so only this computer's boot knows it.
	AgentKey string `json:"agentKey,omitempty"`
	// WinSMB serves Windows images through this computer's own file sharing:
	// Bootbeam mounts the ISO and creates a read-only share. WinSMBUser is the
	// local account it manages for WinPE to log in with.
	WinSMB     bool   `json:"winSMB,omitempty"`
	WinSMBUser string `json:"winSMBUser,omitempty"`
	WinSMBPass string `json:"winSMBPass,omitempty"`
	// ServerStopped is set when Bootbeam stopped the Windows "Server" service to
	// free port 445, so the page can offer to start it again.
	ServerStopped bool `json:"serverStopped,omitempty"`
	// Driver sets (sub-folders of <data>/drivers) offered to Windows images.
	// DriversAll means every set found, including ones added later.
	// NoUpdateCheck stops Bootbeam looking for a newer release at start-up.
	NoUpdateCheck bool `json:"noUpdateCheck,omitempty"`
	// SecureBoot sends 64-bit UEFI computers the Microsoft-signed iPXE shim, so
	// they can network boot with UEFI Secure Boot still turned on.
	SecureBoot bool     `json:"secureBoot,omitempty"`
	DriversAll bool     `json:"driversAll,omitempty"`
	Drivers    []string `json:"drivers,omitempty"`
}

type Image struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Linked bool   `json:"linked"` // true = file stays where it is
	// Folder: the image is an unpacked folder on this computer, not an ISO file.
	// It is always linked (Bootbeam never deletes it) and cannot be used for
	// anything that needs the ISO in one piece (iSCSI, memdisk, RAM download).
	Folder bool   `json:"folder,omitempty"`
	Distro string `json:"distro"`
	Mode   string `json:"mode"` // linux | wimboot | winnt32 | memdisk | sanboot | none
	// LoadRAM, for an unrecognized image booted directly (Mode sanboot):
	// download the whole ISO into RAM and start it with Syslinux memdisk
	// instead of attaching it as a virtual disc. BIOS only.
	LoadRAM bool `json:"loadRam,omitempty"`
	// NoRAMCopy, for Puppy Linux: do not let it copy its files into RAM, which
	// it does by itself when there is enough memory.
	NoRAMCopy bool      `json:"noRamCopy,omitempty"`
	Wim       []wimFile `json:"wim,omitempty"`
	// PEImage names the Windows installer image whose Windows PE runs Setup
	// for a Windows 2000/2003/XP (winnt32) image. Empty picks the best
	// installed Windows PE of the same architecture (Windows 7 first).
	PEImage string `json:"peImage,omitempty"`
	// Windows install media. Empty Share = serve the ISO itself over the
	// built-in share; otherwise use this existing SMB path (\server\share[\dir]).
	// Drivers turns on the selected driver folders for this Windows image:
	// they are loaded into Windows PE, and for wimboot images Setup also
	// installs them into the new Windows.
	Drivers bool `json:"drivers,omitempty"`
	// XPDrivers, for Windows 2000/XP/2003 (winnt32) images: pack the network
	// and storage drivers included on that ISO into a cabinet that starts with
	// Windows PE, then unpack it with expand.exe and load the drivers with
	// drvload before wpeinit. They are loaded into Windows PE only, not into
	// the installed system.
	XPDrivers bool `json:"xpDrivers,omitempty"`
	// BypassChecks, for Windows 11 images: tell Setup to skip its hardware
	// checks (TPM, Secure Boot, memory, processor and disk size).
	BypassChecks bool   `json:"bypassChecks,omitempty"`
	Arch         string `json:"arch,omitempty"` // Windows: x86, amd64 or arm64, read from the media
	Share        string `json:"share,omitempty"`
	ShareUser    string `json:"shareUser,omitempty"`
	SharePass    string `json:"sharePass,omitempty"`
	// Compatibility hook: HookOK = this layout supports it, Hook = switched on,
	// HookArgs = kernel arguments to use instead of Args when it is on.
	// ArchHook = ArchBang needs Bootbeam's own archiso initrd hook on every
	// network boot path (NFS or HTTP fallback).
	HookOK   bool     `json:"hookOk"`
	Hook     bool     `json:"hook"`
	ArchHook bool     `json:"archHook,omitempty"`
	SuseNFS  bool     `json:"suseNfs,omitempty"`
	NixLoop  bool     `json:"nixLoop,omitempty"`
	DebLoop  bool     `json:"debLoop,omitempty"`
	PVE      bool     `json:"pve,omitempty"`
	HookArgs string   `json:"hookArgs,omitempty"`
	Kernel   string   `json:"kernel"`
	Initrds  []string `json:"initrds"`
	Args     string   `json:"args"`
	// SMBArgs is the kernel command line for booting the live system straight
	// from the read-only SMB share instead of downloading the ISO into RAM.
	// Empty for distros that cannot do that.
	SMBArgs string `json:"smbArgs,omitempty"`
	// NFSArgs is the alternate NFS boot recipe. Debian live-boot uses it
	// automatically; Casper images expose it as an explicit per-image choice.
	// Tokens: {NFSHOST}, {NFSEXPORT}.
	NFSArgs      string `json:"nfsArgs,omitempty"`
	UseNFS       bool   `json:"useNfs,omitempty"`       // explicit NFS choice for images with multiple network transports
	NFSChoiceSet bool   `json:"nfsChoiceSet,omitempty"` // preserves explicit SMB choices across startup migration
	// AutoName is the name Bootbeam detected, kept only while the user has
	// given the image another Name.
	AutoName string    `json:"autoName,omitempty"`
	Note     string    `json:"note"`
	Added    time.Time `json:"added"`
	// Unattend is the answer file Bootbeam writes for an automatic Windows
	// install. Only wimboot images use it.
	Unattend *Unattend `json:"unattend,omitempty"`
	// LinuxAuto is the answer file (autoinstall, cloud-init, preseed or
	// kickstart) Bootbeam serves for an automatic Linux install.
	LinuxAuto *LinuxUnattend `json:"linuxAuto,omitempty"`

	// sanDisk is set on a copy of the image while the computer that boots it has
	// an assigned virtual disk attached (see withSANDisk). Never saved.
	sanDisk bool
}

// Disk is a virtual disk base image (fixed/dynamic VHD or VHDX) for a
// per-client copy-on-write iSCSI hard disk. Clients see a 512-byte-sector SCSI
// disk without the container's VHD/VHDX structures.
type Disk struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Path     string    `json:"-"`
	Size     int64     `json:"size"`
	Format   string    `json:"format,omitempty"`
	Attached bool      `json:"attached"`
	Linked   bool      `json:"linked,omitempty"`
	Created  time.Time `json:"created"`
}

// Unattend holds the answers for an automatic Windows Setup run. Empty values
// leave that decision to Setup.
type Unattend struct {
	On         bool   `json:"on"`
	Version    string `json:"version,omitempty"` // "" = Windows 10/11, "7" = Windows 7
	ProductKey string `json:"productKey,omitempty"`
	Index      int    `json:"index,omitempty"` // image index inside install.wim
	Computer   string `json:"computer,omitempty"`
	Locale     string `json:"locale,omitempty"`
	TimeZone   string `json:"timeZone,omitempty"`
	User       string `json:"user,omitempty"`     // local administrator to create
	Password   string `json:"password,omitempty"` // its password, also used for auto-logon
	Wipe       bool   `json:"wipe,omitempty"`     // wipe disk 0 and use the whole disk

	// Filled in by withMediaAnswers while an answer file is served; never saved.
	uiLanguage string // display language on the media; "" = the same as Locale
	keyboard   string // input locale; "" = the keyboard of Locale
}

// Stage is one recorded step of a computer's network boot, in the order the
// server saw them.
type Stage struct {
	Name string    `json:"name"`
	At   time.Time `json:"at"`
}

// Transfer is what the built-in install share is currently reading for a
// computer: the big file (normally sources\install.wim) and how far Setup got.
type Transfer struct {
	File  string `json:"file"`
	Size  int64  `json:"size"`
	Bytes int64  `json:"bytes"`
	Files int    `json:"files"`

	last time.Time // last read, used to forget finished installs
}

type Client struct {
	MAC    string    `json:"mac"`
	IP     string    `json:"ip"`
	Arch   string    `json:"arch"`
	Status string    `json:"status"`
	Image  string    `json:"image"`
	Seen   time.Time `json:"seen"`
	Stages []Stage   `json:"stages,omitempty"`
	// Transfer is filled in from live SMB activity when the client is reading
	// the built-in install share.
	Transfer *Transfer `json:"transfer,omitempty"`
	// Agent is true while the helper (Windows PE or the Linux live system) is
	// talking to us; ScreenW/H is its real screen size, used to map clicks in
	// the browser.
	Agent   bool   `json:"agent,omitempty"`
	OS      string `json:"os,omitempty"`
	ScreenW int    `json:"screenW,omitempty"`
	ScreenH int    `json:"screenH,omitempty"`
	// NextBoot is an image ID this computer will start on its next PXE boot,
	// chosen from the dashboard. Empty means the normal boot menu.
	NextBoot string `json:"nextBoot,omitempty"`
	// Assigned is the image this computer always starts, remembered by MAC.
	// Empty means it uses the boot menu like any other computer.
	Assigned string `json:"assigned,omitempty"`
	// AssignedDisk is the iSCSI disk selected for this computer, keyed by MAC.
	AssignedDisk string `json:"assignedDisk,omitempty"`
	// Capture is set while the computer runs Windows PE in capture mode.
	Capture *CaptureInfo `json:"capture,omitempty"`
}

type state struct {
	Config      Config               `json:"config"`
	Images      []*Image             `json:"images"`
	Disks       []*Disk              `json:"disks,omitempty"`
	DHCPLeases  map[string]dhcpLease `json:"dhcpLeases,omitempty"`
	DiskSources map[string]string    `json:"diskSources,omitempty"`
	// NextBoot is an image ID that the next computer asking for the boot menu
	// should start at once. It is used once and then cleared.
	NextBoot string `json:"nextBoot,omitempty"`
	// BootOne is the same one-shot choice for one particular computer,
	// keyed by its MAC address.
	BootOne map[string]string `json:"bootOne,omitempty"`
	// Remember is a lasting choice per computer, keyed by MAC: that computer
	// skips the menu and always starts this image until it is forgotten.
	Remember map[string]string `json:"remember,omitempty"`
	// DiskAssignments maps each computer MAC to its persistent iSCSI disk.
	DiskAssignments map[string]string `json:"diskAssignments,omitempty"`
	// Cards holds the network card each computer boots from, keyed by MAC.
	Cards map[string]*nicCard `json:"cards,omitempty"`
}

type App struct {
	mu       sync.Mutex // guards everything below except nb
	dir      string
	st       state
	pveMu    sync.Mutex // one Proxmox initrd conversion at a time
	httpPort string
	// httpAddr is the address passed with -http, kept so the status page can
	// say whether the page is reachable only on this computer or on the LAN.
	httpAddr string
	// bootIPs are the network connections where DHCP and TFTP are answering;
	// bootFails lists the connections that could not be started.
	bootIPs   []string
	bootFails []string
	// svc holds the live counters shown on the dashboard. It is guarded by its
	// own lock, not a.mu.
	svc     svcMeters
	clients []*Client
	// transfers holds live read progress of the built-in SMB share, keyed by
	// client IP.
	transfers map[string]*Transfer
	// agents holds the WinPE helpers, keyed by the computer's MAC.
	agents   map[string]*agentConn
	upd      updateInfo               // newest release found on GitHub
	captures map[string]*captureState // disk captures, keyed by the computer's MAC
	agentSeq int
	subs     map[chan struct{}]bool
	isos     map[string]*isoFS
	// xpdMu guards xpdCache, the pre-built Windows XP/2003 driver bundles.
	xpdMu     sync.Mutex
	xpdCache  map[string]*xpdCacheEntry
	ipxe      map[string]string
	sbBusy    bool // the signed Secure Boot loaders are being downloaded
	running   bool
	lastErr   string
	ipxeBusy  bool
	smbAddr   string
	smbActive bool
	// smbPortBusy is set when the install share could not bind (normally
	// because the Windows "Server" service owns port 445).
	smbPortBusy bool
	// The read-only NFS export some Linux live systems need (Debian
	// live-boot has no CIFS support in its initrd).
	nfsAddr      string
	nfsMountAddr string
	nfsPmapAddr  string
	nfsActive    bool
	iscsiAddr    string
	iscsiActive  bool
	dhcpLeaseMu  sync.Mutex
	dhcpLeases   map[string]dhcpLease
	cowMu        sync.Mutex
	cowOverlays  map[string]*cowOverlayRef
	// cowBusy holds disk IDs with an overlay commit/discard in progress, so no
	// iSCSI session opens or writes the base while it is being updated.
	cowBusy map[string]bool
	// cowBaseRefs counts read-only sessions on each disk's shared base target.
	cowBaseRefs map[string]int
	// winSMBStartedService records that Bootbeam started Windows' own file
	// sharing for Windows-sharing mode, so turning the mode off can release
	// port 445 again without touching a service the user was already running.
	winSMBStartedService bool

	// winMu guards the Windows-sharing cache below.
	winMu     sync.Mutex
	winShares map[string]*winShareState

	nbMu sync.Mutex // guards nb
	nb   []io.Closer

	// logFile is the copy of the log in the data folder, closed before a reset
	// deletes the folder.
	logFile *os.File

	shutdown     chan struct{}
	shutdownOnce sync.Once
	shutdownDone chan struct{}
}

// Notes used to end with the system family. The dashboard adds it now, with the
// same label as the Variant column.
var noteFamilies = []string{
	" Ubuntu / Mint.",
	" Debian live-boot systems (Debian Live, Kali, Bunsenlabs, MX).",
	" Fedora Live.",
	" Fedora / RHEL family installers.",
	" Arch Linux and archiso-based live images.",
	" Manjaro and other Miso-based Arch live images.",
}

func trimNoteFamily(note string) string {
	for _, f := range noteFamilies {
		note = strings.TrimSuffix(note, f)
	}
	return note
}

// wimbootNote is the description stored for a Windows ISO that boots WinPE.
const wimbootNote = "Boots Windows PE / Setup (needs wimboot, UEFI or legacy). Setup reads install.wim from this ISO over the built-in SMB share, or from an install share you set on this image."

// risNote is the description of a Windows 2000/XP/2003 image that boots the
// whole ISO through Syslinux memdisk. Bootbeam now starts such media through
// Windows PE and winnt32 instead (winnt32Note); this text stays for the images
// that already carry the memdisk recipe.
const risNote = "Boots Windows 2000/XP/2003 Setup from the ISO with Syslinux memdisk. These Setup media use a no-emulation El Torito catalog that iPXE's sanboot cannot attach; the whole ISO is read into RAM first (about the ISO's size), so leave that much memory free. BIOS only."

// winnt32Note is stored for Windows 2000/XP/2003 (RIS-era) Setup media. They
// carry no Windows PE of their own, so Bootbeam starts the Windows PE from
// another installed installer image and runs the media's own winnt32.exe from
// the share. Setup copies its files to the target disk, which means neither
// the ISO nor the installed system is read over the network afterwards.
const winnt32Note = "Starts a Windows PE from another Windows installer image, connects to this ISO's share and runs its own winnt32.exe. A Windows 7 Windows PE of the same bitness (32-bit for 32-bit media) works best for old hardware; Windows 8/8.1 PE also runs winnt32, but Windows 10/11 PE cannot. Driver folders can be loaded into this PE. Setup copies its files to the first hard disk, so the ISO is never loaded into RAM and text-mode Setup needs no network. The first hard disk is erased. BIOS only."

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func newApp(dir, port string) (*App, error) {
	for _, d := range []string{"images", "ipxe", "disks", "overlays"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			return nil, err
		}
	}
	a := &App{
		dir:          dir,
		httpPort:     port,
		transfers:    map[string]*Transfer{},
		agents:       map[string]*agentConn{},
		captures:     map[string]*captureState{},
		subs:         map[chan struct{}]bool{},
		isos:         map[string]*isoFS{},
		ipxe:         map[string]string{},
		winShares:    map[string]*winShareState{},
		cowOverlays:  map[string]*cowOverlayRef{},
		cowBusy:      map[string]bool{},
		cowBaseRefs:  map[string]int{},
		shutdown:     make(chan struct{}),
		shutdownDone: make(chan struct{}),
	}
	if b, err := os.ReadFile(filepath.Join(dir, "state.json")); err == nil {
		json.Unmarshal(b, &a.st)
	}
	if a.st.DHCPLeases != nil {
		a.dhcpLeases = a.st.DHCPLeases
	}
	changed := false
	for _, disk := range a.st.Disks {
		if disk == nil {
			continue
		}
		if disk.Linked {
			disk.Path = a.st.DiskSources[disk.ID]
			if disk.Format == "" && disk.Path != "" {
				if _, format, err := inspectDiskImage(disk.Path); err == nil {
					disk.Format = format
					changed = true
				}
			}
			continue
		}
		// Managed disks keep their format in state.json. State written before
		// dynamic VHD/VHDX support had no format field and always used .vhd.
		if disk.Format == "" {
			disk.Format = diskFormatVHDFixed
		}
		canonical := filepath.Join(dir, "disks", disk.ID+diskFormatExt(disk.Format))
		path := canonical
		if _, err := os.Stat(path); err != nil {
			for _, ext := range []string{".vhd", ".vhdx"} {
				candidate := filepath.Join(dir, "disks", disk.ID+ext)
				if _, statErr := os.Stat(candidate); statErr == nil {
					path = candidate
					break
				}
			}
		}
		disk.Path = path
		if _, err := os.Stat(path); err == nil {
			if _, format, inspectErr := inspectDiskImage(path); inspectErr == nil && format != disk.Format {
				disk.Format = format
				changed = true
			}
		}
	}
	if len(a.st.Config.IPs) == 0 && a.st.Config.IP != "" {
		a.st.Config.IPs = []string{a.st.Config.IP}
	}
	a.st.Config.IP = ""
	// Recover managed disk images that were created on disk but whose registry
	// entry was not saved (for example, if Bootbeam exited during creation).
	registered := make(map[string]bool, len(a.st.Disks))
	for _, disk := range a.st.Disks {
		if disk != nil {
			registered[disk.ID] = true
		}
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "disks"))
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if ext != ".vhd" && ext != ".vhdx" {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if registered[id] {
			continue
		}
		if _, safe := diskOverlayDir(dir, id); !safe {
			continue
		}
		path := filepath.Join(dir, "disks", entry.Name())
		size, format, err := inspectDiskImage(path)
		if err != nil {
			log.Printf("ignoring orphaned disk image %s: %v", entry.Name(), err)
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		disk := &Disk{ID: id, Name: "Recovered disk " + id[len("disk-"):len("disk-")+6], Path: path, Size: size, Format: format, Attached: true, Created: info.ModTime()}
		a.st.Disks = append(a.st.Disks, disk)
		registered[id] = true
		changed = true
		log.Printf("Recovered unregistered disk image as %s (%s)", disk.Name, diskFormatLabel(format))
	}
	// The program was renamed from Bootbeam to Bootbeam. Saved boot recipes name
	// the initramfs hook (rdinit=/bootbeam-init) and its bootbeam.* arguments, and
	// the renamed hook reads bootbeam.*, so rewrite them once on load.
	for _, im := range a.st.Images {
		if im.Distro == slaxDistro && im.Note != slaxNote {
			im.Note = slaxNote // it said that these network cards do not work
			changed = true
		}
		if n := trimNoteFamily(im.Note); n != im.Note {
			im.Note = n
			changed = true
		}
		for _, p := range []*string{&im.Args, &im.NFSArgs, &im.SMBArgs, &im.HookArgs, &im.Note} {
			if n := renameLegacy(*p); n != *p {
				*p = n
				changed = true
			}
		}
	}
	// Images added before the built-in install share describe Setup as unable
	// to read install.wim. Fix that text once, on load.
	for _, im := range a.st.Images {
		if im.Mode == "wimboot" && strings.Contains(im.Note, "does not serve it") {
			im.Note = wimbootNote
			changed = true
		}
	}
	// Images added before the Windows 7 PE preference still carry the old
	// winnt32 description. Update that text once, on load.
	for _, im := range a.st.Images {
		if im.Mode == "winnt32" && strings.Contains(im.Note, "32-bit Windows 8/8.1 Windows PE works best") {
			im.Note = winnt32Note
			changed = true
		}
	}
	// Windows Vista and later media use their own Windows PE; clear a borrowed
	// PE choice saved by older versions so the image boots its own boot.wim.
	for _, im := range a.st.Images {
		if im.Mode == "wimboot" && im.PEImage != "" {
			im.PEImage = ""
			changed = true
		}
	}
	// Ubuntu-family images added before the network-share boot: fill in the
	// recipe the current code uses. Without this the page keeps saying the ISO
	// is loaded into RAM even though it boots from Bootbeam's share, and the
	// "Download the ISO into RAM instead" choice is missing.
	for _, im := range a.st.Images {
		if im.Mode != "linux" || im.Kernel != casperKernel {
			continue
		}
		if im.SMBArgs == "" {
			im.SMBArgs = casperSMBArgs
			changed = true
		}
		if im.HookArgs == "" {
			im.HookArgs = casperHookArgs
			changed = true
		}
		if im.NFSArgs == "" {
			im.NFSArgs = casperNFSArgs
			changed = true
		}
		if !im.NFSChoiceSet {
			im.UseNFS = true
			im.Hook = false
			im.NFSChoiceSet = true
			changed = true
		}
		if !im.HookOK {
			im.HookOK = true
			changed = true
		}
		if strings.Contains(im.Note, "read-only SMB share") && strings.Contains(im.Note, "Boots straight from") || strings.HasPrefix(im.Note, "Older release (") || strings.HasPrefix(im.Note, "Uses SMB by default;") {
			im.Note = casperNote
			if im.Hook {
				im.Note = casperHookNote
			}
			changed = true
		} else if im.Note == "" || (strings.Contains(im.Note, "RAM") &&
			!strings.Contains(im.Note, "Older release") &&
			!strings.Contains(im.Note, "read-only SMB share")) {
			im.Note = casperNote
			changed = true
		}
	}
	// Fedora / RHEL family installers added before the NFS recipe existed:
	// fill in inst.repo=nfs: so the installer starts from the read-only export
	// instead of downloading its stage2 image into RAM.
	for _, im := range a.st.Images {
		if im.Mode != "linux" || im.Distro != "Fedora / RHEL family installer" || im.NFSArgs != "" {
			continue
		}
		im.NFSArgs = anacondaNFSArgs
		if !im.NFSChoiceSet {
			im.UseNFS = true
			im.NFSChoiceSet = true
		}
		if im.Note == "" || strings.Contains(im.Note, "over HTTP") {
			im.Note = anacondaNFSNote
		}
		changed = true
	}
	// Arch Linux / archiso images added before its native NFS recipe existed:
	// fill in archiso_nfs_srv so only airootfs is read from the export
	// instead of downloading it into RAM.
	for _, im := range a.st.Images {
		if im.Mode != "linux" || im.Distro != "Arch Linux" || im.NFSArgs != "" || im.ArchHook {
			continue
		}
		base := strings.SplitN(strings.TrimPrefix(im.Kernel, "/"), "/", 2)[0]
		if base == "" {
			continue
		}
		im.NFSArgs = archArgs(archLinuxNFSArgs, base, "")
		if !im.NFSChoiceSet {
			im.UseNFS = true
			im.NFSChoiceSet = true
		}
		im.Note = archLinuxNote
		changed = true
	}
	// Miso (Manjaro) and archiso (Arch Linux) images imported before the card was named in ip= keep their
	// saved boot arguments, so fix them once: name eth0 and keep it eth0.
	for _, im := range a.st.Images {
		if im.Mode != "linux" {
			continue
		}
		for _, p := range []*string{&im.Args, &im.NFSArgs, &im.SMBArgs, &im.HookArgs} {
			if !strings.Contains(*p, "miso_nfs_srv=") && !strings.Contains(*p, "miso_http_srv=") &&
				!strings.Contains(*p, "archiso_nfs_srv=") && !strings.Contains(*p, "archiso_http_srv=") {
				continue
			}
			v := *p
			fields := strings.Fields(v)
			for i, f := range fields {
				if f == "ip=dhcp" {
					fields[i] = "ip=:::::eth0:dhcp"
				}
			}
			v = strings.Join(fields, " ")
			if !strings.Contains(v, "net.ifnames=") {
				v += " net.ifnames=0"
			}
			if v != *p {
				*p = v
				changed = true
			}
		}
	}
	// live-boot images saved with ip=dhcp, which it takes for a static address
	// (see liveNFSArgs).
	for _, im := range a.st.Images {
		if im.Mode != "linux" {
			continue
		}
		for _, p := range []*string{&im.Args, &im.NFSArgs} {
			fields := strings.Fields(*p)
			if !slices.Contains(fields, "boot=live") || !slices.Contains(fields, "ip=dhcp") {
				continue
			}
			*p = strings.Join(slices.DeleteFunc(fields, func(f string) bool { return f == "ip=dhcp" }), " ")
			changed = true
		}
	}
	// openSUSE live images imported before the network was requested
	// (rd.neednet=1) keep the old arguments, so replace them once.
	for _, im := range a.st.Images {
		if im.Mode == "linux" && strings.Contains(im.Args, "root=live:") &&
			strings.Contains(im.Args, "ramdisk_size=") && !strings.Contains(im.Args, "rd.neednet=") &&
			!strings.Contains(im.Args, "rd.live.image") {
			im.Args = openSUSELiveArgs
			changed = true
		}
	}
	// openSUSE Live images added before the NFS route existed.
	for _, im := range a.st.Images {
		if im.Mode != "linux" || im.SuseNFS || im.Distro != "openSUSE Live" {
			continue
		}
		im.SuseNFS = true
		im.NFSArgs = openSUSENFSArgs
		if !im.NFSChoiceSet {
			im.UseNFS = true
			im.NFSChoiceSet = true
		}
		im.Note = openSUSELiveNote
		changed = true
	}
	// Debian-style live systems (live-boot) read their files over NFS, so the
	// "download the squashfs into RAM" note is no longer the whole story for
	// images that were added before the NFS export existed.
	for _, im := range a.st.Images {
		if im.Mode != "linux" || im.Hook || im.SMBArgs != "" || im.Kernel == casperKernel {
			continue
		}
		if !strings.HasPrefix(im.Kernel, "live/") || im.NFSArgs != "" {
			continue
		}
		im.NFSArgs = liveNFSArgs
		im.Note = liveNFSNote
		changed = true
	}
	// Windows images used to be named after the DVD label. Read the real
	// product name from the media, so existing image lists improve too.
	for _, im := range a.st.Images {
		if im.Mode != "wimboot" {
			continue
		}
		base := imageBase(im)
		if det := im.detectedName(); !looksAutoName(det) && det != base {
			continue
		}
		iso, err := openISO(im.Path)
		if err != nil {
			continue
		}
		if n := windowsName(iso); n != "" && n != im.detectedName() {
			im.setDetectedName(n)
			changed = true
		}
		iso.close()
	}
	// Older Windows images do not have their architecture recorded yet.
	for _, im := range a.st.Images {
		if im.Mode != "wimboot" || im.Arch != "" {
			continue
		}
		if iso, err := openISO(im.Path); err == nil {
			if arch := windowsArch(iso); arch != "" {
				im.Arch = arch
				changed = true
			}
			iso.close()
		}
	}
	// Windows 2000/XP/2003 media used to be added as direct (sanboot) images,
	// which iPXE cannot start: their no-emulation El Torito catalog needs
	// emulation. They now start Windows PE and run the media's own winnt32.exe.
	for _, im := range a.st.Images {
		if im.Mode != "sanboot" {
			continue
		}
		iso, err := openISO(im.Path)
		if err != nil {
			continue
		}
		arch := risArch(iso)
		if arch == "" {
			iso.close()
			continue
		}
		base := imageBase(im)
		name, rc := detect(iso, base)
		iso.close()
		im.Mode = "winnt32"
		im.LoadRAM = false
		im.Distro = "Windows 2000 / XP / 2003"
		im.Arch = arch
		im.Note = rc.Note
		if name != "" {
			im.setDetectedName(name)
		}
		changed = true
	}
	// Images still stored as experimental (Unrecognized) may now match a real
	// recipe, for example Manjaro/Miso and other Arch-based live ISOs. Retry
	// detection without changing their ID or the user's chosen name.
	for _, im := range a.st.Images {
		if im.Mode != "sanboot" || im.Distro != "Unrecognized" {
			continue
		}
		iso, err := openISO(im.Path)
		if err != nil {
			continue
		}
		base := imageBase(im)
		name, rc := detect(iso, base)
		iso.close()
		if rc.Mode != "linux" {
			continue
		}
		// The disc label was the best name so far; use the real one now,
		// unless the user has renamed the image.
		if im.Name == "" || (im.AutoName == "" && im.Name == strings.TrimSpace(iso.Label)) {
			im.Name = name
		}
		im.Distro = rc.Distro
		im.Mode = rc.Mode
		im.LoadRAM = false
		im.Kernel = rc.Kernel
		im.Initrds = rc.Initrds
		im.Wim = rc.Wim
		im.HookOK = rc.HookOK
		im.Hook = rc.Hook
		im.ArchHook = rc.ArchHook
		im.SuseNFS = rc.SuseNFS
		im.NixLoop = rc.NixLoop
		im.DebLoop = rc.DebLoop
		im.PVE = rc.PVE
		im.HookArgs = rc.HookArgs
		im.Args = rc.Args
		im.SMBArgs = rc.SMBArgs
		im.NFSArgs = rc.NFSArgs
		im.UseNFS = rc.UseNFS
		im.NFSChoiceSet = true
		im.Note = rc.Note
		changed = true
	}
	// Proxmox VE images saved before the recipe had NFS arguments were never
	// listed as NFS exports.
	for _, im := range a.st.Images {
		if !im.PVE || im.Mode != "linux" || im.NFSArgs != "" {
			continue
		}
		im.Args = pveKernelArgs
		im.NFSArgs = pveNFSArgs
		im.Note = proxmoxNote
		if !im.NFSChoiceSet {
			im.UseNFS = true
			im.NFSChoiceSet = true
		}
		changed = true
	}
	if a.st.Config.Token == "" {
		a.st.Config.Token = randHex(12)
		changed = true
	}
	if a.st.Config.DHCPMode != dhcpModeProxy && a.st.Config.DHCPMode != dhcpModeServer {
		a.st.Config.DHCPMode = dhcpModeProxy
		changed = true
	}
	if a.st.Config.SMBUser == "" {
		a.st.Config.SMBUser = "bootbeam"
		changed = true
	}
	if a.st.Config.SMBPass == "" {
		a.st.Config.SMBPass = randHex(8)
		changed = true
	}
	if a.st.Config.AgentKey == "" {
		a.st.Config.AgentKey = randHex(12)
		changed = true
	}
	if a.st.Config.WinSMBUser == "" {
		a.st.Config.WinSMBUser = "Bootbeam-smb"
		changed = true
	}
	if a.st.Config.WinSMBPass == "" {
		// Mixed case, digits and a symbol, so it satisfies a password policy.
		a.st.Config.WinSMBPass = "Ep" + randHex(16) + "!7"
		changed = true
	}
	if changed {
		a.saveLocked()
	}
	a.pruneEmptyOverlays()
	a.compactExistingOverlays()
	return a, nil
}

// saveLocked must be called with a.mu held (or before any goroutines start).
func (a *App) saveLocked() {
	b, err := json.MarshalIndent(a.st, "", "  ")
	if err != nil {
		log.Printf("save state: encode: %v", err)
		return
	}
	tmp := filepath.Join(a.dir, "state.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		log.Printf("save state: write %s: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, filepath.Join(a.dir, "state.json")); err != nil {
		log.Printf("save state: replace state.json: %v", err)
		_ = os.Remove(tmp)
	}
}

// notify wakes every open browser tab. Never call with a.mu held.
func (a *App) notify() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for c := range a.subs {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// touch records activity from a PXE client (matched by MAC or IP).
func (a *App) touch(ip, mac, arch, status, image string) {
	a.mu.Lock()
	var c *Client
	for _, x := range a.clients {
		if (mac != "" && x.MAC == mac) || (ip != "" && x.IP == ip) {
			c = x
			break
		}
	}
	if c == nil {
		c = &Client{}
		a.clients = append([]*Client{c}, a.clients...)
		if len(a.clients) > 30 {
			a.clients = a.clients[:30]
		}
	}
	changed := false
	set := func(dst *string, v string) {
		if v != "" && *dst != v {
			*dst = v
			changed = true
		}
	}
	set(&c.MAC, mac)
	set(&c.IP, ip)
	set(&c.Arch, arch)
	if status != "" {
		if c.Status != status {
			c.Status = status
			c.Stages = append(c.Stages, Stage{Name: status, At: time.Now()})
			if len(c.Stages) > maxStages {
				c.Stages = append([]Stage(nil), c.Stages[len(c.Stages)-maxStages:]...)
			}
			changed = true
		}
		if image != "" && c.Image != image {
			c.Image = image
			changed = true
		}
	}
	c.Seen = time.Now()
	a.mu.Unlock()
	if changed {
		a.notify()
	}
}

// maxStages keeps a client's timeline short enough to read.
const maxStages = 14

// bigFile is the size above which a file read over SMB is worth a progress
// bar (sources\install.wim, boot.wim and friends).
const bigFile = 16 << 20

// smbConnect records a computer opening the built-in install share.
func (a *App) smbConnect(ip string) {
	a.svcNote("smb", ip, "")
	a.touch(ip, "", "", "Connected to the install share", "")
}

// smbOpen records a file opened over SMB. Small files are counted, but only a
// big one (install.wim) becomes the progress shown on the dashboard.
func (a *App) smbOpen(ip, path string, size int64) {
	a.mu.Lock()
	if a.transfers == nil {
		a.transfers = map[string]*Transfer{}
	}
	t := a.transfers[ip]
	if t == nil {
		t = &Transfer{}
		a.transfers[ip] = t
	}
	t.Files++
	t.last = time.Now()
	if size >= bigFile && t.File != path {
		t.File, t.Size, t.Bytes = path, size, 0
	}
	a.mu.Unlock()
	a.svcRequest("smb", ip, path)
	if size >= bigFile {
		a.touch(ip, "", "", "Copying files for Windows Setup", "")
	}
}

// smbRead adds bytes the built-in share sent to a computer.
func (a *App) smbRead(ip, path string, n int) {
	if n <= 0 {
		return
	}
	a.mu.Lock()
	if t, ok := a.transfers[ip]; ok && t.File == path {
		t.Bytes += int64(n)
		t.last = time.Now()
	}
	a.mu.Unlock()
	a.svcBytes("smb", int64(n))
}

// nfsProgress records how much of a file the NFS export sent. The live system
// image (filesystem.squashfs) is read in pieces while it boots, so it becomes
// the progress bar on the dashboard, exactly like install.wim over SMB.
func (a *App) nfsProgress(ip, path string, size int64, n int) {
	if n <= 0 || ip == "" || size < bigFile {
		return
	}
	a.mu.Lock()
	if a.transfers == nil {
		a.transfers = map[string]*Transfer{}
	}
	t := a.transfers[ip]
	if t == nil {
		t = &Transfer{}
		a.transfers[ip] = t
	}
	if t.File != path || t.Size != size {
		t.File, t.Size, t.Bytes = path, size, 0
	}
	t.Bytes += int64(n)
	t.last = time.Now()
	a.mu.Unlock()
}

// ---------- network interfaces ----------

type ifaceInfo struct {
	Name     string `json:"name"`
	IP       string `json:"ip"`
	Bcast    string `json:"-"`
	Mask     string `json:"-"`
	Selected bool   `json:"selected"`
}

func itoa(n int) string { return strconv.Itoa(n) }

func isVirtualName(n string) bool {
	for _, p := range []string{"docker", "veth", "br-", "virbr", "vboxnet", "vmnet", "utun", "awdl", "llw", "vEthernet"} {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

// localIfaces is a variable so tests can substitute fake network connections.
var localIfaces = listIfaces

func listIfaces() []ifaceInfo {
	var real, virt []ifaceInfo
	ifs, _ := net.Interfaces()
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || ifc.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, ad := range addrs {
			n, ok := ad.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := n.IP.To4()
			if ip4 == nil || ip4.IsLinkLocalUnicast() {
				continue
			}
			mask := n.Mask
			if len(mask) == 16 {
				mask = mask[12:]
			}
			if len(mask) != 4 {
				continue
			}
			b := make(net.IP, 4)
			for i := range b {
				b[i] = ip4[i] | ^mask[i]
			}
			info := ifaceInfo{Name: ifc.Name, IP: ip4.String(), Bcast: b.String(), Mask: net.IP(mask).String()}
			if isVirtualName(ifc.Name) {
				virt = append(virt, info)
			} else {
				real = append(real, info)
			}
		}
	}
	sort.SliceStable(real, func(i, j int) bool { return real[i].Name < real[j].Name })
	return append(real, virt...)
}

// selectedIfaces returns the network connections the user ticked (one per
// network device). If none of them exists any more, the first real connection
// is used, so a fresh install works without any setup.
func (a *App) selectedIfaces() []ifaceInfo {
	list := localIfaces()
	if len(list) == 0 {
		return nil
	}
	a.mu.Lock()
	want := map[string]bool{}
	for _, ip := range a.st.Config.IPs {
		want[ip] = true
	}
	a.mu.Unlock()
	var out []ifaceInfo
	seen := map[string]bool{}
	for _, i := range list {
		if want[i.IP] && !seen[i.Name] {
			seen[i.Name] = true
			i.Selected = true
			out = append(out, i)
		}
	}
	if len(out) == 0 {
		list[0].Selected = true
		out = list[:1]
	}
	return out
}

// selectedIP is the "main" connection: the one shown in links and hints.
func (a *App) selectedIP() (ifaceInfo, bool) {
	s := a.selectedIfaces()
	if len(s) == 0 {
		return ifaceInfo{}, false
	}
	return s[0], true
}

func isLocalHost(h string) bool {
	ip := net.ParseIP(h)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	addrs, _ := net.InterfaceAddrs()
	for _, ad := range addrs {
		if n, ok := ad.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// wantBuiltinSMB reports whether any image relies on the built-in share.
func (a *App) wantBuiltinSMB() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.st.Config.WinSMB {
		// Windows' own file sharing owns port 445 in this mode.
		return false
	}
	for _, im := range a.st.Images {
		if strings.TrimSpace(im.Share) != "" {
			continue // served by an external server
		}
		switch im.Mode {
		case "wimboot", "winnt32":
			return true
		case "linux":
			// The live system reads its files from this share unless the
			// compatibility hook is in charge (that path downloads the ISO
			// over HTTP instead). Images added before SMBArgs existed still
			// get the casper default when they boot.
			if !im.Hook && !im.UseNFS && (im.SMBArgs != "" || im.Kernel == casperKernel) {
				return true
			}
		}
	}
	return false
}

// wantBuiltinNFS reports whether any image needs the read-only NFS export.
// Debian live-boot images use it automatically; Casper images use it when
// explicitly selected.
func (a *App) wantBuiltinNFS() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.nfsAddr == "off" {
		return false
	}
	for _, im := range a.st.Images {
		if im.Mode == "linux" && im.NFSArgs != "" && (im.UseNFS || im.Kernel != casperKernel) {
			return true
		}
	}
	return false
}

// ---------- start / stop the PXE services (DHCP + TFTP) ----------

func (a *App) startNetboot() (err error) {
	a.nbMu.Lock()
	defer a.nbMu.Unlock()
	var warn []string
	var smbStarted bool
	var bootIPs []string
	var bootFails []string
	attempted := false
	defer func() {
		a.mu.Lock()
		a.running = a.nb != nil
		if attempted {
			a.smbActive = smbStarted
			a.bootIPs = bootIPs
			a.bootFails = bootFails
		}
		switch {
		case err != nil:
			a.lastErr = err.Error()
		case len(warn) > 0:
			a.lastErr = strings.Join(warn, " ")
		default:
			a.lastErr = ""
		}
		a.mu.Unlock()
		a.notify()
	}()
	if a.nb != nil {
		// The network services are already up, but an image added afterwards
		// may need the Windows install share or the NFS export. Start them on
		// demand.
		smbStarted, attempted = a.startSMBLocked(&warn)
		a.startNFSLocked(&warn)
		a.startISCSILocked(&warn)
		return nil
	}
	attempted = true
	a.svcReset("dhcp")
	a.svcReset("tftp")
	ifaces := a.selectedIfaces()
	if len(ifaces) == 0 {
		return errors.New("no network connection with an IPv4 address was found")
	}
	var firstErr error
	var started []io.Closer
	for _, ifc := range ifaces {
		d, e := startDHCP(a, ifc)
		if e != nil {
			reason := "run as Administrator/root and ensure UDP port 67 is available"
			if a.dhcpMode() == dhcpModeServer {
				reason += "; disable any other DHCP server on this network"
			}
			e = fmt.Errorf("could not start the DHCP part on %s (%s): %v", ifc.Name, reason, e)
			warn = append(warn, e.Error())
			bootFails = append(bootFails, e.Error())
			if firstErr == nil {
				firstErr = e
			}
			continue
		}
		t, e := startTFTP(a, ifc)
		if e != nil {
			d.Close()
			e = fmt.Errorf("could not start the TFTP part on %s (run as Administrator/root): %v", ifc.Name, e)
			warn = append(warn, e.Error())
			bootFails = append(bootFails, e.Error())
			if firstErr == nil {
				firstErr = e
			}
			continue
		}
		started = append(started, d, t)
		bootIPs = append(bootIPs, ifc.IP)
		log.Printf("Network boot server started on %s (%s)", ifc.IP, ifc.Name)
	}
	if len(started) > 0 {
		a.nb = started
		if a.smbAddr != "off" && a.wantBuiltinSMB() {
			smbStarted, _ = a.startSMBLocked(&warn)
		}
		a.startNFSLocked(&warn)
		a.startISCSILocked(&warn)
		return nil
	}
	return firstErr
}

// startSMBLocked starts the built-in Windows install share when it is needed
// and not already running. The caller must hold a.nbMu. It reports whether a
// server was started and whether it was attempted at all.
func (a *App) startSMBLocked(warn *[]string) (started, tried bool) {
	a.mu.Lock()
	active := a.smbActive
	a.mu.Unlock()
	if active || a.smbAddr == "off" || !a.wantBuiltinSMB() {
		return false, false
	}
	s, err := startSMBAt(a, a.smbAddr)
	if err != nil {
		a.mu.Lock()
		a.smbPortBusy = true
		a.mu.Unlock()
		if warn != nil {
			*warn = append(*warn, "The Windows install share did not start (port 445 is probably already used by this computer's file sharing; click Free port 445 in the web page, or set an external share for the Windows image): "+err.Error())
		}
		return false, true
	}
	a.mu.Lock()
	a.smbPortBusy = false
	a.mu.Unlock()
	a.svcReset("smb")
	a.nb = append(a.nb, s)
	return true, true
}

// ensureSMB brings the install share up if the server is running and a Windows
// image needs it (for example when an image is added or its share is cleared
// while the server is already on). The NFS export is started at the same time,
// because a Debian-style live image added later needs it too.
func (a *App) ensureSMB() {
	a.nbMu.Lock()
	defer a.nbMu.Unlock()
	if a.nb == nil {
		return
	}
	var warn []string
	started, tried := a.startSMBLocked(&warn)
	a.startNFSLocked(&warn)
	iscsiTried := a.startISCSILocked(&warn)
	if !tried && !iscsiTried && len(warn) == 0 {
		return
	}
	a.mu.Lock()
	if tried {
		a.smbActive = started
	}
	if len(warn) > 0 {
		a.lastErr = strings.Join(warn, " ")
	} else if started && strings.Contains(a.lastErr, "The Windows install share did not start") {
		// The share is up now (usually after Free port 445); drop the stale
		// bind error so the page stops showing it.
		a.lastErr = ""
	}
	a.mu.Unlock()
	a.notify()
}

// startISCSILocked makes registered ISO images available as read-only optical
// LUNs while the network boot server is running. The caller holds nbMu.
func (a *App) startISCSILocked(warn *[]string) bool {
	a.mu.Lock()
	active, addr := a.iscsiActive, a.iscsiAddr
	a.mu.Unlock()
	if len(a.iscsiTargets()) == 0 || addr == "off" {
		if active {
			a.stopISCSILocked()
		}
		return false
	}
	if active {
		return false
	}
	s, err := startISCSI(a, addr)
	if err != nil {
		if warn != nil {
			*warn = append(*warn, "The iSCSI target server did not start: "+err.Error())
		}
		return true
	}
	a.nb = append(a.nb, s)
	a.mu.Lock()
	a.iscsiActive = true
	a.mu.Unlock()
	a.svcReset("iscsi")
	return true
}

// stopISCSILocked removes the iSCSI listener when no targets remain.
// The caller holds nbMu.
func (a *App) stopISCSILocked() {
	for i, c := range a.nb {
		if _, ok := c.(*iscsiListeners); ok {
			_ = c.Close()
			a.nb = append(a.nb[:i], a.nb[i+1:]...)
			break
		}
	}
	a.mu.Lock()
	a.iscsiActive = false
	a.mu.Unlock()
}

// startNFSLocked starts the read-only NFS export when a Linux image needs it.
// The caller must hold a.nbMu.
func (a *App) startNFSLocked(warn *[]string) {
	a.mu.Lock()
	active := a.nfsActive
	a.mu.Unlock()
	if active || a.nfsAddr == "off" || !a.wantBuiltinNFS() {
		return
	}
	s, err := startNFSAt(a, a.nfsAddr, a.nfsMountAddr, a.nfsPmapAddr)
	if err != nil {
		if warn != nil {
			*warn = append(*warn, "The Linux NFS share did not start (ports 111 and 2049 are probably already used by another program): "+err.Error())
		}
		return
	}
	a.nb = append(a.nb, s)
	a.mu.Lock()
	a.nfsActive = true
	a.mu.Unlock()
	a.svcReset("nfs")
}

func (a *App) stopNetboot() {
	a.nbMu.Lock()
	for _, c := range a.nb {
		c.Close()
	}
	a.nb = nil
	a.nbMu.Unlock()
	a.mu.Lock()
	a.running = false
	a.smbActive = false
	a.smbPortBusy = false
	a.nfsActive = false
	a.iscsiActive = false
	a.bootIPs = nil
	a.bootFails = nil
	a.lastErr = ""
	a.mu.Unlock()
	a.notify()
	log.Println("Network boot server stopped")
}

func (a *App) signalShutdown() {
	a.shutdownOnce.Do(func() {
		if a.shutdown != nil {
			close(a.shutdown)
		}
	})
}

func (a *App) setAutoStart(v bool) {
	a.mu.Lock()
	a.st.Config.AutoStart = v
	a.saveLocked()
	a.mu.Unlock()
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

// openUI shows the dashboard. On Windows the page opens in an app window of
// Edge or Chrome (--app: no tabs, no address bar), which behaves like a
// webview built into Bootbeam. As a fallback, the default browser is used.
func openUI(url string) {
	if runtime.GOOS == "windows" {
		args := []string{
			"--app=" + url,
			"--window-size=1200,900",
			// Keep the window clean: its own profile has no extensions,
			// history or sign-in, and no first-run prompts.
			"--no-first-run",
			"--no-default-browser-check",
			"--disable-extensions",
			"--disable-sync",
		}
		if dir, err := os.UserCacheDir(); err == nil {
			args = append(args, "--user-data-dir="+filepath.Join(dir, "Bootbeam", "window"))
		}
		for _, exe := range appWindowBrowsers() {
			if err := startAppWindow(exe, args); err == nil {
				return
			}
		}
	}
	openBrowser(url)
}

// appWindowBrowsers lists installed Chromium browsers that support --app, in
// order of preference.
func appWindowBrowsers() []string {
	var exes []string
	for _, base := range []string{os.Getenv("ProgramFiles(x86)"), os.Getenv("ProgramFiles"), os.Getenv("LOCALAPPDATA")} {
		if base == "" {
			continue
		}
		exes = append(exes,
			filepath.Join(base, `Microsoft\Edge\Application\msedge.exe`),
			filepath.Join(base, `Google\Chrome\Application\chrome.exe`))
	}
	return exes
}

func main() {
	for _, arg := range os.Args[1:] {
		if arg == "-version" || arg == "--version" {
			fmt.Println("Bootbeam", version)
			return
		}
	}
	addr := flag.String("http", ":8080", "address for the web UI and boot files")
	dir := flag.String("data", "pxe-data", "folder for images and settings")
	noBrowser := flag.Bool("no-browser", false, "don't open the web UI automatically")
	smbAddr := flag.String("smb", ":445", "SMB share for Windows installs (:445; use off to disable)")
	nfsAddr := flag.String("nfs", ":2049", "read-only NFS export for Linux live systems (:2049; use off to disable)")
	nfsMountAddr := flag.String("nfsmount", ":20048", "port of the NFS mount service")
	nfsPmapAddr := flag.String("nfsportmap", ":111", "port of the NFS portmapper")
	iscsiAddr := flag.String("iscsi", ":3260", "iSCSI targets for ISO images and virtual disks (:3260; use off to disable)")
	// Internal flags used by the hidden elevated helper Bootbeam starts on
	// Windows when file-sharing operations need administrator rights.
	elevatedHelper := flag.String("elevated-helper", "", "internal: serve the elevated helper using this state file")
	elevatedParent := flag.Int("elevated-parent", 0, "internal: parent Bootbeam process id for the elevated helper")
	flag.Parse()
	if maybeRunElevationHelper(*elevatedHelper != "", *elevatedHelper, *elevatedParent) {
		return
	}

	_, port, err := net.SplitHostPort(*addr)
	if err != nil {
		log.Fatal("bad -http address: ", err)
	}
	a, err := newApp(*dir, port)
	if err != nil {
		log.Fatal(err)
	}
	// Also keep the log in the data folder: the console window is often left
	// behind (or run elevated), and this is the only way to see why a client
	// could not connect.
	if lf, err := os.OpenFile(filepath.Join(*dir, "bootbeam.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		if st, err := lf.Stat(); err == nil && st.Size() > 4<<20 {
			lf.Truncate(0)
			lf.Seek(0, io.SeekStart)
		}
		a.logFile = lf
		log.SetOutput(io.MultiWriter(os.Stderr, lf))
		log.Printf("---- Bootbeam started ----")
	}
	a.smbAddr = *smbAddr
	a.nfsAddr = *nfsAddr
	a.nfsMountAddr = *nfsMountAddr
	a.nfsPmapAddr = *nfsPmapAddr
	a.iscsiAddr = *iscsiAddr
	a.httpAddr = *addr
	go a.ensureIPXE()
	if a.st.Config.AutoStart {
		if err := a.startNetboot(); err != nil {
			log.Println("auto-start failed:", err)
		}
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	local := "http://localhost:" + port + "/"
	fmt.Println("Bootbeam is running")
	fmt.Println("  Open on this computer:     ", local)
	if ifc, ok := a.selectedIP(); ok {
		fmt.Printf("  Open from another device:   http://%s:%s/?token=%s\n", ifc.IP, port, a.st.Config.Token)
	}
	a.startUpdateCheck()
	if !*noBrowser {
		go openUI(local)
	}
	if err := installConsoleCloseHandler(a.signalShutdown, a.shutdownDone); err != nil {
		log.Printf("register console close handler: %v", err)
	}
	srv := &http.Server{Handler: a.routes(), ReadHeaderTimeout: 10 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	signalCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stopSignals()
	var serverErr error
	select {
	case <-a.shutdown:
	case <-signalCtx.Done():
	case serverErr = <-serveErr:
	}

	a.signalShutdown()
	closeAppWindow()
	stopElevationHelper()
	a.stopNetboot()
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("HTTP server graceful shutdown failed: %v", err)
		if closeErr := srv.Close(); closeErr != nil {
			log.Printf("close HTTP server: %v", closeErr)
		}
	}
	close(a.shutdownDone)
	log.Println("Bootbeam stopped")
	if serverErr != nil && !errors.Is(serverErr, http.ErrServerClosed) {
		log.Fatal(serverErr)
	}
}

// renameLegacy rewrites the old product name in saved boot recipes and notes.
// The old spellings are built from pieces so a text search-and-replace of the
// old name cannot rewrite them.
func renameLegacy(s string) string {
	old := "easy" + "pxe"
	if !strings.Contains(strings.ToLower(s), old) {
		return s
	}
	for _, r := range [][2]string{{"easy" + "PXE", "Bootbeam"}, {"Easy" + "PXE", "Bootbeam"}, {"EASY" + "PXE", "BOOTBEAM"}, {old, "bootbeam"}} {
		s = strings.ReplaceAll(s, r[0], r[1])
	}
	return s
}

// imageBase is the file or folder name an image was added from, without the
// extension of an ISO file (a folder name such as "Win10.x64" keeps its dot).
func imageBase(im *Image) string {
	if im.Folder {
		return filepath.Base(im.Path)
	}
	return strings.TrimSuffix(filepath.Base(im.Path), filepath.Ext(im.Path))
}
