//go:build !unix

package setup

import "os"

func pollableFile(*os.File) bool { return false }

func readOSFile(p *Prompter, f *os.File) {
	p.readGeneric(f)
}
