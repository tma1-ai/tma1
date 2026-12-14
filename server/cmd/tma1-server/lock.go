package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/tma1-ai/tma1/server/internal/config"
)

const lockHelpText = `Usage: tma1-server lock NAME [--shared] [--try] -- COMMAND [ARGS...]

Wait for an exclusive lock, then run COMMAND with its original arguments
and exit status. Sessions using the same TMA1_DATA_DIR and NAME share a
lock across projects and worktrees. No running server is required.

NAME starts with a lowercase letter or digit and may contain lowercase
letters, digits, dots, hyphens and underscores (up to 128 characters).
Lock files stay in TMA1_DATA_DIR/locks after release. Do not delete them
while commands are running or waiting.

  --shared   Allow other shared holders of NAME to run concurrently.
  --try      On contention, print "lock busy" and exit 75 without running COMMAND.

Examples:
  tma1-server lock benchmark -- cargo bench
  tma1-server lock benchmark --shared -- cargo build --release
  tma1-server lock gpu-0 --try -- python train.py
`

var lockName = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,127}$`)
var errLockBusy = errors.New("lock busy")

func runLock(args []string, stderr io.Writer) int {
	if len(args) < 3 || !lockName.MatchString(args[0]) {
		_, _ = fmt.Fprint(stderr, lockHelpText)
		return 2
	}
	name := args[0]
	args = args[1:]
	var shared, try bool
	for len(args) > 0 && args[0] != "--" {
		switch args[0] {
		case "--shared":
			shared = true
		case "--try":
			try = true
		default:
			_, _ = fmt.Fprintf(stderr, "lock: unknown flag %q or missing -- before command\n", args[0])
			return 2
		}
		args = args[1:]
	}
	if len(args) < 2 {
		_, _ = fmt.Fprint(stderr, lockHelpText)
		return 2
	}
	err := lockedCommand(name, shared, try, args[1:])
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exit.ExitCode()
	}
	_, _ = fmt.Fprintf(stderr, "lock %s: %v\n", name, err)
	if errors.Is(err, errLockBusy) {
		return 75
	}
	return 1
}

func lockedCommand(name string, shared, try bool, args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	dir := filepath.Join(cfg.DataDir, "locks")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create lock directory: %w", err)
	}
	// Prefix names so Windows device names such as "con" are ordinary files.
	path := filepath.Join(dir, "tma1-"+name+".lock")
	cmd := exec.Command(args[0], args[1:]...)
	if cmd.Err != nil {
		return cmd.Err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return runWithLock(path, shared, try, cmd)
}
