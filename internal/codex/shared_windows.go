package codex

import (
	"context"
	"io"
)

func dialShared(context.Context, Paths) (io.ReadWriteCloser, error) {
	return nil, ErrNoShared
}
