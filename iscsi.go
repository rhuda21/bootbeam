package main

// ISO targets are read-only. Virtual disk targets expose a read-only VHD base
// plus a persistent per-client copy-on-write overlay.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const iscsiBlockSize = 2048
const iscsiDiskBlockSize = 512

type iscsiTarget struct {
	name      string
	id        string
	image     string
	path      string
	size      int64
	blockSize int64
	readOnly  bool
	kind      string
	overlay   *cowDisk
	mac       string
}

func iscsiTargetName(id string) string { return "iqn.2026-12.com.bootbeam:" + id }

func iscsiOverlayTargetName(id, mac string) string {
	mac = strings.ToLower(strings.ReplaceAll(mac, ":", ""))
	return iscsiTargetName(id) + ":mac-" + mac
}

// iscsiTargets returns the public, read-only bases. Client-specific writable
// targets are resolved from their MAC-suffixed TargetName at login.
func (a *App) iscsiTargets() []iscsiTarget {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]iscsiTarget, 0, len(a.st.Images)+len(a.st.Disks))
	for _, im := range a.st.Images {
		if im == nil || im.Mode == "none" || im.Path == "" || im.Folder {
			continue
		}
		out = append(out, iscsiTarget{name: iscsiTargetName(im.ID), id: im.ID, image: im.Name, path: im.Path, size: im.Size, blockSize: iscsiBlockSize, readOnly: true, kind: "iso"})
	}
	for _, disk := range a.st.Disks {
		if disk == nil || disk.Path == "" || !disk.Attached {
			continue
		}
		out = append(out, iscsiTarget{name: iscsiTargetName(disk.ID), id: disk.ID, image: disk.Name, path: disk.Path, size: disk.Size, blockSize: iscsiDiskBlockSize, readOnly: true, kind: "disk-base"})
	}
	return out
}

func (a *App) iscsiTarget(name string) (iscsiTarget, bool) {
	for _, target := range a.iscsiTargets() {
		if target.name == name {
			return target, true
		}
	}
	return iscsiTarget{}, false
}

func (a *App) resolveISCSITarget(name string) (iscsiTarget, func(), bool, error) {
	if target, ok := a.iscsiTarget(name); ok {
		if target.kind == "disk-base" {
			release, err := a.retainDiskBase(target.id)
			if err != nil {
				return iscsiTarget{}, nil, false, err
			}
			return target, release, true, nil
		}
		return target, nil, true, nil
	}
	marker := strings.LastIndex(name, ":mac-")
	if marker < 0 {
		return iscsiTarget{}, nil, false, nil
	}
	baseName, mac := name[:marker], strings.ToLower(name[marker+5:])
	if len(mac) != 12 {
		return iscsiTarget{}, nil, false, nil
	}
	for _, r := range mac {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return iscsiTarget{}, nil, false, nil
		}
	}
	var base iscsiTarget
	for _, target := range a.iscsiTargets() {
		if target.name == baseName && target.kind == "disk-base" {
			base = target
			break
		}
	}
	if base.name == "" {
		return iscsiTarget{}, nil, false, nil
	}
	key := base.id + "/" + mac
	overlayDir, safe := diskOverlayDir(a.dir, base.id)
	if !safe {
		return iscsiTarget{}, nil, false, errors.New("invalid disk identifier")
	}
	overlayPath := filepath.Join(overlayDir, mac+".cow")
	// Revalidate while holding the state lock so a disk cannot be detached or
	// deleted between target lookup and opening its client overlay.
	a.mu.Lock()
	var current *Disk
	for _, disk := range a.st.Disks {
		if disk != nil && disk.ID == base.id && disk.Attached {
			current = disk
			break
		}
	}
	if current == nil {
		a.mu.Unlock()
		return iscsiTarget{}, nil, false, nil
	}
	base.path, base.size, base.image = current.Path, current.Size, current.Name
	overlay, release, err := a.acquireCOW(key, base.path, overlayPath, base.size)
	a.mu.Unlock()
	if err != nil {
		return iscsiTarget{}, nil, false, err
	}
	base.name = name
	base.kind = "disk-overlay"
	base.readOnly = false
	base.overlay = overlay
	base.mac = mac
	return base, release, true, nil
}

type iscsiListeners struct {
	mu        sync.Mutex
	listeners []net.Listener
	conns     map[net.Conn]bool
	closed    bool
}

func (l *iscsiListeners) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	var first error
	for _, ln := range l.listeners {
		if err := ln.Close(); err != nil && first == nil {
			first = err
		}
	}
	for conn := range l.conns {
		_ = conn.Close()
	}
	return first
}

func (l *iscsiListeners) addConn(conn net.Conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conns == nil {
		l.conns = map[net.Conn]bool{}
	}
	if l.closed {
		return false
	}
	l.conns[conn] = true
	return true
}

func (l *iscsiListeners) removeConn(conn net.Conn) {
	l.mu.Lock()
	delete(l.conns, conn)
	l.mu.Unlock()
}

func startISCSI(a *App, addr string) (io.Closer, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("bad iSCSI address %q: %w", addr, err)
	}
	if port == "" {
		return nil, errors.New("iSCSI TCP port is empty")
	}
	listeners := &iscsiListeners{}
	var failures []string
	for _, ifc := range a.selectedIfaces() {
		listenAddr := net.JoinHostPort(ifc.IP, port)
		ln, e := net.Listen("tcp", listenAddr)
		if e != nil {
			failures = append(failures, ifc.IP+": "+e.Error())
			continue
		}
		listeners.listeners = append(listeners.listeners, ln)
		go serveISCSI(ln, a, listeners)
		log.Printf("iSCSI target listener on %s (%s)", listenAddr, ifc.Name)
	}
	if len(listeners.listeners) == 0 {
		if len(failures) == 0 {
			return nil, errors.New("no selected network interfaces for iSCSI")
		}
		return nil, errors.New(strings.Join(failures, "; "))
	}
	return listeners, nil
}

func serveISCSI(ln net.Listener, a *App, listeners *iscsiListeners) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		if !listeners.addConn(conn) {
			conn.Close()
			continue
		}
		if err := ackAtOnce(conn); err != nil {
			iscsiLogf("ack", "iSCSI: writes from iPXE will be slow, as Windows delays its acknowledgements: %v", err)
		}
		a.svcSession("iscsi", 1)
		go func() {
			defer a.svcSession("iscsi", -1)
			defer listeners.removeConn(conn)
			defer conn.Close()
			if err := handleISCSI(conn, a); err != nil && !isISCSIClientDisconnect(err) {
				a.svcError("iscsi", conn.RemoteAddr().String(), "", err.Error())
				log.Printf("iSCSI %s: %v", conn.RemoteAddr(), err)
			}
		}()
	}
}

// isISCSIClientDisconnect recognises the initiator closing or resetting the
// connection. On Windows a reset arrives as WSAECONNRESET (10054), which is not
// syscall.ECONNRESET, so the number and the message are checked as well.
func isISCSIClientDisconnect(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	var en syscall.Errno
	if errors.As(err, &en) {
		switch uintptr(en) {
		case 10053, 10054, 10058: // WSAECONNABORTED, WSAECONNRESET, WSAESHUTDOWN
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "forcibly closed") || strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "connection aborted") || strings.Contains(msg, "broken pipe")
}

var (
	iscsiLogMu   sync.Mutex
	iscsiLogLast = map[string]time.Time{}
	iscsiTSIHSeq uint32
)

// iscsiLogf logs a session event, but at most once a minute per key, so an
// initiator that retries every few seconds cannot flood the console.
func iscsiLogf(key, format string, args ...any) {
	iscsiLogMu.Lock()
	last, seen := iscsiLogLast[key]
	if seen && time.Since(last) < time.Minute {
		iscsiLogMu.Unlock()
		return
	}
	iscsiLogLast[key] = time.Now()
	iscsiLogMu.Unlock()
	log.Printf(format, args...)
}

// Window of commands the target accepts ahead of ExpCmdSN.
const iscsiCmdWindow = 31

type iscsiPDU struct{ h, p []byte }

type iscsiSession struct {
	a          *App
	conn       net.Conn
	remote     string
	target     string
	targetInfo iscsiTarget
	release    func()
	base       diskImage
	discover   bool
	isid       []byte
	tsih       uint16
	cmdSN      uint32 // CmdSN of the Login Request
	loginReply string // keys for the next login response
	expCmd     uint32 // next CmdSN the target expects (ExpCmdSN)
	statSN     uint32 // StatSN for the next status-bearing PDU

	// Negotiated parameters.
	initMRDSL  int // largest data segment the initiator accepts
	maxBurst   int
	firstBurst int

	commands int
	lastOp   byte

	// Commands that arrived while a write was waiting for its data. Windows keeps
	// several in flight; they are handled, in order, once the write is done.
	pending []iscsiPDU

	// State of the SCSI command being answered, used for the residual count.
	cur struct {
		edtl   uint32
		read   bool
		sent   int
		over   int
		dataSN uint32
	}
}

func handleISCSI(conn net.Conn, a *App) error {
	remote := conn.RemoteAddr().String()
	if host, _, err := net.SplitHostPort(remote); err == nil {
		remote = host
	}
	s := &iscsiSession{a: a, conn: conn, remote: remote, statSN: 1, initMRDSL: 8192, maxBurst: 262144, firstBurst: 65536}
	defer func() {
		if s.base != nil {
			_ = s.base.Close()
		}
		if s.release != nil {
			s.release()
		}
	}()
	err := s.run()
	if err != nil && isISCSIClientDisconnect(err) {
		// Not an error in our server, but say what the initiator got to: this is
		// the clue when a Windows initiator keeps connecting and giving up.
		stage := "before it finished logging in"
		if s.tsih != 0 && s.commands > 0 {
			stage = fmt.Sprintf("after %d commands (last opcode %#x)", s.commands, s.lastOp)
		} else if s.tsih != 0 {
			stage = "right after logging in, before sending a command"
		}
		iscsiLogf("drop:"+s.remote+stage, "iSCSI %s dropped the connection %s (target %q)", s.remote, stage, s.target)
		return nil
	}
	return err
}

func (s *iscsiSession) run() error {
	h, data, err := readISCSIPDU(s.conn)
	if err != nil {
		return err
	}
	if h[0]&0x3f != 0x03 { // Login Request
		return fmt.Errorf("expected Login Request, got opcode %#x", h[0]&0x3f)
	}
	ok, err := s.login(h, data)
	if err != nil || !ok {
		return err
	}
	if s.discover {
		iscsiLogf("login:"+s.remote+":discovery", "iSCSI %s: discovery session", s.remote)
		s.a.svcRequest("iscsi", s.remote, "discovery")
	} else {
		iscsiLogf("login:"+s.remote+":"+s.target, "iSCSI %s logged in to %s", s.remote, s.target)
		s.a.svcRequest("iscsi", s.remote, s.target)
	}
	return s.serve()
}

func iscsiOffers(list, want string) bool {
	for _, v := range strings.Split(list, ",") {
		if strings.EqualFold(strings.TrimSpace(v), want) {
			return true
		}
	}
	return false
}

func atoiClamp(v string, def, lo, hi int) int {
	n := 0
	for _, c := range v {
		if c < '0' || c > '9' {
			return def
		}
		n = n*10 + int(c-'0')
		if n > 1<<30 {
			n = 1 << 30
		}
	}
	if n < lo {
		return lo
	}
	if n > hi {
		return hi
	}
	return n
}

// login runs the login phase, which is a short conversation: a security stage
// (here only AuthMethod=None), then the operational stage where both sides
// settle on limits, then full feature phase. Windows' initiator insists on the
// stages being walked in order and on every number in the responses being
// exactly right. It reports whether the session reached full feature phase.
func (s *iscsiSession) login(h, data []byte) (bool, error) {
	first := true
	for {
		if h[0]&0x3f != 0x03 {
			return false, fmt.Errorf("expected Login Request, got opcode %#x", h[0]&0x3f)
		}
		cur := parseISCSIText(data)
		csg, nsg := (h[1]>>2)&3, h[1]&3
		transit, cont := h[1]&0x80 != 0, h[1]&0x40 != 0
		if first {
			first = false
			s.cmdSN = binary.BigEndian.Uint32(h[24:28])
			s.expCmd = s.cmdSN
			s.isid = append([]byte(nil), h[8:14]...)
			s.target = cur["TargetName"]
			s.discover = strings.EqualFold(cur["SessionType"], "Discovery")
			if !s.discover {
				if s.target == "" {
					return false, s.loginReject(h, 2, 7) // missing parameter
				}
				info, release, ok, err := s.a.resolveISCSITarget(s.target)
				if err != nil {
					log.Printf("iSCSI target %s could not open its client overlay: %v", s.target, err)
					return false, s.loginReject(h, 3, 1) // target error
				}
				if !ok {
					iscsiLogf("notarget:"+s.remote+s.target, "iSCSI %s asked for %q, which does not exist", s.remote, s.target)
					return false, s.loginReject(h, 2, 3) // not found
				}
				s.targetInfo, s.release = info, release
			}
			s.tsih = uint16(atomic.AddUint32(&iscsiTSIHSeq, 1))
			if s.tsih == 0 {
				s.tsih = uint16(atomic.AddUint32(&iscsiTSIHSeq, 1))
			}
			if err := s.loginKeysFirst(cur); err != nil {
				return false, s.loginReject(h, 2, 1) // authentication failed
			}
			if !s.discover {
				s.loginReply = "TargetPortalGroupTag=1\x00"
			}
		} else if csg == 0 {
			if am, ok := cur["AuthMethod"]; ok && !iscsiOffers(am, "None") {
				return false, s.loginReject(h, 2, 1)
			}
		}
		var out strings.Builder
		out.WriteString(s.loginReply)
		s.loginReply = ""
		if csg == 0 {
			if _, ok := cur["AuthMethod"]; ok {
				out.WriteString("AuthMethod=None\x00")
			}
		}
		if csg == 1 {
			s.negotiate(cur, &out)
		}
		if cont {
			// More keys follow in the next PDU; ask for them.
			if err := s.loginResponse(h, csg<<2, 0, 0, nil); err != nil {
				return false, err
			}
		} else {
			flags := csg << 2
			if transit {
				if !(csg == 0 && (nsg == 1 || nsg == 3)) && !(csg == 1 && nsg == 3) {
					return false, s.loginReject(h, 2, 0)
				}
				flags |= 0x80 | nsg
			}
			if err := s.loginResponse(h, flags, 0, 0, []byte(out.String())); err != nil {
				return false, err
			}
			if transit && nsg == 3 {
				return true, nil
			}
		}
		var err error
		h, data, err = readISCSIPDU(s.conn)
		if err != nil {
			return false, err
		}
	}
}

// loginReply carries keys that belong in the first response only.
func (s *iscsiSession) loginKeysFirst(cur map[string]string) error {
	if am, ok := cur["AuthMethod"]; ok && !iscsiOffers(am, "None") {
		return errors.New("initiator requires authentication")
	}
	return nil
}

// negotiate answers the operational parameters the initiator proposed. Only the
// keys it offered are answered, plus our own declarative limit.
func (s *iscsiSession) negotiate(cur map[string]string, out *strings.Builder) {
	add := func(k string, v any) { fmt.Fprintf(out, "%s=%v\x00", k, v) }
	for k, v := range cur {
		switch k {
		case "HeaderDigest", "DataDigest":
			add(k, "None")
		case "MaxRecvDataSegmentLength":
			s.initMRDSL = atoiClamp(v, 8192, 512, 16<<20)
		case "MaxBurstLength":
			s.maxBurst = atoiClamp(v, 262144, 512, 262144)
			add(k, s.maxBurst)
		case "FirstBurstLength":
			s.firstBurst = atoiClamp(v, 65536, 512, 65536)
			add(k, s.firstBurst)
		case "InitialR2T":
			add(k, "Yes")
		case "ImmediateData":
			if strings.EqualFold(v, "No") {
				add(k, "No")
			} else {
				add(k, "Yes")
			}
		case "MaxConnections":
			add(k, 1)
		case "DefaultTime2Wait":
			n := atoiClamp(v, 2, 0, 3600)
			if n < 2 {
				n = 2
			}
			add(k, n)
		case "DefaultTime2Retain":
			add(k, 0)
		case "MaxOutstandingR2T":
			add(k, 1)
		case "DataPDUInOrder", "DataSequenceInOrder":
			add(k, "Yes")
		case "ErrorRecoveryLevel":
			add(k, 0)
		case "IFMarker", "OFMarker":
			add(k, "No")
		case "IFMarkInt", "OFMarkInt":
			add(k, "Reject")
		case "InitiatorName", "InitiatorAlias", "TargetName", "SessionType", "AuthMethod",
			"TargetAlias", "TargetAddress", "TargetPortalGroupTag":
			// not negotiated here
		default:
			add(k, "NotUnderstood")
		}
	}
	if s.firstBurst > s.maxBurst {
		s.firstBurst = s.maxBurst
	}
	add("MaxRecvDataSegmentLength", 262144)
}

func (s *iscsiSession) loginReject(req []byte, class, detail byte) error {
	return s.loginResponse(req, 0, class, detail, nil)
}

func (s *iscsiSession) loginResponse(req []byte, flags, class, detail byte, data []byte) error {
	h := make([]byte, 48)
	h[0], h[1] = 0x23, flags
	copy(h[8:14], req[8:14])
	if class == 0 {
		binary.BigEndian.PutUint16(h[14:16], s.tsih)
	}
	copy(h[16:20], req[16:20])
	binary.BigEndian.PutUint32(h[24:28], s.statSN)
	if class == 0 {
		s.statSN++
	}
	// During login CmdSN is not consumed: ExpCmdSN is the CmdSN of the request,
	// and the first command after login uses that same number.
	binary.BigEndian.PutUint32(h[28:32], s.expCmd)
	binary.BigEndian.PutUint32(h[32:36], s.expCmd+iscsiCmdWindow)
	h[36], h[37] = class, detail
	return writeISCSIPDU(s.conn, h, data)
}

func (s *iscsiSession) serve() error {
	for {
		var h, p []byte
		if len(s.pending) > 0 {
			h, p = s.pending[0].h, s.pending[0].p
			s.pending = s.pending[1:]
		} else {
			var err error
			h, p, err = readISCSIPDU(s.conn)
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
					return nil
				}
				return err
			}
		}
		var err error
		op := h[0] & 0x3f
		s.commands++
		s.lastOp = op
		switch op {
		case 0x00, 0x01, 0x02, 0x04, 0x06: // PDUs that carry a CmdSN
			if h[0]&0x40 == 0 { // immediate commands do not consume a CmdSN
				if sn := binary.BigEndian.Uint32(h[24:28]); int32(sn-s.expCmd) >= 0 {
					s.expCmd = sn + 1
				}
			}
		}
		switch op {
		case 0x00: // NOP-Out
			err = s.nopResponse(h, p)
		case 0x01: // SCSI Command
			err = s.scsiCommand(h, p)
		case 0x02: // Task Management Function
			err = s.tmfResponse(h)
		case 0x04: // Text Request (SendTargets)
			err = s.textResponse(h, p)
		case 0x05: // Data-Out we did not ask for (after an aborted write)
			continue
		case 0x06: // Logout Request
			return s.logoutResponse(h)
		default:
			err = s.reject(h, 0x04) // command not supported
		}
		if err != nil {
			return err
		}
	}
}

func readISCSIPDU(conn net.Conn) ([]byte, []byte, error) {
	h := make([]byte, 48)
	if _, err := io.ReadFull(conn, h); err != nil {
		return nil, nil, err
	}
	if ahs := int(h[4]) * 4; ahs > 0 { // additional header segments are not used
		if _, err := io.CopyN(io.Discard, conn, int64(ahs)); err != nil {
			return nil, nil, err
		}
	}
	n := int(h[5])<<16 | int(h[6])<<8 | int(h[7])
	if n > 1<<20 {
		return nil, nil, fmt.Errorf("iSCSI data segment too large: %d", n)
	}
	data := make([]byte, n)
	if _, err := io.ReadFull(conn, data); err != nil {
		return nil, nil, err
	}
	if pad := (4 - n%4) % 4; pad != 0 {
		if _, err := io.CopyN(io.Discard, conn, int64(pad)); err != nil {
			return nil, nil, err
		}
	}
	return h, data, nil
}

// writeISCSIPDU sends header, data and padding in one write so that they leave
// as one segment.
func writeISCSIPDU(conn net.Conn, h, data []byte) error {
	if len(h) != 48 {
		return errors.New("bad iSCSI response header")
	}
	h[5], h[6], h[7] = byte(len(data)>>16), byte(len(data)>>8), byte(len(data))
	buf := make([]byte, 0, 48+len(data)+3)
	buf = append(buf, h...)
	buf = append(buf, data...)
	for len(buf)%4 != 0 {
		buf = append(buf, 0)
	}
	_, err := conn.Write(buf)
	return err
}

func parseISCSIText(b []byte) map[string]string {
	out := map[string]string{}
	for _, item := range strings.Split(string(b), "\x00") {
		k, v, ok := strings.Cut(item, "=")
		if ok {
			out[k] = v
		}
	}
	return out
}

// seq fills StatSN, ExpCmdSN and MaxCmdSN. Only PDUs that carry status use and
// advance StatSN.
func (s *iscsiSession) seq(h []byte, status bool) {
	if status {
		binary.BigEndian.PutUint32(h[24:28], s.statSN)
		s.statSN++
	}
	binary.BigEndian.PutUint32(h[28:32], s.expCmd)
	binary.BigEndian.PutUint32(h[32:36], s.expCmd+iscsiCmdWindow)
}

func (s *iscsiSession) textResponse(req, payload []byte) error {
	h := make([]byte, 48)
	h[0], h[1] = 0x24, 0x80
	copy(h[16:20], req[16:20])
	binary.BigEndian.PutUint32(h[20:24], 0xffffffff)
	s.seq(h, true)
	var b strings.Builder
	want := parseISCSIText(payload)["SendTargets"]
	local, localPort, _ := net.SplitHostPort(s.conn.LocalAddr().String())
	addr := net.JoinHostPort(local, localPort)
	for _, t := range s.a.iscsiTargets() {
		switch {
		case s.discover && (want == "" || want == "All" || want == t.name):
		case !s.discover && (want == "" || want == "All" || want == t.name) && t.name == s.target:
		default:
			continue
		}
		fmt.Fprintf(&b, "TargetName=%s\x00TargetAddress=%s,1\x00", t.name, addr)
	}
	return writeISCSIPDU(s.conn, h, []byte(b.String()))
}

func (s *iscsiSession) nopResponse(req, ping []byte) error {
	if binary.BigEndian.Uint32(req[16:20]) == 0xffffffff {
		return nil // an answer to our ping or a one-way ping: nothing to send back
	}
	h := make([]byte, 48)
	h[0], h[1] = 0x20, 0x80
	copy(h[8:16], req[8:16])
	copy(h[16:20], req[16:20])
	binary.BigEndian.PutUint32(h[20:24], 0xffffffff)
	s.seq(h, true)
	return writeISCSIPDU(s.conn, h, ping)
}

func (s *iscsiSession) tmfResponse(req []byte) error {
	h := make([]byte, 48)
	h[0], h[1] = 0x22, 0x80
	copy(h[16:20], req[16:20])
	h[2] = 0 // function complete
	s.seq(h, true)
	return writeISCSIPDU(s.conn, h, nil)
}

func (s *iscsiSession) reject(req []byte, reason byte) error {
	h := make([]byte, 48)
	h[0], h[1], h[2] = 0x3f, 0x80, reason
	binary.BigEndian.PutUint32(h[16:20], 0xffffffff)
	s.seq(h, true)
	return writeISCSIPDU(s.conn, h, req[:48])
}

func (s *iscsiSession) logoutResponse(req []byte) error {
	h := make([]byte, 48)
	h[0], h[1] = 0x26, 0x80
	copy(h[16:20], req[16:20])
	h[2] = 0 // logout successful
	s.seq(h, true)
	return writeISCSIPDU(s.conn, h, nil)
}

func (s *iscsiSession) scsiCommand(req, immediate []byte) error {
	itt := append([]byte(nil), req[16:20]...)
	cdb := req[32:48]
	s.cur.edtl = binary.BigEndian.Uint32(req[20:24])
	s.cur.read = req[1]&0x40 != 0 || req[1]&0x20 == 0
	s.cur.sent, s.cur.over, s.cur.dataSN = 0, 0, 0
	t := s.targetInfo

	// Only LUN 0 exists. REPORT LUNS is answered for every LUN, INQUIRY says
	// "no device" for the others.
	lunZero := true
	for _, b := range req[8:16] {
		if b != 0 {
			lunZero = false
			break
		}
	}
	if !lunZero && cdb[0] != 0xa0 {
		if cdb[0] == 0x12 {
			data := make([]byte, 36)
			data[0] = 0x7f
			data[4] = 31
			return s.reply(itt, data)
		}
		return s.checkCondition(itt, 0x05, 0x25, 0x00) // logical unit not supported
	}

	// ISO files are raw byte streams. Disk bases (fixed or dynamic VHD, or
	// VHDX) and overlays are accessed through their virtual disk view.
	var file *os.File
	var err error
	isISO := t.kind == "iso"
	blockSize := t.blockSize
	if blockSize <= 0 {
		blockSize = iscsiBlockSize
	}
	blocks := uint64(0)
	if isISO {
		file, err = os.Open(t.path)
		if err != nil {
			return s.checkCondition(itt, 0x02, 0x3a, 0x00)
		}
		defer file.Close()
		info, statErr := file.Stat()
		if statErr != nil || info.Size() < 0 {
			return s.checkCondition(itt, 0x02, 0x04, 0x00)
		}
		blocks = uint64(info.Size() / blockSize)
	} else {
		if t.size <= 0 {
			return s.checkCondition(itt, 0x02, 0x04, 0x00)
		}
		blocks = uint64(t.size / blockSize)
	}
	var data []byte
	switch cdb[0] {
	case 0x00, 0x1b, 0x1e: // TEST UNIT READY, START STOP, PREVENT/ALLOW
		return s.good(itt)
	case 0x35, 0x91: // SYNCHRONIZE CACHE(10/16)
		// Only client overlays contain unwritten writes. ISO and base targets
		// are read-only for the life of the session.
		if t.overlay != nil {
			if err = t.overlay.Sync(); err != nil {
				return s.checkCondition(itt, 0x04, 0x08, 0)
			}
		}
		return s.good(itt)
	case 0x12:
		var ok bool
		data, ok = inquiry(cdb, blockSize == iscsiDiskBlockSize, t)
		if !ok {
			return s.checkCondition(itt, 0x05, 0x24, 0x00) // invalid field in CDB
		}
	case 0x03:
		data = fixedSense(0, 0, 0)
	case 0x25:
		data = make([]byte, 8)
		last := uint32(0)
		if blocks > 0 {
			if blocks-1 > 0xffffffff {
				last = 0xffffffff
			} else {
				last = uint32(blocks - 1)
			}
		}
		binary.BigEndian.PutUint32(data[:4], last)
		binary.BigEndian.PutUint32(data[4:8], uint32(blockSize))
	case 0x9e:
		if cdb[1]&0x1f != 0x10 {
			return s.checkCondition(itt, 0x05, 0x24, 0x00)
		}
		data = make([]byte, 32)
		if blocks > 0 {
			binary.BigEndian.PutUint64(data[:8], blocks-1)
		}
		binary.BigEndian.PutUint32(data[8:12], uint32(blockSize))
	case 0xa0: // REPORT LUNS (one LUN, address zero)
		data = make([]byte, 16)
		binary.BigEndian.PutUint32(data[:4], 8)
	case 0x1a:
		wp := byte(0)
		if t.readOnly {
			wp = 0x80
		}
		data = []byte{3, 0, wp, 0}
	case 0x5a:
		wp := byte(0)
		if t.readOnly {
			wp = 0x80
		}
		data = []byte{0, 6, 0, wp, 0, 0, 0, 0}
	case 0x08, 0x28, 0xa8, 0x88: // READ(6/10/12/16)
		lba, count, valid := readRange(cdb)
		if !valid || lba+count > blocks {
			return s.checkCondition(itt, 0x05, 0x21, 0x00)
		}
		if count == 0 {
			return s.good(itt)
		}
		size := count * uint64(blockSize)
		if size > 16<<20 {
			return s.checkCondition(itt, 0x05, 0x24, 0x00)
		}
		data = make([]byte, int(size))
		var n int
		var e error
		if t.overlay != nil {
			n, e = t.overlay.ReadAt(data, int64(lba*uint64(blockSize)))
		} else if isISO {
			n, e = file.ReadAt(data, int64(lba*uint64(blockSize)))
		} else {
			base, openErr := s.baseImage(t)
			if openErr != nil {
				return s.checkCondition(itt, 0x02, 0x3a, 0x00)
			}
			n, e = base.ReadAt(data, int64(lba*uint64(blockSize)))
		}
		if e != nil && e != io.EOF {
			return s.checkCondition(itt, 0x02, 0x11, 0x00)
		}
		if n != len(data) {
			return s.checkCondition(itt, 0x02, 0x11, 0x00)
		}
		s.a.svcRequest("iscsi", s.remote, filepath.Base(t.path))
		s.a.svcBytes("iscsi", int64(n))
	case 0x0a, 0x2a, 0xaa, 0x8a: // WRITE(6/10/12/16)
		if t.readOnly {
			return s.checkCondition(itt, 0x07, 0x27, 0x00)
		}
		lba, count, valid := readWriteRange(cdb)
		if !valid || lba+count > blocks {
			return s.checkCondition(itt, 0x05, 0x21, 0x00)
		}
		if count == 0 {
			return s.good(itt)
		}
		if count*uint64(blockSize) > 16<<20 {
			return s.checkCondition(itt, 0x05, 0x24, 0x00)
		}
		want := int(count * uint64(blockSize))
		if len(immediate) > want {
			return s.checkCondition(itt, 0x05, 0x24, 0x00)
		}
		if err := s.receiveWriteData(t, itt, file, int64(lba*uint64(blockSize)), immediate, want); err != nil {
			if isISCSIClientDisconnect(err) {
				return err
			}
			iscsiLogf("write:"+s.remote+err.Error(), "iSCSI %s: write of %d bytes at block %d failed: %v", s.remote, want, lba, err)
			return s.checkCondition(itt, 0x04, 0x08, 0x00)
		}
		return s.good(itt)
	default:
		return s.checkCondition(itt, 0x05, 0x20, 0x00) // invalid command operation code
	}
	// The CDB's allocation length caps what is returned for these.
	allocation := uint64(0)
	switch cdb[0] {
	case 0x12, 0x03, 0x1a:
		allocation = uint64(cdb[4])
		if cdb[0] == 0x12 {
			allocation = uint64(binary.BigEndian.Uint16(cdb[3:5]))
		}
	case 0x5a:
		allocation = uint64(binary.BigEndian.Uint16(cdb[7:9]))
	case 0xa0:
		allocation = uint64(binary.BigEndian.Uint32(cdb[6:10]))
	}
	if allocation > 0 && uint64(len(data)) > allocation {
		data = data[:allocation]
	}
	return s.reply(itt, data)
}

// reply sends data to the initiator (limited to what it said it expects) and
// the final status, with the residual count the initiator checks.
func (s *iscsiSession) reply(itt, data []byte) error {
	if len(data) == 0 {
		return s.good(itt)
	}
	if uint32(len(data)) > s.cur.edtl {
		s.cur.over = len(data) - int(s.cur.edtl)
		data = data[:s.cur.edtl]
	}
	if len(data) > 0 {
		if err := s.dataIn(itt, data); err != nil {
			return err
		}
	}
	return s.good(itt)
}

func readRange(cdb []byte) (uint64, uint64, bool) {
	switch cdb[0] {
	case 0x08, 0x0a:
		lba := uint64(cdb[1]&0x1f)<<16 | uint64(cdb[2])<<8 | uint64(cdb[3])
		count := uint64(cdb[4])
		if count == 0 {
			count = 256
		}
		return lba, count, true
	case 0x28, 0x2a:
		return uint64(binary.BigEndian.Uint32(cdb[2:6])), uint64(binary.BigEndian.Uint16(cdb[7:9])), true
	case 0xa8, 0xaa:
		return uint64(binary.BigEndian.Uint32(cdb[2:6])), uint64(binary.BigEndian.Uint32(cdb[6:10])), true
	case 0x88, 0x8a:
		return binary.BigEndian.Uint64(cdb[2:10]), uint64(binary.BigEndian.Uint32(cdb[10:14])), true
	default:
		return 0, 0, false
	}
}

func readWriteRange(cdb []byte) (uint64, uint64, bool) {
	return readRange(cdb)
}

func (s *iscsiSession) receiveWriteData(target iscsiTarget, itt []byte, file *os.File, fileOffset int64, data []byte, want int) error {
	if len(data) > want {
		return errors.New("immediate data exceeds SCSI write length")
	}
	if len(data) == want {
		_, err := writeTargetAt(target, file, data, fileOffset)
		return err
	}
	// Collect the whole command (16 MB at most) and store it in one go, so an
	// overlay flushes its file once per command and not once per packet.
	all := make([]byte, want)
	copy(all, data)
	burst := s.maxBurst
	if burst <= 0 || burst > 256<<10 {
		burst = 256 << 10
	}
	for offset := len(data); offset < want; {
		chunk := want - offset
		if chunk > burst {
			chunk = burst
		}
		r2t := make([]byte, 48)
		r2t[0], r2t[1] = 0x31, 0x80
		copy(r2t[16:20], itt)
		ttt := binary.BigEndian.Uint32(itt) ^ uint32(offset) ^ 0xa55a0000
		binary.BigEndian.PutUint32(r2t[20:24], ttt)
		s.seq(r2t, false)
		binary.BigEndian.PutUint32(r2t[24:28], s.statSN) // R2T carries the next StatSN without using it
		binary.BigEndian.PutUint32(r2t[36:40], uint32(offset/burst))
		binary.BigEndian.PutUint32(r2t[40:44], uint32(offset))
		binary.BigEndian.PutUint32(r2t[44:48], uint32(chunk))
		if err := writeISCSIPDU(s.conn, r2t, nil); err != nil {
			return err
		}
		received := 0
		for received < chunk {
			h, p, err := readISCSIPDU(s.conn)
			if err != nil {
				return err
			}
			if h[0]&0x3f != 0x05 {
				s.pending = append(s.pending, iscsiPDU{h, p}) // another command: answer it afterwards
				continue
			}
			if !bytes.Equal(h[16:20], itt) {
				continue // data of an earlier write that was abandoned
			}
			if !bytes.Equal(h[16:20], itt) || binary.BigEndian.Uint32(h[20:24]) != ttt || binary.BigEndian.Uint32(h[40:44]) != uint32(offset+received) || len(p) == 0 || received+len(p) > chunk {
				return fmt.Errorf("invalid iSCSI Data-Out while writing disk")
			}
			copy(all[offset+received:], p)
			received += len(p)
		}
		offset += chunk
	}
	_, err := writeTargetAt(target, file, all, fileOffset)
	return err
}

func writeTargetAt(target iscsiTarget, file *os.File, data []byte, offset int64) (int, error) {
	if target.overlay != nil {
		return target.overlay.WriteAt(data, offset)
	}
	if file == nil {
		return 0, errors.New("target is read-only")
	}
	return file.WriteAt(data, offset)
}

// baseImage opens the read-only virtual view of a disk-base target once for
// the session and checks that its real virtual size matches the registry.
func (s *iscsiSession) baseImage(t iscsiTarget) (diskImage, error) {
	if s.base != nil {
		return s.base, nil
	}
	img, err := openDiskImage(t.path, false)
	if err != nil {
		return nil, err
	}
	if img.Size() != t.size {
		img.Close()
		return nil, errors.New("base disk image size does not match its registered capacity")
	}
	s.base = img
	return img, nil
}

// iscsiSerial is a stable, unique serial number per target: Windows tells disks
// apart by it, so two targets must never share one.
func iscsiSerial(t iscsiTarget) string {
	id := strings.ToUpper(strings.NewReplacer("-", "", ":", "").Replace(t.id))
	if t.mac != "" {
		id += strings.ToUpper(t.mac)
	}
	if len(id) > 20 {
		id = id[len(id)-20:]
	}
	return "EPXE" + id
}

func inquiry(cdb []byte, disk bool, t iscsiTarget) ([]byte, bool) {
	devType := byte(0x05) // CD/DVD
	product := "ISO Image       "
	if disk {
		devType, product = 0x00, "Virtual Disk    "
	}
	serial := iscsiSerial(t)
	if cdb[1]&1 != 0 {
		switch cdb[2] {
		case 0x00:
			return []byte{devType, 0x00, 0, 3, 0x00, 0x80, 0x83}, true
		case 0x80:
			return append([]byte{devType, 0x80, 0, byte(len(serial))}, serial...), true
		case 0x83:
			id := "Bootbeam " + product + serial
			des := append([]byte{0x02, 0x01, 0, byte(len(id))}, id...) // ASCII, LUN, T10 vendor ID
			return append([]byte{devType, 0x83, byte(len(des) >> 8), byte(len(des))}, des...), true
		}
		return nil, false
	}
	r := make([]byte, 36)
	r[0], r[2], r[3], r[4] = devType, 0x06, 0x02, 31
	if !disk {
		r[1] = 0x80 // removable media
	}
	copy(r[8:16], "Bootbeam ")
	copy(r[16:32], product)
	copy(r[32:36], "0001")
	return r, true
}

// dataIn sends data in Data-In PDUs no larger than the initiator accepts, and
// ends every burst with the F bit as MaxBurstLength requires.
func (s *iscsiSession) dataIn(itt, data []byte) error {
	chunkSize := s.initMRDSL
	if chunkSize > 256<<10 {
		chunkSize = 256 << 10
	}
	if chunkSize < 512 {
		chunkSize = 512
	}
	burst := s.maxBurst
	if burst < chunkSize {
		burst = chunkSize
	}
	inBurst := 0
	for offset := 0; offset < len(data); {
		n := len(data) - offset
		if n > chunkSize {
			n = chunkSize
		}
		if n > burst-inBurst {
			n = burst - inBurst
		}
		end := offset + n
		inBurst += n
		h := make([]byte, 48)
		h[0] = 0x25
		if end == len(data) || inBurst >= burst {
			h[1] = 0x80
			inBurst = 0
		}
		copy(h[16:20], itt)
		binary.BigEndian.PutUint32(h[20:24], 0xffffffff)
		binary.BigEndian.PutUint32(h[36:40], s.cur.dataSN)
		binary.BigEndian.PutUint32(h[40:44], uint32(offset))
		s.seq(h, false)
		if err := writeISCSIPDU(s.conn, h, data[offset:end]); err != nil {
			return err
		}
		s.cur.dataSN++
		s.cur.sent += n
		offset = end
	}
	return nil
}

func (s *iscsiSession) good(itt []byte) error { return s.scsiResponse(itt, 0, nil) }

func (s *iscsiSession) checkCondition(itt []byte, key, asc, ascq byte) error {
	return s.scsiResponse(itt, 2, fixedSense(key, asc, ascq))
}

func (s *iscsiSession) scsiResponse(itt []byte, status byte, sense []byte) error {
	h := make([]byte, 48)
	h[0], h[1], h[3] = 0x21, 0x80, status
	copy(h[16:20], itt)
	s.seq(h, true)
	binary.BigEndian.PutUint32(h[36:40], s.cur.dataSN) // ExpDataSN: Data-In PDUs sent
	if s.cur.read {
		switch {
		case s.cur.over > 0:
			h[1] |= 0x04 // overflow
			binary.BigEndian.PutUint32(h[44:48], uint32(s.cur.over))
		case s.cur.edtl > uint32(s.cur.sent):
			h[1] |= 0x02 // underflow
			binary.BigEndian.PutUint32(h[44:48], s.cur.edtl-uint32(s.cur.sent))
		}
	}
	if len(sense) > 0 {
		payload := make([]byte, 2+len(sense))
		binary.BigEndian.PutUint16(payload[:2], uint16(len(sense)))
		copy(payload[2:], sense)
		sense = payload
	}
	return writeISCSIPDU(s.conn, h, sense)
}

func fixedSense(key, asc, ascq byte) []byte {
	s := make([]byte, 18)
	s[0], s[2], s[7], s[12], s[13] = 0x70, key, 10, asc, ascq
	return s
}
