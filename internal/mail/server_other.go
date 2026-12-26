//go:build !linux && !darwin

package mail

import (
	"context"
	"errors"
	"log/slog"

	"github.com/Miks221/tether-public/internal/config"
)

// Serve: the mailbox listens on unix sockets and checks who connects to
// its admin socket, which this platform cannot tell; it runs on Linux and
// macOS only.
func Serve(context.Context, config.Mailbox, string, *slog.Logger) error {
	return errors.New("mail: tether mailbox serve runs on Linux and macOS only")
}
