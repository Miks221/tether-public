package cursoracct

import (
	"context"
	"errors"
	"strings"

	"github.com/Miks221/tether-public/internal/cursor/launch"
)

type launcher struct{ l *launch.Launcher }

// NewLauncher adapts the Cursor launcher to a switch.
func NewLauncher(l *launch.Launcher) Launcher { return launcher{l} }

func (a launcher) Find() (bool, error) {
	_, ok, err := a.l.Find()
	return ok, err
}

func (a launcher) OpenURL(ctx context.Context, u string) error { return a.l.OpenURL(ctx, u) }

func (a launcher) RestartWith(ctx context.Context, between func() error) error {
	return a.l.RestartWith(ctx, between)
}

// OpenBrowser shows an https page in the default browser.
func OpenBrowser(u string) error {
	if !strings.HasPrefix(u, "https://") || strings.ContainsAny(u, " \t\r\n\x00\"") {
		return errors.New("cursoracct: only https pages are opened")
	}
	return openURL(u)
}
