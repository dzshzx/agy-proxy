//go:build windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

func prepareChildCommand(bin string, args []string) *exec.Cmd {
	lower := strings.ToLower(bin)
	if strings.HasSuffix(lower, ".cmd") || strings.HasSuffix(lower, ".bat") {
		comspec := os.Getenv("COMSPEC")
		if comspec == "" {
			comspec = "cmd.exe"
		}
		var cmdLine strings.Builder
		cmdLine.WriteString(`"` + comspec + `" /d /s /c "`)
		cmdLine.WriteString(quoteWindowsBatchToken(bin))
		for _, a := range args {
			cmdLine.WriteByte(' ')
			cmdLine.WriteString(quoteWindowsBatchToken(a))
		}
		cmdLine.WriteByte('"')
		cmd := exec.Command(comspec)
		cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: cmdLine.String()}
		return cmd
	}
	return exec.Command(bin, args...)
}

func quoteWindowsBatchToken(s string) string {
	if s == "" {
		return `""`
	}
	// Quote with standard C runtime rules and escape % so cmd.exe /c does not expand %VAR%.
	escapedPct := strings.ReplaceAll(s, "%", "%%")
	return syscall.EscapeArg(escapedPct)
}

func forwardChildSignal(proc *os.Process, sig os.Signal) {
	if proc == nil {
		return
	}
	// Windows console Ctrl+C is delivered directly to attached console processes;
	// Process.Signal only supports os.Kill on Windows, which we use on SIGTERM / close events.
	if sig == syscall.SIGTERM {
		_ = proc.Kill()
	}
}

func exitCodeFromError(err error) (int, bool) {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return 0, false
	}
	return exitErr.ExitCode(), true
}
