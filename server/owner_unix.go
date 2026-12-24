//go:build unix

package main

import (
	"os"
	"syscall"
)

// matchOwner gives paths the same owner as dir. The admin commands are often
// run with sudo while the service runs as its own user; without this the
// service could not read what root wrote.
func matchOwner(dir string, paths ...string) {
	st, err := os.Stat(dir)
	if err != nil || os.Geteuid() != 0 {
		return
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	for _, p := range paths {
		_ = os.Chown(p, int(sys.Uid), int(sys.Gid))
	}
}
