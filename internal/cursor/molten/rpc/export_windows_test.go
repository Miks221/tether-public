package rpc

import (
	"context"
	"net"
)

// DialPipe reads the records and dials the pipe with every check, without
// the HTTP/2 layer on top.
func (c *Client) DialPipe(ctx context.Context) (net.Conn, error) {
	rec, err := readRecord(c.cfg.Root, &c.cfg.Profile)
	if err != nil {
		return nil, err
	}
	return c.dial(ctx, rec)
}
