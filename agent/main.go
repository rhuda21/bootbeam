// Command winpeagent runs inside Windows PE. It shows the WinPE/Setup screen
// in the Bootbeam dashboard and carries out clicks, keys and commands sent from
// there. It is injected by wimboot together with install.bat and needs nothing
// except what Windows PE already has.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/jpeg"
	"io/ioutil"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	user32 = syscall.NewLazyDLL("user32.dll")
	gdi32  = syscall.NewLazyDLL("gdi32.dll")

	procGetDC               = user32.NewProc("GetDC")
	procReleaseDC           = user32.NewProc("ReleaseDC")
	procGetSystemMetrics    = user32.NewProc("GetSystemMetrics")
	procCreateCompatibleDC  = gdi32.NewProc("CreateCompatibleDC")
	procCreateCompatBitmap  = gdi32.NewProc("CreateCompatibleBitmap")
	procSelectObject        = gdi32.NewProc("SelectObject")
	procBitBlt              = gdi32.NewProc("BitBlt")
	procGetDIBits           = gdi32.NewProc("GetDIBits")
	procDeleteObject        = gdi32.NewProc("DeleteObject")
	procDeleteDC            = gdi32.NewProc("DeleteDC")
	procSetCursorPos        = user32.NewProc("SetCursorPos")
	procMouseEvent          = user32.NewProc("mouse_event")
	procKeybdEvent          = user32.NewProc("keybd_event")
	procVkKeyScanW          = user32.NewProc("VkKeyScanW")
	procGetForegroundWindow = user32.NewProc("GetForegroundWindow")
	procGetWindowTextW      = user32.NewProc("GetWindowTextW")
	procSetProcessDPIAware  = user32.NewProc("SetProcessDPIAware")
)

const (
	biRGB      = 0
	srcCopy    = 0x00CC0020
	captureBlt = 0x40000000 // include layered windows in the copy
	maxShotW   = 1280
	jpegQ      = 55
	mouseLeft  = 0x0002 | 0x0004 // down | up
	mouseRight = 0x0008 | 0x0010
	mouseWheel = 0x0800
)

type bitmapInfoHeader struct {
	Size          uint32
	Width         int32
	Height        int32
	Planes        uint16
	BitCount      uint16
	Compression   uint32
	SizeImage     uint32
	XPelsPerMeter int32
	YPelsPerMeter int32
	ClrUsed       uint32
	ClrImportant  uint32
}

type bitmapInfo struct {
	Header bitmapInfoHeader
	Colors [1]uint32
}

type command struct {
	ID     int    `json:"id"`
	Type   string `json:"type"`
	X      int    `json:"x,omitempty"`
	Y      int    `json:"y,omitempty"`
	Button string `json:"button,omitempty"`
	Key    string `json:"key,omitempty"`
	Text   string `json:"text,omitempty"`
	Amount int    `json:"amount,omitempty"`
}

type pollReply struct {
	Shot     bool      `json:"shot"`
	Commands []command `json:"commands"`
}

var (
	server  = flag.String("server", "http://127.0.0.1:8080", "Bootbeam address")
	key     = flag.String("key", "", "Bootbeam agent key")
	imageID = flag.String("image", "", "image being installed")
	id      string
	client  = &http.Client{Timeout: 30 * time.Second}

	lastShotW, lastShotH int

	// WinPE has no console, so problems (especially screen capture) are written
	// to a small file that can be read from the dashboard with a "type" command.
	agentLogFile   *os.File
	lastCaptureErr string
)

func agentLogInit() {
	p := filepath.Join(os.Getenv("SystemRoot"), "Temp", "bootbeam-agent.log")
	if f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644); err == nil {
		agentLogFile = f
	}
}

func agentLogf(format string, args ...interface{}) {
	if agentLogFile == nil {
		return
	}
	fmt.Fprintf(agentLogFile, time.Now().Format("15:04:05 ")+format+"\r\n", args...)
}

func main() {
	flag.Parse()
	procSetProcessDPIAware.Call()
	hostname, _ := os.Hostname()

	log.SetFlags(0)
	log.SetOutput(ioutil.Discard) // WinPE has no console we could write to
	agentLogInit()
	agentLogf("agent start: server=%s image=%s", *server, *imageID)

	// The helper starts before the network is up, so localMAC cannot pick the
	// card that reaches Bootbeam yet. Recompute it on every retry: the first
	// registration that gets through happens after DHCP, with the right MAC,
	// so the helper lands on the same dashboard row as the PXE boot.
	for {
		id = localMAC()
		if err := register(hostname); err == nil {
			agentLogf("registered as %s (%s)", id, hostname)
			break
		}
		time.Sleep(2 * time.Second)
	}

	poll := time.NewTicker(700 * time.Millisecond)
	defer poll.Stop()
	stage := time.NewTicker(3 * time.Second)
	defer stage.Stop()

	lastStage := ""
	for {
		select {
		case <-poll.C:
			pollOnce()
		case <-stage.C:
			if s := windowStage(); s != lastStage {
				lastStage = s
				sendStatus(s)
			}
		}
	}
}

// localMAC picks the network card (and its address) that reaches Bootbeam, so
// the agent lands on the same dashboard row as the computer's PXE boot.
func localMAC() string {
	addr := *server
	u, err := url.Parse(addr)
	if err == nil && u.Host != "" {
		addr = u.Host
	}
	if !strings.Contains(addr, ":") {
		addr += ":80"
	}
	if c, err := net.DialTimeout("udp4", addr, 2*time.Second); err == nil {
		local := c.LocalAddr().(*net.UDPAddr).IP
		c.Close()
		if hw := macForIP(local); hw != "" {
			return hw
		}
	}
	ifaces, _ := net.Interfaces()
	for _, i := range ifaces {
		if i.Flags&net.FlagUp != 0 && i.HardwareAddr != nil && len(i.HardwareAddr) == 6 && !strings.HasPrefix(i.Name, "Loopback") {
			return formatMAC(i.HardwareAddr)
		}
	}
	return "agent-" + fmt.Sprint(time.Now().UnixNano()&0xffffff)
}

func macForIP(ip net.IP) string {
	ifaces, _ := net.Interfaces()
	addrs, _ := net.InterfaceAddrs()
	for i, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			// InterfaceAddrs and Interfaces are in the same order on Windows.
			if i < len(ifaces) && len(ifaces[i].HardwareAddr) == 6 {
				return formatMAC(ifaces[i].HardwareAddr)
			}
		}
	}
	for _, i := range ifaces {
		if i.Flags&net.FlagUp == 0 || len(i.HardwareAddr) != 6 {
			continue
		}
		list, _ := i.Addrs()
		for _, a := range list {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
				return formatMAC(i.HardwareAddr)
			}
		}
	}
	return ""
}

func formatMAC(hw net.HardwareAddr) string {
	parts := make([]string, len(hw))
	for i, b := range hw {
		parts[i] = fmt.Sprintf("%02x", b)
	}
	return strings.Join(parts, ":")
}

func endpoint(op string) string {
	return strings.TrimRight(*server, "/") + "/agent/" + op +
		"?key=" + url.QueryEscape(*key) + "&id=" + url.QueryEscape(id)
}

func postJSON(path string, v interface{}) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	res, err := client.Post(path, "application/json", bytes.NewReader(b))
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", path, res.Status)
	}
	return nil
}

func register(hostname string) error {
	w, h := screenSize()
	req := map[string]interface{}{
		"mac": id, "name": hostname, "arch": "amd64", "image": *imageID, "w": w, "h": h,
	}
	return postJSON(endpoint("register"), req)
}

func pollOnce() {
	res, err := client.Get(endpoint("poll"))
	if err != nil {
		return
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		// Bootbeam was restarted, or forgot this computer. Say hello again.
		if hn, err := os.Hostname(); err == nil {
			register(hn)
		}
		return
	}
	if res.StatusCode != http.StatusOK {
		return
	}
	var rep pollReply
	if err := json.NewDecoder(res.Body).Decode(&rep); err != nil {
		return
	}
	if rep.Shot {
		if jpg, w, h, err := capture(); err != nil {
			if s := err.Error(); s != lastCaptureErr {
				lastCaptureErr = s
				agentLogf("capture failed: %s", s)
			}
		} else {
			if lastCaptureErr != "" {
				lastCaptureErr = ""
				agentLogf("capture ok: %dx%d", w, h)
			}
			if err := postShot(jpg); err != nil {
				agentLogf("send screen: %v", err)
			} else {
				lastShotW, lastShotH = w, h
			}
		}
	}
	for _, c := range rep.Commands {
		out, ok := run(c)
		if c.Type == "run" || !ok {
			postJSON(endpoint("result"), map[string]interface{}{
				"id": c.ID, "ok": ok, "output": out,
			})
		}
	}
}

func postShot(jpg []byte) error {
	res, err := client.Post(endpoint("shot"), "image/jpeg", bytes.NewReader(jpg))
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return nil
}

func sendStatus(stage string) {
	w, h := screenSize()
	postJSON(endpoint("status"), map[string]interface{}{"stage": stage, "w": w, "h": h})
}

func run(c command) (string, bool) {
	switch c.Type {
	case "click":
		button := mouseLeft
		if c.Button == "right" {
			button = mouseRight
		}
		procSetCursorPos.Call(uintptr(c.X), uintptr(c.Y))
		procMouseEvent.Call(uintptr(button), 0, 0, 0, 0)
	case "move":
		procSetCursorPos.Call(uintptr(c.X), uintptr(c.Y))
	case "wheel":
		amount := c.Amount
		if amount == 0 {
			amount = 1
		}
		procSetCursorPos.Call(uintptr(c.X), uintptr(c.Y))
		procMouseEvent.Call(mouseWheel, 0, 0, uintptr(uint32(int32(-120*amount))), 0)
	case "key":
		pressKey(c.Key)
	case "text":
		typeText(c.Text)
	case "run":
		return runCommand(c.Text)
	default:
		return "unknown command " + c.Type, false
	}
	return "", true
}

func runCommand(text string) (string, bool) {
	if strings.TrimSpace(text) == "" {
		return "nothing to run", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "cmd", "/c", text)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	s := strings.TrimRight(string(out), "\r\n")
	if len(s) > 16000 {
		s = s[len(s)-16000:]
	}
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return s + "\r\n(timed out after 60 seconds)", false
		}
		return s + "\r\n" + err.Error(), false
	}
	if s == "" {
		s = "(finished with no output)"
	}
	return s, true
}

var keyCodes = map[string]byte{
	"enter": 0x0D, "return": 0x0D, "tab": 0x09, "esc": 0x1B, "escape": 0x1B,
	"space": 0x20, "backspace": 0x08, "delete": 0x2E, "insert": 0x2D,
	"up": 0x26, "down": 0x28, "left": 0x25, "right": 0x27,
	"home": 0x24, "end": 0x23, "pageup": 0x21, "pagedown": 0x22,
	"win": 0x5B, "alt": 0x12, "ctrl": 0x11, "shift": 0x10,
	"f1": 0x70, "f2": 0x71, "f3": 0x72, "f4": 0x73, "f5": 0x74, "f6": 0x75,
	"f7": 0x76, "f8": 0x77, "f9": 0x78, "f10": 0x79, "f11": 0x7A, "f12": 0x7B,
}

func pressKey(name string) {
	vk, ok := keyCodes[strings.ToLower(strings.TrimSpace(name))]
	if !ok {
		return
	}
	procKeybdEvent.Call(uintptr(vk), 0, 0, 0)
	procKeybdEvent.Call(uintptr(vk), 0, 2 /* KEYEVENTF_KEYUP */, 0)
}

// typeText sends each character with its keyboard scan code. Windows PE runs
// an en-US keyboard, which covers everything Setup asks for.
func typeText(s string) {
	const shift = 0x10
	for _, r := range s {
		if r == '\n' || r == '\r' {
			pressKey("enter")
			continue
		}
		if r == '\t' {
			pressKey("tab")
			continue
		}
		if r < 32 || r > 126 {
			continue
		}
		scan, _, _ := procVkKeyScanW.Call(uintptr(r))
		vk := byte(scan & 0xFF)
		if vk == 0xFF {
			continue
		}
		needShift := (scan>>8)&1 != 0
		if needShift {
			procKeybdEvent.Call(shift, 0, 0, 0)
		}
		procKeybdEvent.Call(uintptr(vk), 0, 0, 0)
		procKeybdEvent.Call(uintptr(vk), 0, 2, 0)
		if needShift {
			procKeybdEvent.Call(shift, 0, 2, 0)
		}
	}
}

func screenSize() (int, int) {
	w, _, _ := procGetSystemMetrics.Call(0) // SM_CXSCREEN
	h, _, _ := procGetSystemMetrics.Call(1) // SM_CYSCREEN
	if w == 0 || h == 0 {
		return 1024, 768
	}
	return int(w), int(h)
}

func windowStage() string {
	hwnd, _, _ := procGetForegroundWindow.Call()
	if hwnd == 0 {
		return "WinPE agent connected"
	}
	buf := make([]uint16, 256)
	n, _, _ := procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	title := strings.TrimSpace(syscall.UTF16ToString(buf[:n]))
	switch {
	case title == "":
		return "WinPE agent connected"
	case strings.Contains(title, "Windows Error Recovery"):
		return "Windows recovery screen"
	case strings.Contains(title, "Install Windows"), strings.Contains(title, "Windows Setup"):
		return "Windows Setup is running"
	case strings.Contains(title, "loading files"):
		return "Windows is loading files"
	}
	if len(title) > 90 {
		title = title[:90]
	}
	return title
}

// capture takes a JPEG of the primary screen, scaled down so a slow WinPE
// network is not flooded with full-size frames.
func capture() ([]byte, int, int, error) {
	w, h := screenSize()
	if w <= 0 || h <= 0 {
		return nil, 0, 0, fmt.Errorf("screen size is %dx%d", w, h)
	}
	hdc, _, e := procGetDC.Call(0)
	if hdc == 0 {
		return nil, 0, 0, fmt.Errorf("GetDC: %v", e)
	}
	defer procReleaseDC.Call(0, hdc)
	mem, _, e := procCreateCompatibleDC.Call(hdc)
	if mem == 0 {
		return nil, 0, 0, fmt.Errorf("CreateCompatibleDC: %v", e)
	}
	defer procDeleteDC.Call(mem)
	bmp, _, e := procCreateCompatBitmap.Call(hdc, uintptr(w), uintptr(h))
	if bmp == 0 {
		return nil, 0, 0, fmt.Errorf("CreateCompatibleBitmap: %v", e)
	}
	defer procDeleteObject.Call(bmp)
	old, _, _ := procSelectObject.Call(mem, bmp)
	copied := false
	if ok, _, _ := procBitBlt.Call(mem, 0, 0, uintptr(w), uintptr(h), hdc, 0, 0, srcCopy); ok != 0 {
		copied = true
	} else if ok, _, _ := procBitBlt.Call(mem, 0, 0, uintptr(w), uintptr(h), hdc, 0, 0, srcCopy|captureBlt); ok != 0 {
		copied = true
	}
	// GetDIBits requires the bitmap to be selected out of every device
	// context. Windows PE enforces this, while a normal desktop tolerates it.
	procSelectObject.Call(mem, old)
	if !copied {
		return nil, 0, 0, fmt.Errorf("BitBlt failed")
	}

	buf := make([]byte, w*h*4)
	info := bitmapInfo{Header: bitmapInfoHeader{
		Size: uint32(unsafe.Sizeof(bitmapInfoHeader{})), Width: int32(w), Height: -int32(h),
		Planes: 1, BitCount: 32, Compression: biRGB,
	}}
	if n, _, e := procGetDIBits.Call(mem, bmp, 0, uintptr(h), uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&info)), 0 /* DIB_RGB_COLORS */); n == 0 {
		return nil, 0, 0, fmt.Errorf("GetDIBits: %v", e)
	}

	dw, dh := w, h
	if w > maxShotW {
		dw = maxShotW
		dh = h * maxShotW / w
	}
	img := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		sy := y * h / dh
		for x := 0; x < dw; x++ {
			sx := x * w / dw
			si := (sy*w + sx) * 4
			di := y*img.Stride + x*4
			img.Pix[di] = buf[si+2] // BGRA -> RGBA
			img.Pix[di+1] = buf[si+1]
			img.Pix[di+2] = buf[si]
			img.Pix[di+3] = 255
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: jpegQ}); err != nil {
		return nil, 0, 0, err
	}
	return out.Bytes(), dw, dh, nil
}
