package rpc

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/Miks221/tether-public/internal/winpeer"
)

// WaitNamedPipeW is not wrapped by x/sys. A one-millisecond wait does not
// connect: success or a timeout means the pipe name exists, file-not-found
// means nothing is listening.
var waitNamedPipeW = windows.NewLazySystemDLL("kernel32.dll").NewProc("WaitNamedPipeW")

func waitNamedPipe(name *uint16) error {
	r1, _, e1 := syscall.SyscallN(waitNamedPipeW.Addr(), uintptr(unsafe.Pointer(name)), 1)
	if r1 != 0 {
		return nil
	}
	if e1 != 0 {
		return e1
	}
	return syscall.EINVAL
}

// openRecord opens a daemon record that is a regular file and not a link.
// Windows records get no ACL check: they live in the user's profile folder
// and rely on its default ACL.
func openRecord(path string) (*os.File, error) {
	link, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrNotExist
		}
		return nil, fmt.Errorf("%w: record not readable", ErrPeer)
	}
	if !link.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: record is not a regular file", ErrPeer)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%w: record not openable", ErrPeer)
	}
	fi, err := f.Stat()
	if err != nil || !os.SameFile(link, fi) {
		f.Close()
		return nil, fmt.Errorf("%w: record changed while opening", ErrPeer)
	}
	return f, nil
}

const pipeRoot = `\\.\pipe\`

// validPipe accepts only a local pipe whose name starts with the profile's
// prefix.
func validPipe(name, prefix string) bool {
	rest, ok := strings.CutPrefix(name, pipeRoot+prefix)
	return ok && len(name) <= 256 && !strings.ContainsAny(rest, `\/`)
}

// pipeProbeTries is how often a missing name is checked again. WaitNamedPipeW
// returns file-not-found at once when no instance exists, and does not wait
// out the gap in which a server replaces an instance.
const (
	pipeProbeTries = 5
	pipeProbeGap   = 2 * time.Millisecond
)

// endpoint probes the pipe without connecting and without taking an instance.
// Success or a timeout means the name is live. File-not-found is checked
// again, and against the pipe directory, before the daemon is reported down.
func (c *Client) endpoint(context.Context) error {
	name := c.cfg.Pipe
	if !validPipe(name, c.cfg.Profile.PipePrefix) {
		return ErrUnavailable
	}
	p16, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return ErrUnavailable
	}
	for i := 0; i < pipeProbeTries; i++ {
		err = waitNamedPipe(p16)
		if err == nil || errors.Is(err, windows.ERROR_SEM_TIMEOUT) || errors.Is(err, windows.ERROR_PIPE_BUSY) {
			return nil
		}
		if !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return ErrUnavailable
		}
		if pipeNameListed(name) {
			return nil
		}
		if i+1 < pipeProbeTries {
			time.Sleep(pipeProbeGap)
		}
	}
	return ErrUnavailable
}

// pipeNameListed reports whether the local pipe directory contains name.
// FindFirstFile does not open the pipe. The entry's name must be name
// itself, so a wildcard cannot count a different pipe.
func pipeNameListed(name string) bool {
	p16, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return false
	}
	var data windows.Win32finddata
	h, err := windows.FindFirstFile(p16, &data)
	if err != nil {
		return false
	}
	windows.FindClose(h)
	return windows.UTF16ToString(data.FileName[:]) == strings.TrimPrefix(name, pipeRoot)
}

// dial opens the daemon's pipe for overlapped I/O and keeps it only if the
// process serving it passes winpeer and is the one the record names.
func (c *Client) dial(ctx context.Context, rec record) (net.Conn, error) {
	name := c.cfg.Pipe
	if !validPipe(name, c.cfg.Profile.PipePrefix) {
		return nil, fmt.Errorf("%w: pipe name", ErrNotAllowed)
	}
	p16, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, fmt.Errorf("%w: pipe name", ErrNotAllowed)
	}
	deadline := time.Now().Add(dialTimeout)
	var h windows.Handle
	for {
		h, err = windows.CreateFile(p16, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil,
			windows.OPEN_EXISTING, windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) || time.Now().After(deadline) || ctx.Err() != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		return nil, ErrUnavailable
	}
	if err := checkPipePeer(h, rec); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	return &pipeConn{f: os.NewFile(uintptr(h), name), addr: pipeAddr(name)}, nil
}

func checkPipePeer(h windows.Handle, rec record) error {
	pid, err := winpeer.CheckPipeServer(h)
	if err != nil {
		return fmt.Errorf("%w: pipe server: %v", ErrPeer, err)
	}
	if int(pid) != rec.pid {
		return fmt.Errorf("%w: pipe server is not the recorded process", ErrPeer)
	}
	start, err := ProcessStart(int(pid))
	if err != nil {
		return fmt.Errorf("%w: pipe server start unknown", ErrPeer)
	}
	return checkStart(start, rec.start)
}

// ProcessStart returns when process pid started.
func ProcessStart(pid int) (time.Time, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return time.Time{}, err
	}
	defer windows.CloseHandle(h)
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return time.Time{}, err
	}
	return time.Unix(0, created.Nanoseconds()), nil
}

// pipeConn is a pipe handle as a net.Conn. os.File runs an overlapped
// handle on the runtime poller, so deadlines work.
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
