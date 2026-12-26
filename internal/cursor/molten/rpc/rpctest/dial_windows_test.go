package rpctest

import (
	"context"
	"errors"
	"net"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

func dialFake(ctx context.Context, d *Daemon) (net.Conn, error) {
	p16, err := windows.UTF16PtrFromString(d.Pipe())
	if err != nil {
		return nil, err
	}
	for {
		h, err := windows.CreateFile(p16, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil,
			windows.OPEN_EXISTING, windows.FILE_FLAG_OVERLAPPED, 0)
		if err == nil {
			return &pipeConn{f: os.NewFile(uintptr(h), d.Pipe()), addr: pipeAddr(d.Pipe())}, nil
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) && !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || ctx.Err() != nil {
			return nil, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}
