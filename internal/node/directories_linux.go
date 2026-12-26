package node

import (
	"os"
	"strings"
)

func localDirectoryVolume(path string) bool {
	// Inspect mount metadata before looking up the requested directory.
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	longest, local := -1, false
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	for _, line := range strings.Split(string(data), "\n") {
		before, after, ok := strings.Cut(line, " - ")
		fields, fs := strings.Fields(before), strings.Fields(after)
		if !ok || len(fields) < 5 || len(fs) < 1 {
			continue
		}
		at := unescape.Replace(fields[4])
		if len(at) <= longest || !(at == "/" || path == at || strings.HasPrefix(path, strings.TrimRight(at, "/")+"/")) {
			continue
		}
		longest, local = len(at), false
		switch fs[0] {
		case "ext2", "ext3", "ext4", "xfs", "btrfs", "tmpfs", "ramfs", "rootfs", "overlay", "zfs", "vfat", "exfat":
			local = true
		}
	}
	return local
}
