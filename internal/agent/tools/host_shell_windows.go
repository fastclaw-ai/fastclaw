//go:build windows

package tools

import (
	"context"
	"os/exec"
	"syscall"
)

func hostShellCommand(ctx context.Context, command string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "cmd.exe", "/d", "/s", "/c", command)
	// os/exec encodes argv for CommandLineToArgvW, but cmd.exe does not use that
	// parser and breaks quoted arguments. Pass the /s command line verbatim;
	// /s strips the outer quotes and leaves the command's own quoting intact.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: `cmd.exe /d /s /c "` + command + `"`,
	}
	return cmd
}
