package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"time"

	"golang.org/x/sys/windows"
)

func runWithLock(path string, shared, try bool, cmd *exec.Cmd) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	var share uint32
	if shared {
		share = windows.FILE_SHARE_READ
	}
	var h windows.Handle
	for {
		h, err = windows.CreateFile(p, windows.GENERIC_READ, share, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
			break
		}
		if try {
			return errLockBusy
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("open lock: %w", err)
	}
	defer windows.CloseHandle(h)
	// The console sends Ctrl+C to both processes. Wait for the child to exit.
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	defer signal.Stop(interrupt)
	return cmd.Run()
}
