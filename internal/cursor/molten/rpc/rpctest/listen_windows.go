package rpctest

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func tempRoot(t testing.TB) string { return t.TempDir() }

// Pipe is the daemon's pipe name.
func (d *Daemon) Pipe() string { return d.pipe }

func (d *Daemon) listener() (net.Listener, error) {
	if d.pipe == "" {
		var b [8]byte
		rand.Read(b[:])
		d.pipe = `\\.\pipe\` + d.Profile.PipePrefix + hex.EncodeToString(b[:])
	}
	l := &pipeListener{name: d.pipe}
	// Arm before returning so New does not hand back a name with no instance.
	if err := l.arm(); err != nil {
		return nil, err
	}
	return l, nil
}

// pipeListener serves a named pipe one instance at a time, as the daemon's
// own server does. The first instance is armed in listener.
type pipeListener struct {
	name    string
	mu      sync.Mutex
	closed  bool
	waiting bool
	cur     windows.Handle
	pend    *pipeWait
}

// pipeWait is one instance in ConnectNamedPipe. ov must stay at this
// address until that call is reaped: the kernel writes the result there.
type pipeWait struct {
	h       windows.Handle
	ev      windows.Handle
	ov      windows.Overlapped
	pending bool
}

func armPipe(name string) (*pipeWait, error) {
	p16, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateNamedPipe(p16, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_OVERLAPPED,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		windows.PIPE_UNLIMITED_INSTANCES, 64<<10, 64<<10, 0, nil)
	if err != nil {
		return nil, err
	}
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	w := &pipeWait{h: h, ev: ev}
	w.ov.HEvent = ev
	err = windows.ConnectNamedPipe(h, &w.ov)
	if errors.Is(err, windows.ERROR_IO_PENDING) {
		w.pending = true
		return w, nil
	}
	if err == nil || errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
		return w, nil
	}
	w.closeHandles()
	return nil, err
}

func (w *pipeWait) closeHandles() {
	if w.h != 0 {
		windows.CloseHandle(w.h)
		w.h = 0
	}
	if w.ev != 0 {
		windows.CloseHandle(w.ev)
		w.ev = 0
	}
}

// release drops an instance Accept has not taken. A pending connect is
// reaped first so ov is still live when the kernel completes it.
func (w *pipeWait) release() {
	if w == nil {
		return
	}
	if w.pending && w.h != 0 {
		w.pending = false
		windows.CancelIoEx(w.h, &w.ov)
		var n uint32
		windows.GetOverlappedResult(w.h, &w.ov, &n, true)
	}
	w.closeHandles()
}

func (l *pipeListener) arm() error {
	w, err := armPipe(l.name)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		w.release()
		return net.ErrClosed
	}
	l.pend = w
	l.cur = w.h
	return nil
}

func (l *pipeListener) Accept() (net.Conn, error) {
	w, err := l.take()
	if err != nil {
		return nil, err
	}
	if w.pending {
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			w.release()
			return nil, net.ErrClosed
		}
		l.waiting = true
		l.cur = w.h
		l.mu.Unlock()
		var n uint32
		err = windows.GetOverlappedResult(w.h, &w.ov, &n, true)
		w.pending = false
		l.mu.Lock()
		l.waiting = false
		l.cur = 0
		closed := l.closed
		l.mu.Unlock()
		if closed || (err != nil && !errors.Is(err, windows.ERROR_PIPE_CONNECTED)) {
			w.closeHandles()
			if closed {
				return nil, net.ErrClosed
			}
			return nil, err
		}
	}
	windows.CloseHandle(w.ev)
	w.ev = 0
	l.mu.Lock()
	l.cur = 0
	closed := l.closed
	l.mu.Unlock()
	if closed {
		windows.CloseHandle(w.h)
		return nil, net.ErrClosed
	}
	return &pipeConn{f: os.NewFile(uintptr(w.h), l.name), addr: pipeAddr(l.name)}, nil
}

// take returns the armed instance, or arms the next one.
func (l *pipeListener) take() (*pipeWait, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, net.ErrClosed
	}
	w := l.pend
	l.pend = nil
	l.mu.Unlock()
	if w != nil {
		return w, nil
	}
	w, err := armPipe(l.name)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		w.release()
		return nil, net.ErrClosed
	}
	l.cur = w.h
	return w, nil
}

func (l *pipeListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	if l.cur != 0 && l.pend == nil {
		windows.CancelIoEx(l.cur, nil)
	}
	if l.pend != nil {
		w := l.pend
		l.pend = nil
		l.cur = 0
		l.mu.Unlock()
		w.release()
		l.mu.Lock()
	}
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr(l.name) }

type pipeConn struct {
	f    *os.File
	addr pipeAddr
}

func (p *pipeConn) Read(b []byte) (int, error)         { return p.f.Read(b) }
func (p *pipeConn) Write(b []byte) (int, error)        { return p.f.Write(b) }
func (p *pipeConn) Close() error                       { return p.f.Close() }
func (p *pipeConn) LocalAddr() net.Addr                { return p.addr }
func (p *pipeConn) RemoteAddr() net.Addr               { return p.addr }
func (p *pipeConn) SetDeadline(t time.Time) error      { return p.f.SetDeadline(t) }
func (p *pipeConn) SetReadDeadline(t time.Time) error  { return p.f.SetReadDeadline(t) }
func (p *pipeConn) SetWriteDeadline(t time.Time) error { return p.f.SetWriteDeadline(t) }

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }
