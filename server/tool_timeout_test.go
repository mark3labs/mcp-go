package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

const (
	toolTimeout     = time.Second
	toolTimeoutText = "tool 'work' timed out after 1s"
)

// timeoutTest runs test on a fake clock, so elapsed times are exact, and then
// lets abandoned handlers return. A goroutine still left over fails the test.
func timeoutTest(t *testing.T, test func(t *testing.T)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		test(t)
		time.Sleep(2 * time.Hour)
	})
}

func callWork(ctx context.Context, s *MCPServer) (*mcp.CallToolResult, *requestError) {
	result, err := s.handleToolCall(ctx, 1, mcp.CallToolRequest{Params: mcp.CallToolParams{Name: "work"}})
	if err != nil {
		return nil, err
	}
	return result.(*mcp.CallToolResult), nil
}

func requireTimeoutResult(t *testing.T, result *mcp.CallToolResult) {
	t.Helper()
	require.NotNil(t, result)
	assert.True(t, result.IsError)
	assert.Equal(t, []mcp.Content{mcp.NewTextContent(toolTimeoutText)}, result.Content)
}

func TestWithToolTimeout(t *testing.T) {
	ignoreContext := func(context.Context) (string, error) {
		time.Sleep(time.Hour)
		return "done", nil
	}

	tests := []struct {
		name     string
		timeout  time.Duration
		handle   func(ctx context.Context) (string, error)
		elapsed  time.Duration
		timedOut bool
		wantErr  error
	}{
		{
			name:     "handler ignores its context",
			timeout:  toolTimeout,
			handle:   ignoreContext,
			elapsed:  toolTimeout,
			timedOut: true,
		},
		{
			name:    "handler returns its context's error",
			timeout: toolTimeout,
			handle: func(ctx context.Context) (string, error) {
				<-ctx.Done()
				return "", ctx.Err()
			},
			elapsed:  toolTimeout,
			timedOut: true,
		},
		{
			name:    "handler returns a partial result once cancelled",
			timeout: toolTimeout,
			handle: func(ctx context.Context) (string, error) {
				<-ctx.Done()
				return "partial", nil
			},
			elapsed:  toolTimeout,
			timedOut: true,
		},
		{
			name:    "handler finishes in time",
			timeout: toolTimeout,
			handle: func(context.Context) (string, error) {
				time.Sleep(toolTimeout - time.Nanosecond)
				return "done", nil
			},
			elapsed: toolTimeout - time.Nanosecond,
		},
		{
			name:    "handler's own shorter deadline is not reported as the tool timeout",
			timeout: toolTimeout,
			handle: func(ctx context.Context) (string, error) {
				ctx, cancel := context.WithTimeout(ctx, toolTimeout/2)
				defer cancel()
				<-ctx.Done()
				return "", ctx.Err()
			},
			elapsed: toolTimeout / 2,
			wantErr: context.DeadlineExceeded,
		},
		{name: "zero disables the timeout", timeout: 0, handle: ignoreContext, elapsed: time.Hour},
		{name: "negative disables the timeout", timeout: -1, handle: ignoreContext, elapsed: time.Hour},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			timeoutTest(t, func(t *testing.T) {
				s := NewMCPServer("test", "1.0.0", WithToolTimeout(tt.timeout))
				addTaskWorkTool(s, false, tt.handle)

				start := time.Now()
				result, err := callWork(t.Context(), s)
				assert.Equal(t, tt.elapsed, time.Since(start))

				if tt.wantErr != nil {
					require.NotNil(t, err)
					assert.ErrorIs(t, err.err, tt.wantErr)
					return
				}
				require.Nil(t, err)
				if tt.timedOut {
					requireTimeoutResult(t, result)
					return
				}
				assert.Equal(t, mcp.NewToolResultText("done"), result)
			})
		})
	}
}

var errToolBug = errors.New("tool bug")

//go:noinline
func panicWithToolBug() { panic(errToolBug) }

func TestWithToolTimeout_Panic(t *testing.T) {
	tests := []struct {
		name  string
		opts  []ServerOption
		delay time.Duration
		check func(t *testing.T, call func() (*mcp.CallToolResult, *requestError))
	}{
		{
			name: "in time, reaches the caller unchanged",
			check: func(t *testing.T, call func() (*mcp.CallToolResult, *requestError)) {
				assert.PanicsWithValue(t, errToolBug, func() { _, _ = call() })
			},
		},
		{
			name: "in time, is recovered by WithRecovery",
			opts: []ServerOption{WithRecovery()},
			check: func(t *testing.T, call func() (*mcp.CallToolResult, *requestError)) {
				_, err := call()
				require.NotNil(t, err)
				assert.EqualError(t, err.err, "panic recovered in work tool handler: tool bug")
			},
		},
		{
			name:  "after the timeout, does not reach the caller",
			delay: time.Hour,
			check: func(t *testing.T, call func() (*mcp.CallToolResult, *requestError)) {
				result, err := call()
				require.Nil(t, err)
				requireTimeoutResult(t, result)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logged bytes.Buffer
			log.SetOutput(&logged)
			defer log.SetOutput(os.Stderr)

			timeoutTest(t, func(t *testing.T) {
				s := NewMCPServer("test", "1.0.0", append(tt.opts, WithToolTimeout(toolTimeout))...)
				addTaskWorkTool(s, false, func(context.Context) (string, error) {
					time.Sleep(tt.delay)
					panicWithToolBug()
					return "", nil
				})
				tt.check(t, func() (*mcp.CallToolResult, *requestError) { return callWork(t.Context(), s) })
			})

			assert.Contains(t, logged.String(), "panic in tool handler work: tool bug")
			assert.Contains(t, logged.String(), "panicWithToolBug", "the stack must name the function that panicked")
		})
	}
}

func TestWithToolTimeout_Tasks(t *testing.T) {
	tests := []struct {
		name     string
		taskTool bool
		elapsed  time.Duration
	}{
		{name: "regular tool run as a task is limited", elapsed: toolTimeout},
		{name: "native task tool is not limited", taskTool: true, elapsed: time.Hour},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			timeoutTest(t, func(t *testing.T) {
				s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true), WithToolTimeout(toolTimeout))
				addTaskWorkTool(s, tt.taskTool, func(context.Context) (string, error) {
					time.Sleep(time.Hour)
					return "done", nil
				})

				start := time.Now()
				taskID := callWorkAsTask(t.Context(), t, s)
				result, resultErr := s.handleTaskResult(t.Context(), 2, mcp.TaskResultRequest{
					Params: mcp.TaskResultParams{TaskId: taskID},
				})
				require.Nil(t, resultErr)
				assert.Equal(t, tt.elapsed, time.Since(start))

				if tt.taskTool {
					assert.Equal(t, []mcp.Content{mcp.NewTextContent("done")}, result.Content)
					return
				}
				assert.True(t, result.IsError)
				assert.Equal(t, []mcp.Content{mcp.NewTextContent(toolTimeoutText)}, result.Content)
			})
		})
	}
}

// Each call has its own deadline and gets its own result.
func TestWithToolTimeout_ConcurrentCalls(t *testing.T) {
	timeoutTest(t, func(t *testing.T) {
		s := NewMCPServer("test", "1.0.0", WithToolTimeout(toolTimeout))
		s.AddTool(mcp.NewTool("work"), func(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			n := request.GetInt("n", 0)
			if n%2 == 1 {
				time.Sleep(time.Hour)
			}
			return mcp.NewToolResultText(fmt.Sprint(n)), nil
		})

		var wg sync.WaitGroup
		for n := range 100 {
			wg.Go(func() {
				result, err := s.handleToolCall(t.Context(), n, mcp.CallToolRequest{
					Params: mcp.CallToolParams{Name: "work", Arguments: map[string]any{"n": n}},
				})
				if !assert.Nil(t, err) {
					return
				}
				want := mcp.NewToolResultText(fmt.Sprint(n))
				if n%2 == 1 {
					want = mcp.NewToolResultError(toolTimeoutText)
				}
				assert.Equal(t, want, result)
			})
		}
		wg.Wait()
	})
}

// A handler that honors its deadline returns at about the moment the call gives
// up on it. The answer is the same whichever comes first. The fake clock fires
// both at once, so this runs in real time.
func TestWithToolTimeout_HandlerReturnsAtTheDeadline(t *testing.T) {
	tests := []struct {
		name   string
		handle func(ctx context.Context) (string, error)
	}{
		{name: "waits for ctx.Done", handle: func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		}},
		// As net.Conn does with SetDeadline, possibly before ctx is done.
		{name: "keeps to ctx.Deadline itself", handle: func(ctx context.Context) (string, error) {
			deadline, _ := ctx.Deadline()
			for time.Now().Before(deadline) {
				runtime.Gosched()
			}
			return "", os.ErrDeadlineExceeded
		}},
		{name: "returns a result at its deadline", handle: func(ctx context.Context) (string, error) {
			deadline, _ := ctx.Deadline()
			for time.Now().Before(deadline) {
				runtime.Gosched()
			}
			return "partial", nil
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMCPServer("test", "1.0.0", WithToolTimeout(time.Millisecond))
			addTaskWorkTool(s, false, tt.handle)
			for range 200 {
				result, err := callWork(t.Context(), s)
				require.Nil(t, err)
				require.Equal(t, mcp.NewToolResultError("tool 'work' timed out after 1ms"), result)
			}
		})
	}
}

func TestWithToolTimeout_CancelsTheHandlersContext(t *testing.T) {
	timeoutTest(t, func(t *testing.T) {
		s := NewMCPServer("test", "1.0.0", WithToolTimeout(toolTimeout))
		start := time.Now()
		cancelledAfter := make(chan time.Duration, 1)
		addTaskWorkTool(s, false, func(ctx context.Context) (string, error) {
			<-ctx.Done()
			cancelledAfter <- time.Since(start)
			return "", ctx.Err()
		})
		_, err := callWork(t.Context(), s)
		require.Nil(t, err)
		assert.Equal(t, toolTimeout, <-cancelledAfter)
	})
}

// A cancelled handler gets to clean up before the call returns, as it does
// without a timeout, but not past the deadline.
func TestWithToolTimeout_CancelledCallWaitsForCleanup(t *testing.T) {
	for _, cleanup := range []time.Duration{toolTimeout / 4, time.Hour} {
		t.Run(cleanup.String(), func(t *testing.T) {
			timeoutTest(t, func(t *testing.T) {
				s := NewMCPServer("test", "1.0.0", WithToolTimeout(toolTimeout))
				addTaskWorkTool(s, false, func(ctx context.Context) (string, error) {
					<-ctx.Done()
					time.Sleep(cleanup)
					return "", ctx.Err()
				})
				ctx, cancel := context.WithCancel(t.Context())
				time.AfterFunc(toolTimeout/2, cancel)

				start := time.Now()
				result, err := callWork(ctx, s)
				assert.Equal(t, min(toolTimeout/2+cleanup, toolTimeout), time.Since(start))
				if cleanup < toolTimeout {
					require.NotNil(t, err)
					assert.ErrorIs(t, err.err, context.Canceled)
					return
				}
				require.Nil(t, err)
				requireTimeoutResult(t, result)
			})
		})
	}
}

// slowElicitSession is a client whose user takes longer than the tool timeout
// to answer.
type slowElicitSession struct {
	*mrtrSession
}

func (s *slowElicitSession) RequestElicitation(ctx context.Context, request mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	select {
	case <-time.After(2 * toolTimeout):
		return s.mrtrSession.RequestElicitation(ctx, request)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestWithToolTimeout_Elicitation(t *testing.T) {
	setup := func(t *testing.T, handler ToolHandlerFunc) (*MCPServer, context.Context) {
		s := NewMCPServer("test", "1.0.0", WithElicitation(), WithToolTimeout(toolTimeout))
		s.AddTool(mcp.NewTool("work"), handler)
		session := newMRTRSession("slow")
		session.response = &mcp.ElicitationResult{
			ElicitationResponse: mcp.ElicitationResponse{
				Action:  mcp.ElicitationResponseActionAccept,
				Content: map[string]any{"name": "Slow"},
			},
		}
		return s, s.WithContext(t.Context(), &slowElicitSession{session})
	}

	t.Run("waiting inside the handler counts", func(t *testing.T) {
		timeoutTest(t, func(t *testing.T) {
			var s *MCPServer
			s, ctx := setup(t, func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				_, err := s.RequestElicitation(ctx, mcp.ElicitationRequest{Params: mcp.ElicitationParams{
					Message:         "What is your name?",
					RequestedSchema: map[string]any{"type": "object"},
				}})
				return nil, err
			})
			result, err := callWork(ctx, s)
			require.Nil(t, err)
			requireTimeoutResult(t, result)
		})
	})

	t.Run("waiting between round trips does not", func(t *testing.T) {
		timeoutTest(t, func(t *testing.T) {
			s, ctx := setup(t, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				time.Sleep(toolTimeout * 3 / 4)
				return confirmThenGreet(ctx, request)
			})
			result, err := callWork(ctx, s)
			require.Nil(t, err)
			assert.Equal(t, mcp.NewToolResultText("hello Slow"), result)
		})
	})
}

func TestWithToolTimeout_MiddlewareSeesTheTimeout(t *testing.T) {
	timeoutTest(t, func(t *testing.T) {
		var logged bytes.Buffer
		s := NewMCPServer("test", "1.0.0",
			WithToolTimeout(toolTimeout),
			WithLogger(slog.New(slog.NewTextHandler(&logged, nil))),
		)
		addTaskWorkTool(s, false, func(context.Context) (string, error) {
			time.Sleep(time.Hour)
			return "done", nil
		})
		_, err := callWork(t.Context(), s)
		require.Nil(t, err)
		assert.Contains(t, logged.String(), "mcp.tool.name=work duration_s=1 outcome=error_result")
	})
}
