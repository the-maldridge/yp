// Package command runs the programs that an agent's configuration names.
package command

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// head keeps the first max bytes written to it.
type head struct {
	bytes.Buffer
	max int
}

func (h *head) Write(p []byte) (int, error) {
	if room := h.max - h.Len(); room > 0 {
		h.Buffer.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

// Run runs argv directly, not by a shell, and returns its exit status and the
// start of what it printed. The status is -1 if it could not be started or was
// killed, and the text then says why unless it printed something. When ctx ends
// its whole process group is killed, so that a script's children do not outlive
// it.
func Run(ctx context.Context, argv []string, maxOutput int) (int, string) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	out := head{max: maxOutput}
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	// Something left holding the output open must not hold up the caller.
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if cmd.ProcessState == nil {
		return -1, err.Error()
	}
	code, text := cmd.ProcessState.ExitCode(), strings.TrimSpace(out.String())
	if text == "" && code != 0 {
		text = cmd.ProcessState.String()
	}
	return code, text
}
