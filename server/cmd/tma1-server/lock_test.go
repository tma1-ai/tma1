package main

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// Run dispatch in a separate process because Unix exec replaces its caller.
func TestLockHelper(t *testing.T) {
	if i := slices.Index(os.Args, "--"); i >= 0 && i+1 < len(os.Args) && os.Args[i+1] == "lock" {
		os.Exit(dispatch(os.Args[i:], os.Stdout, os.Stderr))
	}
}

func TestLockCommand(t *testing.T) {
	if len(os.Args) > 1 && os.Args[len(os.Args)-1] == "--help" {
		_, _ = os.Stdout.WriteString("ready\n")
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(23)
	}
}

func TestNamedLock(t *testing.T) {
	t.Setenv("TMA1_DATA_DIR", t.TempDir())
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := func(flags ...string) *exec.Cmd {
		args := append([]string{"-test.run=^TestLockHelper$", "--", "lock"}, flags...)
		args = append(args, "--", exe, "-test.run=^TestLockCommand$", "--", "--help")
		cmd := exec.CommandContext(ctx, exe, args...)
		cmd.Dir = t.TempDir()
		return cmd
	}
	check := func(want int, flags ...string) {
		t.Helper()
		cmd := command(flags...)
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want || (want == 75 && (!strings.Contains(string(out), "lock busy") || strings.Contains(string(out), "ready"))) {
			t.Fatalf("%v: want exit %d, got %v: %s", flags, want, err, out)
		}
	}
	for _, flags := range [][]string{{"benchmark"}, {"benchmark", "--shared"}} {
		holder := command(flags...)
		in, err := holder.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := holder.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		holder.Stderr = os.Stderr
		if err := holder.Start(); err != nil {
			t.Fatal(err)
		}
		if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
			t.Fatalf("holder: %q %v", line, err)
		}
		check(75, "benchmark", "--try")
		if slices.Contains(flags, "--shared") {
			check(23, "benchmark", "--shared", "--try")
		} else {
			check(75, "benchmark", "--shared", "--try")
		}
		check(23, "gpu-0", "--try")
		if err := in.Close(); err != nil {
			t.Fatal(err)
		}
		if err := holder.Wait(); err == nil || holder.ProcessState.ExitCode() != 23 {
			t.Fatalf("holder: %v", err)
		}
		check(23, "benchmark", "--try")
	}
	check(2, "../escape")
	check(2, "benchmark", "--typo")
}
