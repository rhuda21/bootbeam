package main

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Minimal read-only ISO9660 reader (with Rock Ridge long names), so we can look
// inside an ISO and serve single files out of it over HTTP without mounting.

const isoSector = 2048

type isoEntry struct {
	name  string
	ext   uint32 // first sector (ISO9660)
	size  int64  // ISO9660 size
	dir   bool
	host  string   // folder images: the file or folder on this computer
	u     *udfNode // set for entries that come from the UDF tree
	usize int64    // UDF size
}

func (e isoEntry) length() int64 {
	if e.u != nil {
		return e.usize
	}
	return e.size
}

// fileReader is what we serve files from: seekable for HTTP Range requests.
type fileReader interface {
	io.Reader
	io.Seeker
	io.ReaderAt
}

type isoFS struct {
	f       *os.File
	root    string // folder images: the folder itself (f is nil)
	Label   string
	rootExt uint32
	rootLen uint32
	modTime time.Time
	size    int64
	mu      sync.Mutex
	cache   map[uint32][]isoEntry
	udf     *udfFS // nil if the image has no (readable) UDF tree
}

func openISO(path string) (*isoFS, error) {
	if st, err := os.Stat(path); err == nil && st.IsDir() {
		return openDirTree(path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	iso := &isoFS{f: f, cache: map[uint32][]isoEntry{}}
	if st, err := f.Stat(); err == nil {
		iso.modTime = st.ModTime()
		iso.size = st.Size()
	}
	found := false
	buf := make([]byte, isoSector)
	for sector := 16; sector < 40; sector++ {
		if _, err := f.ReadAt(buf, int64(sector)*isoSector); err != nil || string(buf[1:6]) != "CD001" {
			break
		}
		if buf[0] == 255 {
			break
		}
		if buf[0] == 1 { // primary volume descriptor
			iso.Label = strings.TrimSpace(string(buf[40:72]))
			iso.rootExt = binary.LittleEndian.Uint32(buf[156+2:])
			iso.rootLen = binary.LittleEndian.Uint32(buf[156+10:])
			found = true
			break
		}
	}
	iso.udf, _ = openUDF(f)
	if !found && iso.udf == nil {
		f.Close()
		return nil, errors.New("this doesn't look like a valid ISO9660 or UDF image")
	}
	return iso, nil
}

// rrName reads the Rock Ridge name of a directory record whose system use area
// starts at su, or returns "". A record holds at most 255 bytes, so the rest of
// a long name is in a continuation area elsewhere on the disc (a CE entry).
func (i *isoFS) rrName(rec []byte, su int) string {
	var name []byte
	if su > len(rec) {
		return ""
	}
	area := rec[su:]
	for hops := 0; hops < 8; hops++ { // bounded: a damaged disc could loop
		var next []byte
		for len(area) >= 4 {
			l := int(area[2])
			if l < 4 || l > len(area) {
				break
			}
			e := area[:l]
			area = area[l:]
			switch {
			case e[0] == 'N' && e[1] == 'M' && l > 5 && e[4]&0x6 == 0:
				name = append(name, e[5:]...)
			case e[0] == 'C' && e[1] == 'E' && l >= 28:
				block := binary.LittleEndian.Uint32(e[4:])
				off := binary.LittleEndian.Uint32(e[12:])
				n := binary.LittleEndian.Uint32(e[20:])
				if off >= isoSector || n == 0 || n > isoSector {
					continue
				}
				buf := make([]byte, n)
				if _, err := i.f.ReadAt(buf, int64(block)*isoSector+int64(off)); err == nil {
					next = buf
				}
			}
		}
		if next == nil {
			break
		}
		area = next
	}
	return string(name)
}

func (i *isoFS) readDir(ext, ln uint32) []isoEntry {
	i.mu.Lock()
	if c, ok := i.cache[ext]; ok {
		i.mu.Unlock()
		return c
	}
	i.mu.Unlock()
	if ln == 0 || ln > 64<<20 {
		return nil
	}
	data := make([]byte, ln)
	if _, err := i.f.ReadAt(data, int64(ext)*isoSector); err != nil && err != io.EOF {
		return nil
	}
	var out []isoEntry
	prevMultiExtent := false
	for off := 0; off < len(data); {
		l := int(data[off])
		if l == 0 { // padding to the next sector
			off = (off/isoSector + 1) * isoSector
			continue
		}
		if l < 34 || off+l > len(data) {
			break
		}
		rec := data[off : off+l]
		off += l
		idLen := int(rec[32])
		if 33+idLen > l {
			continue
		}
		id := rec[33 : 33+idLen]
		if idLen == 1 && (id[0] == 0 || id[0] == 1) {
			continue // "." and ".."
		}
		su := 33 + idLen
		if idLen%2 == 0 {
			su++
		}
		name := i.rrName(rec, su)
		if name == "" {
			name = string(id)
			if k := strings.IndexByte(name, ';'); k >= 0 {
				name = name[:k]
			}
			name = strings.TrimSuffix(name, ".")
		}
		extentSize := int64(binary.LittleEndian.Uint32(rec[10:]))
		multiExtent := rec[25]&0x80 != 0
		if len(out) > 0 && prevMultiExtent && out[len(out)-1].name == name {
			out[len(out)-1].size += extentSize
		} else {
			out = append(out, isoEntry{
				name: name,
				ext:  binary.LittleEndian.Uint32(rec[2:]),
				size: extentSize,
				dir:  rec[25]&2 != 0,
			})
		}
		prevMultiExtent = multiExtent
	}
	i.mu.Lock()
	i.cache[ext] = out
	i.mu.Unlock()
	return out
}

// lookup finds a file by path (case-insensitive). The ISO9660 tree is tried
// first; the UDF tree (Windows media) is the fallback.
func (i *isoFS) lookup(p string) (isoEntry, bool) {
	if i.root != "" {
		return i.lookupDir(p)
	}
	if strings.EqualFold(strings.Trim(p, "/"), nixImageName) {
		return i.rawImageEntry(), true
	}
	if e, ok := i.lookupISO(p); ok {
		return e, true
	}
	if i.udf != nil {
		return i.udf.lookup(p)
	}
	return isoEntry{}, false
}

func (i *isoFS) lookupISO(p string) (isoEntry, bool) {
	cur := isoEntry{ext: i.rootExt, size: int64(i.rootLen), dir: true}
	for _, part := range strings.Split(strings.Trim(p, "/"), "/") {
		if part == "" || part == "." {
			continue
		}
		if !cur.dir {
			return isoEntry{}, false
		}
		found := false
		for _, e := range i.readDir(cur.ext, uint32(cur.size)) {
			if strings.EqualFold(e.name, part) {
				cur, found = e, true
				break
			}
		}
		if !found {
			return isoEntry{}, false
		}
	}
	return cur, true
}

func (i *isoFS) reader(e isoEntry) (fileReader, error) {
	if i.root != "" {
		if e.host == "" || e.dir {
			return nil, errors.New("not a file")
		}
		return &hostFile{path: e.host, size: e.size}, nil
	}
	if e.u != nil {
		if i.udf == nil {
			return nil, errors.New("no UDF tree")
		}
		return i.udf.reader(e)
	}
	return io.NewSectionReader(i.f, int64(e.ext)*isoSector, e.size), nil
}

func (i *isoFS) readFile(p string, max int) string {
	e, ok := i.lookup(p)
	if !ok || e.dir {
		return ""
	}
	r, err := i.reader(e)
	if err != nil {
		return ""
	}
	n := int(e.length())
	if n > max {
		n = max
	}
	buf := make([]byte, n)
	m, _ := r.ReadAt(buf, 0)
	return string(buf[:m])
}

func (i *isoFS) list(dir string) []string {
	e, ok := i.lookup(dir)
	if !ok || !e.dir {
		return nil
	}
	var kids []isoEntry
	if i.root != "" {
		kids = dirChildren(e)
	} else if e.u != nil {
		kids = i.udf.readDir(e.u.lbn)
	} else {
		kids = i.readDir(e.ext, uint32(e.size))
	}
	var names []string
	for _, c := range kids {
		names = append(names, c.name)
	}
	sort.Strings(names)
	return names
}

// ---------- distro recognition ----------

// wimFile is one file handed to wimboot: Name is what wimboot sees, Path is
// where it sits inside the ISO.
type wimFile struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type Recipe struct {
	HookOK bool // the compatibility hook can be used for this layout
	Hook   bool // ...and it is needed (the image can't netboot without it)
	// ArchHook marks ArchBang media whose initramfs has no archiso PXE hooks;
	// Bootbeam appends its own hook to mount the live medium over NFS or fetch
	// only the root filesystem image over HTTP.
	ArchHook bool   // mount over NFS or fetch only airootfs.sfs over HTTP
	SuseNFS  bool   // openSUSE Live: Bootbeam's initrd layer mounts the NFS export in place of the RAM download
	DebLoop  bool   // Debian installer DVD: helper reads ISO blocks over HTTP as /dev/nbd0 (installer kernel has no NFS client)
	NixLoop  bool   // NixOS, MX Linux, antiX and Puppy: Bootbeam's initrd layer attaches the ISO from the NFS export as a disk
	PVE      bool   // Proxmox VE: converted initrd, with the ISO as /proxmox.iso from the NFS export or as a second initrd
	UseNFS   bool   // preferred network transport when the recipe offers NFS
	HookArgs string // kernel arguments when the hook is on
	// SMBArgs is the command line for reading the live system from Bootbeam's
	// read-only SMB share instead of copying the ISO into RAM. Tokens:
	// {SMBHOST}, {SMBSHARE}, {SMBUSER}, {SMBPASS}.
	SMBArgs string
	// NFSArgs does the same over the read-only NFS export, for live systems
	// whose initrd has no CIFS support. Tokens: {NFSHOST}, {NFSEXPORT}.
	NFSArgs string
	Wim     []wimFile
	Distro  string
	Mode    string // linux | wimboot | winnt32 | memdisk | sanboot | none
	Kernel  string
	Initrds []string
	Args    string // {ISO} = URL of the whole ISO, {FILES} = URL prefix serving files inside it
	Note    string
}

var releaseRe = regexp.MustCompile(`(\d+)\.\d+`)

// risArch reports the architecture of a Windows 2000/XP/2003 Setup tree
// ("x86", "amd64"), or "" when the tree is not such media.
func risArch(i *isoFS) string {
	if _, ok := i.lookup("amd64/txtsetup.sif"); ok {
		return "amd64"
	}
	if _, ok := i.lookup("i386/txtsetup.sif"); ok {
		return "x86"
	}
	return ""
}

// casperKernel marks Ubuntu/Mint live media (casper is their initrd's live
// system helper).
const casperKernel = "casper/vmlinuz"

// casperSMBArgs boots a casper live system from the read-only SMB share:
// netboot=cifs makes casper mount it and run straight from the squashfs image
// on the server. casper does not parse mount options from the command line,
// so bootbeam.cifsopts is handed to it by the compatibility hook (as NFSOPTS).
const casperSMBArgs = "boot=casper netboot=cifs nfsroot=//{SMBHOST}/{SMBSHARE} ip=dhcp bootbeam.cifsopts=ro,noserverino,user={SMBUSER},password={SMBPASS} rdinit=/bootbeam-init ---"

// casperNFSArgs boots a casper live system from the same read-only NFS export
// used by Debian live-boot. The export root contains the ISO tree.
const casperNFSArgs = "boot=casper netboot=nfs nfsroot={NFSHOST}:{NFSEXPORT} ip=dhcp ---"

// casperHookArgs boots a casper live system through the compatibility hook:
// the hook downloads the whole ISO into RAM and exposes it as /dev/loop7.
// casperHookNote is what the page shows for Ubuntu-family images; it is also
// used to replace the older note ("Loads the ISO into RAM") of images that
// were added before the network-share boot existed.
const casperHookArgs = "boot=casper live-media=/dev/loop7 live-media-timeout=3600 ip=dhcp bootbeam.iso={ISO} rdinit=/bootbeam-init ---"

const casperNote = "Uses NFS by default; you can switch to SMB per image. The live system is read from the network instead of copying the ISO into RAM."

// casperHookNote is the note for releases that casper's netboot=cifs does not
// support (before Ubuntu 20.04 / Mint 20).
const casperHookNote = "Older release. Uses NFS by default; select Copy ISO into RAM for the compatibility hook, or switch to SMB."

// liveNFSArgs boots a Debian-style live system (live-boot) from Bootbeam's
// read-only NFS export. live-boot reads nfsroot= and mounts it with the kernel's
// NFS client, then loop-mounts live/filesystem.squashfs from there, so the
// squashfs is never copied into RAM.
//
// Do not add ip=dhcp: live-boot uses DHCP by itself, and reads ip= as a static
// address (interface:address:netmask...). Clonezilla and GParted Live then look
// for a network card called "dhcp" and never get an address.
const liveNFSArgs = "boot=live components netboot=nfs nfsroot={NFSHOST}:{NFSEXPORT}"

// liveNFSNote is what the page shows for live-boot images.
const liveNFSNote = "Boots straight from Bootbeam's read-only NFS share, so the ISO is not copied into RAM. If the NFS share is off, the squashfs is downloaded into RAM instead."

// openSUSELiveArgs: kiwi-live downloads the ISO with one curl call as soon as
// its RAM disk appears, and nothing in the kiwi hooks asks dracut to bring the
// network up. rd.neednet=1 does that, and the curl options make the download
// wait for the link to come up instead of failing once.
// openSUSENFSArgs keeps kiwi-live's own http trigger (the RAM disk appearing),
// but Bootbeam's extra initrd swaps its script for one that mounts the NFS
// export of the ISO's files instead of downloading the ISO.
const openSUSENFSArgs = "root=live:http://{NFSHOST}/ rd.neednet=1 ip=dhcp bootbeam.nfsroot={NFSHOST}:{NFSEXPORT}"

const openSUSELiveArgs = "root=live:{ISO} rd.neednet=1 ip=dhcp ramdisk_size=4194304 rd.kiwi.live.curl_options=--retry,90,--retry-all-errors,--retry-delay,2"

// openSUSELiveNote explains the one thing people trip over: the whole ISO is
// copied into RAM.
const openSUSELiveNote = "With the NFS share on, openSUSE reads its live system from Bootbeam over NFS, so the ISO is not copied into RAM (Bootbeam adds a small initrd layer for this). With the NFS share off, the whole ISO is downloaded into RAM over HTTP, so give the computer at least 4 GB of memory. Experimental."

// Proxmox VE PXE boot. The ISO's own initrd (/boot/initrd.img, zstd compressed)
// looks for /proxmox.iso inside the initramfs, or for a matching CD-ROM, and
// mounts it to get pve-base.squashfs and pve-installer.squashfs. The documented
// PXE boot therefore hands the kernel the initrd plus the whole ISO as a second
// initrd named proxmox.iso (iPXE puts named initrds into a cpio archive). iPXE
// cannot pass the zstd-compressed initrd together with that extra archive, so
// Bootbeam serves it recompressed as gzip. This is the same layout the
// proxmox-auto-install-assistant --pxe output uses.
//
// The kernel limits the initramfs to half of the memory that is free early in
// boot. That is too little for the ISO on UEFI computers with 6 GB, and for the
// initrd alone with 2 GB; initramfs_options lifts it (older kernels ignore it).
const pveKernelArgs = "ramdisk_size=16777216 rw quiet splash=silent initrd=initrd.img " + pveInitramfsSize

const pveInitramfsSize = "initramfs_options=size=100%"

// pveNFSArgs starts Bootbeam's initrd layer (hook/bootbeam-pve-init) instead of
// the installer's /init. It mounts the NFS export and links the ISO file on it
// to /proxmox.iso, so the ISO is read on demand and not copied into RAM.
const pveNFSArgs = pveKernelArgs + " " + nixNFSArgs + " rdinit=/bootbeam-pve-init"

const proxmoxNote = "With the NFS share on, the Proxmox VE installer reads its ISO from Bootbeam over NFS, so the ISO is not copied into RAM (Bootbeam adds a small initrd layer for this). With the NFS share off, the whole ISO is loaded into RAM, so give the computer at least 6 GB of memory (8 GB with UEFI). BIOS and UEFI without Secure Boot."

// proxmoxCDInfo parses the shell-style /cd-info file on Proxmox VE media.
func proxmoxCDInfo(i *isoFS) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(i.readFile(".cd-info", 4096), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '\'' && v[len(v)-1] == '\'' || v[0] == '"' && v[len(v)-1] == '"') {
			v = v[1 : len(v)-1]
		}
		out[strings.TrimSpace(k)] = v
	}
	return out
}

// isProxmoxVE recognises the Proxmox VE installer ISO from its squashfs
// images and kernel/initrd paths.
func isProxmoxVE(i *isoFS) bool {
	for _, p := range []string{"pve-installer.squashfs", "pve-base.squashfs", "boot/linux26", "boot/initrd.img"} {
		if e, ok := i.lookup(p); !ok || e.dir {
			return false
		}
	}
	return true
}

// isOpenSUSELive recognises an openSUSE live ISO by its volume label, for
// example "openSUSE_Tumbleweed_KDE_Live": the DVD and network installers share
// the same kernel path but need a different recipe.
func isOpenSUSELive(i *isoFS) bool {
	l := strings.ToUpper(i.Label)
	if !strings.HasPrefix(l, "OPENSUSE") {
		return false
	}
	_, hasLiveOS := i.lookup("LiveOS")
	return hasLiveOS || strings.Contains(l, "LIVE")
}

// fedoraNFSArgs boots Fedora Live from Bootbeam's read-only NFS export.
// livenet mounts the export's LiveOS directory itself and dmsquash-live
// loop-mounts squashfs.img straight from it, so nothing is copied into RAM.
const fedoraNFSArgs = "root=live:nfs://{NFSHOST}:{NFSEXPORT}/LiveOS/squashfs.img rd.live.image ip=dhcp"

const fedoraNFSNote = "Boots straight from Bootbeam's read-only NFS share, so the squashfs is not copied into RAM. If the NFS share is off, the ISO is downloaded into RAM instead."

// suseInstallerDistro marks the full openSUSE installation media (Tumbleweed
// and Leap 15 DVDs). They start linuxrc and YaST, not KIWI's live system.
const suseInstallerDistro = "openSUSE installer"

// linuxrc brings up the network itself for a network install= address, and
// reads both its installation system and the packages from there
// (https://en.opensuse.org/SDB:Linuxrc). Its initrd has the network drivers and
// the NFS client, so Bootbeam adds no initrd layer.
const (
	suseInstallerArgs    = "install={FILES} splash=silent"
	suseInstallerNFSArgs = "install=nfs://{NFSHOST}{NFSEXPORT} splash=silent"
)

const suseInstallerNote = "Starts the openSUSE installer (YaST) and installs the packages from this ISO: over Bootbeam's read-only NFS share, or over HTTP when the share is off. The ISO is never downloaded as a whole."

// isSUSEInstaller recognises installation media that carry both the YaST
// installation system and a package repository.
func isSUSEInstaller(i *isoFS) bool {
	for _, p := range []string{"boot/x86_64/loader/linux", "boot/x86_64/loader/initrd", "boot/x86_64/root", "boot/x86_64/common", "repodata"} {
		if _, ok := i.lookup(p); !ok {
			return false
		}
	}
	return true
}

// suseInstallerName reads the product name from .treeinfo, for example
// "openSUSE Tumbleweed", or returns "" when it is not there.
func suseInstallerName(i *isoFS) string {
	for _, l := range strings.Split(i.readFile(".treeinfo", 4096), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok && strings.TrimSpace(k) == "name" {
			if v = strings.TrimSpace(v); v != "" {
				return v + " installer"
			}
		}
	}
	return ""
}

// anacondaNFSArgs boots an Anaconda-based installer (Fedora, RHEL family,
// Silverblue and other ostree installers) straight from Bootbeam's read-only
// NFS export. inst.repo=nfs: makes Anaconda mount the ISO tree at
// /run/install/repo, so it can start its stage2 image (images/install.img) and
// read the install source from there without copying them into RAM.
const anacondaNFSArgs = "inst.repo=nfs:{NFSHOST}:{NFSEXPORT} ip=dhcp"

const anacondaNFSNote = "Boots the installer straight from Bootbeam's read-only NFS share, so the stage2 image is not copied into RAM. If the NFS share is off, the installer reads from the ISO over HTTP."

// archBangNFSArgs boots ArchBang from Bootbeam's read-only NFS export through
// the initrd hook in hook/archbang-nfs. ArchBang's initramfs only has the
// archiso and archiso_loop_mnt hooks, without the PXE network hooks, so the
// hook mounts the export at /run/archiso/bootmnt before archiso looks for it.
// copytoram=n keeps archiso from quietly copying airootfs.sfs into RAM even
// when the machine has plenty of memory. bootbeam.http is a fallback source.
const archBangNFSArgs = "archisobasedir=arch cow_spacesize=4G copytoram=n bootbeam.nfsroot={NFSHOST}:{NFSEXPORT} bootbeam.http={FILES}"

// archBangArgs is the HTTP-only fallback when NFS is off: the hook downloads
// only airootfs.sfs (about 1.3 GB) into RAM, not the whole ISO.
const archBangArgs = "archisobasedir=arch cow_spacesize=4G copytoram=n bootbeam.http={FILES}"

const archBangNote = "Boots straight from Bootbeam's read-only NFS share, so nothing is copied into RAM. If the NFS share is off, only the root filesystem image is downloaded into RAM. ArchBang's initramfs carries virtio-net and a few server network drivers; other network cards are not supported."

// archLinuxNote / archLinuxNFSArgs / archLinuxHTTPArgs are the native archiso
// recipes used by Arch Linux and other archiso-based live media (not
// ArchBang, whose initramfs lacks the archiso PXE hooks). archiso mounts the
// export and loop-mounts airootfs.sfs or airootfs.erofs without copying it;
// copytoram=n disables its automatic copy-to-RAM decision.
const archLinuxNote = "Boots straight from Bootbeam's read-only NFS share when it is running, so only the root filesystem image is read over the network. If the NFS share is off, the root filesystem image is downloaded over HTTP into RAM."

// ip= names the card because the ipconfig in the archiso/Miso initramfs only
// gets a DHCP answer when told which card to use (see misoNFSArgs).
const archLinuxHTTPArgs = "archisobasedir={BASEDIR} archiso_http_srv={FILES} ip=:::::eth0:dhcp net.ifnames=0 checksum=n"

const archLinuxNFSArgs = "archisobasedir={BASEDIR} archiso_nfs_srv={NFSHOST}:{NFSEXPORT} copytoram=n ip=:::::eth0:dhcp net.ifnames=0 checksum=n"

// misoNote / misoNFSArgs / misoHTTPArgs cover Manjaro and other Arch-based live
// images built with the Miso initramfs hooks. miso_pxe_nfs mounts the export
// and miso_pxe_http fetches the .sfs files into RAM; copytoram=n stops the NFS
// path from copying every .sfs file into RAM. net.ifnames=0 keeps the network
// card called eth0: otherwise udev renames it (to ens33 and the like) while the
// initramfs is configuring it. The card is also named in ip=: Manjaro's
// ipconfig only gets a DHCP answer when it is told which card to use (plain
// ip=dhcp ends in "No such device" and a 20 second timeout), and with
// net.ifnames=0 the first card is always eth0.
const misoNote = "Boots straight from Bootbeam's read-only NFS share when it is running, so the live filesystems are not copied into RAM. If the NFS share is off, they are downloaded over HTTP into RAM."

const misoHTTPArgs = "misobasedir={BASEDIR} arch={ARCH} miso_http_srv={FILES} ip=:::::eth0:dhcp net.ifnames=0"

const misoNFSArgs = "misobasedir={BASEDIR} arch={ARCH} copytoram=n miso_nfs_srv={NFSHOST}:{NFSEXPORT} ip=:::::eth0:dhcp net.ifnames=0"

func archArgs(tmpl, basedir, arch string) string {
	r := strings.NewReplacer("{BASEDIR}", basedir, "{ARCH}", arch)
	return r.Replace(tmpl)
}

// archLiveLayout is a bootable Arch-family live tree found inside an ISO.
// basedir and arch are the directory and architecture names its initramfs
// expects in archisobasedir / misobasedir and arch=.
type archLiveLayout struct {
	kernel  string
	initrds []string
	basedir string
	arch    string
}

func lowerNames(names []string) map[string]string {
	m := make(map[string]string, len(names))
	for _, n := range names {
		m[strings.ToLower(n)] = n
	}
	return m
}

// findArchISO looks for an archiso live tree: <basedir>/boot/<arch>/vmlinuz*
// plus matching initramfs, and <basedir>/<arch>/airootfs.{sfs,erofs}. This is
// the layout of Arch Linux, ArchBang and other archiso-based derivatives.
func findArchISO(i *isoFS) (archLiveLayout, bool) {
	for _, base := range i.list("") {
		for _, arch := range i.list(base) {
			_, sfs := i.lookup(base + "/" + arch + "/airootfs.sfs")
			_, erofs := i.lookup(base + "/" + arch + "/airootfs.erofs")
			if !sfs && !erofs {
				continue
			}
			bootDir := base + "/boot/" + arch
			names := i.list(bootDir)
			if len(names) == 0 {
				continue
			}
			lower := lowerNames(names)
			kernel, initrd := "", ""
			if n, ok := lower["vmlinuz-linux"]; ok {
				kernel = n
			} else if n, ok := lower["vmlinuz"]; ok {
				kernel = n
			}
			if kernel == "" {
				for _, n := range names {
					if strings.HasPrefix(strings.ToLower(n), "vmlinuz") {
						kernel = n
						break
					}
				}
			}
			if kernel == "" {
				continue
			}
			suffix := strings.ToLower(strings.TrimPrefix(kernel, "vmlinuz"))
			for _, cand := range []string{"initramfs" + suffix + ".img", "initramfs.img", "initramfs-linux.img"} {
				if n, ok := lower[cand]; ok {
					initrd = n
					break
				}
			}
			if initrd == "" {
				var fallback string
				for _, n := range names {
					ln := strings.ToLower(n)
					if !strings.HasPrefix(ln, "initramfs") || !strings.HasSuffix(ln, ".img") {
						continue
					}
					if strings.Contains(ln, "fallback") {
						if fallback == "" {
							fallback = n
						}
						continue
					}
					initrd = n
					break
				}
				if initrd == "" {
					initrd = fallback
				}
			}
			if initrd == "" {
				continue
			}
			var initrds []string
			for _, n := range []string{"intel-ucode.img", "amd-ucode.img"} {
				if u, ok := lower[n]; ok {
					initrds = append(initrds, bootDir+"/"+u)
				} else if u, ok := lowerNames(i.list(base + "/boot"))[n]; ok {
					initrds = append(initrds, base+"/boot/"+u)
				}
			}
			initrds = append(initrds, bootDir+"/"+initrd)
			return archLiveLayout{
				kernel:  bootDir + "/" + kernel,
				initrds: initrds,
				basedir: base,
				arch:    arch,
			}, true
		}
	}
	return archLiveLayout{}, false
}

// findMisoLive looks for a Miso-based live tree: boot/vmlinuz-* and its
// matching boot/initramfs-*.img plus <basedir>/<arch>/*.sfs (rootfs.sfs,
// desktopfs.sfs, ...). Manjaro uses this layout; so can other Arch derivatives
// built with Miso. No brand name is required.
func findMisoLive(i *isoFS) (archLiveLayout, bool) {
	bootNames := i.list("boot")
	if len(bootNames) == 0 {
		return archLiveLayout{}, false
	}
	lower := lowerNames(bootNames)
	pickKernel := func(arch string) (string, string) {
		la := strings.ToLower(arch)
		if k, ok := lower["vmlinuz-"+la]; ok {
			if ir, ok := lower["initramfs-"+la+".img"]; ok {
				return k, ir
			}
		}
		for _, n := range bootNames {
			ln := strings.ToLower(n)
			if !strings.HasPrefix(ln, "vmlinuz") {
				continue
			}
			suffix := strings.TrimPrefix(ln, "vmlinuz")
			for _, cand := range []string{"initramfs" + suffix + ".img", "initramfs-" + la + ".img"} {
				if ir, ok := lower[cand]; ok {
					return n, ir
				}
			}
		}
		return "", ""
	}
	for _, base := range i.list("") {
		for _, arch := range i.list(base) {
			found := false
			for _, sf := range []string{"rootfs.sfs", "desktopfs.sfs", "mhwdfs.sfs", "livefs.sfs"} {
				if _, ok := i.lookup(base + "/" + arch + "/" + sf); ok {
					found = true
					break
				}
			}
			if !found {
				continue
			}
			kernel, initrd := pickKernel(arch)
			if kernel == "" {
				continue
			}
			var initrds []string
			for _, names := range [][]string{
				{"amd_ucode.img", "amd-ucode.img"},
				{"intel_ucode.img", "intel-ucode.img"},
			} {
				for _, n := range names {
					if u, ok := lower[n]; ok {
						initrds = append(initrds, "boot/"+u)
						break
					}
				}
			}
			initrds = append(initrds, "boot/"+initrd)
			return archLiveLayout{
				kernel:  "boot/" + kernel,
				initrds: initrds,
				basedir: base,
				arch:    arch,
			}, true
		}
	}
	return archLiveLayout{}, false
}

// isArchBang reports whether an Arch-family ISO is ArchBang rather than the
// official Arch Linux ISO. ArchBang's initramfs lacks the archiso PXE hooks.
func isArchBang(i *isoFS) bool {
	if strings.HasPrefix(strings.ToUpper(i.Label), "ARCHBANG") {
		return true
	}
	for _, n := range i.list("loader/entries") {
		if strings.Contains(strings.ToLower(n), "archbang") {
			return true
		}
	}
	return false
}

// releaseMajor pulls the major version out of a ".disk/info" line such as
// "Ubuntu 18.04.6 LTS" or "Linux Mint 19.3" (0 = unknown).
func releaseMajor(info string) int {
	if m := releaseRe.FindStringSubmatch(info); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

func detect(i *isoFS, fallback string) (string, Recipe) {
	name := strings.TrimSpace(strings.SplitN(i.readFile(".disk/info", 512), "\n", 2)[0])
	major := releaseMajor(name)
	if k := strings.Index(name, " - "); k > 0 {
		name = name[:k]
	}
	if name == "" {
		name = i.Label
	}
	if name == "" {
		name = fallback
	}

	has := func(p string) bool { _, ok := i.lookup(p); return ok }
	pick := func(paths ...string) string {
		for _, p := range paths {
			if has(p) {
				return p
			}
		}
		return ""
	}
	prefix := func(dir, pre string) string {
		for _, n := range i.list(dir) {
			if strings.HasPrefix(strings.ToLower(n), pre) {
				return dir + "/" + n
			}
		}
		return ""
	}
	mk := func(distro, kernel string, initrds []string, args, note string) Recipe {
		var ir []string
		for _, x := range initrds {
			if x != "" {
				ir = append(ir, x)
			}
		}
		if kernel == "" || len(ir) == 0 {
			return Recipe{Distro: distro, Mode: "none", Note: "Couldn't find the kernel/initrd inside this ISO."}
		}
		return Recipe{Distro: distro, Mode: "linux", Kernel: kernel, Initrds: ir, Args: args, Note: note}
	}

	archLayout, hasArchISO := findArchISO(i)
	misoLayout, hasMisoLive := findMisoLive(i)

	switch {
	case has("sources/boot.wim"):
		// Windows install media / WinPE: boot.wim is started by wimboot. bootmgr,
		// BCD and boot.sdi are passed along when present (wimboot can also build
		// what is missing from the WIM, and patches the BCD for UEFI).
		// The DVD label means nothing to people; read the real product name
		// (for example "Windows 10 x64 Version 1809") from the media.
		if n := windowsName(i); n != "" {
			name = n
		}
		var wim []wimFile
		for _, c := range []wimFile{{"bootmgr", "bootmgr"}, {"BCD", "boot/bcd"}, {"boot.sdi", "boot/boot.sdi"}, {"boot.wim", "sources/boot.wim"}} {
			if has(c.Path) {
				wim = append(wim, c)
			}
		}
		return name, Recipe{Distro: "Windows", Mode: "wimboot", Wim: wim, Note: wimbootNote}

	case has("nix-store.squashfs"):
		nx, ok := findNixOS(i)
		if !ok {
			return name, Recipe{Distro: "NixOS", Mode: "none", Note: "Couldn't read the kernel and initrd entries from this NixOS ISO's grub.cfg."}
		}
		rc := mk("NixOS", nx.kernel, []string{nx.initrd}, nx.args, nixOSNote)
		if rc.Mode == "linux" {
			rc.NixLoop = true
			rc.NFSArgs = nx.args + " " + nixNFSArgs
			rc.UseNFS = true
		}
		return name, rc

	case isProxmoxVE(i):
		info := proxmoxCDInfo(i)
		product, release, arch := info["PRODUCTLONG"], info["RELEASE"], info["ARCH"]
		if product == "" {
			product = "Proxmox VE"
		}
		name = product
		if release != "" {
			name += " " + release
		}
		if arch != "" && arch != "amd64" {
			return name, Recipe{Distro: "Proxmox VE", Mode: "none", Note: "Proxmox VE installer media are supported for amd64 only."}
		}
		return name, Recipe{
			Distro: "Proxmox VE", Mode: "linux", Kernel: "boot/linux26",
			Initrds: []string{"boot/initrd.img"}, Args: pveKernelArgs,
			PVE: true, NFSArgs: pveNFSArgs, UseNFS: true, Note: proxmoxNote,
		}

	case has(mxLinux) && has(mxKernel):
		if n := mxName(i); n != "" {
			name = n
		}
		args := mxArgs(i.readFile("boot/grub/grub.cfg", 1<<20))
		rc := mk(mxDistro, mxKernel, []string{pick(mxInitrd)}, args, mxNote)
		if rc.Mode == "linux" {
			rc.NixLoop = true
			rc.NFSArgs = args + " " + nixNFSArgs
			rc.UseNFS = true
		}
		return name, rc

	case has(slaxKernel) && has(slaxInitrd):
		return "Slax", mk(slaxDistro, slaxKernel, []string{slaxInitrd}, slaxArgs, slaxNote)

	case has("vmlinuz") && has("initrd.gz") && puppyFile(i, puppySFS) != "":
		if n := puppyName(i); n != "" {
			name = n
		}
		if puppyFile(i, puppyDrivers) == "" {
			return name, Recipe{Distro: puppyDistro, Mode: "none", Note: "This Puppy Linux ISO has no driver file (zdrv_*.sfs), so Bootbeam cannot give it a network connection."}
		}
		rc := mk(puppyDistro, "vmlinuz", []string{pick("ucode.cpio"), "initrd.gz"}, puppyArgs, puppyNote)
		rc.NixLoop = true
		rc.NFSArgs = puppyArgs + " " + nixNFSArgs + " bootbeam.dns=${net0/dns}"
		rc.UseNFS = true
		return name, rc

	case has("casper/vmlinuz"):
		rc := mk("Ubuntu / Mint", "casper/vmlinuz",
			[]string{pick("casper/initrd", "casper/initrd.lz", "casper/initrd.gz")},
			"boot=casper netboot=url url={ISO} ip=dhcp ---",
			casperNote)
		if rc.Mode == "linux" {
			rc.HookOK = true
			rc.HookArgs = casperHookArgs
			rc.NFSArgs = casperNFSArgs
			rc.UseNFS = true
			// casper can mount a CIFS share itself (netboot=cifs), so the
			// live system is read from Bootbeam's read-only share instead of
			// being copied into RAM. casper does not parse extra mount
			// options from the command line, so the hook passes them along
			// (NFSOPTS, which casper uses for the cifs mount).
			rc.SMBArgs = casperSMBArgs
			if major > 0 && major < 20 { // this release was never tested with netboot=cifs
				rc.Note = casperHookNote
			}
		}
		return name, rc

	case has("live/filesystem.squashfs"):
		rc := mk("Debian Live / Kali", prefix("live", "vmlinuz"),
			[]string{prefix("live", "initrd")},
			"boot=live components fetch={FILES}live/filesystem.squashfs",
			liveNFSNote)
		// live-boot can read the live system over NFS (it has the kernel's NFS
		// client and klibc's nfsmount), but not over SMB: its initrd ships no
		// mount.cifs and no cifs module. Bootbeam's NFS export is used when it
		// is running; otherwise the fetch= line above downloads into RAM.
		if rc.Mode == "linux" {
			rc.NFSArgs = liveNFSArgs
		}
		return name, rc

	case isOpenSUSELive(i) && has("boot/x86_64/loader/linux") && has("boot/x86_64/loader/initrd"):
		// openSUSE live ISOs use KIWI's kiwi-live dracut module. Its documented
		// network boot is root=live:<http, https, ftp or dolly url> with ip=dhcp
		// (https://osinside.github.io/kiwi/example_use_cases/network_live_iso_boot.html):
		// the ISO is downloaded into a RAM disk. There is no NFS or SMB mode.
		// rd.kiwi.live.pxe is left out: it selects the AoE mode, and with it a
		// test ended in "Failed to mount live ISO device" with an empty RAM disk.
		rc := mk("openSUSE Live", "boot/x86_64/loader/linux",
			[]string{"boot/x86_64/loader/initrd"},
			openSUSELiveArgs,
			openSUSELiveNote)
		if rc.Mode == "linux" {
			rc.SuseNFS = true
			rc.NFSArgs = openSUSENFSArgs
			rc.UseNFS = true
		}
		return name, rc

	case isSUSEInstaller(i):
		if n := suseInstallerName(i); n != "" {
			name = n
		}
		rc := mk(suseInstallerDistro, "boot/x86_64/loader/linux",
			[]string{"boot/x86_64/loader/initrd"},
			suseInstallerArgs,
			suseInstallerNote)
		rc.NFSArgs = suseInstallerNFSArgs
		rc.UseNFS = true
		return name, rc

	case isAlpine(i):
		if al, ok := findAlpine(i); ok {
			if al.version != "" {
				name = "Alpine Linux " + al.version
			} else {
				name = "Alpine Linux"
			}
			if al.flavor != "lts" {
				name += " (" + al.flavor + ")"
			}
			return name, mk("Alpine Linux", al.kernel, []string{al.initrd}, al.args(), alpineNote)
		}
		return name, Recipe{Distro: "Alpine Linux", Mode: "none", Note: "Couldn't find the kernel, initramfs and modloop inside this Alpine ISO."}

	case has("images/pxeboot/vmlinuz"):
		if has("LiveOS") {
			rc := mk("Fedora Live", "images/pxeboot/vmlinuz",
				[]string{"images/pxeboot/initrd.img"},
				"root=live:{ISO} rd.live.image ip=dhcp",
				fedoraNFSNote)
			if rc.Mode == "linux" {
				rc.NFSArgs = fedoraNFSArgs
				rc.UseNFS = true
			}
			return name, rc
		}
		rc := mk("Fedora / RHEL family installer", "images/pxeboot/vmlinuz",
			[]string{"images/pxeboot/initrd.img"},
			"inst.repo={FILES} ip=dhcp",
			anacondaNFSNote)
		if rc.Mode == "linux" {
			rc.NFSArgs = anacondaNFSArgs
			rc.UseNFS = true
		}
		return name, rc

	case has("boot/x86_64/loader/linux") && has("LiveOS"):
		rc := mk("Fedora Live", "boot/x86_64/loader/linux",
			[]string{"boot/x86_64/loader/initrd"},
			"root=live:{ISO} rd.live.image ip=dhcp",
			fedoraNFSNote)
		if rc.Mode == "linux" {
			rc.NFSArgs = fedoraNFSArgs
			rc.UseNFS = true
		}
		return name, rc

	case hasMisoLive:
		rc := mk("Arch-based live (Miso)", misoLayout.kernel, misoLayout.initrds,
			archArgs(misoHTTPArgs, misoLayout.basedir, misoLayout.arch),
			misoNote)
		if rc.Mode == "linux" {
			rc.NFSArgs = archArgs(misoNFSArgs, misoLayout.basedir, misoLayout.arch)
			rc.UseNFS = true
		}
		return name, rc

	case hasArchISO:
		if isArchBang(i) && archLayout.basedir == "arch" && archLayout.arch == "x86_64" {
			rc := mk("ArchBang", archLayout.kernel,
				archLayout.initrds, archBangArgs, archBangNote)
			if rc.Mode == "linux" {
				rc.ArchHook = true
				rc.NFSArgs = archBangNFSArgs
				rc.UseNFS = true
			}
			return name, rc
		}
		rc := mk("Arch Linux", archLayout.kernel, archLayout.initrds,
			archArgs(archLinuxHTTPArgs, archLayout.basedir, archLayout.arch),
			archLinuxNote)
		if rc.Mode == "linux" {
			rc.NFSArgs = archArgs(archLinuxNFSArgs, archLayout.basedir, archLayout.arch)
			rc.UseNFS = true
		}
		return name, rc

	case has("install.amd/vmlinuz") || has("install/vmlinuz") || has("install.386/vmlinuz") || has("install.a64/vmlinuz"):
		if di, ok := findDebianDVD(i); ok {
			if di.arch != "amd64" {
				return name, Recipe{Distro: "Debian installer", Mode: "none",
					Note: "Debian installer discs are supported for amd64 only."}
			}
			rc := mk("Debian installer", di.kernel, []string{di.initrd}, "", debDVDNote)
			if rc.Mode == "linux" {
				rc.DebLoop = true
				rc.Args = debLoopArgs
			}
			return name, rc
		}
		return name, Recipe{Distro: "Debian installer", Mode: "none",
			Note: "Debian installer ISOs can't be network-booted directly. Use a Debian Live ISO instead."}
	case has("i386/txtsetup.sif") || has("amd64/txtsetup.sif"):
		// Windows 2000/XP/2003 (RIS-era) Setup media have no Windows PE and a
		// no-emulation El Torito catalog neither sanboot nor the firmware can
		// attach. Bootbeam starts the Windows PE of another installer image and
		// runs this media's own winnt32.exe from the share, so Setup copies the
		// files to the hard disk and nothing is loaded into RAM.
		//
		// Their volume labels are MSDN codes such as GRTMPVOL_EN, so the file
		// name says more about which media this is.
		if fallback != "" {
			name = fallback
		}
		return name, Recipe{Distro: "Windows 2000 / XP / 2003", Mode: "winnt32", Note: winnt32Note}
	}

	return name, Recipe{Distro: "Unrecognized", Mode: "sanboot",
		Note: "Unrecognized image. Added as experimental: it may not boot over the network. If attaching the ISO directly fails, turn on Load ISO into RAM in the image settings (BIOS only)."}
}

// ---------- Alpine Linux ----------

// Alpine's standard, extended and virt ISOs share one layout: boot/vmlinuz-<flavor>,
// boot/initramfs-<flavor>, boot/modloop-<flavor> (the kernel modules as a
// squashfs) and an apks/<arch>/ package repository. Alpine's network boot
// (https://wiki.alpinelinux.org/wiki/PXE_boot) is the kernel and initramfs plus
// ip=dhcp, modloop=<url> and alpine_repo=<url>. The system then runs from RAM
// (diskless mode). Its initramfs has no NFS or SMB mount for the install medium.
const alpineNote = "Alpine runs from RAM (allow at least 1 GB, 2 GB is comfortable): the kernel and initramfs come from Bootbeam, and the kernel modules (modloop, about 300 MB) and packages are downloaded over HTTP from inside the ISO. Network cards: the ISO's initramfs only carries virtio-net, so this boots in QEMU/KVM, Proxmox and VirtualBox with a virtio adapter, but not in VMware or on most real hardware yet. There is no NFS or SMB mode."

var alpineVersionRE = regexp.MustCompile(`\d+\.\d+(\.\d+)?`)

type alpineLayout struct {
	version, flavor, arch string
	kernel, initrd        string
	modloop               string
}

// args builds the kernel arguments; {FILES} is filled in when the image boots.
func (l alpineLayout) args() string {
	return "ip=dhcp modules=loop,squashfs alpine_repo={FILES}apks modloop={FILES}" + l.modloop
}

func isAlpine(i *isoFS) bool {
	_, ok := i.lookup(".alpine-release")
	return ok
}

func findAlpine(i *isoFS) (alpineLayout, bool) {
	var l alpineLayout
	// The file is one short line; pull the version number out of it.
	l.version = alpineVersionRE.FindString(strings.SplitN(i.readFile(".alpine-release", 64), "\n", 2)[0])
	// Prefer the lts flavor, then any other that has all three files.
	var flavors []string
	for _, n := range i.list("boot") {
		if strings.HasPrefix(n, "vmlinuz-") {
			flavors = append(flavors, strings.TrimPrefix(n, "vmlinuz-"))
		}
	}
	sort.SliceStable(flavors, func(a, b int) bool { return flavors[a] == "lts" && flavors[b] != "lts" })
	for _, f := range flavors {
		k, in, m := "boot/vmlinuz-"+f, "boot/initramfs-"+f, "boot/modloop-"+f
		_, ok1 := i.lookup(k)
		_, ok2 := i.lookup(in)
		_, ok3 := i.lookup(m)
		if ok1 && ok2 && ok3 {
			l.flavor, l.kernel, l.initrd, l.modloop = f, k, in, m
			break
		}
	}
	if l.kernel == "" {
		return l, false
	}
	for _, n := range i.list("apks") {
		if _, ok := i.lookup("apks/" + n + "/APKINDEX.tar.gz"); ok {
			l.arch = n
			break
		}
	}
	return l, l.arch != ""
}
