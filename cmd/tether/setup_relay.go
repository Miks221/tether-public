package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/Miks221/tether-public/internal/relaysetup"
)

// cmdSetupRelay installs a relay on this Linux server (tether setup relay).
// It has to be root. The tunnel token is accepted only as --tunnel-token -,
// which reads one line from stdin, so the token is not a command argument.
func cmdSetupRelay(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("setup relay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	host := fs.String("host", "", "public host name of this relay")
	token := fs.String("tunnel-token", "", "read a tunnel token from stdin; the only value is -")
	noTunnel := fs.Bool("no-tunnel", false, "do not set up a Cloudflare Tunnel")
	installCloudflared := fs.Bool("install-cloudflared", false, "download and verify the official cloudflared release when it is missing")
	port := fs.Int("port", 7430, "loopback port the relay listens on")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "tether setup relay: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if *host == "" {
		var err error
		*host, err = setupPromptHost(stdin, stdout)
		if err != nil || *host == "" {
			fmt.Fprintln(stderr, "tether setup relay: --host is required")
			return 2
		}
	}
	if *token != "" && *token != "-" {
		fmt.Fprintln(stderr, "tether setup relay: --tunnel-token only accepts - so the token is read from stdin and not the command line")
		return 2
	}
	if *noTunnel && *token == "-" {
		fmt.Fprintln(stderr, "tether setup relay: --no-tunnel and --tunnel-token cannot be used together")
		return 2
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "tether setup relay: %v\n", err)
		return 1
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return setupRelayRun(relaysetup.Options{
		Host:               *host,
		Port:               *port,
		NoTunnel:           *noTunnel,
		ReadToken:          *token == "-",
		InstallCloudflared: *installCloudflared,
		Stdin:              stdin,
		Stdout:             stdout,
		Stderr:             stderr,
		Version:            version,
		Exe:                exe,
	})
}
