//go:build unix && !darwin && !linux

package rpc

import (
	"errors"
	"time"
)

var errNoPeerCred = errors.New("peer credentials are not supported on this platform")

func peerCred(int) (int, int, error) { return -1, -1, errNoPeerCred }

// ProcessStart is not supported here, so no daemon passes the peer check.
func ProcessStart(int) (time.Time, error) { return time.Time{}, errNoPeerCred }
