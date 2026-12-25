package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"hash/fnv"
	"io"
	"log"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
)

// A read-only NFSv3 server.
//
// Some live systems can only read their filesystem over NFS: Debian live-boot
// (Debian Live, Kali, Bunsenlabs, MX) ships an initrd with the NFS client and
// klibc's nfsmount, but no CIFS helper, so "netboot=cifs" is not available
// there. This server exports the same ISO tree the SMB share does, under the
// same image IDs, so such a live system boots from the network instead of
// downloading its squashfs into RAM.
//
// Three RPC programs are answered:
//
//	100000 portmapper (111)  - tells the kernel which port the mount service uses
//	100005 mount      (20048) - turns "/<image id>" into a file handle
//	100003 NFSv3      (2049) - the file reads themselves
//
// Everything is read-only: the ISO is opened by the same isoFS the HTTP and SMB
// sides use, so nothing is extracted or copied.
const (
	rpcProgPortmap = 100000
	rpcProgMount   = 100005
	rpcProgNFS     = 100003

	rpcAuthSys = 1

	nfs3OK           = 0
	nfs3ErrNoEnt     = 2
	nfs3ErrIO        = 5
	nfs3ErrAcces     = 13
	nfs3ErrNotDir    = 20
	nfs3ErrInval     = 22
	nfs3ErrROFS      = 30
	nfs3ErrNameLong  = 63
	nfs3ErrStale     = 70
	nfs3ErrBadHandle = 10001

	nfs3AccessRead    = 0x001
	nfs3AccessLookup  = 0x002
	nfs3AccessExecute = 0x020

	// nfs3FHSmax is the largest file handle NFSv3 allows.
	nfs3FHSmax = 64

	// nfs3MaxRead caps one READ reply so a TCP answer stays reasonable.
	nfs3MaxRead = 1 << 20
	// nfs3MaxUDP keeps a UDP answer inside one datagram.
	nfs3MaxUDP = 32 << 10
)

// nfsServer holds the bound sockets. One server serves every image, the same
// way the built-in SMB share does.
type nfsServer struct {
	a         *App
	nfsPort   uint32
	mountPort uint32
	closers   []io.Closer
	conns     map[net.Conn]bool
	long      map[uint64]string // paths too long for a file handle, by hash
	indexed   map[string]bool   // images whose long paths are all in long
	mu        sync.Mutex
	once      sync.Once
}

// startNFSAt starts the NFSv3 server. Empty addresses mean the standard ports.
func startNFSAt(a *App, nfsAddr, mountAddr, pmapAddr string) (*nfsServer, error) {
	if nfsAddr == "" {
		nfsAddr = ":2049"
	}
	if mountAddr == "" {
		mountAddr = ":20048"
	}
	if pmapAddr == "" {
		pmapAddr = ":111"
	}
	s := &nfsServer{a: a, conns: map[net.Conn]bool{}}
	closeAll := func() {
		for _, c := range s.closers {
			c.Close()
		}
	}

	udpNFS, err := net.ListenPacket("udp4", nfsAddr)
	if err != nil {
		return nil, err
	}
	s.closers = append(s.closers, udpNFS)
	s.nfsPort = uint32(udpNFS.LocalAddr().(*net.UDPAddr).Port)
	tcpNFS, err := net.Listen("tcp4", nfsAddr)
	if err != nil {
		closeAll()
		return nil, err
	}
	s.closers = append(s.closers, tcpNFS)

	udpMount, err := net.ListenPacket("udp4", mountAddr)
	if err != nil {
		closeAll()
		return nil, err
	}
	s.closers = append(s.closers, udpMount)
	s.mountPort = uint32(udpMount.LocalAddr().(*net.UDPAddr).Port)
	tcpMount, err := net.Listen("tcp4", mountAddr)
	if err != nil {
		closeAll()
		return nil, err
	}
	s.closers = append(s.closers, tcpMount)

	udpPmap, err := net.ListenPacket("udp4", pmapAddr)
	if err != nil {
		closeAll()
		return nil, err
	}
	s.closers = append(s.closers, udpPmap)
	tcpPmap, err := net.Listen("tcp4", pmapAddr)
	if err != nil {
		closeAll()
		return nil, err
	}
	s.closers = append(s.closers, tcpPmap)

	go s.serveUDP(udpNFS)
	go s.serveTCP(tcpNFS)
	go s.serveUDP(udpMount)
	go s.serveTCP(tcpMount)
	go s.serveUDP(udpPmap)
	go s.serveTCP(tcpPmap)
	log.Printf("Linux live share (NFS) listening on %s (mountd %d, portmapper %d)", udpNFS.LocalAddr(), s.mountPort, tcpPmap.Addr().(*net.TCPAddr).Port)
	return s, nil
}

func (s *nfsServer) Close() error {
	s.once.Do(func() {
		for _, c := range s.closers {
			c.Close()
		}
		s.mu.Lock()
		for c := range s.conns {
			c.Close()
		}
		s.mu.Unlock()
	})
	return nil
}

func (s *nfsServer) serveUDP(pc net.PacketConn) {
	buf := make([]byte, 65536)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		ip := ""
		if ua, ok := from.(*net.UDPAddr); ok {
			ip = ua.IP.String()
		}
		reply, ok := s.call(append([]byte(nil), buf[:n]...), ip, nfs3MaxUDP)
		if !ok || reply == nil || len(reply) > 65000 {
			continue
		}
		pc.WriteTo(reply, from)
	}
}

func (s *nfsServer) serveTCP(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[c] = true
		s.mu.Unlock()
		s.a.svcSession("nfs", 1)
		go s.handleTCP(c)
	}
}

func (s *nfsServer) handleTCP(c net.Conn) {
	defer s.a.svcSession("nfs", -1)
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
		c.Close()
	}()
	ip := ""
	if ta, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		ip = ta.IP.String()
	}
	r := bufio.NewReaderSize(c, 128<<10)
	for {
		msg, err := readNFSRecord(r)
		if err != nil {
			return
		}
		reply, ok := s.call(msg, ip, nfs3MaxRead)
		if !ok || reply == nil {
			continue
		}
		if err := writeNFSRecord(c, reply); err != nil {
			return
		}
	}
}

// readNFSRecord collects one RPC message from a TCP stream (record marking).
func readNFSRecord(r *bufio.Reader) ([]byte, error) {
	var msg []byte
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return nil, err
		}
		v := binary.BigEndian.Uint32(hdr[:])
		n := int(v & 0x7fffffff)
		if n < 0 || n > 8<<20 {
			return nil, errors.New("NFS: oversized fragment")
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		msg = append(msg, buf...)
		if v&0x80000000 != 0 {
			return msg, nil
		}
	}
}

func writeNFSRecord(w io.Writer, msg []byte) error {
	// One write for header and body: klibc's nfsmount reads the whole reply
	// with a single read(), and a split write lets it see only the 4-byte
	// record marker first ("short read: 4 < 28").
	buf := make([]byte, 4+len(msg))
	binary.BigEndian.PutUint32(buf, 0x80000000|uint32(len(msg)))
	copy(buf[4:], msg)
	_, err := w.Write(buf)
	return err
}

// ---------- XDR ----------

type xdr struct{ b []byte }

func (x *xdr) u32(v uint32) *xdr {
	x.b = append(x.b, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
	return x
}

func (x *xdr) u64(v uint64) *xdr {
	x.u32(uint32(v >> 32))
	return x.u32(uint32(v))
}

func (x *xdr) bool(v bool) *xdr {
	if v {
		return x.u32(1)
	}
	return x.u32(0)
}

// raw appends fixed-size data and pads it to a four-byte boundary.
func (x *xdr) raw(p []byte) *xdr {
	x.b = append(x.b, p...)
	for len(x.b)%4 != 0 {
		x.b = append(x.b, 0)
	}
	return x
}

// opaque appends variable-size data (length, data, padding).
func (x *xdr) opaque(p []byte) *xdr {
	x.u32(uint32(len(p)))
	return x.raw(p)
}

func (x *xdr) str(sv string) *xdr { return x.opaque([]byte(sv)) }

type xdrIn struct {
	b   []byte
	off int
	bad bool
}

func (r *xdrIn) u32() uint32 {
	if r.bad || r.off+4 > len(r.b) {
		r.bad = true
		return 0
	}
	v := binary.BigEndian.Uint32(r.b[r.off:])
	r.off += 4
	return v
}

func (r *xdrIn) u64() uint64 {
	hi := r.u32()
	return uint64(hi)<<32 | uint64(r.u32())
}

func (r *xdrIn) opaque() []byte {
	n := int(r.u32())
	if r.bad || n < 0 || r.off+n > len(r.b) {
		r.bad = true
		return nil
	}
	p := r.b[r.off : r.off+n]
	r.off += (n + 3) &^ 3
	if r.off > len(r.b) {
		r.bad = true
	}
	return p
}

func (r *xdrIn) skip(n int) {
	if r.off+n > len(r.b) {
		r.bad = true
		return
	}
	r.off += n
}

// ---------- RPC envelope ----------

func rpcReply(xid uint32, accept uint32, rest []byte) []byte {
	b := make([]byte, 0, 24+len(rest))
	b = append(b, byte(xid>>24), byte(xid>>16), byte(xid>>8), byte(xid))
	b = append(b, 0, 0, 0, 1) // MSG_REPLY
	b = append(b, 0, 0, 0, 0) // MSG_ACCEPTED
	b = append(b, 0, 0, 0, 0) // AUTH_NULL verifier
	b = append(b, 0, 0, 0, 0) // verifier length
	b = append(b,
		byte(accept>>24), byte(accept>>16), byte(accept>>8), byte(accept))
	return append(b, rest...)
}

// call answers one RPC message. The reply is nil when the message must be
// dropped (a reply, even an empty one, is always sent otherwise).
func (s *nfsServer) call(msg []byte, peer string, max int) ([]byte, bool) {
	in := &xdrIn{b: msg}
	xid := in.u32()
	if in.bad || in.u32() != 0 { // MSG_CALL
		return nil, false
	}
	if in.u32() != 2 { // RPC version
		return nil, false
	}
	prog, vers, proc := in.u32(), in.u32(), in.u32()
	skipAuth(in) // credentials
	skipAuth(in) // verifier
	if in.bad {
		return nil, false
	}
	var body []byte
	var handled bool
	switch prog {
	case rpcProgPortmap:
		if vers != 2 {
			return rpcReply(xid, 2, new(xdr).u32(2).u32(2).b), true // PROG_MISMATCH
		}
		body, handled = s.portmapCall(proc, in)
	case rpcProgMount:
		if vers < 1 || vers > 3 {
			return rpcReply(xid, 2, new(xdr).u32(1).u32(3).b), true
		}
		body, handled = s.mountCall(vers, proc, in, peer)
	case rpcProgNFS:
		if vers != 3 {
			return rpcReply(xid, 2, new(xdr).u32(3).u32(3).b), true
		}
		body, handled = s.nfsCall(proc, in, peer, max)
		body = nfsFailure(proc, body)
	default:
		s.a.svcError("nfs", peer, "", "unsupported RPC program")
		return rpcReply(xid, 1, nil), true // PROG_UNAVAIL
	}
	if !handled {
		s.a.svcError("nfs", peer, "", "unsupported NFS procedure")
		return rpcReply(xid, 3, nil), true // PROC_UNAVAIL
	}
	return rpcReply(xid, 0, body), true
}

// skipAuth consumes one opaque auth structure (flavor + body).
func skipAuth(in *xdrIn) {
	in.u32()
	in.opaque()
}

// ---------- portmap (program 100000) ----------

func (s *nfsServer) portmapCall(proc uint32, in *xdrIn) ([]byte, bool) {
	switch proc {
	case 0: // NULL
		return []byte{}, true
	case 1, 2: // SET, UNSET: always succeed, we only advertise fixed ports
		return new(xdr).bool(true).b, true
	case 3: // GETPORT
		prog, vers, prot := in.u32(), in.u32(), in.u32()
		_ = in.u32() // the caller's own port is not used
		if in.bad {
			return nil, false
		}
		return new(xdr).u32(s.mapPort(prog, vers, prot)).b, true
	case 4: // DUMP: an empty mapping list
		return new(xdr).bool(false).b, true
	}
	return nil, false
}

func (s *nfsServer) mapPort(prog, vers, prot uint32) uint32 {
	switch prog {
	case rpcProgNFS:
		if vers == 3 {
			return s.nfsPort
		}
	case rpcProgMount:
		if vers >= 1 && vers <= 3 {
			return s.mountPort
		}
	}
	return 0
}

// ---------- mount (program 100005) ----------

func (s *nfsServer) mountCall(vers, proc uint32, in *xdrIn, peer string) ([]byte, bool) {
	switch proc {
	case 0: // NULL
		return []byte{}, true
	case 1: // MNT
		dir := string(in.opaque())
		if in.bad {
			return new(xdr).u32(nfs3ErrInval).b, true
		}
		if vers >= 3 && dir != "" && strings.Trim(dir, "/") == "" {
			s.a.svcRequest("nfs", peer, "mount "+dir)
			return new(xdr).u32(0).opaque([]byte(nfsRootFH)).u32(1).u32(rpcAuthSys).b, true
		}
		im, sub, ok := s.exportImage(dir)
		if !ok {
			s.a.svcError("nfs", peer, "mount "+dir, "no such export")
			return new(xdr).u32(nfs3ErrNoEnt).b, true
		}
		fh := s.makeFH(im.ID, sub)
		if fh == nil {
			return new(xdr).u32(nfs3ErrNameLong).b, true
		}
		x := new(xdr).u32(0)
		if vers >= 3 {
			x.opaque(fh)
		} else {
			// The older mount protocol uses a fixed 32-byte handle.
			old := make([]byte, 32)
			copy(old, fh)
			x.raw(old)
		}
		x.u32(1).u32(rpcAuthSys) // one auth flavour: AUTH_SYS
		log.Printf("NFS: %s mounted %s", peer, dir)
		s.a.svcRequest("nfs", peer, "mount "+dir)
		s.a.touch(peer, "", "", "Reading the live system from the network", im.ID)
		return x.b, true
	case 2: // DUMP
		return new(xdr).bool(false).b, true
	case 3, 4: // UMNT, UMNTALL
		return []byte{}, true
	case 5: // EXPORT
		x := new(xdr).bool(true)
		for _, id := range s.exportIDs() {
			x.str("/" + id)
			x.u32(0) // no group restrictions
		}
		x.bool(false)
		return x.b, true
	}
	return nil, false
}

// exportImage maps an export path ("/<image id>" or a subdirectory below it,
// such as "/<image id>/LiveOS") to an image and the file handle path. NFS
// clients such as Fedora's nfs_fetch_url mount the directory that contains
// the file they fetch and then open the file relative to that mount.
func (s *nfsServer) exportImage(dir string) (*Image, string, bool) {
	p := strings.Trim(strings.ReplaceAll(dir, "\\", "/"), "/")
	if p == "" {
		return nil, "", false
	}
	id, sub := p, ""
	if i := strings.IndexByte(p, '/'); i >= 0 {
		id, sub = p[:i], strings.Trim(p[i+1:], "/")
	}
	im, iso := s.a.findImage(strings.ToLower(id))
	if im == nil || iso == nil || (im.Mode != "linux" && im.Mode != "wimboot") {
		return nil, "", false
	}
	if sub != "" {
		e, ok := iso.lookup(sub)
		if !ok || !e.dir {
			return nil, "", false
		}
	}
	return im, sub, true
}

// ---------- file handles ----------

// A handle is the image ID followed by the path inside the ISO. Handles stay
// valid across a restart, which a table of numbers would not. A path too long
// for that is replaced by its hash, which longPath turns back into the path.
func (s *nfsServer) makeFH(id, path string) []byte {
	if b := pathFH(id, path); b != nil {
		return b
	}
	h := nfsHash(id, path)
	b := binary.BigEndian.AppendUint64([]byte("H1/"+id+"/"), h)
	if len(b) > nfs3FHSmax {
		return nil
	}
	s.mu.Lock()
	if s.long == nil {
		s.long = map[uint64]string{}
	}
	s.long[h] = path
	s.mu.Unlock()
	return b
}

func (s *nfsServer) parseHandle(b []byte) (id, path string, ok bool) {
	if len(b) < 13 || string(b[:3]) != "H1/" || b[len(b)-9] != '/' {
		return parseFH(b)
	}
	id = string(b[3 : len(b)-9])
	path, ok = s.longPath(id, binary.BigEndian.Uint64(b[len(b)-8:]))
	return id, path, ok
}

// longPath finds the path behind a hashed handle. A client may still hold one
// from before Bootbeam restarted; the image is then searched once for all of
// its long paths.
func (s *nfsServer) longPath(id string, h uint64) (string, bool) {
	s.mu.Lock()
	p, ok := s.long[h]
	done := s.indexed[id]
	s.mu.Unlock()
	if ok || done {
		return p, ok
	}
	_, iso := s.a.findImage(id)
	if iso == nil {
		return "", false
	}
	var walk func(e isoEntry, dir string, depth int)
	walk = func(e isoEntry, dir string, depth int) {
		for _, c := range iso.smbChildren(e) {
			cp := nfsJoin(dir, c.name)
			if pathFH(id, cp) == nil {
				s.makeFH(id, cp)
			}
			if c.dir && depth < 32 {
				walk(c, cp, depth+1)
			}
		}
	}
	walk(iso.smbRoot(), "", 0)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.indexed == nil {
		s.indexed = map[string]bool{}
	}
	s.indexed[id] = true
	p, ok = s.long[h]
	return p, ok
}

// pathFH is the handle that holds the path itself, or nil if it does not fit.
func pathFH(id, path string) []byte {
	b := make([]byte, 0, 3+len(id)+1+len(path))
	b = append(b, 'E', '1', '/')
	b = append(b, id...)
	b = append(b, '/')
	b = append(b, path...)
	if len(b) > nfs3FHSmax {
		return nil
	}
	return b
}

func parseFH(b []byte) (id, path string, ok bool) {
	if len(b) < 5 || b[0] != 'E' || b[1] != '1' || b[2] != '/' {
		return "", "", false
	}
	rest := string(b[3:])
	i := strings.IndexByte(rest, '/')
	if i <= 0 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}

func nfsJoin(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func nfsParent(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

func nfsHash(parts ...string) uint64 {
	h := fnv.New64a()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return h.Sum64()
}

// ---------- NFSv3 (program 100003) ----------

type nfsTarget struct {
	im   *Image
	iso  *isoFS
	id   string
	path string
	ent  isoEntry
}

// nfsFailure completes a reply that is only an error status. Every procedure
// but NULL and GETATTR follows it with optional attributes; without them Linux
// reports "Input/output error" for a file that simply does not exist.
func nfsFailure(proc uint32, body []byte) []byte {
	if proc > 1 && len(body) == 4 {
		return new(xdr).raw(body).bool(false).b
	}
	return body
}

// nfsRootFH is the handle of "/", a folder that lists the exported images.
// openSUSE's libzypp mounts the top of the server to look for signing keys,
// and stops with an error when it cannot (NFSv4 servers always have one).
const nfsRootFH = "R1/root"

func (s *nfsServer) rootTarget() nfsTarget {
	return nfsTarget{iso: &isoFS{}, ent: isoEntry{dir: true}}
}

// exportIDs lists the images that can be mounted.
func (s *nfsServer) exportIDs() []string {
	s.a.mu.Lock()
	defer s.a.mu.Unlock()
	var ids []string
	for _, im := range s.a.st.Images {
		if im.Mode == "linux" || im.Mode == "wimboot" {
			ids = append(ids, im.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

// child is the target for an entry returned by children.
func (s *nfsServer) child(t nfsTarget, e isoEntry) (nfsTarget, bool) {
	if t.im == nil {
		c, st := s.target(e.name, "")
		return c, st == nfs3OK
	}
	return nfsTarget{im: t.im, iso: t.iso, id: t.id, path: nfsJoin(t.path, e.name), ent: e}, true
}

func (s *nfsServer) resolve(in *xdrIn) (nfsTarget, uint32) {
	fh := in.opaque()
	if in.bad {
		return nfsTarget{}, nfs3ErrBadHandle
	}
	if string(fh) == nfsRootFH {
		return s.rootTarget(), nfs3OK
	}
	id, path, ok := s.parseHandle(fh)
	if !ok {
		if strings.HasPrefix(string(fh), "H1/") {
			return nfsTarget{}, nfs3ErrStale
		}
		return nfsTarget{}, nfs3ErrBadHandle
	}
	return s.target(id, path)
}

func (s *nfsServer) target(id, path string) (nfsTarget, uint32) {
	im, iso := s.a.findImage(id)
	if im == nil || iso == nil {
		return nfsTarget{}, nfs3ErrStale
	}
	if path == "" {
		return nfsTarget{im: im, iso: iso, id: id, path: "", ent: iso.smbRoot()}, nfs3OK
	}
	e, ok := iso.lookup(path)
	if !ok {
		return nfsTarget{}, nfs3ErrStale
	}
	return nfsTarget{im: im, iso: iso, id: id, path: path, ent: e}, nfs3OK
}

func (s *nfsServer) children(t nfsTarget) []isoEntry {
	if t.im == nil {
		var out []isoEntry
		for _, id := range s.exportIDs() {
			out = append(out, isoEntry{name: id, dir: true})
		}
		return out
	}
	kids := t.iso.smbChildren(t.ent)
	out := append([]isoEntry(nil), kids...)
	if t.im.NixLoop && t.path == "" {
		out = append(out, t.iso.rawImageEntry()) // NixOS, MX Linux: the ISO file itself, for the initrd to attach as a disk
	}
	if t.im.PVE && t.im.UseNFS && t.path == "" {
		out = append(out, t.iso.rawImageEntry()) // Proxmox VE: the ISO file, which the installer mounts as /proxmox.iso
	}
	sort.SliceStable(out, func(i, j int) bool {
		return strings.ToLower(out[i].name) < strings.ToLower(out[j].name)
	})
	return out
}

func nfsTime(t time.Time) []byte {
	sec := uint32(t.Unix())
	x := new(xdr).u32(sec).u32(uint32(t.Nanosecond()))
	return x.b
}

// fattr encodes fattr3 (84 bytes).
func (s *nfsServer) fattr(t nfsTarget) []byte {
	typ, mode, nlink := uint32(1), uint32(0o444), uint32(1) // NF3REG
	if t.ent.dir {
		typ, mode, nlink = 2, 0o555, 2 // NF3DIR
	}
	size := uint64(t.ent.length())
	if t.ent.dir && size == 0 {
		size = 4096
	}
	mt := nfsTime(t.iso.modTime)
	x := new(xdr)
	x.u32(typ).u32(mode).u32(nlink).u32(0).u32(0)   // type, mode, nlink, uid, gid
	x.u64(size).u64(size)                           // size, used
	x.u32(0).u32(0)                                 // rdev
	x.u64(nfsHash(t.id)).u64(nfsHash(t.id, t.path)) // fsid, fileid
	x.raw(mt).raw(mt).raw(mt)                       // atime, mtime, ctime
	return x.b
}

func nfsBool(v bool) uint32 {
	if v {
		return 1
	}
	return 0
}

func (s *nfsServer) nfsCall(proc uint32, in *xdrIn, peer string, max int) ([]byte, bool) {
	switch proc {
	case 0: // NULL
		return []byte{}, true

	case 1: // GETATTR
		t, st := s.resolve(in)
		if st != nfs3OK {
			return new(xdr).u32(st).b, true
		}
		return new(xdr).u32(nfs3OK).raw(s.fattr(t)).b, true

	case 2, 7, 8, 9, 10, 11, 12, 13, 21: // SETATTR, WRITE, CREATE, MKDIR, SYMLINK, MKNOD, REMOVE, RMDIR, COMMIT: read-only
		// Every failure carries a weak cache consistency block.
		return new(xdr).u32(nfs3ErrROFS).bool(false).bool(false).b, true

	case 14, 15: // RENAME, LINK: read-only, and both name two objects
		return new(xdr).u32(nfs3ErrROFS).bool(false).bool(false).bool(false).bool(false).b, true

	case 3: // LOOKUP
		t, st := s.resolve(in)
		if st != nfs3OK {
			return new(xdr).u32(st).b, true
		}
		name := string(in.opaque())
		if in.bad {
			return new(xdr).u32(nfs3ErrInval).b, true
		}
		if !t.ent.dir {
			return new(xdr).u32(nfs3ErrNotDir).b, true
		}
		if name == "" || name == "." {
			return nfsLookupOK(s, t), true
		}
		if name == ".." {
			if t.im == nil {
				return nfsLookupOK(s, t), true
			}
			p := nfsParent(t.path)
			pt, st := s.target(t.id, p)
			if st != nfs3OK {
				return new(xdr).u32(st).b, true
			}
			return nfsLookupOK(s, pt), true
		}
		if strings.ContainsAny(name, "/\\\x00") || len(name) > 255 {
			return new(xdr).u32(nfs3ErrInval).b, true
		}
		var child isoEntry
		found := false
		for _, e := range s.children(t) {
			if e.name == name {
				child, found = e, true
				break
			}
		}
		if !found { // ISO names are case-insensitive, so let a client be too
			for _, e := range s.children(t) {
				if strings.EqualFold(e.name, name) {
					child, found = e, true
					break
				}
			}
		}
		if !found {
			return new(xdr).u32(nfs3ErrNoEnt).b, true
		}
		ct, ok := s.child(t, child)
		if !ok {
			return new(xdr).u32(nfs3ErrNoEnt).b, true
		}
		return nfsLookupOK(s, ct), true

	case 4: // ACCESS
		t, st := s.resolve(in)
		mask := in.u32()
		if st != nfs3OK {
			return new(xdr).u32(st).b, true
		}
		granted := uint32(nfs3AccessRead)
		if t.ent.dir {
			granted |= nfs3AccessLookup
		}
		return new(xdr).u32(nfs3OK).bool(true).raw(s.fattr(t)).u32(mask & granted).b, true

	case 5: // READLINK: no symbolic links in an ISO
		return new(xdr).u32(nfs3ErrInval).b, true

	case 6: // READ
		t, st := s.resolve(in)
		off := in.u64()
		count := in.u32()
		if st != nfs3OK {
			return new(xdr).u32(st).b, true
		}
		if in.bad {
			return new(xdr).u32(nfs3ErrInval).b, true
		}
		if t.ent.dir {
			return new(xdr).u32(nfs3ErrInval).b, true
		}
		size := uint64(t.ent.length())
		limit := uint32(nfs3MaxRead)
		if max > 0 && max < nfs3MaxRead {
			limit = uint32(max)
		}
		if count > limit {
			count = limit
		}
		var data []byte
		if off < size {
			if uint64(count) > size-off {
				count = uint32(size - off)
			}
			buf := make([]byte, count)
			if count > 0 {
				rd, err := t.iso.reader(t.ent)
				if err != nil {
					return new(xdr).u32(nfs3ErrIO).b, true
				}
				n, _ := rd.ReadAt(buf, int64(off))
				buf = buf[:n]
			}
			data = buf
		}
		s.a.nfsProgress(peer, t.path, int64(size), len(data))
		s.a.svcRequest("nfs", peer, t.path)
		s.a.svcBytes("nfs", int64(len(data)))
		x := new(xdr).u32(nfs3OK)
		x.bool(true).raw(s.fattr(t))
		x.u32(uint32(len(data))).bool(off+uint64(len(data)) >= size)
		x.opaque(data)
		return x.b, true

	case 16, 17: // READDIR, READDIRPLUS
		return s.readDir(proc == 17, in, max)

	case 18: // FSSTAT
		t, st := s.resolve(in)
		if st != nfs3OK {
			return new(xdr).u32(st).b, true
		}
		x := new(xdr).u32(nfs3OK)
		x.bool(true).raw(s.fattr(t))
		size := uint64(t.iso.size)
		x.u64(size).u64(0).u64(0)    // total, free, available bytes
		x.u64(1 << 20).u64(0).u64(0) // total, free, available files
		x.u32(0)                     // invarsec
		return x.b, true

	case 19: // FSINFO
		t, st := s.resolve(in)
		if st != nfs3OK {
			return new(xdr).u32(st).b, true
		}
		x := new(xdr).u32(nfs3OK)
		x.bool(true).raw(s.fattr(t))
		// Advertise the largest read this transport can actually carry, so a
		// UDP client does not ask for more than one datagram holds.
		rtmax := uint32(max)
		if max <= 0 || rtmax > nfs3MaxRead {
			rtmax = nfs3MaxRead
		}
		x.u32(rtmax).u32(64 << 10).u32(4096) // rtmax, rtpref, rtmult
		x.u32(0).u32(0).u32(0)               // no writing
		x.u32(32 << 10)                      // dtpref
		x.u64(0x7fffffffffffffff)            // maxfilesize
		x.u32(0).u32(1)                      // time_delta
		x.u32(0)                             // properties: no links/symlinks
		return x.b, true

	case 20: // PATHCONF
		t, st := s.resolve(in)
		if st != nfs3OK {
			return new(xdr).u32(st).b, true
		}
		x := new(xdr).u32(nfs3OK)
		x.bool(true).raw(s.fattr(t))
		x.u32(1).u32(255)                              // linkmax, name_max
		x.bool(true).bool(true).bool(false).bool(true) // no_trunc, chown_restricted, case_insensitive, case_preserving
		return x.b, true
	}
	return nil, false
}

func (s *nfsServer) targetFH(t nfsTarget) []byte {
	if t.im == nil {
		return []byte(nfsRootFH)
	}
	return s.makeFH(t.id, t.path)
}

// nfsLookupOK encodes a successful LOOKUP: handle plus attributes.
func nfsLookupOK(s *nfsServer, t nfsTarget) []byte {
	x := new(xdr).u32(nfs3OK)
	// LOOKUP3resok.object is a plain nfs_fh3 (length + data), unlike the
	// post_op_fh3 used by READDIRPLUS, which has a bool in front.
	x.opaque(s.targetFH(t))
	x.bool(true).raw(s.fattr(t))
	x.bool(false) // dir_attributes: the parent's attributes are unchanged
	return x.b
}

func (s *nfsServer) readDir(plus bool, in *xdrIn, max int) ([]byte, bool) {
	t, st := s.resolve(in)
	if st != nfs3OK {
		return new(xdr).u32(st).b, true
	}
	cookie := in.u64()
	var verf [8]byte
	if in.off+8 <= len(in.b) {
		copy(verf[:], in.b[in.off:])
	}
	in.skip(8)
	count := in.u32()
	if in.bad {
		return new(xdr).u32(nfs3ErrInval).b, true
	}
	if !t.ent.dir {
		return new(xdr).u32(nfs3ErrNotDir).b, true
	}
	kids := s.children(t)
	start := len(kids)
	if cookie < uint64(len(kids)) {
		start = int(cookie)
	}
	budget := int(count)
	if budget <= 0 {
		budget = 4096
	}
	if budget > max-256 {
		budget = max - 256
	}
	if budget < 512 {
		budget = 512
	}
	var entries [][]byte
	used := 0
	i := start
	for ; i < len(kids); i++ {
		kid := kids[i]
		ct, ok := s.child(t, kid)
		if !ok {
			continue // an image whose file is missing right now
		}
		x := new(xdr)
		x.u64(nfsHash(ct.id, ct.path))
		x.str(kid.name)
		x.u64(uint64(i + 1))
		if plus {
			x.bool(true).raw(s.fattr(ct))
			if fh := s.targetFH(ct); fh != nil {
				x.bool(true).opaque(fh)
			} else {
				x.bool(false)
			}
		}
		x.bool(true) // the final entry in the reply is patched below
		if used+len(x.b) > budget && len(entries) > 0 {
			break
		}
		used += len(x.b)
		entries = append(entries, x.b)
	}
	x := new(xdr).u32(nfs3OK)
	x.bool(true).raw(s.fattr(t))
	x.raw(verf[:])
	if len(entries) > 0 {
		// dirlist3 is a linked list: the pointer in front of every entry is
		// an XDR bool, and the last one is FALSE. The bools at the end of the
		// entry buffers are those pointers, so the last one is cleared.
		x.bool(true)
		last := entries[len(entries)-1]
		binary.BigEndian.PutUint32(last[len(last)-4:], 0)
	} else {
		x.bool(false) // the list is empty
	}
	for _, e := range entries {
		x.b = append(x.b, e...)
	}
	x.bool(i >= len(kids))
	return x.b, true
}
