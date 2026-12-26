//go:build unix

package antigravity

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

func checkHubDir(dir string) error {
	fi, err := os.Lstat(dir)
	if err != nil {
		return errHubMissing
	}
	if !fi.IsDir() {
		return errHubDenied
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return errHubDenied
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return errHubDenied
	}
	return nil
}

func openHubFile(path string) (*os.File, os.FileInfo, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		if err == unix.ENOENT {
			return nil, nil, errHubMissing
		}
		return nil, nil, errHubDenied
	}
	f := os.NewFile(uintptr(fd), path)
	if f == nil {
		_ = unix.Close(fd)
		return nil, nil, errHubMissing
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, errHubMissing
	}
	return f, fi, nil
}

func checkHubFileOwner(path string, fi os.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return errHubDenied
	}
	if int(st.Uid) != os.Getuid() {
		return errHubDenied
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return errHubDenied
	}
	_ = path
	return nil
}

func languageServerRunning(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	uid, name := processUIDName(pid)
	if uid != os.Getuid() {
		return false
	}
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	return name == "language_server"
}

func processUIDName(pid int) (int, string) {
	if raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status"); err == nil {
		uid, name := -1, ""
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "Uid:") {
				f := strings.Fields(line)
				if len(f) >= 2 {
					uid, _ = strconv.Atoi(f[1])
				}
			}
			if strings.HasPrefix(line, "Name:") {
				name = strings.TrimSpace(strings.TrimPrefix(line, "Name:"))
			}
		}
		if name != "" {
			return uid, name
		}
	}
	out, err := exec.Command("ps", "-o", "uid=,comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return -1, ""
	}
	f := strings.Fields(string(out))
	if len(f) < 2 {
		return -1, ""
	}
	uid, _ := strconv.Atoi(f[0])
	return uid, f[1]
}
