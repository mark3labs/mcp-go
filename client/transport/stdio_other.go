//go:build !unix

package transport

import (
	"os"
	"os/exec"
	"syscall"
)

func detachProcessGroup(cmd *exec.Cmd) {}

func leaderProcessGroup(cmd *exec.Cmd) int { return 0 }

func signalChild(cmd *exec.Cmd, pgid int, sig syscall.Signal) error {
	if cmd == nil || cmd.Process == nil {
		return os.ErrProcessDone
	}
	return cmd.Process.Signal(sig)
}

func reapProcessGroup(pgid int, signaledTerm bool) error { return nil }
