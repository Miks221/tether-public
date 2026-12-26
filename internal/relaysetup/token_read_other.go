//go:build !unix

package relaysetup

import "io"

func readTokenLine(r io.Reader) (string, error) {
	return readTokenPlain(r)
}
