//go:build unix

package main

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func tryBenchmarkLock(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockHelper$", "--", "lock", "benchmark", "--try", "--", "true")
	if err := cmd.Run(); err != nil && cmd.ProcessState == nil {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode()
}

func TestLockDaemon(t *testing.T) {
	t.Setenv("TMA1_DATA_DIR", t.TempDir())
	// Redirect all streams so the shell can exit independently of the daemon.
	out, err := exec.Command(os.Args[0], "-test.run=^TestLockHelper$", "--", "lock", "benchmark", "--shared", "--", "sh", "-c",
		"sleep 30 </dev/null >/dev/null 2>&1 & echo $!").Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
	if code := tryBenchmarkLock(t); code != 0 {
		t.Fatalf("exclusive lock after shell exit: got %d, want 0", code)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("daemon exited before lock check: %v", err)
	}
}

func TestLockForwardSignal(t *testing.T) {
	t.Setenv("TMA1_DATA_DIR", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLockHelper$", "--", "lock", "benchmark", "--", "sh", "-c",
		"exec 3>&- 4>&- 5>&- 6>&- 7>&- 8>&- 9>&-; trap 'exit 42' INT QUIT; echo ready; read line")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("child: %q %v", line, err)
	}
	// Target only the wrapper so a forwarded interrupt cannot coalesce
	// with one delivered directly to the child by the terminal.
	for _, sig := range []os.Signal{syscall.SIGINT, syscall.SIGQUIT} {
		if err := cmd.Process.Signal(sig); err != nil {
			t.Fatal(err)
		}
	}
	if code := tryBenchmarkLock(t); code != 75 {
		t.Errorf("exclusive lock while child is running: got %d, want 75", code)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 143 {
		t.Fatalf("want exit 143, got %v", err)
	}
}
