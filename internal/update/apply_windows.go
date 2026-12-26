//go:build windows

package update

import "os"

// Swap renames the running binary to <exe>.prev (Windows allows renaming
// a binary that is running) and then renames <exe>.new onto <exe>. The
// two renames are separate: a crash between them leaves the exe path
// missing and .prev as the old file, which RestorePrev puts back. If the
// second rename fails, the first is undone. keepPrev leaves .prev as it
// is and replaces the staged, never-run exe with .new; a crash between
// the remove and the rename leaves exe missing and RestorePrev puts the
// running binary back.
func Swap(exe string, keepPrev bool) error {
	prev, fresh := exe+".prev", exe+".new"
	if keepPrev {
		if err := os.Remove(exe); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := os.Rename(fresh, exe); err != nil {
			_ = RestorePrev(exe)
			return err
		}
		return nil
	}
	_ = os.Remove(prev)
	if err := os.Rename(exe, prev); err != nil {
		return err
	}
	if err := os.Rename(fresh, exe); err != nil {
		_ = os.Rename(prev, exe)
		return err
	}
	return nil
}
