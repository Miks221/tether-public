package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/Miks221/tether-public/internal/node"
)

const maxLogBytes = 10 << 20

// cmdNode runs the device daemon until interrupted. The configuration is
// validated first: listeners other than loopback / tailnet refuse to start.
func cmdNode(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("node", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFlag := fs.String("config", "", "path of node.toml (default $TETHER_CONFIG or ~/.config/tether/node.toml)")
	restarted := fs.String("restarted", "", "set by tether daemon: why the previous node stopped")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, path, missing, err := loadConfig(*cfgFlag)
	if err != nil {
		fmt.Fprintf(stderr, "tether node: %v\n", err)
		return 1
	}
	if missing {
		fmt.Fprintf(stderr, "tether node: %s not found, running with defaults (tether init writes one)\n", path)
	}
	logFile, err := openRotatingLog(cfg.LogPath(), maxLogBytes)
	if err != nil {
		fmt.Fprintf(stderr, "tether node: log: %v\n", err)
		return 1
	}
	defer logFile.Close()
	logger := slog.New(slog.NewJSONHandler(logFile, &slog.HandlerOptions{Level: slog.LevelInfo}))
	n, err := node.New(cfg, node.Options{Version: version, Logger: logger, Restarted: *restarted})
	if err != nil {
		fmt.Fprintf(stderr, "tether node: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := n.Run(ctx); err != nil {
		fmt.Fprintf(stderr, "tether node: %v\n", err)
		return 1
	}
	return 0
}

// openLog opens node.log for appending (0600), rotating it once past maxLogBytes.
func openLog(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if fi, err := os.Stat(path); err == nil && fi.Size() > maxLogBytes {
		_ = os.Rename(path, path+".1")
	}
	return os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
}

// rotatingLog is node.log while the node runs: once the file passes max
// bytes it becomes path.1 (replacing the older generation) and logging goes
// on in a fresh file, so the log never takes much more than twice max.
type rotatingLog struct {
	mu     sync.Mutex
	path   string
	max    int64
	f      *os.File // nil while no fresh file could be opened; the next write tries again
	size   int64
	closed bool
}

func openRotatingLog(path string, max int64) (*rotatingLog, error) {
	f, err := openLog(path)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &rotatingLog{path: path, max: max, f: f, size: fi.Size()}, nil
}

func (l *rotatingLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, os.ErrClosed
	}
	if l.f == nil {
		if err := l.freshLocked(); err != nil {
			return 0, err
		}
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	if l.size > l.max {
		l.f.Close()
		l.f = nil
		// an open file cannot be renamed on Windows, hence the close first
		_ = os.Rename(l.path, l.path+".1")
		_ = l.freshLocked()
	}
	return n, err
}

// freshLocked opens an empty node.log. When the rename failed (a reader
// holds one of the files open), the old content is truncated instead, so
// the log stays bounded either way.
func (l *rotatingLog) freshLocked() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	l.f, l.size = f, 0
	return nil
}

func (l *rotatingLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}
