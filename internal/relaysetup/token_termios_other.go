//go:build unix && !linux && !darwin

package relaysetup

func silenceEcho(int) (func() error, error) {
	return nil, errNoTermios
}
