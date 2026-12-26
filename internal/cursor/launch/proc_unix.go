//go:build !windows

package launch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"time"
)

// listProcesses reads `ps`; the command line carries the executable path,
// lstart the start time (to the second, local time; LC_ALL=C keeps it in
// English).
func listProcesses(string) ([]ProcInfo, error) {
	cmd := exec.Command("/bin/ps", "-axww", "-o", "pid=,ppid=,lstart=,command=")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ps: %w", err)
	}
	return parsePSTable(out, time.Local), nil
}

func alive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func execDetached(exe string, args, env []string) (int, error) {
	cmd := exec.Command(exe, args...)
	cmd.Env = env
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	go func() { _ = cmd.Wait() }() // reap, so an exited child is not a zombie
	return pid, nil
}

func requestExit(ctx context.Context, pid int, grace time.Duration) error {
	if runtime.GOOS != "darwin" {
		return errors.ErrUnsupported
	}
	const request = `function run(args) {
		ObjC.import("AppKit");
		const app = $.NSRunningApplication.runningApplicationWithProcessIdentifier(Number(args[0]));
		if (!app || !app.terminate) throw Error("application did not accept quit");
	}`
	if err := exec.CommandContext(ctx, "/usr/bin/osascript", "-l", "JavaScript", "-e", request, fmt.Sprint(pid)).Run(); err != nil {
		return err
	}
	if !waitExit(ctx, pid, grace) {
		return fmt.Errorf("application %d is still running", pid)
	}
	return nil
}

func terminate(ctx context.Context, pid int, grace time.Duration) error {
	_ = syscall.Kill(pid, syscall.SIGTERM)
	if waitExit(ctx, pid, grace) {
		return nil
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	if waitExit(ctx, pid, 5*time.Second) {
		return nil
	}
	return fmt.Errorf("process %d did not exit", pid)
}

func openURL(u string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("/usr/bin/open", u).Run()
	}
	return exec.Command("xdg-open", u).Start()
}
