//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

func runWithLock(path string, shared, try bool, cmd *exec.Cmd) error {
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
	// Keep the lock close-on-exec so build daemons cannot prolong it.
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
	defer signal.Stop(signals)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case err := <-done:
			return err
		case sig := <-signals:
			// The terminal already sends these to the entire foreground group.
			if sig == syscall.SIGINT || sig == syscall.SIGQUIT {
				continue
			}
			if err := cmd.Process.Signal(sig); err != nil && !errors.Is(err, os.ErrProcessDone) {
				_, _ = fmt.Fprintf(os.Stderr, "lock: forward %s: %v\n", sig, err)
			}
		}
	}
}
