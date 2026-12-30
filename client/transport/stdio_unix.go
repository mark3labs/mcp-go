//go:build unix

package transport

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// detachProcessGroup starts cmd in a new process group so Close can signal the
// server together with grandchildren spawned by a wrapper (sh -c, npx, uvx).
// It is used only when WithProcessGroup is set. A custom CommandFunc is left
// alone: its SysProcAttr and Cancel stay as the caller set them.
//
// The new group is not the terminal's foreground group, so Ctrl-C does not
// deliver SIGINT to the server. The MCP shutdown signal is stdin EOF when the
// client goes away; Close signals the group if the server ignores that.
func detachProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// CommandContext.Cancel kills only the direct child. A cancelled Start
	// context would otherwise orphan the same grandchildren Close is fixing.
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return signalChild(cmd, leaderProcessGroup(cmd), syscall.SIGKILL)
	}
}

// leaderProcessGroup returns the child's pid when it leads its own process
// group, and 0 when signals must go to that pid alone.
func leaderProcessGroup(cmd *exec.Cmd) int {
	if cmd == nil || cmd.Process == nil {
		return 0
	}
	pid := cmd.Process.Pid
	pgid, err := syscall.Getpgid(pid)
	if err != nil || pgid != pid || pgid <= 1 {
		return 0
	}
	return pgid
}

// signalChild delivers sig to the process group when pgid is a real group
// leader, and to the direct child otherwise. ESRCH is os.ErrProcessDone so
// CommandContext treats an already-exited child as finished.
func signalChild(cmd *exec.Cmd, pgid int, sig syscall.Signal) error {
	if cmd == nil || cmd.Process == nil {
		return os.ErrProcessDone
	}
	if pgid > 1 {
		if err := syscall.Kill(-pgid, sig); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
	return cmd.Process.Signal(sig)
}

// reapProcessGroup stops whatever is left in pgid after the direct child has
// been reaped. signaledTerm means the group was already sent SIGTERM, so this
// only waits out forceKillTimeout and then SIGKILLs. An empty group is left
// untouched, which keeps an EOF exit free of signals. pgid 0 is a no-op.
func reapProcessGroup(pgid int, signaledTerm bool) error {
	if pgid <= 1 || processGroupEmpty(pgid) {
		return nil
	}
	if !signaledTerm {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
	}
	if waitProcessGroupEmpty(pgid, forceKillTimeout) {
		return nil
	}
	// The final existence probe in waitProcessGroupEmpty and this SIGKILL are
	// not atomic. If the original group empties and its numeric PGID is reused
	// in that window, the signal can reach an unrelated group. On Linux,
	// remaining members keep the PGID reserved, so reaping the leader alone
	// does not free it. The race needs PID reuse in a short window and is
	// unlikely. Another probe would narrow the window without proving group
	// identity.
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

func processGroupEmpty(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return errors.Is(err, syscall.ESRCH)
}

func waitProcessGroupEmpty(pgid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if processGroupEmpty(pgid) {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}
