//go:build linux || darwin

package mail

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/unixsock"
)

// Serve runs the mailbox (tether mailbox serve) until ctx ends: the
// participants' socket (0660, for nginx's group), the admin socket (0600,
// this user only), expiry, purge and backups, and the webhook wakes.
func Serve(ctx context.Context, cfg config.Mailbox, version string, log *slog.Logger) error {
	if log == nil {
		log = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	logf := func(msg string, args ...any) { log.Info(msg, args...) }
	credDir := os.Getenv("CREDENTIALS_DIRECTORY")
	if credDir == "" {
		credDir = cfg.CredentialsDir
	}
	hooks, err := LoadWebhooks(cfg.Webhooks, credDir)
	if err != nil {
		return err
	}
	names := map[string]bool{}
	for _, h := range hooks {
		names[h.Participant] = true
	}
	s, err := Open(cfg.Store, cfg.Limits, Options{Webhook: func(n string) bool { return names[n] }})
	if err != nil {
		return err
	}
	defer s.Close()
	pub, err := unixsock.Listen(cfg.Listen.Socket, 0o660)
	if err != nil {
		return fmt.Errorf("mail: %w", err)
	}
	adm, err := unixsock.Listen(cfg.Listen.AdminSocket, 0o600)
	if err != nil {
		pub.Close()
		return fmt.Errorf("mail: %w", err)
	}
	srv := &http.Server{
		Handler:           NewEntry(s, version, log),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      90 * time.Second, // a 50-second wait and the answer
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, 2)
	go func() { errc <- srv.Serve(pub) }()
	go func() { errc <- NewAdmin(s, log).Serve(ctx, adm) }()
	go s.Maintain(ctx, logf)
	go NewWaker(s, hooks, nil, logf).Run(ctx, 30*time.Second)
	log.Info("mailbox listening", "socket", cfg.Listen.Socket, "admin", cfg.Listen.AdminSocket, "webhooks", len(hooks), "version", version)
	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-errc:
	}
	cancel()
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer scancel()
	srv.Shutdown(sctx)
	adm.Close()
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return fmt.Errorf("mail: %w", serveErr)
	}
	return nil
}
