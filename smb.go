package main

// A small read-only SMB2 server. Windows Setup (and WinPE) can speak SMB
// natively, but it cannot mount an HTTP URL; this is what lets Setup find
// install.wim. The share is backed by the same ISO reader used by the web
// server, so nothing is extracted to disk.
//
// Deliberately narrow: SMB 2.0.1/2.0.2, signing enabled but not required, no
// encryption, no writes, no named pipes. That is all WinPE needs to open and
// read files. NTLMv2 credentials are checked, though the ISO is also
// downloadable over the unauthenticated HTTP endpoint.

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

const (
	smbDialect200 = 0x0000 // Windows Vista RTM direct SMB2 negotiate
	smbDialect201 = 0x0201
	smbDialect202 = 0x0202
	smbDialect210 = 0x0210
	smbHeaderSize = 64
)

const smbDialect201WireRevision = 0x0006

const smbSecuritySigningEnabled = 0x0001

const (
	smbCmdNegotiate      = 0x0000
	smbCmdSessionSetup   = 0x0001
	smbCmdLogoff         = 0x0002
	smbCmdTreeConnect    = 0x0003
	smbCmdTreeDisconnect = 0x0004
	smbCmdCreate         = 0x0005
	smbCmdClose          = 0x0006
	smbCmdFlush          = 0x0007
	smbCmdRead           = 0x0008
	smbCmdWrite          = 0x0009
	smbCmdLock           = 0x000A
	smbCmdIoctl          = 0x000B
	smbCmdCancel         = 0x000C
	smbCmdEcho           = 0x000D
	smbCmdQueryDirectory = 0x000E
	smbCmdChangeNotify   = 0x000F
	smbCmdQueryInfo      = 0x0010
	smbCmdSetInfo        = 0x0011
	smbCmdOplockBreak    = 0x0012
)

const (
	smbFlagServerToRedir = 0x00000001
	smbFlagAsync         = 0x00000002
	smbFlagRelated       = 0x00000004
	smbFlagSigned        = 0x00000008
)

const (
	statusSuccess             = 0x00000000
	statusMoreProcessing      = 0xC0000016
	statusAccessDenied        = 0xC0000022
	statusObjectNameNotFound  = 0xC0000034
	statusObjectPathNotFound  = 0xC000003A
	statusEndOfFile           = 0xC0000011
	statusNotImplemented      = 0xC0000002
	statusInvalidParameter    = 0xC000000D
	statusNoMoreFiles         = 0x80000006
	statusBufferOverflow      = 0x80000005
	statusFileIsADirectory    = 0xC00000BA
	statusNotADirectory       = 0xC0000103
	statusNotSupported        = 0xC00000BB
	statusFileClosed          = 0xC0000128
	statusBadNetworkName      = 0xC00000CC
	statusLogonFailure        = 0xC000006D
	statusInvalidInfoClass    = 0xC0000003
	statusNoEasOnFile         = 0xC0000052
	statusInvalidDeviceReq    = 0xC0000010
	statusNetworkNameDeleted  = 0xC00000C9
	statusInvalidHandle       = 0xC0000008
	statusDiskFull            = 0xC000007F
	statusMediaWriteProtected = 0xC00000A2
	statusFSDriverRequired    = 0xC000019C
)

const (
	fsctlValidateNegotiateInfo     = 0x00140204
	fsctlQueryNetworkInterfaceInfo = 0x001401FC
	fsctlDFSGetReferrals           = 0x00060194
	fsctlDFSGetReferralsEx         = 0x000601B0
)

const (
	fileDirectoryFile    = 0x00000001
	fileNonDirectoryFile = 0x00000040
)

const (
	smbDirRestart = 0x01
	smbDirSingle  = 0x02
	smbDirReopen  = 0x10
)

const (
	fileAttrReadonly  = 0x00000001
	fileAttrHidden    = 0x00000002
	fileAttrSystem    = 0x00000004
	fileAttrDirectory = 0x00000010
	fileAttrArchive   = 0x00000020
	fileAttrNormal    = 0x00000080
)

const (
	smbInfoFile       = 0x01
	smbInfoFileSystem = 0x02
	smbInfoSecurity   = 0x03
)

// smbServer listens on TCP 445 and resolves share names to ISO readers.
type smbServer struct {
	ln    net.Listener
	a     *App
	start time.Time
	guid  [16]byte
	once  sync.Once
	mu    sync.Mutex
	conns map[net.Conn]bool
}

// startSMBAt starts the read-only SMB server. addr is normally ":445"; a high
// port is useful for testing and for hosts that already run an SMB server.
func startSMBAt(a *App, addr string) (*smbServer, error) {
	if addr == "" {
		addr = ":445"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &smbServer{ln: ln, a: a, start: time.Now(), conns: map[net.Conn]bool{}}
	rand.Read(s.guid[:])
	go s.serve()
	log.Printf("Windows install SMB share listening on %s", ln.Addr())
	return s, nil
}

func (s *smbServer) Close() error {
	var err error
	s.once.Do(func() {
		err = s.ln.Close()
		s.mu.Lock()
		for c := range s.conns {
			c.Close()
		}
		s.mu.Unlock()
	})
	return err
}

func (s *smbServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		if tc, ok := conn.(*net.TCPConn); ok {
			tc.SetNoDelay(true)
		}
		s.mu.Lock()
		s.conns[conn] = true
		s.mu.Unlock()
		go s.handle(conn)
	}
}

func (s *smbServer) handle(conn net.Conn) {
	s.a.svcSession("smb", 1)
	defer s.a.svcSession("smb", -1)
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		conn.Close()
	}()
	c := &smbConn{
		srv:     s,
		c:       conn,
		trees:   map[uint32]*isoFS{},
		ipc:     map[uint32]bool{},
		handles: map[uint64]*smbHandle{},
	}
	c.serve()
}

// share maps an SMB share name to an ISO. Share names are Bootbeam image IDs;
// Windows install media, Windows 2000/XP/2003 Setup media and Linux boot trees
// are exposed (all read-only).
func (s *smbServer) share(name string) (*isoFS, bool) {
	im, iso := s.a.findImage(strings.ToLower(name))
	if im == nil || iso == nil || (im.Mode != "wimboot" && im.Mode != "winnt32" && im.Mode != "linux") {
		return nil, false
	}
	return iso, true
}

type smbConn struct {
	srv *smbServer
	c   net.Conn

	negotiated      bool
	dialect         uint16
	dialectRevision uint16 // legacy wire revision for Vista RTM
	authStage       int
	authed          bool
	sessionID       uint64
	challenge       [8]byte
	spnego          bool
	sessKey         []byte

	trees      map[uint32]*isoFS
	ipc        map[uint32]bool
	handles    map[uint64]*smbHandle
	nextTree   uint32
	nextHandle uint64
}

type smbHandle struct {
	id      uint64
	iso     *isoFS
	path    string
	ent     isoEntry
	rd      fileReader
	isDir   bool
	entries []isoEntry
	pos     int
	started bool
}

type smbCtx struct {
	lastFile uint64
	hasFile  bool
}

type smbResult struct {
	body   []byte
	status uint32
	sessID uint64
	treeID uint32
	skip   bool
	// quiet marks failures that clients cause on purpose (for example asking
	// for an optional FSCTL), so they are not logged as errors.
	quiet bool
}

func smbErr(status uint32) smbResult {
	// Error responses still need the SMB2 ERROR Response body (StructureSize 9);
	// some clients refuse to parse an empty one.
	b := make([]byte, 8)
	put16(b, 9)
	return smbResult{body: b, status: status}
}

func smbSimple() []byte { return []byte{4, 0, 0, 0} }

func put16(b []byte, v uint16) { binary.LittleEndian.PutUint16(b, v) }
func put32(b []byte, v uint32) { binary.LittleEndian.PutUint32(b, v) }
func put64(b []byte, v uint64) { binary.LittleEndian.PutUint64(b, v) }

func round8(n int) int { return (n + 7) &^ 7 }

func smbUTF16(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, len(u)*2)
	for i, v := range u {
		binary.LittleEndian.PutUint16(b[i*2:], v)
	}
	return b
}

func smbString(b []byte) string {
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[i*2:])
	}
	return string(utf16.Decode(u))
}

func filetime(t time.Time) uint64 {
	if t.IsZero() {
		return 0
	}
	return uint64(t.Unix())*10000000 + uint64(t.Nanosecond()/100) + 116444736000000000
}

func (c *smbConn) serve() {
	defer c.c.Close()
	log.Printf("SMB: connection from %s", c.c.RemoteAddr())
	for {
		frame, err := readSMBFrame(c.c)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				log.Printf("SMB: read from %s: %v", c.c.RemoteAddr(), err)
			}
			return
		}
		switch {
		case len(frame) >= 4 && frame[0] == 0xff && frame[1] == 'S' && frame[2] == 'M' && frame[3] == 'B':
			// Windows clients first ask with an SMB1 NEGOTIATE that offers
			// "SMB 2.002"/"SMB 2.???". Replying to it with an SMB2 NEGOTIATE
			// response is how an SMB2-only server gets them to continue in SMB2.
			if err := c.smb1Negotiate(frame); err != nil {
				log.Printf("SMB: SMB1 probe from %s: %v", c.c.RemoteAddr(), err)
				return
			}
		case len(frame) >= 4 && frame[0] == 0xfe && frame[1] == 'S' && frame[2] == 'M' && frame[3] == 'B':
			if err := c.handleFrame(frame); err != nil {
				log.Printf("SMB: closing %s: %v", c.c.RemoteAddr(), err)
				return
			}
		default:
			log.Printf("SMB: unexpected frame from %s: % x", c.c.RemoteAddr(), frame[:minInt(8, len(frame))])
			return
		}
	}
}

func readSMBFrame(r io.Reader) ([]byte, error) {
	var l [4]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint32(l[:]))
	if n < smbHeaderSize || n > 32<<20 {
		return nil, fmt.Errorf("bad SMB frame length %d", n)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	return b, nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func writeSMBFrame(w io.Writer, b []byte) error {
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], uint32(len(b)))
	if _, err := w.Write(l[:]); err != nil {
		return err
	}
	_, err := w.Write(b)
	return err
}

func (c *smbConn) handleFrame(frame []byte) error {
	var out []byte
	ctx := &smbCtx{}
	off := 0
	lastTree := uint32(0)
	lastSess := uint64(0)
	reqSigned := false
	if len(frame) >= smbHeaderSize && le32(frame[16:])&smbFlagSigned != 0 {
		reqSigned = true
		if !c.verifyMessage(frame) {
			log.Printf("SMB: %s SIGNATURE MISMATCH", c.c.RemoteAddr())
		}
	}
	for off+smbHeaderSize <= len(frame) {
		hdr := frame[off : off+smbHeaderSize]
		if hdr[0] != 0xfe || hdr[1] != 'S' || hdr[2] != 'M' || hdr[3] != 'B' {
			return errors.New("bad SMB2 header")
		}
		next := int(le32(hdr[20:]))
		end := len(frame)
		if next > 0 {
			end = off + next
			if end > len(frame) || end < off+smbHeaderSize {
				return errors.New("bad compound request")
			}
		}
		body := frame[off+smbHeaderSize : end]
		cmd := le16(hdr[12:])
		msgID := le64(hdr[24:])
		flags := le32(hdr[16:])
		treeID := le32(hdr[36:])
		sessID := le64(hdr[40:])
		creditReq := le16(hdr[14:])
		charge := le16(hdr[6:])
		if flags&smbFlagRelated != 0 {
			if treeID == 0 {
				treeID = lastTree
			}
			if sessID == 0 {
				sessID = lastSess
			}
		}
		res := c.dispatch(cmd, body, treeID, sessID, flags, ctx)
		// 0xC0000016 (more processing) and 0x80000006 (no more files) are
		// normal parts of session setup and directory enumeration.
		if res.status != 0 && res.status != statusMoreProcessing && res.status != statusNoMoreFiles && !res.quiet {
			log.Printf("SMB: %s %s failed: %08x", c.c.RemoteAddr(), smbCmdName(cmd), res.status)
		}
		// Trace the request sequence: a client that stops after the IPC$ tree
		// connect and then waits has nothing else to log, so the last command
		// must be visible. Reads are skipped to keep the log small.
		if res.status == 0 && cmd != smbCmdRead && cmd != smbCmdWrite && cmd != smbCmdEcho {
			log.Printf("SMB: %s %s ok tree=%d", c.c.RemoteAddr(), smbCmdName(cmd), treeID)
		}
		if res.treeID != 0 {
			treeID = res.treeID
		}
		if res.sessID != 0 {
			sessID = res.sessID
		}
		if !res.skip {
			cr := creditReq
			if cr == 0 {
				cr = 1
			}
			if cr > 64 {
				cr = 64
			}
			ch := charge
			if c.dialect == smbDialect200 || c.dialect == smbDialect201 {
				ch = 0
				if cr > 1 {
					cr = 1
				}
			}
			out = append(out, smbResponseFrame(cmd, msgID, treeID, sessID, ch, cr, res, next > 0)...)
		}
		lastTree, lastSess = treeID, sessID
		if next <= 0 {
			break
		}
		off += next
	}
	if len(out) > 0 {
		if reqSigned {
			c.signMessage(out)
		}
		return writeSMBFrame(c.c, out)
	}
	return nil
}

// verifyMessage checks an SMB2 signature. Only called for requests that carry
// the SMB2_FLAGS_SIGNED bit.
func (c *smbConn) verifyMessage(msg []byte) bool {
	if len(c.sessKey) == 0 || len(msg) < smbHeaderSize {
		return false
	}
	sig := msg[48:64]
	cp := append([]byte(nil), msg...)
	for i := 48; i < 64; i++ {
		cp[i] = 0
	}
	mac := hmac.New(sha256.New, c.sessKey)
	mac.Write(cp)
	return hmac.Equal(sig, mac.Sum(nil)[:16])
}

// signMessage signs an SMB2 response frame in place (HMAC-SHA256, SMB 2.0.2).
func (c *smbConn) signMessage(msg []byte) {
	if len(c.sessKey) == 0 || len(msg) < smbHeaderSize {
		return
	}
	put32(msg[16:], le32(msg[16:])|smbFlagSigned)
	for i := 48; i < 64; i++ {
		msg[i] = 0
	}
	mac := hmac.New(sha256.New, c.sessKey)
	mac.Write(msg)
	copy(msg[48:64], mac.Sum(nil)[:16])
}

// smbResponseFrame builds one SMB2 response message. compound tells it to set
// NextCommand so several responses can share a frame.
func smbResponseFrame(cmd uint16, msgID uint64, treeID uint32, sessID uint64, charge, credit uint16, res smbResult, compound bool) []byte {
	r := make([]byte, smbHeaderSize+len(res.body))
	r[0], r[1], r[2], r[3] = 0xfe, 'S', 'M', 'B'
	put16(r[4:], smbHeaderSize)
	put16(r[6:], charge)
	put32(r[8:], res.status)
	put16(r[12:], cmd)
	put16(r[14:], credit)
	put32(r[16:], smbFlagServerToRedir)
	put64(r[24:], msgID)
	put32(r[36:], treeID)
	put64(r[40:], sessID)
	copy(r[smbHeaderSize:], res.body)
	if compound {
		for len(r)%8 != 0 {
			r = append(r, 0)
		}
		put32(r[20:], uint32(len(r)))
	}
	return r
}

// smb1Negotiate answers SMB1-style negotiation probes with an SMB2 NEGOTIATE
// response for the matching SMB2 dialect.
func (c *smbConn) smb1Negotiate(frame []byte) error {
	if len(frame) < 35 || frame[4] != 0x72 { // SMB_COM_NEGOTIATE
		return errors.New("not an SMB1 negotiate")
	}
	if frame[32] != 0 { // WordCount must be 0
		return errors.New("odd SMB1 negotiate")
	}
	bc := int(le16(frame[33:]))
	if 35+bc > len(frame) {
		bc = len(frame) - 35
	}
	buf := frame[35 : 35+bc]
	var dialects []string
	dialect := uint16(0)
	for _, s := range bytes.Split(buf, []byte{0}) {
		if len(s) > 0 && s[0] == 0x02 {
			s = s[1:]
		}
		if len(s) > 0 {
			name := string(s)
			dialects = append(dialects, name)
			switch strings.ToUpper(name) {
			case "SMB 2.001":
				if dialect == 0 {
					dialect = smbDialect201
					c.dialectRevision = smbDialect201WireRevision
				}
			case "SMB 2.002", "SMB 2.???":
				dialect = smbDialect202
				c.dialectRevision = 0
			}
		}
	}
	log.Printf("SMB: SMB1 negotiate probe from %s dialects %q", c.c.RemoteAddr(), dialects)
	if dialect == 0 {
		return errors.New("client offered no SMB2 dialect")
	}
	c.negotiated = true
	c.dialect = dialect
	credit := uint16(32)
	if dialect == smbDialect201 {
		credit = 1
	}
	res := smbResult{body: c.negotiateResponse()}
	return writeSMBFrame(c.c, smbResponseFrame(smbCmdNegotiate, 0, 0, 0, 0, credit, res, false))
}

func (c *smbConn) dispatch(cmd uint16, body []byte, treeID uint32, sessID uint64, flags uint32, ctx *smbCtx) smbResult {
	if flags&smbFlagAsync != 0 && cmd != smbCmdCancel {
		res := smbErr(statusNotSupported)
		if cmd == smbCmdIoctl {
			res.quiet = true // clients send optional IOCTLs asynchronously
		}
		return res
	}
	switch cmd {
	case smbCmdNegotiate:
		return c.negotiate(body)
	case smbCmdSessionSetup:
		return c.sessionSetup(body, sessID)
	case smbCmdLogoff:
		c.authed = false
		c.sessionID = 0
		return smbResult{body: smbSimple()}
	case smbCmdEcho:
		return smbResult{body: smbSimple()}
	case smbCmdTreeConnect:
		return c.treeConnect(body)
	}
	if !c.authed {
		return smbErr(statusAccessDenied)
	}
	switch cmd {
	case smbCmdTreeDisconnect:
		delete(c.trees, treeID)
		delete(c.ipc, treeID)
		return smbResult{body: smbSimple()}
	case smbCmdCreate:
		return c.create(body, treeID, flags, ctx)
	case smbCmdClose:
		return c.close(body, flags, ctx)
	case smbCmdFlush:
		return smbResult{body: smbSimple()}
	case smbCmdRead:
		return c.read(body, flags, ctx)
	case smbCmdWrite:
		return smbErr(statusMediaWriteProtected)
	case smbCmdQueryDirectory:
		return c.queryDirectory(body, flags, ctx)
	case smbCmdQueryInfo:
		return c.queryInfo(body, treeID, flags, ctx)
	case smbCmdSetInfo:
		return smbErr(statusMediaWriteProtected)
	case smbCmdIoctl:
		return c.ioctl(body, treeID)
	case smbCmdCancel:
		return smbResult{skip: true}
	case smbCmdLock:
		// Windows Setup locks INI files (Product.ini, Lang.ini) before reading
		// them; refusing with STATUS_NOT_SUPPORTED makes Vista RTM fail with
		// "Windows could not determine the language to use for Setup".
		return smbResult{body: smbSimple()}
	case smbCmdChangeNotify, smbCmdOplockBreak:
		// A read-only share: change notifications and oplock breaks are
		// refused on purpose, so they are not errors worth logging.
		res := smbErr(statusNotSupported)
		res.quiet = true
		return res
	}
	return smbErr(statusNotImplemented)
}

func smbCmdName(cmd uint16) string {
	switch cmd {
	case smbCmdNegotiate:
		return "NEGOTIATE"
	case smbCmdSessionSetup:
		return "SESSION_SETUP"
	case smbCmdLogoff:
		return "LOGOFF"
	case smbCmdTreeConnect:
		return "TREE_CONNECT"
	case smbCmdTreeDisconnect:
		return "TREE_DISCONNECT"
	case smbCmdCreate:
		return "CREATE"
	case smbCmdClose:
		return "CLOSE"
	case smbCmdFlush:
		return "FLUSH"
	case smbCmdRead:
		return "READ"
	case smbCmdWrite:
		return "WRITE"
	case smbCmdIoctl:
		return "IOCTL"
	case smbCmdEcho:
		return "ECHO"
	case smbCmdQueryDirectory:
		return "QUERY_DIRECTORY"
	case smbCmdQueryInfo:
		return "QUERY_INFO"
	case smbCmdSetInfo:
		return "SET_INFO"
	}
	return fmt.Sprintf("CMD-%d", cmd)
}

func (c *smbConn) negotiate(body []byte) smbResult {
	if len(body) < 36 {
		log.Printf("SMB: short NEGOTIATE body from %s: len=%d data=% x",
			c.c.RemoteAddr(), len(body), body)
		return smbErr(statusInvalidParameter)
	}

	count := int(binary.LittleEndian.Uint16(body[2:4]))

	var ds []string
	var offered []uint16
	for i := 0; i < count && 36+2*i+2 <= len(body); i++ {
		d := le16(body[36+2*i:])
		offered = append(offered, d)
		ds = append(ds, fmt.Sprintf("%04x", d))
	}
	log.Printf("SMB: negotiate from %s dialects %s", c.c.RemoteAddr(), strings.Join(ds, ","))
	// Answer with the best dialect both sides know. SMB 2.1 matters for Linux:
	// current kernels refuse to mount a server that negotiates 2.0.2 unless
	// they were built with legacy dialects enabled, which many are not.
	dialect, ok := pickDialect(offered)
	if !ok {
		log.Printf("SMB: no common dialect with %s", c.c.RemoteAddr())
		return smbErr(statusNotSupported)
	}
	c.dialect = dialect
	if dialect == smbDialect200 {
		c.dialectRevision = smbDialect201WireRevision
	} else {
		c.dialectRevision = 0
	}
	c.negotiated = true
	return smbResult{body: c.negotiateResponse()}
}

// pickDialect returns the highest dialect this server implements that the
// client offered.
func pickDialect(offered []uint16) (uint16, bool) {
	best := uint16(0)
	found := false
	for _, d := range offered {
		if d != smbDialect200 && d != smbDialect201 && d != smbDialect202 && d != smbDialect210 {
			continue
		}
		if !found || d > best {
			best = d
			found = true
		}
	}
	return best, found
}

// negotiateResponse is the SMB2 NEGOTIATE response body, shared by the direct
// SMB2 path and the SMB1 probe answer.
func (c *smbConn) negotiateResponse() []byte {
	blob := smbMechList()
	b := make([]byte, 64+len(blob))
	put16(b[0:], 65)
	put16(b[2:], smbSecuritySigningEnabled)
	revision := c.dialect
	if c.dialectRevision != 0 {
		revision = c.dialectRevision
	}
	put16(b[4:], revision)
	put16(b[6:], 0)
	copy(b[8:24], c.srv.guid[:])
	put32(b[24:], 0) // capabilities
	put32(b[28:], 65536)
	put32(b[32:], 65536)
	put32(b[36:], 65536)
	put64(b[40:], filetime(time.Now()))
	put64(b[48:], filetime(c.srv.start))
	put16(b[56:], 64+64) // security buffer offset
	put16(b[58:], uint16(len(blob)))
	if len(blob) > 0 {
		copy(b[64:], blob)
	}
	return b
}

func (c *smbConn) sessionSetup(body []byte, sessID uint64) smbResult {
	if len(body) < 24 || !c.negotiated {
		return smbErr(statusInvalidParameter)
	}
	secOff := int(le16(body[12:]))
	secLen := int(le16(body[14:]))
	var token []byte
	if secLen > 0 && secOff >= smbHeaderSize && secOff-smbHeaderSize+secLen <= len(body) {
		token = body[secOff-smbHeaderSize : secOff-smbHeaderSize+secLen]
	}
	log.Printf("SMB: session setup from %s stage=%d token=%d", c.c.RemoteAddr(), c.authStage, len(token))
	if c.authStage == 0 {
		c.spnego = !bytes.HasPrefix(token, []byte("NTLMSSP\x00"))
		raw := token
		if c.spnego {
			if i := bytes.Index(token, []byte("NTLMSSP\x00")); i >= 0 {
				raw = token[i:]
			}
		}
		if !bytes.HasPrefix(raw, []byte("NTLMSSP\x00")) || len(raw) < 32 {
			return smbErr(statusLogonFailure)
		}
		rand.Read(c.challenge[:])
		t2 := c.makeType2()
		c.authStage = 1
		if sessID == 0 {
			sessID = c.newSessionID()
		}
		c.sessionID = sessID
		var out []byte
		if c.spnego {
			out = spnegoResp(1, t2)
		} else {
			out = t2
		}
		return smbResult{body: sessionSetupBody(out), status: statusMoreProcessing, sessID: sessID}
	}
	// Derive the NTLM session key from the share password so replies to signed
	// requests can be signed too. Windows signs FSCTL_VALIDATE_NEGOTIATE_INFO.
	t3, err := parseNTLMType3(token)
	if err != nil {
		log.Printf("SMB: session setup from %s: %v", c.c.RemoteAddr(), err)
		return smbErr(statusLogonFailure)
	}
	key, err := t3.sessionKey(c.srv.a.st.Config.SMBPass, c.challenge[:])
	if err != nil {
		log.Printf("SMB: login %q failed: %v", t3.user, err)
		return smbErr(statusLogonFailure)
	}
	c.sessKey = key
	c.authed = true
	var out []byte
	if c.spnego {
		out = spnegoResp(0, nil)
	}
	return smbResult{body: sessionSetupBody(out), sessID: sessID}
}

func sessionSetupBody(blob []byte) []byte {
	b := make([]byte, 8+len(blob))
	put16(b[0:], 9)
	put16(b[2:], 0)
	put16(b[4:], 64+8)
	put16(b[6:], uint16(len(blob)))
	copy(b[8:], blob)
	return b
}

func (c *smbConn) newSessionID() uint64 {
	for {
		var b [8]byte
		rand.Read(b[:])
		id := binary.LittleEndian.Uint64(b[:])
		if id != 0 {
			return id
		}
	}
}

// makeType2 builds an NTLMSSP CHALLENGE message. The target-info AV pairs make
// Windows send an NTLMv2 response instead of the old NTLMv1 form.
func (c *smbConn) makeType2() []byte {
	domain := smbUTF16("WORKGROUP")
	ti := ntlmTargetInfo()
	flags := uint32(0xA0888205)
	b := make([]byte, 48+len(domain)+len(ti))
	copy(b, []byte("NTLMSSP\x00"))
	put32(b[8:], 2)
	put16(b[12:], uint16(len(domain)))
	put16(b[14:], uint16(len(domain)))
	put32(b[16:], 48)
	put32(b[20:], flags)
	copy(b[24:32], c.challenge[:])
	put16(b[40:], uint16(len(ti)))
	put16(b[42:], uint16(len(ti)))
	put32(b[44:], uint32(48+len(domain)))
	copy(b[48:], domain)
	copy(b[48+len(domain):], ti)
	return b
}

func ntlmTargetInfo() []byte {
	var b []byte
	add := func(id uint16, val []byte) {
		var h [4]byte
		binary.LittleEndian.PutUint16(h[0:], id)
		binary.LittleEndian.PutUint16(h[2:], uint16(len(val)))
		b = append(b, h[:]...)
		b = append(b, val...)
	}
	add(1, smbUTF16("BOOTBEAM"))
	add(2, smbUTF16("WORKGROUP"))
	add(3, smbUTF16("bootbeam"))
	add(4, smbUTF16("workgroup"))
	var ts [8]byte
	binary.LittleEndian.PutUint64(ts[:], filetime(time.Now()))
	add(7, ts[:])
	add(0, nil)
	return b
}

func derLen(n int) []byte {
	switch {
	case n < 0x80:
		return []byte{byte(n)}
	case n < 0x100:
		return []byte{0x81, byte(n)}
	default:
		return []byte{0x82, byte(n >> 8), byte(n)}
	}
}

// smbMechList is the SPNEGO NegTokenInit blob advertising NTLMSSP. Windows
// expects the (silly) RFC4178 hint name, so keep it byte-for-byte.
func smbMechList() []byte {
	return []byte{
		0x60, 0x48, 0x06, 0x06, 0x2b, 0x06, 0x01, 0x05, 0x05, 0x02,
		0xa0, 0x3e, 0x30, 0x3c, 0xa0, 0x0e, 0x30, 0x0c, 0x06, 0x0a,
		0x2b, 0x06, 0x01, 0x04, 0x01, 0x82, 0x37, 0x02, 0x02, 0x0a,
		0xa3, 0x2a, 0x30, 0x28, 0xa0, 0x26, 0x1b, 0x24,
		'n', 'o', 't', '_', 'd', 'e', 'f', 'i', 'n', 'e', 'd', '_', 'i', 'n',
		'_', 'R', 'F', 'C', '4', '1', '7', '8', '@', 'p', 'l', 'e', 'a', 's',
		'e', '_', 'i', 'g', 'n', 'o', 'r', 'e',
	}
}

func derWrap(tag byte, content []byte) []byte {
	out := append([]byte{tag}, derLen(len(content))...)
	return append(out, content...)
}

func spnegoResp(state byte, token []byte) []byte {
	var inner []byte
	inner = append(inner, derWrap(0xa0, []byte{0x0a, 0x01, state})...)
	if state != 0 || token != nil {
		oid := []byte{0x06, 0x0a, 0x2b, 0x06, 0x01, 0x04, 0x01, 0x82, 0x37, 0x02, 0x02, 0x0a}
		inner = append(inner, derWrap(0xa1, oid)...)
	}
	if token != nil {
		inner = append(inner, derWrap(0xa2, derWrap(0x04, token))...)
	}
	return derWrap(0xa1, derWrap(0x30, inner))
}

func (c *smbConn) treeConnect(body []byte) smbResult {
	if len(body) < 8 {
		return smbErr(statusInvalidParameter)
	}
	po := int(le16(body[4:]))
	pl := int(le16(body[6:]))
	if po < smbHeaderSize || po-smbHeaderSize+pl > len(body) {
		return smbErr(statusInvalidParameter)
	}
	path := smbString(body[po-smbHeaderSize : po-smbHeaderSize+pl])
	path = strings.TrimRight(path, `\/`)
	share := path
	if i := strings.LastIndexByte(share, '\\'); i >= 0 {
		share = share[i+1:]
	}
	share = strings.ToLower(strings.TrimSpace(share))
	log.Printf("SMB: tree connect %q from %s", share, c.c.RemoteAddr())
	if share == "" {
		return smbErr(statusBadNetworkName)
	}
	if share == "ipc$" {
		// Windows opens IPC$ before/while using a share (credential checks,
		// share enumeration). Advertise an empty pipe share; named-pipe
		// creates on it are refused rather than failing the whole mount.
		c.nextTree++
		id := c.nextTree
		c.ipc[id] = true
		b := make([]byte, 16)
		put16(b[0:], 16)
		b[2] = 2 // pipe share
		put32(b[12:], 0x001F01FF)
		log.Printf("SMB: ipc$ connected")
		return smbResult{body: b, treeID: id}
	}
	iso, ok := c.srv.share(share)
	if !ok {
		return smbErr(statusBadNetworkName)
	}
	c.nextTree++
	id := c.nextTree
	c.trees[id] = iso
	b := make([]byte, 16)
	put16(b[0:], 16)
	b[2] = 1 // disk share
	put32(b[4:], 0)
	put32(b[8:], 0)
	put32(b[12:], 0x001200A9) // read + execute only
	log.Printf("SMB: share %q connected", share)
	if c.srv.a != nil {
		c.srv.a.smbConnect(c.ip())
	}
	return smbResult{body: b, treeID: id}
}

// ip returns the client address without the port.
func (c *smbConn) ip() string {
	if ta, ok := c.c.RemoteAddr().(*net.TCPAddr); ok {
		return ta.IP.String()
	}
	h, _, _ := net.SplitHostPort(c.c.RemoteAddr().String())
	return h
}

// ioctl answers the two control codes that are mandatory in practice:
// FSCTL_VALIDATE_NEGOTIATE_INFO, which Windows sends right after connecting
// and treats as fatal when it fails, and (benignly refused)
// FSCTL_QUERY_NETWORK_INTERFACE_INFO. Everything else is refused.
func (c *smbConn) ioctl(body []byte, treeID uint32) smbResult {
	if len(body) < 56 {
		return smbErr(statusInvalidParameter)
	}
	ctl := le32(body[4:])
	inOff := int(le32(body[24:]))
	inLen := int(le32(body[28:]))
	log.Printf("SMB: %s IOCTL %08x tree=%d", c.c.RemoteAddr(), ctl, treeID)
	switch ctl {
	case fsctlValidateNegotiateInfo:
		if inOff < smbHeaderSize || inLen < 24 || inOff-smbHeaderSize+inLen > len(body) {
			return smbErr(statusInvalidParameter)
		}
		in := body[inOff-smbHeaderSize : inOff-smbHeaderSize+inLen]
		count := int(le16(in[22:]))
		if 24+2*count > len(in) {
			return smbErr(statusInvalidParameter)
		}
		ok := count == 0 // empty list: client validates the negotiated dialect itself
		for i := 0; i < count; i++ {
			if le16(in[24+2*i:]) == c.dialect {
				ok = true
			}
		}
		if !ok {
			return smbErr(statusAccessDenied)
		}
		out := make([]byte, 24)
		put32(out[0:], 0) // capabilities: no DFS, no large MTU, no leases
		copy(out[4:20], c.srv.guid[:])
		put16(out[20:], smbSecuritySigningEnabled)
		put16(out[22:], c.dialect)
		return ioctlResponse(ctl, body[8:24], out)
	case fsctlQueryNetworkInterfaceInfo:
		return c.queryNetworkInterfaces(body[8:24])
	case fsctlDFSGetReferrals, fsctlDFSGetReferralsEx:
		// Not a DFS server. Windows 10 PE asks for a DFS referral before it
		// connects a share and treats STATUS_NOT_SUPPORTED as "try again",
		// retrying every 5 seconds until net use gives up with error 2.
		// MS-SMB2 requires STATUS_FS_DRIVER_REQUIRED for a non-DFS server.
		res := smbErr(statusFSDriverRequired)
		res.quiet = true
		return res
	}
	res := smbErr(statusNotSupported)
	res.quiet = true
	return res
}

// queryNetworkInterfaces answers FSCTL_QUERY_NETWORK_INTERFACE_INFO with one
// entry describing this connection. Windows 7 asks for it right after the tree
// connect, and refusing it makes the client stop using the share even though
// the tree connect itself succeeded.
func (c *smbConn) queryNetworkInterfaces(fileID []byte) smbResult {
	ta, ok := c.c.LocalAddr().(*net.TCPAddr)
	if !ok {
		res := smbErr(statusNotSupported)
		res.quiet = true
		return res
	}
	ip := ta.IP.To4()
	if ip == nil {
		res := smbErr(statusNotSupported)
		res.quiet = true
		return res
	}
	// SMB2_NETWORK_INTERFACE_INFO: Next, IfIndex, Capability, LinkSpeed,
	// then a 128-byte SOCKADDR_STORAGE.
	buf := make([]byte, 148)
	put32(buf[0:], 0)           // no next entry
	put32(buf[4:], 1)           // interface index
	put32(buf[8:], 1)           // capability: RSS
	put64(buf[12:], 1250000000) // link speed, bytes/s
	put16(buf[20:], 2)          // AF_INET
	put16(buf[22:], 445)        // port, big endian
	copy(buf[24:28], ip)        // IPv4 address
	return ioctlResponse(fsctlQueryNetworkInterfaceInfo, fileID, buf)
}

func ioctlResponse(ctl uint32, fileID []byte, out []byte) smbResult {
	b := make([]byte, 48+len(out))
	put16(b[0:], 49)
	put32(b[4:], ctl)
	if len(fileID) >= 16 {
		copy(b[8:24], fileID[:16])
	}
	put32(b[32:], smbHeaderSize+48) // output offset
	put32(b[36:], uint32(len(out))) // output count
	put32(b[40:], 1)                // FSCTL_IS_FSCTL
	copy(b[48:], out)
	return smbResult{body: b}
}

func (c *smbConn) findHandle(body []byte, off int, flags uint32, ctx *smbCtx) (*smbHandle, bool) {
	if off+16 > len(body) {
		return nil, false
	}
	id := le64(body[off:])
	if flags&smbFlagRelated != 0 && (id == 0 || id == ^uint64(0)) && ctx.hasFile {
		id = ctx.lastFile
	}
	h, ok := c.handles[id]
	return h, ok
}

func (c *smbConn) create(body []byte, treeID uint32, flags uint32, ctx *smbCtx) smbResult {
	if c.ipc[treeID] {
		// No named pipes (srvsvc, winreg, ...) are served. Refusing the pipe
		// is harmless; Windows falls back to plain share access.
		return smbErr(statusObjectNameNotFound)
	}
	iso := c.trees[treeID]
	if iso == nil {
		return smbErr(statusNetworkNameDeleted)
	}
	if len(body) < 56 {
		return smbErr(statusInvalidParameter)
	}
	nameOff := int(le16(body[44:]))
	nameLen := int(le16(body[46:]))
	createOpts := le32(body[40:])
	name := ""
	if nameLen > 0 {
		if nameOff < smbHeaderSize || nameOff-smbHeaderSize+nameLen > len(body) {
			return smbErr(statusInvalidParameter)
		}
		name = smbString(body[nameOff-smbHeaderSize : nameOff-smbHeaderSize+nameLen])
	}
	p := strings.Trim(strings.ReplaceAll(name, "\\", "/"), "/")
	log.Printf("SMB: %s CREATE %q", c.c.RemoteAddr(), p)
	var ent isoEntry
	var ok bool
	if p == "" {
		ent = iso.smbRoot()
		ok = true
	} else {
		ent, ok = iso.smbLookup(p)
	}
	if !ok {
		return smbErr(statusObjectNameNotFound)
	}
	if createOpts&fileDirectoryFile != 0 && !ent.dir {
		return smbErr(statusNotADirectory)
	}
	if createOpts&fileNonDirectoryFile != 0 && ent.dir {
		return smbErr(statusFileIsADirectory)
	}
	h := &smbHandle{iso: iso, path: p, ent: ent, isDir: ent.dir}
	if ent.dir {
		h.entries = iso.smbChildren(ent)
	} else {
		rd, err := iso.reader(ent)
		if err != nil {
			return smbErr(statusAccessDenied)
		}
		h.rd = rd
		if c.srv.a != nil {
			c.srv.a.smbOpen(c.ip(), p, int64(entEOF(ent)))
		}
	}
	c.nextHandle++
	h.id = c.nextHandle
	c.handles[h.id] = h
	ctx.lastFile = h.id
	ctx.hasFile = true

	b := make([]byte, 88)
	put16(b[0:], 89)
	put32(b[4:], 1) // FILE_OPENED
	ft := filetime(entTime(iso, ent))
	put64(b[8:], ft)
	put64(b[16:], ft)
	put64(b[24:], ft)
	put64(b[32:], ft)
	put64(b[40:], entAlloc(ent))
	put64(b[48:], entEOF(ent))
	put32(b[56:], entAttrs(ent))
	put64(b[64:], h.id)
	put64(b[72:], h.id)
	return smbResult{body: b}
}

func (c *smbConn) close(body []byte, flags uint32, ctx *smbCtx) smbResult {
	if len(body) < 24 {
		return smbErr(statusInvalidParameter)
	}
	id := le64(body[8:])
	if flags&smbFlagRelated != 0 && (id == 0 || id == ^uint64(0)) && ctx.hasFile {
		id = ctx.lastFile
	}
	h := c.handles[id]
	if h != nil {
		delete(c.handles, id)
		ctx.hasFile = false
	}
	b := make([]byte, 60)
	put16(b[0:], 60)
	if h != nil {
		ft := filetime(entTime(h.iso, h.ent))
		put64(b[8:], ft)
		put64(b[16:], ft)
		put64(b[24:], ft)
		put64(b[32:], ft)
		put64(b[40:], entAlloc(h.ent))
		put64(b[48:], entEOF(h.ent))
		put32(b[56:], entAttrs(h.ent))
	}
	return smbResult{body: b}
}

func (c *smbConn) read(body []byte, flags uint32, ctx *smbCtx) smbResult {
	if len(body) < 48 {
		return smbErr(statusInvalidParameter)
	}
	length := int(le32(body[4:]))
	offset := int64(le64(body[8:]))
	h, ok := c.findHandle(body, 16, flags, ctx)
	if !ok {
		log.Printf("SMB: %s READ unknown handle flags=%#x", c.c.RemoteAddr(), flags)
		c.srv.a.svcError("smb", c.ip(), "", "read of an unknown file handle")
		return smbErr(statusFileClosed)
	}
	if h.isDir {
		return smbErr(statusInvalidDeviceReq)
	}
	size := h.ent.length()
	if offset >= size {
		// A zero-length success is the end-of-file answer: Linux and Windows
		// clients both stop at it. STATUS_END_OF_FILE makes Linux clients
		// report the last chunk as an I/O error instead.
		b := make([]byte, 16)
		put16(b[0:], 17)
		b[2] = 80
		return smbResult{body: b}
	}
	if offset < 0 {
		return smbErr(statusInvalidParameter)
	}
	if int64(length) > size-offset {
		length = int(size - offset)
	}
	if length > 1<<20 {
		length = 1 << 20
	}
	buf := make([]byte, length)
	n, err := h.rd.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		log.Printf("SMB: %s READ %q off=%d len=%d err=%v", c.c.RemoteAddr(), h.path, offset, length, err)
	}
	if c.srv.a != nil {
		c.srv.a.smbRead(c.ip(), h.path, n)
	}
	b := make([]byte, 16+n)
	put16(b[0:], 17)
	b[2] = 80
	put32(b[4:], uint32(n))
	copy(b[16:], buf[:n])
	return smbResult{body: b}
}

func (c *smbConn) queryDirectory(body []byte, flags uint32, ctx *smbCtx) smbResult {
	if len(body) < 32 {
		return smbErr(statusInvalidParameter)
	}
	class := body[2]
	dflags := body[3]
	outLen := int(le32(body[28:]))
	h, ok := c.findHandle(body, 8, flags, ctx)
	if !ok {
		return smbErr(statusFileClosed)
	}
	if !h.isDir {
		return smbErr(statusNotADirectory)
	}
	pattern := ""
	nameOff := int(le16(body[24:]))
	nameLen := int(le16(body[26:]))
	if nameLen > 0 {
		if nameOff < smbHeaderSize || nameOff-smbHeaderSize+nameLen > len(body) {
			return smbErr(statusInvalidParameter)
		}
		pattern = smbString(body[nameOff-smbHeaderSize : nameOff-smbHeaderSize+nameLen])
	}
	if dflags&smbDirRestart != 0 || dflags&smbDirReopen != 0 || !h.started {
		h.pos = 0
		h.started = true
	}
	var buf []byte
	var offsets []int
	pos := h.pos
	for pos < len(h.entries) {
		e := h.entries[pos]
		if !smbMatch(pattern, e.name) {
			pos++
			continue
		}
		ent := buildDirEntry(class, e, h.iso, uint32(pos))
		if ent == nil {
			return smbErr(statusInvalidInfoClass)
		}
		entLen := round8(len(ent))
		if len(buf)+entLen > outLen {
			if len(offsets) == 0 {
				return smbErr(statusBufferOverflow)
			}
			break
		}
		offsets = append(offsets, len(buf))
		buf = append(buf, ent...)
		for len(buf)%8 != 0 {
			buf = append(buf, 0)
		}
		pos++
		if dflags&smbDirSingle != 0 {
			break
		}
	}
	h.pos = pos
	if len(offsets) == 0 {
		return smbErr(statusNoMoreFiles)
	}
	for i, off := range offsets {
		if i+1 < len(offsets) {
			put32(buf[off:], uint32(offsets[i+1]-off))
		} else {
			put32(buf[off:], 0)
		}
	}
	b := make([]byte, 8+len(buf))
	put16(b[0:], 9)
	put16(b[2:], 64+8)
	put32(b[4:], uint32(len(buf)))
	copy(b[8:], buf)
	return smbResult{body: b}
}

func (c *smbConn) queryInfo(body []byte, treeID uint32, flags uint32, ctx *smbCtx) smbResult {
	if len(body) < 40 {
		return smbErr(statusInvalidParameter)
	}
	infoType := body[2]
	class := body[3]
	outLen := int(le32(body[4:]))
	var data []byte
	switch infoType {
	case smbInfoFile:
		h, ok := c.findHandle(body, 24, flags, ctx)
		if !ok {
			return smbErr(statusFileClosed)
		}
		if class == 0x0f { // FILE_FULL_EA_INFORMATION
			// Nothing in an ISO image carries extended attributes.
			// STATUS_NO_EAS_ON_FILE is what Windows returns and is
			// mapped by Linux clients to "no data", not an I/O error.
			return smbErr(statusNoEasOnFile)
		}
		data = fileInfo(h, class)
		if data == nil {
			log.Printf("SMB: %s QUERY_INFO unhandled file class %#x on %q", c.c.RemoteAddr(), class, h.path)
		}
	case smbInfoFileSystem:
		iso := c.trees[treeID]
		if iso == nil {
			return smbErr(statusNetworkNameDeleted)
		}
		data = fsInfo(iso, class)
	case smbInfoSecurity:
		data = securityInfo()
	default:
		return smbErr(statusNotSupported)
	}
	if data == nil {
		return smbErr(statusInvalidInfoClass)
	}
	if outLen > 0 && len(data) > outLen {
		data = data[:outLen]
	}
	b := make([]byte, 8+len(data))
	put16(b[0:], 9)
	put16(b[2:], 64+8)
	put32(b[4:], uint32(len(data)))
	copy(b[8:], data)
	return smbResult{body: b}
}

func entTime(iso *isoFS, e isoEntry) time.Time {
	if iso == nil {
		return time.Time{}
	}
	return iso.modTime
}

func entEOF(e isoEntry) uint64 {
	if e.dir {
		return 0
	}
	return uint64(e.length())
}

func entAlloc(e isoEntry) uint64 {
	if e.dir {
		return 0
	}
	n := e.length()
	if n <= 0 {
		return 0
	}
	return uint64((n + 4095) &^ 4095)
}

func entAttrs(e isoEntry) uint32 {
	if e.dir {
		return fileAttrDirectory
	}
	return fileAttrReadonly | fileAttrArchive
}

func entIndex(p string) uint64 {
	h := uint64(1469598103934665603)
	for i := 0; i < len(p); i++ {
		h ^= uint64(p[i])
		h *= 1099511628211
	}
	if h == 0 {
		h = 1
	}
	return h
}

func writeBasic(b []byte, h *smbHandle) {
	ft := filetime(entTime(h.iso, h.ent))
	put64(b[0:], ft)
	put64(b[8:], ft)
	put64(b[16:], ft)
	put64(b[24:], ft)
	put32(b[32:], entAttrs(h.ent))
}

func writeStandard(b []byte, h *smbHandle) {
	put64(b[0:], entAlloc(h.ent))
	put64(b[8:], entEOF(h.ent))
	put32(b[16:], 1) // link count
	b[20] = 0        // delete pending
	if h.ent.dir {
		b[21] = 1
	} else {
		b[21] = 0
	}
}

func fileInfo(h *smbHandle, class byte) []byte {
	switch class {
	case 0x04: // FILE_BASIC_INFORMATION (40 bytes in SMB2, incl. Reserved1)
		b := make([]byte, 40)
		writeBasic(b, h)
		return b
	case 0x05: // FILE_STANDARD_INFORMATION
		b := make([]byte, 24)
		writeStandard(b, h)
		return b
	case 0x06: // FILE_INTERNAL_INFORMATION
		b := make([]byte, 8)
		put64(b, entIndex(h.path))
		return b
	case 0x07: // FILE_EA_INFORMATION
		return make([]byte, 4)
	case 0x08: // FILE_ACCESS_INFORMATION
		b := make([]byte, 4)
		put32(b, 0x00120089)
		return b
	case 0x0e: // FILE_POSITION_INFORMATION
		return make([]byte, 8)
	case 0x16: // FILE_STREAM_INFORMATION
		// Clients use this to enumerate alternate data streams. The ISO
		// tree has exactly one, the unnamed data stream of a file.
		if h.ent.dir {
			return []byte{}
		}
		name := smbUTF16("::$DATA")
		b := make([]byte, 24+len(name))
		put32(b[4:], uint32(len(name)))
		put64(b[8:], entEOF(h.ent))
		put64(b[16:], entAlloc(h.ent))
		copy(b[24:], name)
		return b
	case 0x10, 0x11: // FILE_MODE_INFORMATION, FILE_ALIGNMENT_INFORMATION
		return make([]byte, 4)
	case 0x12: // FILE_ALL_INFORMATION
		name := "\\"
		if h.path != "" {
			name = "\\" + strings.ReplaceAll(h.path, "/", "\\")
		}
		u := smbUTF16(name)
		b := make([]byte, 104+len(u))
		writeBasic(b[0:40], h)     // FILE_BASIC_INFORMATION: 40 bytes
		writeStandard(b[40:64], h) // FILE_STANDARD_INFORMATION
		put64(b[64:], entIndex(h.path))
		put32(b[72:], 0)          // EaSize
		put32(b[76:], 0x00120089) // AccessFlags
		put64(b[80:], 0)          // CurrentByteOffset
		put32(b[88:], 0)          // Mode
		put32(b[92:], 0)          // AlignmentRequirement
		put32(b[96:], uint32(len(u)))
		copy(b[100:], u)
		return b
	case 0x22: // FILE_NETWORK_OPEN_INFORMATION (56 bytes incl. padding)
		b := make([]byte, 56)
		ft := filetime(entTime(h.iso, h.ent))
		put64(b[0:], ft)
		put64(b[8:], ft)
		put64(b[16:], ft)
		put64(b[24:], ft)
		put64(b[32:], entAlloc(h.ent))
		put64(b[40:], entEOF(h.ent))
		put32(b[48:], entAttrs(h.ent))
		return b
	case 0x23: // FILE_ATTRIBUTE_TAG_INFORMATION
		b := make([]byte, 8)
		put32(b[0:], entAttrs(h.ent))
		return b
	}
	return nil
}

// securityInfo is a permissive self-relative security descriptor (Everyone:
// read + execute). Windows may ask for it when it checks access; without one,
// some clients treat the share as inaccessible even though reads would work.
func securityInfo() []byte {
	everyone := []byte{1, 1, 0, 0, 0, 0, 0, 5, 0, 0, 0, 0}
	ace := make([]byte, 20)
	put16(ace[2:], 20)
	put32(ace[4:], 0x001200A9)
	copy(ace[8:], everyone)
	acl := make([]byte, 8+len(ace))
	acl[0] = 2
	put16(acl[2:], uint16(len(acl)))
	put16(acl[4:], 1)
	copy(acl[8:], ace)
	b := make([]byte, 44+len(acl))
	b[0] = 1
	put16(b[2:], 0x8004) // self-relative, DACL present
	put32(b[4:], 20)
	put32(b[8:], 32)
	put32(b[16:], 44)
	copy(b[20:], everyone)
	copy(b[32:], everyone)
	copy(b[44:], acl)
	return b
}

func fsInfo(iso *isoFS, class byte) []byte {
	switch class {
	case 1: // FS_VOLUME_INFORMATION
		label := smbUTF16(iso.Label)
		b := make([]byte, 18+len(label))
		put64(b[0:], filetime(iso.modTime))
		put32(b[8:], 0xE45A9C01)
		put32(b[12:], uint32(len(label)))
		copy(b[18:], label)
		return b
	case 3: // FS_SIZE_INFORMATION
		b := make([]byte, 24)
		put64(b[0:], uint64(iso.size/4096))
		put32(b[16:], 8)
		put32(b[20:], 512)
		return b
	case 4: // FS_DEVICE_INFORMATION
		b := make([]byte, 8)
		put32(b[0:], 7) // FILE_DEVICE_DISK
		return b
	case 5: // FS_ATTRIBUTE_INFORMATION
		name := smbUTF16("NTFS")
		b := make([]byte, 12+len(name))
		put32(b[0:], 0x00080006) // read-only volume, unicode, case preserved
		put32(b[4:], 255)
		put32(b[8:], uint32(len(name)))
		copy(b[12:], name)
		return b
	case 7: // FS_FULL_SIZE_INFORMATION
		b := make([]byte, 32)
		put64(b[0:], uint64(iso.size/4096))
		put32(b[24:], 8)
		put32(b[28:], 512)
		return b
	}
	return nil
}

// buildDirEntry renders one FILE_*_DIRECTORY_INFORMATION record. NextEntryOffset
// is filled in by the caller once the final truncation point is known.
func buildDirEntry(class byte, e isoEntry, iso *isoFS, index uint32) []byte {
	name := smbUTF16(e.name)
	ft := filetime(entTime(iso, e))
	attrs := entAttrs(e)
	alloc := entAlloc(e)
	eof := entEOF(e)
	switch class {
	case 0x01: // FILE_DIRECTORY_INFORMATION
		b := make([]byte, 64+len(name))
		put32(b[4:], index)
		put64(b[8:], ft)
		put64(b[16:], ft)
		put64(b[24:], ft)
		put64(b[32:], ft)
		put64(b[40:], eof)
		put64(b[48:], alloc)
		put32(b[56:], attrs)
		put32(b[60:], uint32(len(name)))
		copy(b[64:], name)
		return b
	case 0x02: // FILE_FULL_DIRECTORY_INFORMATION
		b := make([]byte, 68+len(name))
		put32(b[4:], index)
		put64(b[8:], ft)
		put64(b[16:], ft)
		put64(b[24:], ft)
		put64(b[32:], ft)
		put64(b[40:], eof)
		put64(b[48:], alloc)
		put32(b[56:], attrs)
		put32(b[60:], uint32(len(name)))
		copy(b[68:], name)
		return b
	case 0x03: // FILE_BOTH_DIRECTORY_INFORMATION
		b := make([]byte, 94+len(name))
		put32(b[4:], index)
		put64(b[8:], ft)
		put64(b[16:], ft)
		put64(b[24:], ft)
		put64(b[32:], ft)
		put64(b[40:], eof)
		put64(b[48:], alloc)
		put32(b[56:], attrs)
		put32(b[60:], uint32(len(name)))
		copy(b[94:], name)
		return b
	case 0x25: // FILE_ID_BOTH_DIRECTORY_INFORMATION
		b := make([]byte, 104+len(name))
		put32(b[4:], index)
		put64(b[8:], ft)
		put64(b[16:], ft)
		put64(b[24:], ft)
		put64(b[32:], ft)
		put64(b[40:], eof)
		put64(b[48:], alloc)
		put32(b[56:], attrs)
		put32(b[60:], uint32(len(name)))
		put64(b[96:], uint64(index+1)) // FileId; must be nonzero
		copy(b[104:], name)
		return b
	case 0x26: // FILE_ID_FULL_DIRECTORY_INFORMATION
		b := make([]byte, 80+len(name))
		put32(b[4:], index)
		put64(b[8:], ft)
		put64(b[16:], ft)
		put64(b[24:], ft)
		put64(b[32:], ft)
		put64(b[40:], eof)
		put64(b[48:], alloc)
		put32(b[56:], attrs)
		put32(b[60:], uint32(len(name)))
		put64(b[72:], uint64(index+1)) // FileId; must be nonzero
		copy(b[80:], name)
		return b
	case 0x0c: // FILE_NAMES_INFORMATION
		b := make([]byte, 12+len(name))
		put32(b[4:], index)
		put32(b[8:], uint32(len(name)))
		copy(b[12:], name)
		return b
	}
	return nil
}

// smbMatch is a small case-insensitive wildcard matcher for QUERY_DIRECTORY.
func smbMatch(pattern, name string) bool {
	if pattern == "" || pattern == "*" || pattern == "*.*" {
		return true
	}
	p := strings.ToLower(strings.ReplaceAll(pattern, "\\", "/"))
	n := strings.ToLower(name)
	var m func(i, j int) bool
	m = func(i, j int) bool {
		for i < len(p) {
			switch p[i] {
			case '*':
				for i+1 < len(p) && p[i+1] == '*' {
					i++
				}
				if i+1 == len(p) {
					return true
				}
				for k := j; k <= len(n); k++ {
					if m(i+1, k) {
						return true
					}
				}
				return false
			case '?':
				if j >= len(n) {
					return false
				}
				i++
				j++
			default:
				if j >= len(n) || p[i] != n[j] {
					return false
				}
				i++
				j++
			}
		}
		return j == len(n)
	}
	return m(0, 0)
}

// ---------- ISO helpers used by the SMB side ----------

// smbRoot returns the share root. Windows media keeps its real tree in UDF, so
// prefer that when it is readable.
func (i *isoFS) smbRoot() isoEntry {
	if i.root != "" {
		return isoEntry{host: i.root, dir: true}
	}
	if i.udf != nil {
		return isoEntry{dir: true, u: &udfNode{lbn: i.udf.root}}
	}
	return isoEntry{ext: i.rootExt, size: int64(i.rootLen), dir: true}
}

func (i *isoFS) smbLookup(p string) (isoEntry, bool) {
	return i.lookup(p)
}

func (i *isoFS) smbChildren(e isoEntry) []isoEntry {
	if i.root != "" {
		return dirChildren(e)
	}
	if e.u != nil {
		if i.udf == nil {
			return nil
		}
		return i.udf.readDir(e.u.lbn)
	}
	return i.readDir(e.ext, uint32(e.size))
}
