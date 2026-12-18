//go:build !windows

package main

import (
	"os"
	"strconv"
	"strings"
	"syscall"
)

// dpkgLockPath is the lock every dpkg frontend (apt, dpkg itself) holds while
// it installs. A var for the tests.
var dpkgLockPath = "/var/lib/dpkg/lock-frontend"

// dpkgBusy reports whether something holds dpkg's frontend lock. dpkg takes
// an fcntl lock, which /proc/locks lists by device:inode; reading that takes
// no lock of our own, so this cannot get in an installer's way.
func dpkgBusy() bool {
	fi, err := os.Stat(dpkgLockPath)
	if err != nil {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	locks, err := os.ReadFile("/proc/locks")
	if err != nil {
		return false
	}
	return locksHoldInode(string(locks), uint64(st.Ino))
}

// locksHoldInode scans /proc/locks lines such as
//
//	1: POSIX  ADVISORY  WRITE 1234 b3:02:524301 0 EOF
//
// for a lock on the given inode.
func locksHoldInode(locks string, ino uint64) bool {
	want := ":" + strconv.FormatUint(ino, 10)
	for _, line := range strings.Split(locks, "\n") {
		for _, f := range strings.Fields(line) {
			if strings.Count(f, ":") == 2 && strings.HasSuffix(f, want) {
				return true
			}
		}
	}
	return false
}
