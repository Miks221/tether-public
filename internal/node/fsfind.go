package node

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/fsfind"
	"github.com/Miks221/tether-public/internal/protocol"
)

func (n *Node) registerFSFind() {
	n.Handle(string(capability.FSFind), n.fsFind)
	n.Handle(string(capability.FSDirectories), n.fsDirectories)
}

// fsFind searches the configured roots. Without roots the action is
// disabled and answers unauthorized like any other missing permission.
func (n *Node) fsFind(ctx context.Context, c Caller, args json.RawMessage) (any, error) {
	var a struct {
		Pattern string `json:"pattern"`
		Limit   int    `json:"limit"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	res, err := fsfind.Find(ctx, fsfind.Options{Roots: n.cfg.FSFind.Roots, MaxResults: n.cfg.FSFind.MaxResults}, a.Pattern, a.Limit)
	switch {
	case errors.Is(err, fsfind.ErrDisabled):
		n.log.Info("fs.find refused", "reason", "no-roots", "remote", c.Remote)
		return nil, &protocol.Error{Code: protocol.CodeUnauthorized}
	case errors.Is(err, fsfind.ErrBadPattern):
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid pattern")
	case err != nil:
		return nil, protocol.NewError(protocol.CodeInternal, "search failed")
	}
	n.log.Info("fs.find", "results", len(res.Paths), "truncated", res.Truncated, "remote", c.Remote, "device", c.Device)
	return res, nil
}
