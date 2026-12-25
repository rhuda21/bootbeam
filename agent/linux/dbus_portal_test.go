package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePortalServer is a small session bus that implements Hello,
// NameHasOwner, AddMatch and the portal Screenshot request, answering with a
// Request.Response signal pointing at a PNG file.
type fakePortalServer struct {
	dir         string
	busPath     string
	ln          *net.UnixListener
	done        chan struct{}
	signalFirst bool

	mu          sync.Mutex
	conn        *net.UnixConn
	srvErr      error
	shotCount   int
	files       []string
	interactive []bool
	tokens      []string
	helloSeen   bool
	matches     []string
	dropShots   int
	kiosk       bool // offer GNOME Kiosk's screenshot service
}

func startFakePortal(t *testing.T, signalFirst bool) *fakePortalServer {
	t.Helper()
	dir := t.TempDir()
	busPath := filepath.Join(dir, "bus")
	addr, err := net.ResolveUnixAddr("unix", busPath)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.ListenUnix("unix", addr)
	if err != nil {
		t.Fatal(err)
	}
	s := &fakePortalServer{dir: dir, busPath: busPath, ln: ln, done: make(chan struct{}), signalFirst: signalFirst}
	go s.serve()
	t.Cleanup(s.Close)
	return s
}

func (s *fakePortalServer) Close() {
	s.ln.Close()
	s.mu.Lock()
	c := s.conn
	s.conn = nil
	s.mu.Unlock()
	if c != nil {
		c.Close()
	}
	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
	}
}

func (s *fakePortalServer) setErr(err error) {
	s.mu.Lock()
	if s.srvErr == nil {
		s.srvErr = err
	}
	s.mu.Unlock()
}

func (s *fakePortalServer) serverErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.srvErr
}

func (s *fakePortalServer) filesList() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.files...)
}

func testPortalPNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 64, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 64; x++ {
			if x < 32 {
				img.SetRGBA(x, y, color.RGBA{R: 255, G: 0, B: 0, A: 255})
			} else {
				img.SetRGBA(x, y, color.RGBA{R: 0, G: 0, B: 255, A: 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func (s *fakePortalServer) serve() {
	defer close(s.done)
	for {
		uc, err := s.ln.AcceptUnix()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conn = uc
		s.mu.Unlock()
		s.handleConn(uc)
		s.mu.Lock()
		if s.conn == uc {
			s.conn = nil
		}
		s.mu.Unlock()
		uc.Close()
	}
}

func (s *fakePortalServer) handleConn(uc *net.UnixConn) {
	br := bufio.NewReader(uc)
	readLine := func() (string, error) {
		uc.SetReadDeadline(time.Now().Add(5 * time.Second))
		line, err := br.ReadString('\n')
		if err != nil {
			return "", err
		}
		return strings.TrimRight(line, "\r\n"), nil
	}
	for {
		line, err := readLine()
		if err != nil {
			return
		}
		switch {
		case strings.HasPrefix(line, "\x00AUTH EXTERNAL "):
			if _, err := io.WriteString(uc, "OK 1234\r\n"); err != nil {
				s.setErr(err)
				return
			}
		case line == "NEGOTIATE_UNIX_FD":
			if _, err := io.WriteString(uc, "AGREE_UNIX_FD\r\n"); err != nil {
				s.setErr(err)
				return
			}
		case line == "BEGIN":
			goto messages
		default:
			s.setErr(fmt.Errorf("fake portal: unexpected auth line %q", line))
			return
		}
	}

messages:
	uc.SetReadDeadline(time.Time{})
	d := &dbusConn{uc: uc, r: br}
	pngData := testPortalPNG()
	var serial uint32
	nextSerial := func() uint32 {
		serial++
		return serial
	}
	write := func(b []byte) error {
		for len(b) > 0 {
			n, err := uc.Write(b)
			if err != nil {
				return err
			}
			b = b[n:]
		}
		return nil
	}
	for {
		m, err := d.readMessage(30 * time.Second)
		if err != nil {
			return
		}
		if m.typ != 1 {
			continue
		}
		switch m.member {
		case "Hello":
			s.mu.Lock()
			s.helloSeen = true
			s.mu.Unlock()
			rep := testDBusMsg(2, nextSerial(), m.serial, "", "", "", "s", func(w *dbusWriter) {
				w.str(":1.99")
			})
			if err := write(rep); err != nil {
				s.setErr(err)
				return
			}
		case "AddMatch":
			r := dbusReader{b: m.body}
			rule, _ := r.str()
			s.mu.Lock()
			s.matches = append(s.matches, rule)
			s.mu.Unlock()
			rep := testDBusMsg(2, nextSerial(), m.serial, "", "", "", "", nil)
			if err := write(rep); err != nil {
				s.setErr(err)
				return
			}
		case "NameHasOwner":
			nr := dbusReader{b: m.body}
			name, _ := nr.str()
			has := uint32(1)
			if name == shellShot && !s.kiosk {
				has = 0
			}
			rep := testDBusMsg(2, nextSerial(), m.serial, "", "", "", "b", func(w *dbusWriter) {
				w.u32(has)
			})
			if err := write(rep); err != nil {
				s.setErr(err)
				return
			}
		case "Screenshot":
			s.mu.Lock()
			drop := s.dropShots > 0
			if drop {
				s.dropShots--
			}
			s.mu.Unlock()
			if drop {
				// Simulate the session bus dropping the connection.
				return
			}
			r := dbusReader{b: m.body}
			if m.iface == shellShot {
				r.u32()
				r.u32()
				path, err := r.str()
				if err == nil {
					err = os.WriteFile(path, pngData, 0o600)
				}
				if err == nil {
					err = write(testDBusMsg(2, nextSerial(), m.serial, "", "", "", "bs", func(w *dbusWriter) {
						w.u32(1)
						w.str(path)
					}))
				}
				if err != nil {
					s.setErr(err)
					return
				}
				continue
			}
			parent, err := r.str()
			if err != nil {
				s.setErr(err)
				return
			}
			opts, err := r.asv()
			if err != nil {
				s.setErr(err)
				return
			}
			token, _ := opts["handle_token"].(string)
			inter, _ := opts["interactive"].(bool)
			if parent != "" || token == "" {
				s.setErr(fmt.Errorf("fake portal: bad Screenshot arguments parent=%q token=%q", parent, token))
				return
			}
			s.mu.Lock()
			s.shotCount++
			n := s.shotCount
			s.interactive = append(s.interactive, inter)
			s.tokens = append(s.tokens, token)
			path := filepath.Join(s.dir, "portal-"+strconv.Itoa(n)+".png")
			s.files = append(s.files, path)
			s.mu.Unlock()
			if err := os.WriteFile(path, pngData, 0o600); err != nil {
				s.setErr(err)
				return
			}
			handle := "/org/freedesktop/portal/desktop/request/1_99/" + token
			uri := "file://" + path
			sigMsg := testDBusMsg(4, nextSerial(), 0, handle, "org.freedesktop.portal.Request", "Response", "ua{sv}",
				func(w *dbusWriter) {
					w.u32(0)
					writeASV(w, map[string]any{"uri": uri})
				})
			reply := testDBusMsg(2, nextSerial(), m.serial, "", "", "", "o", func(w *dbusWriter) {
				w.str(handle)
			})
			if s.signalFirst {
				if err := write(sigMsg); err != nil {
					s.setErr(err)
					return
				}
				if err := write(reply); err != nil {
					s.setErr(err)
					return
				}
			} else {
				if err := write(reply); err != nil {
					s.setErr(err)
					return
				}
				if err := write(sigMsg); err != nil {
					s.setErr(err)
					return
				}
			}
		default:
			s.setErr(fmt.Errorf("fake portal: unexpected method %q", m.member))
			errMsg := testDBusMsg(3, nextSerial(), m.serial, "", "", "", "s", func(w *dbusWriter) {
				w.str("unknown method " + m.member)
			})
			_ = write(errMsg)
		}
	}
}

// testDBusMsg builds a D-Bus message with the same wire rules the helper
// speaks. Only the header fields used by the portal are supported.
func testDBusMsg(typ byte, serial, replySerial uint32, path, iface, member, sig string, body func(*dbusWriter)) []byte {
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
	if path != "" {
		addStr(1, "o", path)
	}
	if iface != "" {
		addStr(2, "s", iface)
	}
	if member != "" {
		addStr(3, "s", member)
	}
	if replySerial != 0 {
		w.align(8)
		w.b = append(w.b, 5)
		w.signature("u")
		w.align(4)
		w.u32(replySerial)
	}
	if sig != "" {
		addStr(8, "g", sig)
	}
	fieldsLen := len(w.b) - 16
	binary.LittleEndian.PutUint32(w.b[12:16], uint32(fieldsLen))
	w.align(8)
	bodyStart := len(w.b)
	if body != nil {
		body(&w)
	}
	w.b[0], w.b[1], w.b[2], w.b[3] = 'l', typ, 0, 1
	binary.LittleEndian.PutUint32(w.b[4:8], uint32(len(w.b)-bodyStart))
	binary.LittleEndian.PutUint32(w.b[8:12], serial)
	return w.b
}
