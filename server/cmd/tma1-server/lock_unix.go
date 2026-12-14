//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"

	"golang.org/x/sys/unix"
)

func runWithLock(path string, shared, try bool, args []string) error {
	exe, err := exec.LookPath(args[0])
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	op := unix.LOCK_EX
	if shared {
		op = unix.LOCK_SH
	}
	if try {
		op |= unix.LOCK_NB
	}
	for {
		err = unix.Flock(int(f.Fd()), op)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if errors.Is(err, unix.EWOULDBLOCK) {
		return errLockBusy
	}
	if err != nil {
		return fmt.Errorf("flock: %w", err)
	}
	// Replace the wrapper so signals reach the command directly. The open
	// file description holds the lock across exec until its last close.
	if _, err := unix.FcntlInt(f.Fd(), unix.F_SETFD, 0); err != nil {
		return fmt.Errorf("inherit lock: %w", err)
	}
	return unix.Exec(exe, args, os.Environ())
}
