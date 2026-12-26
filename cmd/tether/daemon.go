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
	"runtime"
	"syscall"

	"github.com/Miks221/tether-public/internal/daemon"
)

// cmdDaemon keeps `tether node` alive (see internal/daemon).
func cmdDaemon(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "install" {
		return cmdDaemonInstall(args[1:], stdout, stderr)
	}
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFlag := fs.String("config", "", "path of node.toml (default $TETHER_CONFIG or ~/.config/tether/node.toml)")
	background := fs.Bool("background", false, "drop the console window (used by the scheduled task)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, path, _, err := loadConfig(*cfgFlag)
	if err != nil {
		fmt.Fprintf(stderr, "tether daemon: %v\n", err)
		return 1
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "tether daemon: locate binary: %v\n", err)
		return 1
	}
	logFile, err := openLog(cfg.DaemonLogPath())
	if err != nil {
		fmt.Fprintf(stderr, "tether daemon: log: %v\n", err)
		return 1
	}
	defer logFile.Close()
	out, err := openLog(cfg.NodeOutPath())
	if err != nil {
		fmt.Fprintf(stderr, "tether daemon: node output: %v\n", err)
		return 1
	}
	defer out.Close()
	if *background {
		daemon.Detach()
	}
	d := daemon.New(daemon.Options{
		Command:   []string{exe, "node", "--config", path},
		Heartbeat: cfg.HeartbeatPath(),
		Logger:    slog.New(slog.NewJSONHandler(logFile, nil)),
		Output:    out,
	})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := d.Run(ctx); err != nil {
		fmt.Fprintf(stderr, "tether daemon: %v\n", err)
		return 1
	}
	return 0
}

func cmdDaemonInstall(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("daemon install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	print := fs.Bool("print", false, "print the service definition for this OS (nothing is installed)")
	target := fs.String("os", runtime.GOOS, "windows | darwin | linux | all")
	cfgFlag := fs.String("config", "", "node.toml the daemon should use")
	yes := fs.Bool("yes", false, "install without asking")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !*print {
		return installDaemonService(*yes, *cfgFlag, stdout, stderr)
	}
	cfg, path, _, err := loadConfig(*cfgFlag)
	if err != nil {
		fmt.Fprintf(stderr, "tether daemon install: %v\n", err)
		return 1
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "tether daemon install: locate binary: %v\n", err)
		return 1
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	if *target == "windows" || *target == "all" {
		w, err := daemon.WindowsTask(exe, path)
		if err != nil {
			fmt.Fprintf(stderr, "tether daemon install: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "## Windows Task Scheduler (logon trigger, restart on failure)\n%s\n", w.Register)
	}
	if *target == "darwin" || *target == "all" {
		m, err := daemon.LaunchdPlist(exe, path, cfg.Paths.State)
		if err != nil {
			fmt.Fprintf(stderr, "tether daemon install: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "## macOS launchd (RunAtLoad + KeepAlive): save as %s\n%s\n# then\n%s\n", m.Path, m.Plist, m.Load)
	}
	if *target == "linux" || *target == "all" {
		unit, err := daemon.SystemdUserUnit(exe, path)
		if err != nil {
			fmt.Fprintf(stderr, "tether daemon install: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "## Linux systemd user service: ~/.config/systemd/user/tether-daemon.service\n%s\nsystemctl --user daemon-reload\nsystemctl --user enable --now tether-daemon.service\n", unit)
	}
	if *target != "windows" && *target != "darwin" && *target != "linux" && *target != "all" {
		fmt.Fprintf(stderr, "tether daemon install: no service definition for %q\n", *target)
		return 2
	}
	return 0
}
