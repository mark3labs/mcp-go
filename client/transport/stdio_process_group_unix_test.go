//go:build unix

package transport

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// stubbornGrandchildScript is a shell wrapper that does not exec its child.
// The grandchild ignores SIGTERM and stdin EOF, records its own pid, and
// keeps stderr open.
func stubbornGrandchildScript(pidFile string) string {
	return fmt.Sprintf(`(
trap '' TERM HUP PIPE
mypid=$(exec sh -c 'echo $PPID')
echo "$mypid" > %q
cat >/dev/null
while :; do
  echo still-alive >&2
  sleep 30
done
) &
wait
`, pidFile)
}

func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

func waitForPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var last string
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil {
			last = strings.TrimSpace(string(b))
			pid, convErr := strconv.Atoi(last)
			if convErr == nil && pid > 1 && processAlive(pid) {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("grandchild pid was not written to %s (last %q)", path, last)
	return 0
}

// waitProcessGone reports whether pid has exited. A zombie still counts as
// alive so a reparented server cannot pass the check.
func waitProcessGone(t *testing.T, pid int, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if !processAlive(pid) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStdio_Default_ChildSharesParentProcessGroup(t *testing.T) {
	stdio := NewStdio("cat", nil)
	require.NoError(t, stdio.Start(t.Context()))
	t.Cleanup(func() {
		_ = stdio.Close()
	})

	require.NotNil(t, stdio.cmd)
	require.NotNil(t, stdio.cmd.Process)

	childPGID, err := syscall.Getpgid(stdio.cmd.Process.Pid)
	require.NoError(t, err)
	parentPGID, err := syscall.Getpgid(os.Getpid())
	require.NoError(t, err)
	require.Equal(t, parentPGID, childPGID,
		"default stdio child must stay in the parent process group so Ctrl-C still reaches it")
	require.NotEqual(t, stdio.cmd.Process.Pid, childPGID,
		"default stdio child must not lead a new process group")
}

func TestStdio_Close_DefaultLeavesWrapperGrandchild(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	stdio := NewStdio("sh", nil, "-c", stubbornGrandchildScript(pidFile))

	require.NoError(t, stdio.Start(t.Context()))
	pid := waitForPIDFile(t, pidFile)
	t.Cleanup(func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	})

	deadline := gracefulShutdownTimeout + 2*forceKillTimeout + 2*time.Second
	closeErrCh := make(chan error, 1)
	go func() { closeErrCh <- stdio.Close() }()
	select {
	case <-closeErrCh:
	case <-time.After(deadline):
		t.Fatalf("Close() did not return within %s", deadline)
	}

	// Without a dedicated process group, Close signals only the wrapper pid.
	// The grandchild ignores SIGTERM and stdin EOF, matching the pre-fix orphan.
	time.Sleep(200 * time.Millisecond)
	require.Truef(t, processAlive(pid),
		"grandchild pid %d was killed; default Close signaled more than the direct child", pid)
}

func TestStdio_WithProcessGroup_ChildLeadsOwnGroup(t *testing.T) {
	stdio := NewStdioWithOptions("cat", nil, nil, WithProcessGroup())
	require.NoError(t, stdio.Start(t.Context()))
	t.Cleanup(func() {
		_ = stdio.Close()
	})

	require.NotNil(t, stdio.cmd)
	require.NotNil(t, stdio.cmd.Process)

	childPGID, err := syscall.Getpgid(stdio.cmd.Process.Pid)
	require.NoError(t, err)
	parentPGID, err := syscall.Getpgid(os.Getpid())
	require.NoError(t, err)
	require.Equal(t, stdio.cmd.Process.Pid, childPGID)
	require.NotEqual(t, parentPGID, childPGID)
}

func TestStdio_Close_KillsGrandchildOfShellWrapper(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	stdio := NewStdioWithOptions("sh", nil, []string{"-c", stubbornGrandchildScript(pidFile)}, WithProcessGroup())

	require.NoError(t, stdio.Start(t.Context()))
	pid := waitForPIDFile(t, pidFile)
	t.Cleanup(func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	})

	// The grandchild holds stderr open. Close must still return, and readers
	// of Stderr() must unblock once the transport drops the pipe.
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(io.Discard, stdio.Stderr())
	}()

	deadline := gracefulShutdownTimeout + 2*forceKillTimeout + 2*time.Second
	closeErrCh := make(chan error, 1)
	start := time.Now()
	go func() {
		closeErrCh <- stdio.Close()
	}()

	var closeErr error
	select {
	case closeErr = <-closeErrCh:
	case <-time.After(deadline):
		t.Fatalf("Close() did not return within %s", deadline)
	}
	t.Logf("Close returned in %s: %v", time.Since(start).Round(time.Millisecond), closeErr)

	select {
	case <-stderrDone:
	case <-time.After(2 * time.Second):
		t.Error("Stderr reader still blocked after Close")
	}

	require.Truef(t, waitProcessGone(t, pid, time.Second),
		"grandchild pid %d still alive after Close", pid)
}

func TestStdio_Close_ExitsOnStdinEOFWithoutSignal(t *testing.T) {
	tests := []struct {
		name string
		opts []StdioOption
	}{
		{name: "default"},
		{name: "WithProcessGroup", opts: []StdioOption{WithProcessGroup()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdio := NewStdioWithOptions("sh", nil, []string{"-c", "cat >/dev/null"}, tt.opts...)
			require.NoError(t, stdio.Start(t.Context()))
			t.Cleanup(func() {
				if stdio.cmd != nil && stdio.cmd.Process != nil {
					_ = stdio.cmd.Process.Kill()
				}
			})

			start := time.Now()
			require.NoError(t, stdio.Close())
			elapsed := time.Since(start)
			require.Less(t, elapsed, gracefulShutdownTimeout, "EOF exit must finish before any signal is sent")

			require.NotNil(t, stdio.cmd.ProcessState)
			ws, ok := stdio.cmd.ProcessState.Sys().(syscall.WaitStatus)
			require.True(t, ok)
			require.False(t, ws.Signaled(), "process died by signal: %s", stdio.cmd.ProcessState)
			require.Equal(t, 0, ws.ExitStatus())
		})
	}
}

func TestStdio_Close_CommandFuncWithoutOwnGroupSignalsOnlyChild(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	attr := &syscall.SysProcAttr{}
	stdio := NewStdioWithOptions("sh", nil, []string{"-c", stubbornGrandchildScript(pidFile)},
		WithProcessGroup(),
		WithCommandFunc(func(ctx context.Context, command string, env []string, args []string) (*exec.Cmd, error) {
			cmd := exec.CommandContext(ctx, command, args...)
			cmd.SysProcAttr = attr
			cmd.Env = os.Environ()
			return cmd, nil
		}),
	)

	require.NoError(t, stdio.Start(t.Context()))
	pid := waitForPIDFile(t, pidFile)
	t.Cleanup(func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	})
	require.Same(t, attr, stdio.cmd.SysProcAttr)
	require.False(t, stdio.cmd.SysProcAttr.Setpgid)

	deadline := gracefulShutdownTimeout + 2*forceKillTimeout + 2*time.Second
	closeErrCh := make(chan error, 1)
	go func() { closeErrCh <- stdio.Close() }()
	select {
	case <-closeErrCh:
	case <-time.After(deadline):
		t.Fatalf("Close() did not return within %s", deadline)
	}

	// The child shares the caller's process group. Close must not signal that
	// group: the grandchild keeps running, and this test process is still here.
	time.Sleep(200 * time.Millisecond)
	require.Truef(t, processAlive(pid),
		"grandchild pid %d was killed; Close signaled more than the direct child", pid)
}

func TestStdio_Close_CommandFuncOwnGroupKillsGrandchild(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	attr := &syscall.SysProcAttr{Setpgid: true}
	stdio := NewStdioWithOptions("sh", nil, []string{"-c", stubbornGrandchildScript(pidFile)},
		WithProcessGroup(),
		WithCommandFunc(func(ctx context.Context, command string, env []string, args []string) (*exec.Cmd, error) {
			cmd := exec.CommandContext(ctx, command, args...)
			cmd.SysProcAttr = attr
			cmd.Env = os.Environ()
			return cmd, nil
		}),
	)

	require.NoError(t, stdio.Start(t.Context()))
	pid := waitForPIDFile(t, pidFile)
	t.Cleanup(func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	})
	require.Same(t, attr, stdio.cmd.SysProcAttr)
	require.True(t, stdio.cmd.SysProcAttr.Setpgid)

	deadline := gracefulShutdownTimeout + 2*forceKillTimeout + 2*time.Second
	closeErrCh := make(chan error, 1)
	go func() { closeErrCh <- stdio.Close() }()
	select {
	case err := <-closeErrCh:
		t.Logf("Close: %v", err)
	case <-time.After(deadline):
		t.Fatalf("Close() did not return within %s", deadline)
	}

	require.Truef(t, waitProcessGone(t, pid, time.Second),
		"grandchild pid %d still alive after Close of a group-leading CommandFunc child", pid)
}

func TestStdio_StartContextCancel_KillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	stdio := NewStdioWithOptions("sh", nil, []string{"-c", stubbornGrandchildScript(pidFile)}, WithProcessGroup())
	require.NoError(t, stdio.Start(ctx))
	pid := waitForPIDFile(t, pidFile)
	t.Cleanup(func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	})

	// Wait directly so Close's shutdown cannot hide a pid-only Cancel.
	cancel()
	done := make(chan error, 1)
	go func() { done <- stdio.cmd.Wait() }()
	select {
	case err := <-done:
		t.Logf("Wait after cancel: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("cancelling the Start context did not reap the child")
	}

	require.Truef(t, waitProcessGone(t, pid, time.Second),
		"grandchild pid %d survived cancellation of the Start context", pid)
}
