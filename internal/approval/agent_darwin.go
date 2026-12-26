//go:build darwin

package approval

import (
	"os/exec"
	"strconv"
	"strings"
)

func procOf(pid int) (name string, ppid int, ok bool) {
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "ppid=,comm=").Output()
	if err != nil {
		return "", 0, false
	}
	line := strings.TrimSpace(string(out))
	if line == "" {
		return "", 0, false
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return "", 0, false
	}
	ppid, err = strconv.Atoi(fields[0])
	if err != nil {
		return "", 0, false
	}
	return strings.Join(fields[1:], " "), ppid, true
}
