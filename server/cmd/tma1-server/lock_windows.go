package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func runWithLock(path string, shared, try bool, args []string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	// Share modes follow the inherited handle even if the wrapper dies.
	var share uint32
	if shared {
		share = windows.FILE_SHARE_READ
	}
	sa := windows.SecurityAttributes{InheritHandle: 1}
	sa.Length = uint32(unsafe.Sizeof(sa))
	var h windows.Handle
	for {
		h, err = windows.CreateFile(p, windows.GENERIC_READ, share, &sa, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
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
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(h)}}
	return cmd.Run()
}
