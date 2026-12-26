//go:build !unix && !windows

package rpc

import (
	"context"
	"errors"
	"net"
	"os"
	"time"
)

var errNoPlatform = errors.New("the daemon is not reachable on this platform")

func openRecord(string) (*os.File, error) { return nil, ErrUnavailable }

func (c *Client) dial(context.Context, record) (net.Conn, error) { return nil, ErrUnavailable }

func (c *Client) endpoint(context.Context) error { return ErrUnavailable }

// ProcessStart is not supported here.
func ProcessStart(int) (time.Time, error) { return time.Time{}, errNoPlatform }
