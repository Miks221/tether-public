package plugin

import (
	"os"
	"path/filepath"
	"sync"
)

// stderrMax is how large stderr.log may grow before it is rotated to
// stderr.log.1. The node log records the byte count, never the text.
const stderrMax = 256 << 10

type stderrLog struct {
	mu    sync.Mutex
	path  string
	f     *os.File
	size  int
	total int
}

func openStderr(path string) (*stderrLog, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	s := &stderrLog{path: path}
	if err := s.open(); err != nil {
		return nil, err
	}
	if s.size >= stderrMax {
		if err := s.rotate(); err != nil {
			_ = s.f.Close()
			return nil, err
		}
	}
	return s, nil
}

func (s *stderrLog) open() error {
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_ = f.Chmod(0o600)
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	s.f = f
	s.size = int(fi.Size())
	return nil
}

func (s *stderrLog) rotate() error {
	if s.f != nil {
		_ = s.f.Close()
		s.f = nil
	}
	rolled := s.path + ".1"
	_ = os.Remove(rolled)
	if err := os.Rename(s.path, rolled); err != nil && !os.IsNotExist(err) {
		return err
	}
	s.size = 0
	return s.open()
}

func (s *stderrLog) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wrote := 0
	for len(p) > 0 {
		if s.size >= stderrMax {
			if err := s.rotate(); err != nil {
				return wrote, err
			}
		}
		n := len(p)
		if room := stderrMax - s.size; n > room {
			n = room
		}
		if n == 0 {
			n = len(p)
		}
		nw, err := s.f.Write(p[:n])
		s.size += nw
		s.total += nw
		wrote += nw
		p = p[nw:]
		if err != nil {
			return wrote, err
		}
	}
	return wrote, nil
}

func (s *stderrLog) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.f == nil {
		return nil
	}
	err := s.f.Close()
	s.f = nil
	return err
}

func (s *stderrLog) bytes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}
