//go:build unix

package relaysetup

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// errNoTermios means this Unix has no termios helper here, so the token
// is read with echo left on.
var errNoTermios = errors.New("termios unavailable")

func readTokenLine(r io.Reader) (string, error) {
	f, ok := r.(*os.File)
	if !ok {
		return readTokenPlain(r)
	}
	restore, err := silenceEcho(int(f.Fd()))
	if errors.Is(err, errNoTermios) || errors.Is(err, unix.ENOTTY) {
		return readTokenPlain(r)
	}
	if err != nil {
		return "", errors.New("could not read the tunnel token")
	}
	defer func() { _ = restore() }()
	line, err := readTokenPlain(f)
	if rerr := restore(); err == nil && rerr != nil {
		return "", errors.New("could not read the tunnel token")
	}
	return line, err
}
