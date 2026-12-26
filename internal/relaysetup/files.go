package relaysetup

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func (j *job) disk(logical string) string {
	if j.opt.Root == "" || !strings.HasPrefix(logical, "/") {
		return logical
	}
	return filepath.Join(j.opt.Root, logical[1:])
}

// writeNew replaces path by renaming a temporary file in the same directory.
// mode is applied with chmod, so the umask cannot widen it.
func writeNew(path string, body []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".write-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.Write(body); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// writeIfChanged writes body only when path is missing or different.
// A file that already matches is left in place, mode included.
func writeIfChanged(path string, body []byte, mode os.FileMode) (bool, error) {
	cur, err := os.ReadFile(path)
	if err == nil && bytes.Equal(cur, body) {
		return false, nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := writeNew(path, body, mode); err != nil {
		return false, err
	}
	return true, nil
}

// writeSecret is writeIfChanged for a file that holds a tunnel token.
// Callers must not log body. The file is mode 0600 before it is renamed
// into place.
func writeSecret(path string, body []byte) (bool, error) {
	cur, err := os.ReadFile(path)
	if err == nil && bytes.Equal(cur, body) {
		return false, os.Chmod(path, 0o600)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err := writeNew(path, body, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

// copyExe reports whether it replaced dst. The same inode is left in place:
// the running relay already has that file. A new inode needs a restart,
// because the process keeps the previous one open.
func copyExe(dst, src string) (bool, error) {
	in, err := os.Open(src)
	if err != nil {
		return false, err
	}
	defer in.Close()
	inInfo, err := in.Stat()
	if err != nil {
		return false, err
	}
	if outInfo, err := os.Stat(dst); err == nil && os.SameFile(inInfo, outInfo) {
		return false, os.Chmod(dst, 0o755)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tether-*")
	if err != nil {
		return false, err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(name, dst); err != nil {
		return false, err
	}
	return true, nil
}

// atomicSymlink reports whether link's target changed.
func atomicSymlink(target, link string) (bool, error) {
	if cur, err := os.Readlink(link); err == nil && cur == target {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(link), ".symlink-*")
	if err != nil {
		return false, err
	}
	name := tmp.Name()
	tmp.Close()
	if err := os.Remove(name); err != nil {
		return false, err
	}
	if err := os.Symlink(target, name); err != nil {
		return false, err
	}
	if err := os.Rename(name, link); err != nil {
		os.Remove(name)
		return false, err
	}
	return true, nil
}

func safeAbs(p string) error {
	if p == "" || !filepath.IsAbs(p) || strings.ContainsAny(p, " \t\r\n\"'`$") || strings.Contains(p, "..") {
		return fmt.Errorf("path is not a plain absolute path")
	}
	return nil
}

func safeVersion(v string) error {
	if v == "" || v == "." || v == ".." || strings.Contains(v, "..") || len(v) > 64 {
		return errors.New("the build version cannot be used as a directory name")
	}
	for _, c := range v {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return errors.New("the build version cannot be used as a directory name")
		}
	}
	return nil
}

// validHost matches the relay config's host rule: a DNS name, never an IP.
func validHost(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	labels := strings.Split(h, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	last := labels[len(labels)-1]
	return strings.Trim(last, "0123456789") != ""
}
