package rpc

import (
	"time"

	"golang.org/x/sys/unix"
)

// peerCred returns the user and process at the other end of the unix
// socket fd, as the kernel recorded them when the connection was made.
func peerCred(fd int) (uid, pid int, err error) {
	cred, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return -1, -1, err
	}
	pid, err = unix.GetsockoptInt(fd, unix.SOL_LOCAL, unix.LOCAL_PEERPID)
	if err != nil {
		return -1, -1, err
	}
	return int(cred.Uid), pid, nil
}

// ProcessStart returns when process pid started.
func ProcessStart(pid int) (time.Time, error) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return time.Time{}, err
	}
	if int(k.Proc.P_pid) != pid {
		return time.Time{}, unix.ESRCH
	}
	tv := k.Proc.P_starttime
	return time.Unix(int64(tv.Sec), int64(tv.Usec)*1000), nil
}
