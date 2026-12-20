// Package capture streams a disk to Bootbeam. Blank areas are not sent, so a
// mostly empty disk goes quickly and the server file stays sparse.
package capture

import (
	"errors"
	"io"
	"time"
)

const (
	// Block is how much is read at a time. It is a multiple of every sector
	// size, which raw disk reads on Windows require.
	Block = 1 << 20
	// unit is the granularity used to tell blank areas from data.
	unit = 64 << 10
	// maxRun is the largest piece sent in one request.
	maxRun = 4 << 20
)

// Sender receives the data. Put is called with runs of non-blank bytes at
// increasing offsets; Progress is called now and then with how far reading
// has got and how many bytes were sent.
type Sender interface {
	Put(off int64, data []byte) error
	Progress(done, sent int64) error
}

// ErrCancelled is returned when the cancel function reports true.
var ErrCancelled = errors.New("capture cancelled")

func blank(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// Stream reads size bytes from r and passes the non-blank parts to s.
// It returns the number of bytes sent.
func Stream(r io.ReaderAt, size int64, s Sender, cancel func() bool) (int64, error) {
	buf := make([]byte, Block)
	run := make([]byte, 0, maxRun+Block)
	var runOff, sent int64
	last := time.Now()

	flush := func() error {
		if len(run) == 0 {
			return nil
		}
		if err := s.Put(runOff, run); err != nil {
			return err
		}
		sent += int64(len(run))
		run = run[:0]
		return nil
	}

	for off := int64(0); off < size; {
		if cancel != nil && cancel() {
			return sent, ErrCancelled
		}
		n := int64(Block)
		if size-off < n {
			n = size - off
		}
		got, err := r.ReadAt(buf[:n], off)
		if int64(got) < n {
			if err == nil || err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return sent, err
		}
		for u := int64(0); u < n; u += unit {
			end := u + unit
			if end > n {
				end = n
			}
			piece := buf[u:end]
			if blank(piece) {
				if err := flush(); err != nil {
					return sent, err
				}
				continue
			}
			if len(run) > 0 && runOff+int64(len(run)) != off+u {
				if err := flush(); err != nil {
					return sent, err
				}
			}
			if len(run) == 0 {
				runOff = off + u
			}
			run = append(run, piece...)
			if len(run) >= maxRun {
				if err := flush(); err != nil {
					return sent, err
				}
			}
		}
		off += n
		if time.Since(last) > 2*time.Second {
			if err := flush(); err != nil {
				return sent, err
			}
			if err := s.Progress(off, sent); err != nil {
				return sent, err
			}
			last = time.Now()
		}
	}
	if err := flush(); err != nil {
		return sent, err
	}
	return sent, s.Progress(size, sent)
}
