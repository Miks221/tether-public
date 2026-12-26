package main

import (
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/Miks221/tether-public/internal/update"
)

const releaseLocal = "release keys and manifests are made on this computer only"

func cmdRelease(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "tether release: expected keygen or sign")
		return 2
	}
	switch args[0] {
	case "keygen":
		return cmdReleaseKeygen(args[1:], stdout, stderr)
	case "sign":
		return cmdReleaseSign(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "tether release: unknown command %q\n", args[0])
		return 2
	}
}

func cmdReleaseKeygen(args []string, stdout, stderr io.Writer) int {
	c := newLocalCLIFlags("release keygen", releaseLocal, stderr)
	out := c.fs.String("out", "", "path of the new private key")
	if err := c.fs.Parse(args); err != nil {
		return 2
	}
	if c.refuseRemote("release keygen", stderr) {
		return 2
	}
	if *out == "" {
		fmt.Fprintln(stderr, "tether release keygen: --out is required")
		return 2
	}
	pub, err := update.Keygen(*out)
	if err != nil {
		fmt.Fprintf(stderr, "tether release keygen: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, pub)
	return 0
}

func cmdReleaseSign(args []string, stdout, stderr io.Writer) int {
	c := newLocalCLIFlags("release sign", releaseLocal, stderr)
	key := c.fs.String("key", "", "path of the release private key")
	ver := c.fs.String("version", "", "version string written into the manifest")
	serial := c.fs.String("serial", "", "monotonic serial, 1 or more")
	dir := c.fs.String("dir", "", "directory of tether-<goos>-<goarch> files")
	if err := c.fs.Parse(args); err != nil {
		return 2
	}
	if c.refuseRemote("release sign", stderr) {
		return 2
	}
	if *key == "" || *ver == "" || *serial == "" || *dir == "" {
		fmt.Fprintln(stderr, "tether release sign: --key, --version, --serial and --dir are required")
		return 2
	}
	n, err := strconv.ParseInt(*serial, 10, 64)
	if err != nil || n < 1 {
		fmt.Fprintln(stderr, "tether release sign: --serial must be 1 or more")
		return 2
	}
	if err := update.Sign(*key, *ver, n, *dir, time.Now()); err != nil {
		fmt.Fprintf(stderr, "tether release sign: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "signed")
	return 0
}
