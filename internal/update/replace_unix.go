//go:build !windows

package update

import "syscall"

// Replace overlays this process with exe. It does not return on success.
// argv[0] is set to exe. env is the new environment.
func Replace(exe string, argv, env []string) error {
	if len(argv) == 0 {
		argv = []string{exe}
	}
	argv[0] = exe
	return syscall.Exec(exe, argv, env)
}
