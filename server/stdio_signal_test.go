//go:build unix

package server

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	stdioSignalModeEnv  = "MCP_GO_STDIO_SIGNAL_MODE"
	stdioSignalReturned = "ServeStdio returned"
	stdioSignalHandled  = "own handler got "
	stdioSignalPing     = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	stdioSignalToolCall = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"slow"}}`
)

// TestServeStdioSignalProcess is not a test of its own. It is the program the
// tests below start, because signals act on a whole process.
func TestServeStdioSignalProcess(t *testing.T) {
	mode := os.Getenv(stdioSignalModeEnv)
	if mode == "" {
		t.Skip("only runs as a child process")
	}

	// The first Notify starts a goroutine that os/signal keeps, so start it
	// before counting.
	own := make(chan os.Signal, 2)
	signal.Notify(own, syscall.SIGINT, syscall.SIGTERM)
	if mode != "own handler" {
		signal.Stop(own)
	}
	before := runtime.NumGoroutine()

	s := NewMCPServer("test", "1.0.0")
	s.AddTool(mcp.NewTool("slow"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		fmt.Println("tool started")
		<-ctx.Done()
		// A second signal must not end the process during the shutdown. The
		// pauses let an early return to the default behavior take effect.
		time.Sleep(100 * time.Millisecond)
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			return nil, err
		}
		time.Sleep(100 * time.Millisecond)
		return mcp.NewToolResultText("tool finished"), nil
	})
	err := ServeStdio(s)

	if mode == "goroutines" {
		for deadline := time.Now().Add(2 * time.Second); runtime.NumGoroutine() > before && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		fmt.Println("leaked goroutines:", runtime.NumGoroutine()-before)
		os.Exit(0)
	}

	fmt.Printf("%s: %v\n", stdioSignalReturned, err)
	if mode == "own handler" {
		for sig := range own {
			fmt.Printf("%s%v\n", stdioSignalHandled, sig)
		}
	}
	time.Sleep(time.Minute) // The parent ends the process.
	os.Exit(0)
}

type stdioSignalProcess struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	lines chan string
}

// startStdioSignalProcess starts the child and waits until it serves requests.
func startStdioSignalProcess(t *testing.T, mode string) *stdioSignalProcess {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestServeStdioSignalProcess$")
	cmd.Env = append(os.Environ(), stdioSignalModeEnv+"="+mode)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	p := &stdioSignalProcess{cmd: cmd, stdin: stdin, lines: make(chan string, 16)}
	go func() {
		defer close(p.lines)
		for scanner := bufio.NewScanner(stdout); scanner.Scan(); {
			p.lines <- scanner.Text()
		}
	}()
	p.send(t, stdioSignalPing)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":1,"result":{}}`, p.next(t))
	return p
}

func (p *stdioSignalProcess) send(t *testing.T, line string) {
	t.Helper()
	_, err := io.WriteString(p.stdin, line+"\n")
	require.NoError(t, err)
}

// next returns the child's next line of output.
func (p *stdioSignalProcess) next(t *testing.T) string {
	t.Helper()
	select {
	case line, ok := <-p.lines:
		require.True(t, ok, "the process ended early")
		return line
	case <-time.After(10 * time.Second):
		require.Fail(t, "no output from the process")
		return ""
	}
}

// requireEndedBy waits until sig has ended the process.
func (p *stdioSignalProcess) requireEndedBy(t *testing.T, sig syscall.Signal) {
	t.Helper()
	select {
	case line, ok := <-p.lines:
		require.False(t, ok, "unexpected output: %s", line)
	case <-time.After(5 * time.Second):
		require.Fail(t, "the process ignored the signal", "%v", sig)
	}
	_ = p.cmd.Wait()
	status, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	require.True(t, status.Signaled(), "ended with %v", p.cmd.ProcessState)
	assert.Equal(t, sig, status.Signal())
}

// skipIfIgnored skips the test when the process inherited an ignored signal,
// as SIGINT is for a background job of a non-interactive shell.
func skipIfIgnored(t *testing.T, sig syscall.Signal) {
	t.Helper()
	if signal.Ignored(sig) {
		t.Skipf("%v is ignored in this environment", sig)
	}
}

func TestServeStdioRestoresSignalsAfterReturning(t *testing.T) {
	tests := []struct {
		name         string
		stopBySignal bool
		wantReturned string
	}{
		{name: "stdin closed", wantReturned: stdioSignalReturned + ": <nil>"},
		{name: "stopped by a signal", stopBySignal: true, wantReturned: stdioSignalReturned + ": context canceled"},
	}
	for _, tt := range tests {
		for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
			t.Run(tt.name+"/"+sig.String(), func(t *testing.T) {
				skipIfIgnored(t, sig)
				p := startStdioSignalProcess(t, "default")
				if tt.stopBySignal {
					require.NoError(t, p.cmd.Process.Signal(sig))
				} else {
					require.NoError(t, p.stdin.Close())
				}
				require.Equal(t, tt.wantReturned, p.next(t))

				require.NoError(t, p.cmd.Process.Signal(sig))
				p.requireEndedBy(t, sig)
			})
		}
	}
}

func TestServeStdioKeepsTheProgramsOwnSignalHandler(t *testing.T) {
	p := startStdioSignalProcess(t, "own handler")

	// While serving, both the program and ServeStdio get the signal.
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
	require.Equal(t, stdioSignalReturned+": context canceled", p.next(t))
	require.Equal(t, stdioSignalHandled+"terminated", p.next(t))

	// Afterwards the program's handler still works.
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
	require.Equal(t, stdioSignalHandled+"terminated", p.next(t))
}

func TestServeStdioLeavesNoSignalGoroutine(t *testing.T) {
	p := startStdioSignalProcess(t, "goroutines")
	require.NoError(t, p.stdin.Close())
	require.Equal(t, "leaked goroutines: 0", p.next(t))
}

func TestServeStdioFinishesShutdownOnRepeatedSignals(t *testing.T) {
	p := startStdioSignalProcess(t, "default")
	p.send(t, stdioSignalToolCall)
	require.Equal(t, "tool started", p.next(t))

	require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
	require.Contains(t, p.next(t), "tool finished")
	require.Equal(t, stdioSignalReturned+": context canceled", p.next(t))
}
