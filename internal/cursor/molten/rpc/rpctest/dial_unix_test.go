//go:build unix

package rpctest

import (
	"context"
	"net"
)

func dialFake(ctx context.Context, d *Daemon) (net.Conn, error) {
	var nd net.Dialer
	return nd.DialContext(ctx, "unix", d.Sock())
}
