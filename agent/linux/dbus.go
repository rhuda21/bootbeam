// Minimal D-Bus client for the session bus: enough to ask the desktop portal
// for a non-interactive screenshot. It runs over the session bus socket, uses
// the standard EXTERNAL authentication and speaks the D-Bus wire format
// directly (no libdbus, no cgo, no external programs).
package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type dbusConn struct {
	uc *net.UnixConn
	r  *bufio.Reader

	mu      sync.Mutex
	serial  uint32
	signals []*dbusMessage
	dead    bool
}

func dialDBus(path string) (*dbusConn, error) {
	nc, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return nil, err
	}
	uc, ok := nc.(*net.UnixConn)
	if !ok {
		nc.Close()
		return nil, fmt.Errorf("D-Bus socket is not a Unix connection")
	}
	r := bufio.NewReader(uc)
	uidHex := fmt.Sprintf("%x", []byte(strconv.Itoa(os.Geteuid())))
	uc.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(uc, "\x00AUTH EXTERNAL %s\r\n", uidHex); err != nil {
		uc.Close()
		return nil, err
	}
	line, err := r.ReadString('\n')
	if err != nil {
		uc.Close()
		return nil, err
	}
	if !strings.HasPrefix(line, "OK ") {
		uc.Close()
		return nil, fmt.Errorf("D-Bus authentication failed: %s", strings.TrimSpace(line))
	}
	if _, err := io.WriteString(uc, "NEGOTIATE_UNIX_FD\r\n"); err != nil {
		uc.Close()
		return nil, err
	}
	line, err = r.ReadString('\n')
	if err != nil {
		uc.Close()
		return nil, err
	}
	if !strings.HasPrefix(line, "AGREE_UNIX_FD") {
		uc.Close()
		return nil, fmt.Errorf("D-Bus connection has no UNIX FD passing")
	}
	if _, err := io.WriteString(uc, "BEGIN\r\n"); err != nil {
		uc.Close()
		return nil, err
	}
	uc.SetDeadline(time.Time{})
	return &dbusConn{uc: uc, r: r}, nil
}

func (d *dbusConn) Close() {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.dead = true
	if d.uc != nil {
		d.uc.Close()
	}
	d.mu.Unlock()
}

func (d *dbusConn) isDead() bool {
	if d == nil {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dead
}

// breakLocked closes a connection whose framing is no longer trustworthy
// after a timeout or partial read. The caller holds d.mu.
func (d *dbusConn) breakLocked() {
	d.dead = true
	if d.uc != nil {
		d.uc.Close()
	}
}

type dbusWriter struct {
	b []byte
}

func (w *dbusWriter) align(n int) {
	for len(w.b)%n != 0 {
		w.b = append(w.b, 0)
	}
}

func (w *dbusWriter) u32(v uint32) {
	w.align(4)
	w.b = binary.LittleEndian.AppendUint32(w.b, v)
}

func (w *dbusWriter) u64(v uint64) {
	w.align(8)
	w.b = binary.LittleEndian.AppendUint64(w.b, v)
}

// str writes a STRING or OBJECT_PATH: the length without the terminating NUL,
// the bytes and the NUL.
func (w *dbusWriter) str(s string) {
	w.align(4)
	w.b = binary.LittleEndian.AppendUint32(w.b, uint32(len(s)))
	w.b = append(w.b, s...)
	w.b = append(w.b, 0)
}

func (w *dbusWriter) signature(s string) {
	w.b = append(w.b, byte(len(s)))
	w.b = append(w.b, s...)
	w.b = append(w.b, 0)
}

func (w *dbusWriter) variant(sig string, val any) {
	w.signature(sig)
	switch sig {
	case "s":
		w.align(4)
		w.str(val.(string))
	case "g":
		s := val.(string)
		w.b = append(w.b, byte(len(s)))
		w.b = append(w.b, s...)
		w.b = append(w.b, 0)
	case "b":
		w.align(4)
		if val.(bool) {
			w.u32(1)
		} else {
			w.u32(0)
		}
	case "u":
		w.u32(val.(uint32))
	case "i":
		w.u32(uint32(val.(int32)))
	case "d":
		w.u64(math.Float64bits(val.(float64)))
	}
}

func writeASV(w *dbusWriter, vals map[string]any) {
	w.align(4)
	start := len(w.b)
	w.b = append(w.b, 0, 0, 0, 0)
	w.align(8)
	dataStart := len(w.b)
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		w.align(8)
		w.str(k)
		switch v := vals[k].(type) {
		case bool:
			w.variant("b", v)
		case string:
			w.variant("s", v)
		case uint32:
			w.variant("u", v)
		case int32:
			w.variant("i", v)
		case float64:
			w.variant("d", v)
		}
	}
	binary.LittleEndian.PutUint32(w.b[start:start+4], uint32(len(w.b)-dataStart))
}

type dbusMessage struct {
	typ         byte
	serial      uint32
	replySerial uint32
	path        string
	iface       string
	member      string
	sender      string
	errName     string
	sig         string
	body        []byte
}

// dbusCall builds and sends a method call, returning the matching reply body.
func (d *dbusConn) dbusCall(dest, path, iface, member, sig string, body func(*dbusWriter), fds []int) (*dbusMessage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.dead {
		return nil, fmt.Errorf("D-Bus: connection closed")
	}
	d.serial++
	serial := d.serial

	w := dbusWriter{}
	w.b = append(w.b, make([]byte, 16)...)
	addStr := func(code byte, typ, val string) {
		w.align(8)
		w.b = append(w.b, code)
		w.signature(typ)
		if typ == "g" {
			w.b = append(w.b, byte(len(val)))
			w.b = append(w.b, val...)
			w.b = append(w.b, 0)
			return
		}
		w.align(4)
		w.str(val)
	}
	addStr(1, "o", path)
	addStr(2, "s", iface)
	addStr(3, "s", member)
	if dest != "" {
		addStr(6, "s", dest)
	}
	if sig != "" {
		addStr(8, "g", sig)
	}
	if len(fds) > 0 {
		w.align(8)
		w.b = append(w.b, 9)
		w.signature("u")
		w.align(4)
		w.u32(uint32(len(fds)))
	}
	fieldsLen := len(w.b) - 16
	binary.LittleEndian.PutUint32(w.b[12:16], uint32(fieldsLen))
	w.align(8)
	bodyStart := len(w.b)
	if body != nil {
		body(&w)
	}
	binary.LittleEndian.PutUint32(w.b[0:4], uint32('l')|uint32(1)<<8) // placeholder fixed below
	w.b[0] = 'l'
	w.b[1] = 1 // METHOD_CALL
	w.b[2] = 0
	w.b[3] = 1
	binary.LittleEndian.PutUint32(w.b[4:8], uint32(len(w.b)-bodyStart))
	binary.LittleEndian.PutUint32(w.b[8:12], serial)

	var oob []byte
	if len(fds) > 0 {
		oob = syscall.UnixRights(fds...)
	}
	d.uc.SetWriteDeadline(time.Now().Add(10 * time.Second))
	n, _, err := d.uc.WriteMsgUnix(w.b, oob, nil)
	if err != nil {
		d.breakLocked()
		return nil, err
	}
	if n < len(w.b) {
		if _, err := d.uc.Write(w.b[n:]); err != nil {
			d.breakLocked()
			return nil, err
		}
	}

	for {
		m, err := d.readMessage(15 * time.Second)
		if err != nil {
			d.breakLocked()
			return nil, err
		}
		if m.typ == 3 && m.replySerial == serial {
			msg := ""
			if m.sig == "s" {
				r := dbusReader{b: m.body}
				msg, _ = r.str()
			}
			if m.errName != "" && msg != "" {
				return nil, fmt.Errorf("%s: %s", m.errName, msg)
			}
			if m.errName != "" {
				return nil, errors.New(m.errName)
			}
			return nil, errors.New("D-Bus call failed")
		}
		if m.typ == 2 && m.replySerial == serial {
			return m, nil
		}
		if m.typ == 4 {
			// Keep signals (such as a portal Response) that may arrive
			// before the method reply.
			d.signals = append(d.signals, m)
			continue
		}
		// Unrelated replies are ignored.
	}
}

func (d *dbusConn) readMessage(timeout time.Duration) (*dbusMessage, error) {
	d.uc.SetReadDeadline(time.Now().Add(timeout))
	hdr := make([]byte, 16)
	if _, err := io.ReadFull(d.r, hdr); err != nil {
		return nil, err
	}
	if hdr[0] != 'l' {
		return nil, fmt.Errorf("D-Bus: unsupported byte order %q", hdr[0])
	}
	bodyLen := binary.LittleEndian.Uint32(hdr[4:8])
	fieldsLen := binary.LittleEndian.Uint32(hdr[12:16])
	if bodyLen > 128<<20 || fieldsLen > 1<<20 {
		return nil, fmt.Errorf("D-Bus: message too large")
	}
	fields := make([]byte, int(fieldsLen))
	if _, err := io.ReadFull(d.r, fields); err != nil {
		return nil, err
	}
	pad := (8 - ((16 + int(fieldsLen)) % 8)) % 8
	if pad > 0 {
		var p [7]byte
		if _, err := io.ReadFull(d.r, p[:pad]); err != nil {
			return nil, err
		}
	}
	body := make([]byte, int(bodyLen))
	if bodyLen > 0 {
		if _, err := io.ReadFull(d.r, body); err != nil {
			return nil, err
		}
	}
	m := &dbusMessage{typ: hdr[1], serial: binary.LittleEndian.Uint32(hdr[8:12]), body: body}
	r := dbusReader{b: fields}
	for r.pos < len(r.b) {
		r.align(8)
		if r.pos >= len(r.b) || allZero(r.b[r.pos:]) {
			break
		}
		code := r.b[r.pos]
		r.pos++
		sig, err := r.signature()
		if err != nil {
			return nil, err
		}
		switch sig {
		case "s", "o", "g":
			var s string
			var err error
			if sig == "g" {
				s, err = r.sigValue()
			} else {
				s, err = r.str()
			}
			if err != nil {
				return nil, err
			}
			switch code {
			case 1:
				m.path = s
			case 2:
				m.iface = s
			case 3:
				m.member = s
			case 4:
				m.errName = s
			case 7:
				m.sender = s
			case 8:
				m.sig = s
			}
		case "u", "h":
			v, err := r.u32()
			if err != nil {
				return nil, err
			}
			if code == 5 {
				m.replySerial = v
			}
		case "b":
			if _, err := r.u32(); err != nil {
				return nil, err
			}
		case "y":
			if r.pos >= len(r.b) {
				return nil, io.ErrUnexpectedEOF
			}
			r.pos++
		default:
			return nil, fmt.Errorf("D-Bus: unsupported header field signature %q", sig)
		}
	}
	return m, nil
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

type dbusReader struct {
	b   []byte
	pos int
}

func (r *dbusReader) align(n int) {
	for r.pos%n != 0 {
		r.pos++
	}
}

func (r *dbusReader) u32() (uint32, error) {
	r.align(4)
	if r.pos+4 > len(r.b) {
		return 0, io.ErrUnexpectedEOF
	}
	v := binary.LittleEndian.Uint32(r.b[r.pos:])
	r.pos += 4
	return v, nil
}

func (r *dbusReader) u64() (uint64, error) {
	r.align(8)
	if r.pos+8 > len(r.b) {
		return 0, io.ErrUnexpectedEOF
	}
	v := binary.LittleEndian.Uint64(r.b[r.pos:])
	r.pos += 8
	return v, nil
}

func (r *dbusReader) str() (string, error) {
	n, err := r.u32()
	if err != nil {
		return "", err
	}
	if int64(r.pos)+int64(n)+1 > int64(len(r.b)) {
		return "", io.ErrUnexpectedEOF
	}
	s := string(r.b[r.pos : r.pos+int(n)])
	r.pos += int(n)
	if r.b[r.pos] != 0 {
		return "", errors.New("D-Bus: bad string")
	}
	r.pos++
	return s, nil
}

func (r *dbusReader) signature() (string, error) {
	return r.sigValue()
}

// sigValue reads a D-Bus SIGNATURE value: a one-byte length, the bytes and a
// terminating NUL, with no alignment padding.
func (r *dbusReader) sigValue() (string, error) {
	if r.pos >= len(r.b) {
		return "", io.ErrUnexpectedEOF
	}
	n := int(r.b[r.pos])
	r.pos++
	if r.pos+n+1 > len(r.b) {
		return "", io.ErrUnexpectedEOF
	}
	s := string(r.b[r.pos : r.pos+n])
	r.pos += n
	if r.b[r.pos] != 0 {
		return "", errors.New("D-Bus: bad signature")
	}
	r.pos++
	return s, nil
}

func dbusAlign(t byte) int {
	switch t {
	case 'b', 'u', 'i', 'h', 's', 'o', 'a':
		return 4
	case 'd', 't', 'x', '{':
		return 8
	}
	return 1
}

func (r *dbusReader) variant() (any, error) {
	sig, err := r.signature()
	if err != nil {
		return nil, err
	}
	if sig == "" {
		return nil, nil
	}
	r.align(dbusAlign(sig[0]))
	switch sig[0] {
	case 's', 'o':
		return r.str()
	case 'g':
		return r.sigValue()
	case 'u', 'h':
		return r.u32()
	case 'i':
		v, err := r.u32()
		return int32(v), err
	case 'b':
		v, err := r.u32()
		return v != 0, err
	case 'd':
		v, err := r.u64()
		return math.Float64frombits(v), err
	case 't', 'x':
		return r.u64()
	case 'y':
		if r.pos >= len(r.b) {
			return nil, io.ErrUnexpectedEOF
		}
		v := r.b[r.pos]
		r.pos++
		return v, nil
	}
	return nil, fmt.Errorf("D-Bus: unsupported variant signature %q", sig)
}

func (r *dbusReader) asv() (map[string]any, error) {
	r.align(4)
	n, err := r.u32()
	if err != nil {
		return nil, err
	}
	r.align(8)
	end := r.pos + int(n)
	if n > uint32(len(r.b)) || end > len(r.b) {
		return nil, io.ErrUnexpectedEOF
	}
	out := map[string]any{}
	for r.pos < end {
		r.align(8)
		if r.pos >= end {
			break
		}
		k, err := r.str()
		if err != nil {
			return nil, err
		}
		v, err := r.variant()
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	r.pos = end
	return out, nil
}

func (d *dbusConn) dbusHello() error {
	rep, err := d.dbusCall("org.freedesktop.DBus", "/org/freedesktop/DBus",
		"org.freedesktop.DBus", "Hello", "", nil, nil)
	if err != nil {
		return err
	}
	r := dbusReader{b: rep.body}
	_, err = r.str()
	return err
}

func (d *dbusConn) dbusNameHasOwner(name string) (bool, error) {
	rep, err := d.dbusCall("org.freedesktop.DBus", "/org/freedesktop/DBus",
		"org.freedesktop.DBus", "NameHasOwner", "s", func(w *dbusWriter) {
			w.str(name)
		}, nil)
	if err != nil {
		return false, err
	}
	r := dbusReader{b: rep.body}
	v, err := r.u32()
	return v != 0, err
}

func (d *dbusConn) addMatch(rule string) error {
	_, err := d.dbusCall("org.freedesktop.DBus", "/org/freedesktop/DBus",
		"org.freedesktop.DBus", "AddMatch", "s", func(w *dbusWriter) {
			w.str(rule)
		}, nil)
	return err
}

func (d *dbusConn) pruneSignals(iface, member string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	keep := d.signals[:0]
	for _, m := range d.signals {
		if m.typ == 4 && m.iface == iface && m.member == member {
			continue
		}
		keep = append(keep, m)
	}
	d.signals = keep
}

func signalMatches(m *dbusMessage, path, iface, member string) bool {
	return m.typ == 4 &&
		(path == "" || m.path == path) &&
		(iface == "" || m.iface == iface) &&
		(member == "" || m.member == member)
}

// waitSignal waits for a signal already received while a call was in flight or
// arriving later on the connection.
func (d *dbusConn) waitSignal(path, iface, member string, timeout time.Duration) (*dbusMessage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, m := range d.signals {
		if signalMatches(m, path, iface, member) {
			d.signals = append(d.signals[:i], d.signals[i+1:]...)
			return m, nil
		}
	}
	if d.dead {
		return nil, fmt.Errorf("D-Bus: connection closed")
	}
	deadline := time.Now().Add(timeout)
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil, fmt.Errorf("D-Bus: timed out waiting for signal %s", member)
		}
		m, err := d.readMessage(rem)
		if err != nil {
			d.dead = true
			d.uc.Close()
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				return nil, fmt.Errorf("D-Bus: timed out waiting for signal %s", member)
			}
			return nil, err
		}
		if signalMatches(m, path, iface, member) {
			return m, nil
		}
		if m.typ == 4 {
			d.signals = append(d.signals, m)
		}
	}
}
