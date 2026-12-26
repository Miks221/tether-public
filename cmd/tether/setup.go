package main

import "io"

// cmdSetup sets this computer up (tether setup), or a relay of one's own
// on a Linux server (tether setup relay).
func cmdSetup(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "relay" {
		return cmdSetupRelay(args[1:], stdin, stdout, stderr)
	}
	if len(args) > 0 && args[0] == "check" {
		return cmdSetupCheck(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "node" {
		args = args[1:]
	}
	return cmdSetupNode(args, stdin, stdout, stderr)
}
