package main

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

type testPut struct {
	off  int64
	data []byte
}

type testProgress struct {
	done int64
	sent int64
}

type testSender struct {
	puts   []testPut
	prog   []testProgress
	putErr error
}

func (s *testSender) Put(off int64, data []byte) error {
	if s.putErr != nil {
		return s.putErr
	}
	cp := append([]byte(nil), data...)
	s.puts = append(s.puts, testPut{off: off, data: cp})
	return nil
}

func (s *testSender) Progress(done, sent int64) error {
	s.prog = append(s.prog, testProgress{done: done, sent: sent})
	return nil
}

func fill(buf []byte, off, n int, v byte) {
	for i := off; i < off+n; i++ {
		buf[i] = v
	}
}

func TestStreamDiskSkipsBlank(t *testing.T) {
	size := 5 * capUnit
	buf := make([]byte, size)
	fill(buf, 0, capUnit, 1)
	fill(buf, 2*capUnit, capUnit, 2)
	fill(buf, 4*capUnit, capUnit, 3)

	s := &testSender{}
	sent, err := streamDisk(bytes.NewReader(buf), int64(size), s, nil)
	if err != nil {
		t.Fatalf("streamDisk: %v", err)
	}
	if sent != 3*capUnit {
		t.Fatalf("sent = %d, want %d", sent, 3*capUnit)
	}
	if len(s.puts) != 3 {
		t.Fatalf("puts = %d, want 3", len(s.puts))
	}
	for i, wantOff := range []int64{0, 2 * capUnit, 4 * capUnit} {
		p := s.puts[i]
		if p.off != wantOff || len(p.data) != capUnit {
			t.Fatalf("put %d: off=%d len=%d, want off=%d len=%d", i, p.off, len(p.data), wantOff, capUnit)
		}
		want := buf[wantOff : wantOff+capUnit]
		if !bytes.Equal(p.data, want) {
			t.Fatalf("put %d: content differs", i)
		}
	}
	if len(s.prog) != 1 || s.prog[0].done != int64(size) || s.prog[0].sent != 3*capUnit {
		t.Fatalf("progress = %+v, want one entry done=%d sent=%d", s.prog, size, 3*capUnit)
	}
}

func TestStreamDiskCoalescesRuns(t *testing.T) {
	size := 2 * capUnit
	buf := bytes.Repeat([]byte{7}, size)

	s := &testSender{}
	sent, err := streamDisk(bytes.NewReader(buf), int64(size), s, nil)
	if err != nil {
		t.Fatalf("streamDisk: %v", err)
	}
	if sent != int64(size) {
		t.Fatalf("sent = %d, want %d", sent, size)
	}
	if len(s.puts) != 1 {
		t.Fatalf("puts = %d, want 1", len(s.puts))
	}
	if s.puts[0].off != 0 || !bytes.Equal(s.puts[0].data, buf) {
		t.Fatalf("put = off %d len %d, want off 0 len %d", s.puts[0].off, len(s.puts[0].data), size)
	}
}

func TestStreamDiskCancel(t *testing.T) {
	buf := bytes.Repeat([]byte{1}, capUnit)
	s := &testSender{}
	sent, err := streamDisk(bytes.NewReader(buf), int64(len(buf)), s, func() bool { return true })
	if err != errCaptureCancelled {
		t.Fatalf("err = %v, want %v", err, errCaptureCancelled)
	}
	if sent != 0 || len(s.puts) != 0 || len(s.prog) != 0 {
		t.Fatalf("cancelled stream sent %d, puts=%d prog=%d", sent, len(s.puts), len(s.prog))
	}
}

func TestStreamDiskShortRead(t *testing.T) {
	buf := []byte("short")
	s := &testSender{}
	_, err := streamDisk(bytes.NewReader(buf), 2*capBlock, s, nil)
	if err != io.ErrUnexpectedEOF {
		t.Fatalf("err = %v, want %v", err, io.ErrUnexpectedEOF)
	}
}

func TestStreamDiskPutError(t *testing.T) {
	wantErr := errors.New("link down")
	buf := bytes.Repeat([]byte{1}, capUnit)
	s := &testSender{putErr: wantErr}
	_, err := streamDisk(bytes.NewReader(buf), int64(len(buf)), s, nil)
	if err != wantErr {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
}
