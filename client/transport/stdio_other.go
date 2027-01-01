//go:build !unix

package transport

import (
	"os"
	"os/exec"
	"syscall"
)

// detachProcessGroup is a no-op on non-Unix platforms. WithProcessGroup still
// changes Close's stderr-close order on Windows; see WithProcessGroup.
func detachProcessGroup(cmd *exec.Cmd) {}

func leaderProcessGroup(cmd *exec.Cmd) int { return 0 }

func signalChild(cmd *exec.Cmd, pgid int, sig syscall.Signal) error {
	if cmd == nil || cmd.Process == nil {
		return os.ErrProcessDone
	}
	return cmd.Process.Signal(sig)
}

func reapProcessGroup(pgid int, signaledTerm bool) error { return nil }
