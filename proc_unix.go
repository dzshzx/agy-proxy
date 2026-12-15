//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func prepareChildCommand(bin string, args []string) *exec.Cmd {
	return exec.Command(bin, args...)
}

func stdinIsTTY() bool {
	fi, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

func forwardChildSignal(proc *os.Process, sig os.Signal) {
	if proc == nil {
		return
	}
	// When attached to an interactive TTY, Ctrl+C (SIGINT) is already delivered by the
	// kernel terminal driver to the entire foreground process group (including child agy).
	if sig == os.Interrupt && stdinIsTTY() {
		return
	}
	_ = proc.Signal(sig)
}

func exitCodeFromError(err error) (int, bool) {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return 0, false
	}
	if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal()), true
	}
	return exitErr.ExitCode(), true
}
