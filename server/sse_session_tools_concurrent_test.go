package server

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestSSESession_ConcurrentSetAndGetSessionToolsPreservesUnmodifiedTools(t *testing.T) {
	session := &sseSession{
		sessionID:           "sse-concurrent-tools",
		done:                make(chan struct{}),
		eventQueue:          make(chan string, 1),
		notificationChannel: make(chan mcp.JSONRPCNotification, 1),
	}

	stableTool := ServerTool{
		Tool: mcp.NewTool("stable_tool"),
		Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		},
	}
	ephemeralTool := ServerTool{
		Tool: mcp.NewTool("ephemeral_tool"),
		Handler: func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		},
	}

	session.SetSessionTools(map[string]ServerTool{
		"stable_tool": stableTool,
	})

	const iterations = 2000
	var done atomic.Bool
	var missing atomic.Int64

	var readersWg sync.WaitGroup
	for range 4 {
		readersWg.Go(func() {
			for !done.Load() {
				tools := session.GetSessionTools()
				if _, ok := tools["stable_tool"]; !ok {
					missing.Add(1)
					return
				}
			}
		})
	}

	for i := range iterations {
		session.SetSessionTools(map[string]ServerTool{
			"stable_tool":              stableTool,
			fmt.Sprintf("extra_%d", i): ephemeralTool,
		})
		if missing.Load() > 0 {
			break
		}
	}

	done.Store(true)
	readersWg.Wait()

	require.Zero(t, missing.Load(), "concurrent GetSessionTools must never observe unmodified tools missing during SetSessionTools")
}
