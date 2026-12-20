package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/ioutil"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	captureMode = flag.Bool("capture", false, "capture mode: send this computer's disk to Bootbeam when asked")

	capMu      sync.Mutex
	capRunning bool
	capCancel  int32

	// Data requests can take a while on a slow link.
	bigClient = &http.Client{Timeout: 3 * time.Minute}
)

func capturing() bool {
	capMu.Lock()
	defer capMu.Unlock()
	return capRunning
}

// startCapture begins sending one disk in the background.
func startCapture(disk int, name string) (string, bool) {
	if !*captureMode {
		return "this computer was not started in capture mode", false
	}
	capMu.Lock()
	if capRunning {
		capMu.Unlock()
		return "a capture is already running", false
	}
	capRunning = true
	atomic.StoreInt32(&capCancel, 0)
	capMu.Unlock()
	go func() {
		err := runCapture(disk, name)
		msg := ""
		if err != nil {
			msg = err.Error()
			agentLogf("capture failed: %v", err)
		}
		capMu.Lock()
		capRunning = false
		capMu.Unlock()
		_ = msg
	}()
	return "capture started", true
}

type captureSender struct {
	session string
}

func (s *captureSender) call(method, op string, q url.Values, body []byte) ([]byte, error) {
	var lastErr error
	for try := 0; try < 6; try++ {
		if try > 0 {
			time.Sleep(time.Duration(try) * 2 * time.Second)
		}
		u := endpoint("capture/"+op) + "&session=" + url.QueryEscape(s.session)
		if len(q) > 0 {
			u += "&" + q.Encode()
		}
		req, err := http.NewRequest(method, u, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		res, err := bigClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		out, _ := ioutil.ReadAll(io.LimitReader(res.Body, 1<<16))
		res.Body.Close()
		if res.StatusCode == http.StatusOK {
			return out, nil
		}
		lastErr = fmt.Errorf("%s: %s", res.Status, strings.TrimSpace(string(out)))
		if res.StatusCode >= 400 && res.StatusCode < 500 {
			break // the server said no; retrying will not help
		}
	}
	return nil, lastErr
}

func (s *captureSender) Put(off int64, data []byte) error {
	_, err := s.call(http.MethodPut, "data", url.Values{"off": {fmt.Sprint(off)}}, data)
	return err
}

func (s *captureSender) Progress(done, sent int64) error {
	_, err := s.call(http.MethodPost, "progress", url.Values{"done": {fmt.Sprint(done)}, "sent": {fmt.Sprint(sent)}}, nil)
	return err
}

func runCapture(disk int, name string) (err error) {
	f, err := openDisk(disk)
	if err != nil {
		return fmt.Errorf("cannot open disk %d: %v", disk, err)
	}
	defer f.Close()
	size, err := diskLength(f)
	if err != nil || size <= 0 {
		return fmt.Errorf("cannot read the size of disk %d: %v", disk, err)
	}
	b, _ := json.Marshal(map[string]interface{}{"disk": disk, "size": size, "name": name})
	res, err := client.Post(endpoint("capture/begin"), "application/json", bytes.NewReader(b))
	if err != nil {
		return err
	}
	body, _ := ioutil.ReadAll(io.LimitReader(res.Body, 1<<14))
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("Bootbeam refused the capture: %s", strings.TrimSpace(string(body)))
	}
	var begun struct {
		Session string `json:"session"`
	}
	if err := json.Unmarshal(body, &begun); err != nil || begun.Session == "" {
		return fmt.Errorf("unexpected reply from Bootbeam")
	}
	s := &captureSender{session: begun.Session}
	agentLogf("capture: disk %d, %d bytes, session %s", disk, size, begun.Session)

	_, err = streamDisk(f, size, s, func() bool { return atomic.LoadInt32(&capCancel) != 0 })
	ok := "1"
	msg := ""
	if err != nil {
		ok, msg = "0", err.Error()
	}
	_, endErr := s.call(http.MethodPost, "end", url.Values{"ok": {ok}, "msg": {msg}}, nil)
	if err == nil {
		err = endErr
	}
	return err
}

func cancelCapture() { atomic.StoreInt32(&capCancel, 1) }
