//go:build !windows

package featureop

import (
	"os"
	"syscall"
)

func sameDevice(a, b string) bool {
	da, oka := deviceID(a)
	db, okb := deviceID(b)
	return oka && okb && da == db
}

func deviceID(path string) (uint64, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true
}
