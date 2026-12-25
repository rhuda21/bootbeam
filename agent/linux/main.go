// Command bootbeam-agent runs inside a Linux live system. Bootbeam's initrd hook
// copies it into the live system before it starts, together with a systemd
// unit. It shows the live screen in the Bootbeam dashboard and carries out
// clicks, keys and commands sent from there, the same way the WinPE helper
// does on Windows.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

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

const (
	maxShotW = 1280
	jpegQ    = 55
)

var (
	server  = flag.String("server", "http://127.0.0.1:8080", "Bootbeam address")
	key     = flag.String("key", "", "Bootbeam agent key")
	imageID = flag.String("image", "", "image being booted")

	id     string
	client = &http.Client{Timeout: 30 * time.Second}

	x         *xconn
	xRetry    time.Time
	xLastErr  string
	shotRetry time.Time
	shotErr   string
	lastStage string
	lastW     int
	lastH     int
)

func main() {
	// Generic Wayland capture and input run in a child copy of this binary
	// dropped to the desktop user's account.
	if len(os.Args) > 1 && os.Args[1] == "wayland-helper" {
		os.Exit(runWaylandChild(os.Args[2:]))
	}
	// ArchBang's initrd hook uses the same static binary to mount Bootbeam's
	// NFS export before archiso starts. Handle that mode before the normal
	// helper's flags and registration loop.
	if len(os.Args) > 1 && os.Args[1] == "nfsmount" {
		os.Exit(runNFSMount(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "nixboot" {
		os.Exit(runNixBoot())
	}
	flag.Parse()
	log.SetFlags(log.Ltime)
	log.SetPrefix("bootbeam-agent: ")
	hostname, _ := os.Hostname()

	// The helper may start before the network is ready: keep trying. The MAC
	// is recomputed every time so the helper lands on the computer's existing
	// dashboard row.
	var lastLog time.Time
	for {
		id = localMAC()
		err := register(hostname)
		if err == nil {
			log.Printf("registered as %s (%s)", id, hostname)
			break
		}
		if time.Since(lastLog) > 30*time.Second {
			lastLog = time.Now()
			log.Printf("cannot register with Bootbeam yet: %v (still trying)", err)
		}
		time.Sleep(2 * time.Second)
	}

	poll := time.NewTicker(700 * time.Millisecond)
	defer poll.Stop()
	stage := time.NewTicker(3 * time.Second)
	defer stage.Stop()

	for {
		select {
		case <-poll.C:
			pollOnce()
		case <-stage.C:
			if waylandSession() {
				// Native Wayland: never use Xwayland's root window as the
				// desktop picture. Prefer GNOME's own interface, then the
				// generic Wayland backend.
				if x != nil {
					dropX(nil)
				}
				if !gnomeReady() && !waylandReady() {
					ensureGnome()
					if !gnomeAlive() {
						ensureWayland()
					}
				}
			} else {
				ensureX()
				// No X server, or one that cannot show its screen (Xwayland
				// on GNOME): ask GNOME itself instead.
				if x == nil || shotErr != "" {
					ensureGnome()
				}
			}
			s := stageText()
			w, h := screenSize()
			if s != lastStage || w != lastW || h != lastH {
				lastStage, lastW, lastH = s, w, h
				sendStatus(s)
			}
		}
	}
}

// localMAC picks the network card that reaches Bootbeam, so the helper lands on
// the same dashboard row as the computer's PXE boot.
func localMAC() string {
	addr := *server
	if u, err := url.Parse(addr); err == nil && u.Host != "" {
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
		if i.Flags&net.FlagUp != 0 && len(i.HardwareAddr) == 6 && i.Flags&net.FlagLoopback == 0 {
			return formatMAC(i.HardwareAddr)
		}
	}
	return "agent-" + fmt.Sprint(time.Now().UnixNano()&0xffffff)
}

func macForIP(ip net.IP) string {
	ifaces, _ := net.Interfaces()
	for _, i := range ifaces {
		if len(i.HardwareAddr) != 6 {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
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

func postJSON(path string, v any) error {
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

func screenSize() (int, int) {
	if gnomeReady() {
		return gnomeSize()
	}
	if waylandReady() {
		return waylandSize()
	}
	if waylandSession() {
		// Never report Xwayland's size as the desktop size on a Wayland
		// session: the dashboard maps clicks onto the native screen.
		return 0, 0
	}
	if x == nil {
		return 0, 0
	}
	return x.w, x.h
}

func register(hostname string) error {
	w, h := screenSize()
	return postJSON(endpoint("register"), map[string]any{
		"mac": id, "name": hostname, "arch": runtime.GOARCH, "image": *imageID,
		"w": w, "h": h, "os": "linux",
	})
}

// ensureX connects to the desktop's X server once it is up. Live systems start
// their display manager after the helper, so failures are expected at first.
func ensureX() *xconn {
	if x != nil {
		return x
	}
	if time.Now().Before(xRetry) {
		return nil
	}
	c, err := findX()
	if err != nil {
		xRetry = time.Now().Add(3 * time.Second)
		msg := err.Error()
		if msg != xLastErr {
			xLastErr = msg
			log.Printf("no usable X11 screen yet: %v (still trying)", err)
		}
		return nil
	}
	x = c
	xLastErr = ""
	log.Printf("connected to the X server (%dx%d, %d-bit)", c.w, c.h, c.bpp)
	return x
}

func dropX(reason error) {
	if x != nil {
		x.Close()
		x = nil
	}
	xRetry = time.Now().Add(2 * time.Second)
	if reason != nil && reason.Error() != xLastErr {
		xLastErr = reason.Error()
		log.Printf("lost the X connection: %v", reason)
	}
}

func stageText() string {
	if gnomeReady() {
		return "Linux live system running (GNOME on Wayland)"
	}
	if waylandReady() {
		return "Linux live system running (Wayland)"
	}
	if waylandSession() {
		if waylandErrText() != "" {
			return "Linux live system (Wayland: the screen cannot be read on this desktop; commands still work)"
		}
		return "Linux live system (waiting for the Wayland desktop)"
	}
	if x != nil {
		if shotErr != "" {
			return "Linux live system (the screen cannot be read on this desktop; input and commands still work)"
		}
		return "Linux live system running"
	}
	return "Linux live system (waiting for the desktop)"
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
	if rep.Shot && gnomeReady() {
		if jpg, err := gnomeFrame(); err == nil {
			if err := postShot(jpg); err != nil {
				log.Printf("send screen: %v", err)
			}
		}
	} else if rep.Shot && waylandReady() {
		if jpg, err := waylandFrame(maxShotW, jpegQ); err != nil {
			if err.Error() != waylandShotErr {
				waylandShotErr = err.Error()
				log.Printf("cannot read the Wayland screen: %v", err)
			}
		} else if err := postShot(jpg); err != nil {
			log.Printf("send screen: %v", err)
		} else if waylandShotErr != "" {
			waylandShotErr = ""
		}
	} else if rep.Shot && !waylandSession() {
		if c := ensureX(); c != nil && !time.Now().Before(shotRetry) {
			// Nothing to send when there is no screen yet; the dashboard
			// keeps the last picture.
			if jpg, _, _, err := c.captureJPEG(maxShotW, jpegQ); err != nil {
				// A live X server can refuse to hand out its pixels (a
				// rootless Xwayland, for example) while input through
				// XTEST still works, so only drop the connection when it
				// is really gone.
				if c.ping() != nil {
					shotErr = ""
					dropX(err)
				} else {
					shotRetry = time.Now().Add(20 * time.Second)
					if shotErr != err.Error() {
						shotErr = err.Error()
						log.Printf("cannot read the screen: %v (input still works)", err)
					}
				}
			} else if err := postShot(jpg); err != nil {
				log.Printf("send screen: %v", err)
			} else if shotErr != "" {
				shotErr = ""
			}
		}
	}
	for _, c := range rep.Commands {
		out, ok := run(c)
		if c.Type == "run" || !ok {
			postJSON(endpoint("result"), map[string]any{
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
	postJSON(endpoint("status"), map[string]any{"stage": stage, "w": w, "h": h})
}

func run(c command) (string, bool) {
	switch c.Type {
	case "run":
		return runCommand(c.Text)
	case "click", "move", "wheel", "key", "text":
	default:
		return "unknown command " + c.Type, false
	}
	if gnomeReady() {
		if err := gnomeInput(c); err != nil {
			return err.Error(), false
		}
		return "", true
	}
	var xc *xconn
	if waylandSession() {
		if !waylandReady() {
			ensureWayland()
		}
		if waylandReady() {
			if err := waylandInput(c); err != nil {
				return err.Error(), false
			}
			return "", true
		}
		msg := waylandErrText()
		if msg == "" {
			return "waiting for the Wayland desktop", false
		}
		// The compositor has no generic Wayland support. Xwayland may still
		// be running; its X11 input reaches X11 apps even though its root
		// window cannot be used for the picture.
		if xc = ensureX(); xc == nil {
			return "Wayland screen control is not available: " + msg, false
		}
	} else {
		xc = ensureX()
		if xc == nil {
			if xLastErr != "" {
				return "no usable X11 display: " + xLastErr, false
			}
			return "no usable X11 display", false
		}
	}
	var err error
	switch c.Type {
	case "click":
		err = xc.click(c.X, c.Y, c.Button)
	case "move":
		err = xc.moveMouse(c.X, c.Y)
	case "wheel":
		err = xc.wheel(c.X, c.Y, c.Amount)
	case "key":
		err = xc.pressKey(c.Key)
	case "text":
		err = xc.typeText(c.Text)
	}
	if err != nil {
		dropX(err)
		return err.Error(), false
	}
	return "", true
}

func runCommand(text string) (string, bool) {
	if strings.TrimSpace(text) == "" {
		return "nothing to run", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", text)
	cmd.Env = append(os.Environ(), "DISPLAY=", "XAUTHORITY=")
	out, err := cmd.CombinedOutput()
	s := strings.TrimRight(string(out), "\r\n")
	if len(s) > 16000 {
		s = s[len(s)-16000:]
	}
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return s + "\n(timed out after 60 seconds)", false
		}
		return s + "\n" + err.Error(), false
	}
	if s == "" {
		s = "(finished with no output)"
	}
	return s, true
}
