//go:build linux

package approval

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"strings"
)

func procOf(pid int) (name string, ppid int, ok bool) {
	comm, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return "", 0, false
	}
	name = strings.TrimSpace(string(comm))
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return name, 0, false
	}
	// comm is in parentheses and may contain spaces; ppid is the field after state.
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 || i+2 >= len(stat) {
		return name, 0, false
	}
	fields := strings.Fields(string(stat[i+2:]))
	if len(fields) < 2 {
		return name, 0, false
	}
	ppid, err = strconv.Atoi(fields[1])
	if err != nil {
		return name, 0, false
	}
	return name, ppid, true
}
