//go:build windows

package launch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// listProcesses walks a Toolhelp snapshot; processes whose image name equals
// nameHint also get their full image path, command line and start time.
func listProcesses(nameHint string) ([]ProcInfo, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("process snapshot: %w", err)
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	var out []ProcInfo
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if e.Threads == 0 {
			continue // exited, kept in the table only by open handles
		}
		p := ProcInfo{PID: int(e.ProcessID), PPID: int(e.ParentProcessID)}
		if strings.EqualFold(windows.UTF16ToString(e.ExeFile[:]), nameHint) && !describe(&p) {
			continue
		}
		out = append(out, p)
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, fmt.Errorf("process walk: %w", err)
	}
	return out, nil
}

// stillActive is the exit code Windows reports for a running process.
const stillActive = 259

// describe fills image path, command line and start time; it reports false
// for a process that has already exited.
func describe(p *ProcInfo) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(p.PID))
	if err != nil {
		return true // not ours to inspect (another user, protected); still listed
	}
	defer windows.CloseHandle(h)
	var code uint32
	if windows.GetExitCodeProcess(h, &code) == nil && code != stillActive {
		return false
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	size := uint32(len(buf))
	if windows.QueryFullProcessImageName(h, 0, &buf[0], &size) == nil {
		p.Exe = windows.UTF16ToString(buf[:size])
	}
	var created, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(h, &created, &exited, &kernel, &user) == nil {
		p.Started = time.Unix(0, created.Nanoseconds())
	}
	p.CmdLine = commandLine(h)
	return true
}

// commandLine uses ProcessCommandLineInformation (Windows 8.1+); the result
// is a UNICODE_STRING followed by its characters in the same buffer.
func commandLine(h windows.Handle) string {
	var size uint32
	_ = windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation, nil, 0, &size)
	if size < uint32(unsafe.Sizeof(windows.NTUnicodeString{})) || size > 1<<20 {
		return ""
	}
	buf := make([]uint64, (size+7)/8) // 8-byte aligned backing store
	if err := windows.NtQueryInformationProcess(h, windows.ProcessCommandLineInformation, unsafe.Pointer(&buf[0]), size, &size); err != nil {
		return ""
	}
	return (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0])).String()
}

func alive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	ev, err := windows.WaitForSingleObject(h, 0)
	return err == nil && ev == uint32(windows.WAIT_TIMEOUT)
}

// startDetached starts exe outside node's console and process group so it
// outlives node.
func startDetached(exe string, args, env []string) (int, error) {
	cmd := exec.Command(exe, args...)
	cmd.Env = env
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	go func() { _ = cmd.Wait() }()
	return pid, nil
}

func requestExit(ctx context.Context, pid int, grace time.Duration) error {
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	if ctx.Err() != nil || closeWindows(uint32(pid)) == 0 || !waitHandle(ctx, handle, grace) {
		return fmt.Errorf("application %d did not exit", pid)
	}
	return nil
}

// terminate posts WM_CLOSE to the process's visible top-level windows (what
// clicking the close button does), waits up to grace, then terminates the
// whole process tree. The tree is fixed when terminate starts: every member
// is held by a handle, which keeps its id from being reused, and is
// terminated through that handle.
func terminate(ctx context.Context, pid int, grace time.Duration) error {
	tree, err := holdTree(pid)
	defer func() {
		for _, p := range tree {
			windows.CloseHandle(p.h)
		}
	}()
	if err != nil {
		return fmt.Errorf("terminate %d: %w", pid, err)
	}
	if len(tree) == 0 {
		return nil // already gone
	}
	root := tree[0].h
	if closeWindows(uint32(pid)) > 0 && waitHandle(ctx, root, grace) {
		return nil
	}
	var firstErr error
	for _, p := range tree {
		if err := windows.TerminateProcess(p.h, 1); err != nil && firstErr == nil && p.PID == pid {
			firstErr = err
		}
	}
	if waitHandle(ctx, root, 5*time.Second) {
		return nil
	}
	if firstErr != nil {
		return fmt.Errorf("terminate %d: %w", pid, firstErr)
	}
	return fmt.Errorf("process %d did not exit", pid)
}

// heldProc is a process of the tree and the handle that pins it.
type heldProc struct {
	procNode
	h windows.Handle
}

// holdTree takes a process snapshot and opens pid and its descendants. A
// process is kept only when its creation time shows it existed before the
// snapshot (an id reused since then belongs to someone else), and only as a
// child of a parent created no later than itself (treeOf). An empty tree
// means pid is not running any more.
func holdTree(pid int) ([]heldProc, error) {
	var before windows.Filetime
	windows.GetSystemTimeAsFileTime(&before)
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("process snapshot: %w", err)
	}
	defer windows.CloseHandle(snap)
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	var all []procNode
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if e.Threads != 0 { // exited ones stay listed while handles are open
			all = append(all, procNode{PID: int(e.ProcessID), PPID: int(e.ParentProcessID)})
		}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return nil, fmt.Errorf("process walk: %w", err)
	}
	// candidates by parent id alone (no creation times yet)
	held := map[int]windows.Handle{}
	var known []procNode
	for _, c := range treeOf(pid, all) {
		h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(c.PID))
		if err != nil {
			if c.PID == pid && !errors.Is(err, windows.ERROR_INVALID_PARAMETER) { // invalid parameter: exited meanwhile
				closeAll(held)
				return nil, err
			}
			continue
		}
		var created, exited, kernel, user windows.Filetime
		if windows.GetProcessTimes(h, &created, &exited, &kernel, &user) != nil || created.Nanoseconds() > before.Nanoseconds() {
			windows.CloseHandle(h)
			continue
		}
		c.Created = time.Unix(0, created.Nanoseconds())
		known = append(known, c)
		held[c.PID] = h
	}
	var out []heldProc
	for _, p := range treeOf(pid, known) {
		out = append(out, heldProc{procNode: p, h: held[p.PID]})
		delete(held, p.PID)
	}
	closeAll(held) // opened, but not in the tree once creation order counts
	return out, nil
}

func closeAll(handles map[int]windows.Handle) {
	for _, h := range handles {
		windows.CloseHandle(h)
	}
}

// waitHandle waits up to limit for the process behind h to exit.
func waitHandle(ctx context.Context, h windows.Handle, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for {
		ev, err := windows.WaitForSingleObject(h, 50)
		if err == nil && ev == windows.WAIT_OBJECT_0 {
			return true
		}
		if err != nil || ctx.Err() != nil || time.Now().After(deadline) {
			return false
		}
	}
}

const wmClose = 0x0010

var (
	postMessage = windows.NewLazySystemDLL("user32.dll").NewProc("PostMessageW")
	enumMu      sync.Mutex
	enumPID     uint32
	enumFound   []windows.HWND
	// one callback for the life of the process: NewCallback slots are never freed
	enumCallback = windows.NewCallback(func(h windows.HWND, _ uintptr) uintptr {
		var pid uint32
		if _, err := windows.GetWindowThreadProcessId(h, &pid); err == nil && pid == enumPID && windows.IsWindowVisible(h) {
			enumFound = append(enumFound, h)
		}
		return 1
	})
)

// closeWindows posts WM_CLOSE to every visible top-level window of pid and
// reports how many it found.
func closeWindows(pid uint32) int {
	enumMu.Lock()
	defer enumMu.Unlock()
	enumPID, enumFound = pid, nil
	_ = windows.EnumWindows(enumCallback, nil)
	for _, h := range enumFound {
		_, _, _ = postMessage.Call(uintptr(h), wmClose, 0, 0)
	}
	return len(enumFound)
}

// openURL hands the URL to the registered protocol handler. ShellExecute
// passes it as one argument (cmd /c start would cut it at '&').
func openURL(u string) error {
	verb, err := windows.UTF16PtrFromString("open")
	if err != nil {
		return err
	}
	file, err := windows.UTF16PtrFromString(u)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, verb, file, nil, nil, windows.SW_SHOWNORMAL)
}
