//go:build !unix

package relaysetup

import "errors"

func currentEuid() int { return -1 }

func osChown(string, int, int) error {
	return errors.New("chown is not supported on this system")
}
