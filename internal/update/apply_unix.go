//go:build !windows

package update

import (
	"io"
	"os"
)

// Swap keeps the current binary as <exe>.prev (a hard link, or a copy
// when the link cannot be made) and renames <exe>.new onto <exe>.
// keepPrev leaves .prev as it is: the on-disk exe is a staged, never-run
// file, and .prev is the binary that is still running.
func Swap(exe string, keepPrev bool) error {
	prev, fresh := exe+".prev", exe+".new"
	if keepPrev {
		return os.Rename(fresh, exe)
	}
	_ = os.Remove(prev)
	if err := os.Link(exe, prev); err != nil {
		if err := copyFile(exe, prev); err != nil {
			return err
		}
	}
	if err := os.Rename(fresh, exe); err != nil {
		_ = os.Remove(prev)
		return err
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(dst)
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
	return nil
}
