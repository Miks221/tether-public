//go:build unix

package setup

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func pollableFile(f *os.File) bool { return f != nil }

type pollMsg struct{ eof bool }

func readOSFile(p *Prompter, f *os.File) {
	defer close(p.lines)
	fd := int(f.Fd())
	stop := make(chan struct{})
	defer close(stop)
	ready := make(chan pollMsg)
	again := make(chan struct{})
	go pollFile(fd, ready, again, stop)
	var acc []byte
	for {
		select {
		case ack := <-p.drop:
			acc = nil
			discardPending(fd, f)
			select {
			case msg := <-ready:
				discardPending(fd, f)
				if msg.eof {
					close(ack)
					return
				}
				again <- struct{}{}
			default:
			}
			close(ack)
		case msg := <-ready:
			acc = append(acc, readAvailable(fd, f)...)
			p.emitLines(&acc)
			if msg.eof {
				return
			}
			again <- struct{}{}
		}
	}
}

func pollFile(fd int, ready chan<- pollMsg, again <-chan struct{}, stop <-chan struct{}) {
	for {
		var pfds [1]unix.PollFd
		pfds[0] = unix.PollFd{Fd: int32(fd), Events: unix.POLLIN}
		n, err := unix.Poll(pfds[:], -1)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			select {
			case <-stop:
			case ready <- pollMsg{eof: true}:
			}
			return
		}
		if n == 0 {
			continue
		}
		rev := pfds[0].Revents
		hup := rev&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0
		if rev&unix.POLLIN == 0 && !hup {
			continue
		}
		msg := pollMsg{eof: hup && rev&unix.POLLIN == 0}
		select {
		case <-stop:
			return
		case ready <- msg:
		}
		if msg.eof {
			return
		}
		select {
		case <-stop:
			return
		case <-again:
		}
	}
}

func (p *Prompter) emitLines(acc *[]byte) {
	b := *acc
	for {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			break
		}
		line := strings.TrimRight(string(b[:i]), "\r")
		b = b[i+1:]
		p.lines <- line
	}
	*acc = append((*acc)[:0], b...)
}

func discardPending(fd int, f *os.File) {
	_ = readAvailable(fd, f)
}

func readAvailable(fd int, f *os.File) []byte {
	n, err := bytesPending(fd)
	if err != nil || n <= 0 {
		return nil
	}
	buf := make([]byte, n)
	got, err := f.Read(buf)
	if got <= 0 {
		if err != nil && !errors.Is(err, io.EOF) {
			return nil
		}
		return nil
	}
	return buf[:got]
}
