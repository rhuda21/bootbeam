// Streaming a disk to Bootbeam. Blank areas are not sent, so a mostly empty
// disk goes quickly and the server file stays sparse. This file has no Windows
// calls so it can be tested anywhere (see scripts/test-agent.sh).

package main

import (
	"errors"
	"io"
	"time"
)

const (
	// capBlock is how much is read at a time. It is a multiple of every sector
	// size, which raw disk reads on Windows require.
	capBlock = 1 << 20
	// capUnit is the granularity used to tell capBlank areas from data.
	capUnit = 64 << 10
	// capMaxRun is the largest piece sent in one request.
	capMaxRun = 4 << 20
)

// capSender receives the data. Put is called with runs of non-capBlank bytes at
// increasing offsets; Progress is called now and then with how far reading
// has got and how many bytes were sent.
type capSender interface {
	Put(off int64, data []byte) error
	Progress(done, sent int64) error
}

// errCaptureCancelled is returned when the cancel function reports true.
var errCaptureCancelled = errors.New("capture cancelled")

func capBlank(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// streamDisk reads size bytes from r and passes the non-capBlank parts to s.
// It returns the number of bytes sent.
func streamDisk(r io.ReaderAt, size int64, s capSender, cancel func() bool) (int64, error) {
	buf := make([]byte, capBlock)
	run := make([]byte, 0, capMaxRun+capBlock)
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
			return sent, errCaptureCancelled
		}
		n := int64(capBlock)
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
		for u := int64(0); u < n; u += capUnit {
			end := u + capUnit
			if end > n {
				end = n
			}
			piece := buf[u:end]
			if capBlank(piece) {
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
			if len(run) >= capMaxRun {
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
