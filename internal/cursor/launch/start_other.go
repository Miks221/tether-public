//go:build !windows && !darwin

package launch

func startDetached(exe string, args, env []string) (int, error) {
	return execDetached(exe, args, env)
}
