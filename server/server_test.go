package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMCPServer_NewMCPServer(t *testing.T) {
	server := NewMCPServer("test-server", "1.0.0")
	assert.NotNil(t, server)
	assert.Equal(t, "test-server", server.name)
	assert.Equal(t, "1.0.0", server.version)
}

func TestMCPServer_ImplementationMetadata(t *testing.T) {
	tests := []struct {
		name     string
		options  []ServerOption
		validate func(t *testing.T, response mcp.JSONRPCMessage)
	}{
		{
			name:    "No implementation metadata",
			options: []ServerOption{},
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				require.True(t, ok)

				initResult, ok := resp.Result.(mcp.InitializeResult)
				require.True(t, ok)

				assert.Equal(t, "test-server", initResult.ServerInfo.Name)
				assert.Equal(t, "1.0.0", initResult.ServerInfo.Version)
				assert.Empty(t, initResult.ServerInfo.Title)
				assert.Empty(t, initResult.ServerInfo.Description)
				assert.Empty(t, initResult.ServerInfo.WebsiteURL)
				assert.Nil(t, initResult.ServerInfo.Icons)
			},
		},
		{
			name: "With title",
			options: []ServerOption{
				WithTitle("My Server"),
			},
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				require.True(t, ok)

				initResult, ok := resp.Result.(mcp.InitializeResult)
				require.True(t, ok)

				assert.Equal(t, "My Server", initResult.ServerInfo.Title)
			},
		},
		{
			name: "With description",
			options: []ServerOption{
				WithDescription("A server that does amazing things"),
			},
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				require.True(t, ok)

				initResult, ok := resp.Result.(mcp.InitializeResult)
				require.True(t, ok)

				assert.Equal(t, "A server that does amazing things", initResult.ServerInfo.Description)
			},
		},
		{
			name: "With website URL",
			options: []ServerOption{
				WithWebsiteURL("https://example.com"),
			},
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				require.True(t, ok)

				initResult, ok := resp.Result.(mcp.InitializeResult)
				require.True(t, ok)

				assert.Equal(t, "https://example.com", initResult.ServerInfo.WebsiteURL)
			},
		},
		{
			name: "With icons",
			options: []ServerOption{
				WithIcons(
					mcp.Icon{
						Src:      "https://example.com/icon.png",
						MIMEType: "image/png",
						Sizes:    []string{"48x48"},
					},
				),
			},
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				require.True(t, ok)

				initResult, ok := resp.Result.(mcp.InitializeResult)
				require.True(t, ok)

				require.Len(t, initResult.ServerInfo.Icons, 1)
				assert.Equal(t, "https://example.com/icon.png", initResult.ServerInfo.Icons[0].Src)
				assert.Equal(t, "image/png", initResult.ServerInfo.Icons[0].MIMEType)
				assert.Equal(t, []string{"48x48"}, initResult.ServerInfo.Icons[0].Sizes)
			},
		},
		{
			name: "With multiple icons",
			options: []ServerOption{
				WithIcons(
					mcp.Icon{
						Src:      "https://example.com/icon.png",
						MIMEType: "image/png",
						Sizes:    []string{"48x48"},
					},
					mcp.Icon{
						Src:      "https://example.com/icon.svg",
						MIMEType: "image/svg+xml",
						Sizes:    []string{"any"},
					},
				),
			},
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				require.True(t, ok)

				initResult, ok := resp.Result.(mcp.InitializeResult)
				require.True(t, ok)

				require.Len(t, initResult.ServerInfo.Icons, 2)
				assert.Equal(t, "https://example.com/icon.png", initResult.ServerInfo.Icons[0].Src)
				assert.Equal(t, "https://example.com/icon.svg", initResult.ServerInfo.Icons[1].Src)
			},
		},
		{
			name: "With all implementation metadata",
			options: []ServerOption{
				WithTitle("My Server"),
				WithDescription("A server that does amazing things"),
				WithWebsiteURL("https://example.com"),
				WithIcons(
					mcp.Icon{
						Src:      "https://example.com/icon.png",
						MIMEType: "image/png",
						Sizes:    []string{"48x48"},
					},
				),
			},
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				require.True(t, ok)

				initResult, ok := resp.Result.(mcp.InitializeResult)
				require.True(t, ok)

				assert.Equal(t, "test-server", initResult.ServerInfo.Name)
				assert.Equal(t, "1.0.0", initResult.ServerInfo.Version)
				assert.Equal(t, "My Server", initResult.ServerInfo.Title)
				assert.Equal(t, "A server that does amazing things", initResult.ServerInfo.Description)
				assert.Equal(t, "https://example.com", initResult.ServerInfo.WebsiteURL)
				require.Len(t, initResult.ServerInfo.Icons, 1)
				assert.Equal(t, "https://example.com/icon.png", initResult.ServerInfo.Icons[0].Src)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := NewMCPServer("test-server", "1.0.0", tt.options...)
			message := mcp.JSONRPCRequest{
				JSONRPC: "2.0",
				ID:      mcp.NewRequestId(int64(1)),
				Request: mcp.Request{
					Method: "initialize",
				},
			}
			messageBytes, err := json.Marshal(message)
			require.NoError(t, err)

			response := server.HandleMessage(t.Context(), messageBytes)
			tt.validate(t, response)
		})
	}
}

func TestMCPServer_WithIcons_DefensiveCopy(t *testing.T) {
	// Verify that WithIcons makes a defensive copy so external mutation
	// does not affect the server's stored icons.
	icons := []mcp.Icon{
		{
			Src:      "https://example.com/icon.png",
			MIMEType: "image/png",
			Sizes:    []string{"48x48"},
		},
	}

	server := NewMCPServer("test-server", "1.0.0", WithIcons(icons...))

	// Mutate the caller's slice and nested Sizes after passing to WithIcons.
	icons[0].Src = "https://malicious.example.com/icon.png"
	icons[0].Sizes[0] = "999x999"

	message := mcp.JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      mcp.NewRequestId(int64(1)),
		Request: mcp.Request{
			Method: "initialize",
		},
	}
	messageBytes, err := json.Marshal(message)
	require.NoError(t, err)

	response := server.HandleMessage(t.Context(), messageBytes)
	resp, ok := response.(mcp.JSONRPCResponse)
	require.True(t, ok)

	initResult, ok := resp.Result.(mcp.InitializeResult)
	require.True(t, ok)

	require.Len(t, initResult.ServerInfo.Icons, 1)
	assert.Equal(t, "https://example.com/icon.png", initResult.ServerInfo.Icons[0].Src)
	assert.Equal(t, []string{"48x48"}, initResult.ServerInfo.Icons[0].Sizes)
}

func TestMCPServer_Capabilities(t *testing.T) {
	tests := []struct {
		name     string
		options  []ServerOption
		validate func(t *testing.T, response mcp.JSONRPCMessage)
	}{
		{
			name:    "No capabilities",
			options: []ServerOption{},
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				assert.True(t, ok)

				initResult, ok := resp.Result.(mcp.InitializeResult)
				assert.True(t, ok)

				assert.Equal(
					t,
					"2025-03-26", // Backward compatibility: no protocol version provided,
					initResult.ProtocolVersion,
				)
				assert.Equal(t, "test-server", initResult.ServerInfo.Name)
				assert.Equal(t, "1.0.0", initResult.ServerInfo.Version)
				assert.Nil(t, initResult.Capabilities.Resources)
				assert.Nil(t, initResult.Capabilities.Prompts)
				assert.Nil(t, initResult.Capabilities.Tools)
				assert.Nil(t, initResult.Capabilities.Logging)
			},
		},
		{
			name: "All capabilities",
			options: []ServerOption{
				WithResourceCapabilities(true, true),
				WithPromptCapabilities(true),
				WithToolCapabilities(true),
				WithLogging(),
			},
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				assert.True(t, ok)

				initResult, ok := resp.Result.(mcp.InitializeResult)
				assert.True(t, ok)

				assert.Equal(
					t,
					"2025-03-26", // Backward compatibility: no protocol version provided,
					initResult.ProtocolVersion,
				)
				assert.Equal(t, "test-server", initResult.ServerInfo.Name)
				assert.Equal(t, "1.0.0", initResult.ServerInfo.Version)

				assert.NotNil(t, initResult.Capabilities.Resources)

				assert.True(t, initResult.Capabilities.Resources.Subscribe)
				assert.True(t, initResult.Capabilities.Resources.ListChanged)

				assert.NotNil(t, initResult.Capabilities.Prompts)
				assert.True(t, initResult.Capabilities.Prompts.ListChanged)

				assert.NotNil(t, initResult.Capabilities.Tools)
				assert.True(t, initResult.Capabilities.Tools.ListChanged)

				assert.NotNil(t, initResult.Capabilities.Logging)
			},
		},
		{
			name: "Specific capabilities",
			options: []ServerOption{
				WithResourceCapabilities(true, false),
				WithPromptCapabilities(true),
				WithToolCapabilities(false),
				WithLogging(),
			},
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				assert.True(t, ok)

				initResult, ok := resp.Result.(mcp.InitializeResult)
				assert.True(t, ok)

				assert.Equal(
					t,
					"2025-03-26", // Backward compatibility: no protocol version provided,
					initResult.ProtocolVersion,
				)
				assert.Equal(t, "test-server", initResult.ServerInfo.Name)
				assert.Equal(t, "1.0.0", initResult.ServerInfo.Version)

				assert.NotNil(t, initResult.Capabilities.Resources)

				assert.True(t, initResult.Capabilities.Resources.Subscribe)
				assert.False(t, initResult.Capabilities.Resources.ListChanged)

				assert.NotNil(t, initResult.Capabilities.Prompts)
				assert.True(t, initResult.Capabilities.Prompts.ListChanged)

				// Tools capability should be non-nil even when WithToolCapabilities(false) is used
				assert.NotNil(t, initResult.Capabilities.Tools)
				assert.False(t, initResult.Capabilities.Tools.ListChanged)

				assert.NotNil(t, initResult.Capabilities.Logging)
			},
		},
		{
			name: "Experimental capabilities",
			options: []ServerOption{
				WithExperimental(map[string]any{
					"claude/channel": map[string]any{},
				}),
			},
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				assert.True(t, ok)

				initResult, ok := resp.Result.(mcp.InitializeResult)
				assert.True(t, ok)

				assert.NotNil(t, initResult.Capabilities.Experimental)
				_, hasChannel := initResult.Capabilities.Experimental["claude/channel"]
				assert.True(t, hasChannel, "expected claude/channel in experimental capabilities")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := NewMCPServer("test-server", "1.0.0", tt.options...)
			message := mcp.JSONRPCRequest{
				JSONRPC: "2.0",
				ID:      mcp.NewRequestId(int64(1)),
				Request: mcp.Request{
					Method: "initialize",
				},
			}
			messageBytes, err := json.Marshal(message)
			assert.NoError(t, err)

			response := server.HandleMessage(t.Context(), messageBytes)
			tt.validate(t, response)
		})
	}
}

func TestMCPServer_Tools(t *testing.T) {
	tests := []struct {
		name                  string
		action                func(*testing.T, *MCPServer, chan mcp.JSONRPCNotification)
		expectedNotifications int
		validate              func(*testing.T, []mcp.JSONRPCNotification, mcp.JSONRPCMessage)
	}{
		{
			name: "SetTools sends no notifications/tools/list_changed without active sessions",
			action: func(t *testing.T, server *MCPServer, notificationChannel chan mcp.JSONRPCNotification) {
				server.SetTools(ServerTool{
					Tool: mcp.NewTool("test-tool-1"),
					Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return &mcp.CallToolResult{}, nil
					},
				}, ServerTool{
					Tool: mcp.NewTool("test-tool-2"),
					Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return &mcp.CallToolResult{}, nil
					},
				})
			},
			expectedNotifications: 0,
			validate: func(t *testing.T, notifications []mcp.JSONRPCNotification, toolsList mcp.JSONRPCMessage) {
				tools := toolsList.(mcp.JSONRPCResponse).Result.(mcp.ListToolsResult).Tools
				assert.Len(t, tools, 2)
				assert.Equal(t, "test-tool-1", tools[0].Name)
				assert.Equal(t, "test-tool-2", tools[1].Name)
			},
		},
		{
			name: "SetTools sends single notifications/tools/list_changed with one active session",
			action: func(t *testing.T, server *MCPServer, notificationChannel chan mcp.JSONRPCNotification) {
				err := server.RegisterSession(t.Context(), &fakeSession{
					sessionID:           "test",
					notificationChannel: notificationChannel,
					initialized:         true,
				})
				require.NoError(t, err)
				server.SetTools(ServerTool{
					Tool: mcp.NewTool("test-tool-1"),
					Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return &mcp.CallToolResult{}, nil
					},
				}, ServerTool{
					Tool: mcp.NewTool("test-tool-2"),
					Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return &mcp.CallToolResult{}, nil
					},
				})
			},
			expectedNotifications: 1,
			validate: func(t *testing.T, notifications []mcp.JSONRPCNotification, toolsList mcp.JSONRPCMessage) {
				assert.Equal(t, mcp.MethodNotificationToolsListChanged, notifications[0].Method)
				tools := toolsList.(mcp.JSONRPCResponse).Result.(mcp.ListToolsResult).Tools
				assert.Len(t, tools, 2)
				assert.Equal(t, "test-tool-1", tools[0].Name)
				assert.Equal(t, "test-tool-2", tools[1].Name)
			},
		},
		{
			name: "SetTools sends single notifications/tools/list_changed per each active session",
			action: func(t *testing.T, server *MCPServer, notificationChannel chan mcp.JSONRPCNotification) {
				for i := range 5 {
					err := server.RegisterSession(t.Context(), &fakeSession{
						sessionID:           fmt.Sprintf("test%d", i),
						notificationChannel: notificationChannel,
						initialized:         true,
					})
					require.NoError(t, err)
				}
				// also let's register inactive sessions
				for i := range 5 {
					err := server.RegisterSession(t.Context(), &fakeSession{
						sessionID:           fmt.Sprintf("test%d", i+5),
						notificationChannel: notificationChannel,
						initialized:         false,
					})
					require.NoError(t, err)
				}
				server.SetTools(ServerTool{
					Tool: mcp.NewTool("test-tool-1"),
					Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return &mcp.CallToolResult{}, nil
					},
				}, ServerTool{
					Tool: mcp.NewTool("test-tool-2"),
					Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return &mcp.CallToolResult{}, nil
					},
				})
			},
			expectedNotifications: 5,
			validate: func(t *testing.T, notifications []mcp.JSONRPCNotification, toolsList mcp.JSONRPCMessage) {
				for _, notification := range notifications {
					assert.Equal(t, mcp.MethodNotificationToolsListChanged, notification.Method)
				}
				tools := toolsList.(mcp.JSONRPCResponse).Result.(mcp.ListToolsResult).Tools
				assert.Len(t, tools, 2)
				assert.Equal(t, "test-tool-1", tools[0].Name)
				assert.Equal(t, "test-tool-2", tools[1].Name)
			},
		},
		{
			name: "AddTool sends multiple notifications/tools/list_changed",
			action: func(t *testing.T, server *MCPServer, notificationChannel chan mcp.JSONRPCNotification) {
				err := server.RegisterSession(t.Context(), &fakeSession{
					sessionID:           "test",
					notificationChannel: notificationChannel,
					initialized:         true,
				})
				require.NoError(t, err)
				server.AddTool(
					mcp.NewTool("test-tool-1"),
					func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return &mcp.CallToolResult{}, nil
					},
				)
				server.AddTool(
					mcp.NewTool("test-tool-2"),
					func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						return &mcp.CallToolResult{}, nil
					},
				)
			},
			expectedNotifications: 2,
			validate: func(t *testing.T, notifications []mcp.JSONRPCNotification, toolsList mcp.JSONRPCMessage) {
				assert.Equal(t, mcp.MethodNotificationToolsListChanged, notifications[0].Method)
				assert.Equal(t, mcp.MethodNotificationToolsListChanged, notifications[1].Method)
				tools := toolsList.(mcp.JSONRPCResponse).Result.(mcp.ListToolsResult).Tools
				assert.Len(t, tools, 2)
				assert.Equal(t, "test-tool-1", tools[0].Name)
				assert.Equal(t, "test-tool-2", tools[1].Name)
			},
		},
		{
			name: "DeleteTools sends single notifications/tools/list_changed",
			action: func(t *testing.T, server *MCPServer, notificationChannel chan mcp.JSONRPCNotification) {
				err := server.RegisterSession(t.Context(), &fakeSession{
					sessionID:           "test",
					notificationChannel: notificationChannel,
					initialized:         true,
				})
				require.NoError(t, err)
				server.SetTools(
					ServerTool{Tool: mcp.NewTool("test-tool-1")},
					ServerTool{Tool: mcp.NewTool("test-tool-2")})
				server.DeleteTools("test-tool-1", "test-tool-2")
			},
			expectedNotifications: 2,
			validate: func(t *testing.T, notifications []mcp.JSONRPCNotification, toolsList mcp.JSONRPCMessage) {
				// One for SetTools
				assert.Equal(t, mcp.MethodNotificationToolsListChanged, notifications[0].Method)
				// One for DeleteTools
				assert.Equal(t, mcp.MethodNotificationToolsListChanged, notifications[1].Method)

				// Expect a successful response with an empty list of tools
				resp, ok := toolsList.(mcp.JSONRPCResponse)
				assert.True(t, ok, "Expected JSONRPCResponse, got %T", toolsList)

				result, ok := resp.Result.(mcp.ListToolsResult)
				assert.True(t, ok, "Expected ListToolsResult, got %T", resp.Result)

				assert.Empty(t, result.Tools, "Expected empty tools list")
			},
		},
		{
			name: "DeleteTools with non-existent tools does nothing and not receives notifications from MCPServer",
			action: func(t *testing.T, server *MCPServer, notificationChannel chan mcp.JSONRPCNotification) {
				err := server.RegisterSession(t.Context(), &fakeSession{
					sessionID:           "test",
					notificationChannel: notificationChannel,
					initialized:         true,
				})
				require.NoError(t, err)
				server.SetTools(
					ServerTool{Tool: mcp.NewTool("test-tool-1")},
					ServerTool{Tool: mcp.NewTool("test-tool-2")})

				// Remove non-existing tools
				server.DeleteTools("test-tool-3", "test-tool-4")
			},
			expectedNotifications: 1,
			validate: func(t *testing.T, notifications []mcp.JSONRPCNotification, toolsList mcp.JSONRPCMessage) {
				// Only one notification expected for SetTools
				assert.Equal(t, mcp.MethodNotificationToolsListChanged, notifications[0].Method)

				// Confirm the tool list does not change
				tools := toolsList.(mcp.JSONRPCResponse).Result.(mcp.ListToolsResult).Tools
				assert.Len(t, tools, 2)
				assert.Equal(t, "test-tool-1", tools[0].Name)
				assert.Equal(t, "test-tool-2", tools[1].Name)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			server := NewMCPServer("test-server", "1.0.0", WithToolCapabilities(true))
			_ = server.HandleMessage(ctx, []byte(`{
				"jsonrpc": "2.0",
				"id": 1,
				"method": "initialize"
			}`))
			notificationChannel := make(chan mcp.JSONRPCNotification, 100)
			notifications := make([]mcp.JSONRPCNotification, 0)
			tt.action(t, server, notificationChannel)
			for done := false; !done; {
				select {
				case serverNotification := <-notificationChannel:
					notifications = append(notifications, serverNotification)
					if len(notifications) == tt.expectedNotifications {
						done = true
					}
				case <-time.After(1 * time.Second):
					done = true
				}
			}
			assert.Len(t, notifications, tt.expectedNotifications)
			toolsList := server.HandleMessage(ctx, []byte(`{
				"jsonrpc": "2.0",
				"id": 1,
				"method": "tools/list"
			}`))
			tt.validate(t, notifications, toolsList)
		})
	}
}

func TestMCPServer_HandleValidMessages(t *testing.T) {
	server := NewMCPServer("test-server", "1.0.0",
		WithResourceCapabilities(true, true),
		WithPromptCapabilities(true),
	)

	tests := []struct {
		name     string
		message  any
		validate func(t *testing.T, response mcp.JSONRPCMessage)
	}{
		{
			name: "Initialize request",
			message: mcp.JSONRPCRequest{
				JSONRPC: "2.0",
				ID:      mcp.NewRequestId(int64(1)),
				Request: mcp.Request{
					Method: "initialize",
				},
			},
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				assert.True(t, ok)

				initResult, ok := resp.Result.(mcp.InitializeResult)
				assert.True(t, ok)

				assert.Equal(
					t,
					"2025-03-26", // Backward compatibility: no protocol version provided,
					initResult.ProtocolVersion,
				)
				assert.Equal(t, "test-server", initResult.ServerInfo.Name)
				assert.Equal(t, "1.0.0", initResult.ServerInfo.Version)
			},
		},
		{
			name: "Ping request",
			message: mcp.JSONRPCRequest{
				JSONRPC: "2.0",
				ID:      mcp.NewRequestId(int64(1)),
				Request: mcp.Request{
					Method: "ping",
				},
			},
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				assert.True(t, ok)

				_, ok = resp.Result.(mcp.EmptyResult)
				assert.True(t, ok)
			},
		},
		{
			name: "List resources",
			message: mcp.JSONRPCRequest{
				JSONRPC: "2.0",
				ID:      mcp.NewRequestId(int64(1)),
				Request: mcp.Request{
					Method: "resources/list",
				},
			},
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				assert.True(t, ok)

				_, ok = resp.Result.(mcp.ListResourcesResult)
				assert.True(t, ok)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			messageBytes, err := json.Marshal(tt.message)
			assert.NoError(t, err)

			response := server.HandleMessage(t.Context(), messageBytes)
			assert.NotNil(t, response)
			tt.validate(t, response)
		})
	}
}

func TestMCPServer_HandlePagination(t *testing.T) {
	server := createTestServer()
	cursor := base64.StdEncoding.EncodeToString([]byte("My Resource"))
	tests := []struct {
		name     string
		message  string
		validate func(t *testing.T, response mcp.JSONRPCMessage)
	}{
		{
			name: "List resources with cursor",
			message: fmt.Sprintf(`{
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "resources/list",
                    "params": {
                        "cursor": "%s"
                    }
                }`, cursor),
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				assert.True(t, ok)

				listResult, ok := resp.Result.(mcp.ListResourcesResult)
				assert.True(t, ok)
				assert.NotNil(t, listResult.Resources)
				assert.Equal(t, mcp.Cursor(""), listResult.NextCursor)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := server.HandleMessage(
				t.Context(),
				[]byte(tt.message),
			)
			tt.validate(t, response)
		})
	}
}

func TestMCPServer_HandleNotifications(t *testing.T) {
	server := createTestServer()
	notificationReceived := false

	server.AddNotificationHandler(
		"notifications/initialized",
		func(ctx context.Context, notification mcp.JSONRPCNotification) {
			notificationReceived = true
		},
	)

	message := `{
            "jsonrpc": "2.0",
            "method": "notifications/initialized"
        }`

	response := server.HandleMessage(t.Context(), []byte(message))
	assert.Nil(t, response)
	assert.True(t, notificationReceived)
}

func TestMCPServer_SendNotificationToClient(t *testing.T) {
	tests := []struct {
		name           string
		contextPrepare func(context.Context, *MCPServer) context.Context
		validate       func(*testing.T, context.Context, *MCPServer)
	}{
		{
			name: "no active session",
			contextPrepare: func(ctx context.Context, srv *MCPServer) context.Context {
				return ctx
			},
			validate: func(t *testing.T, ctx context.Context, srv *MCPServer) {
				require.Error(t, srv.SendNotificationToClient(ctx, "method", nil))
			},
		},
		{
			name: "uninit session",
			contextPrepare: func(ctx context.Context, srv *MCPServer) context.Context {
				return srv.WithContext(ctx, fakeSession{
					sessionID:           "test",
					notificationChannel: make(chan mcp.JSONRPCNotification, 10),
					initialized:         false,
				})
			},
			validate: func(t *testing.T, ctx context.Context, srv *MCPServer) {
				require.Error(t, srv.SendNotificationToClient(ctx, "method", nil))
				_, ok := ClientSessionFromContext(ctx).(fakeSession)
				require.True(t, ok, "session not found or of incorrect type")
			},
		},
		{
			name: "active session",
			contextPrepare: func(ctx context.Context, srv *MCPServer) context.Context {
				return srv.WithContext(ctx, fakeSession{
					sessionID:           "test",
					notificationChannel: make(chan mcp.JSONRPCNotification, 10),
					initialized:         true,
				})
			},
			validate: func(t *testing.T, ctx context.Context, srv *MCPServer) {
				for range 10 {
					require.NoError(t, srv.SendNotificationToClient(ctx, "method", nil))
				}
				session, ok := ClientSessionFromContext(ctx).(fakeSession)
				require.True(t, ok, "session not found or of incorrect type")
				for range 10 {
					select {
					case record := <-session.notificationChannel:
						assert.Equal(t, "method", record.Method)
					default:
						t.Errorf("notification not sent")
					}
				}
			},
		},
		{
			name: "session with blocked channel",
			contextPrepare: func(ctx context.Context, srv *MCPServer) context.Context {
				return srv.WithContext(ctx, fakeSession{
					sessionID:           "test",
					notificationChannel: make(chan mcp.JSONRPCNotification, 1),
					initialized:         true,
				})
			},
			validate: func(t *testing.T, ctx context.Context, srv *MCPServer) {
				require.NoError(t, srv.SendNotificationToClient(ctx, "method", nil))
				require.Error(t, srv.SendNotificationToClient(ctx, "method", nil))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := NewMCPServer("test-server", "1.0.0")
			ctx := tt.contextPrepare(t.Context(), server)
			_ = server.HandleMessage(ctx, []byte(`{
				"jsonrpc": "2.0",
				"id": 1,
				"method": "initialize"
			}`))

			tt.validate(t, ctx, server)
		})
	}
}

func TestMCPServer_SendNotificationToAllClients(t *testing.T) {

	contextPrepare := func(ctx context.Context, srv *MCPServer) context.Context {
		// Create 5 active sessions
		for i := range 5 {
			err := srv.RegisterSession(ctx, &fakeSession{
				sessionID:           fmt.Sprintf("test%d", i),
				notificationChannel: make(chan mcp.JSONRPCNotification, 10),
				initialized:         true,
			})
			require.NoError(t, err)
		}
		return ctx
	}

	validate := func(t *testing.T, _ context.Context, srv *MCPServer) {
		// Send 10 notifications to all sessions
		for i := range 10 {
			srv.SendNotificationToAllClients("method", map[string]any{
				"count": i,
			})
		}

		// Verify each session received all 10 notifications
		srv.sessions.Range(func(k, v any) bool {
			session := v.(ClientSession)
			fakeSess := session.(*fakeSession)
			notificationCount := 0

			// Read all notifications from the channel
			for notificationCount < 10 {
				select {
				case notification := <-fakeSess.notificationChannel:
					// Verify notification method
					assert.Equal(t, "method", notification.Method)
					// Verify count parameter
					count, ok := notification.Params.AdditionalFields["count"]
					assert.True(t, ok, "count parameter not found")
					assert.Equal(
						t,
						notificationCount,
						count.(int),
						"count should match notification count",
					)
					notificationCount++
				case <-time.After(100 * time.Millisecond):
					t.Errorf(
						"timeout waiting for notification %d for session %s",
						notificationCount,
						session.SessionID(),
					)
					return false
				}
			}

			// Verify no more notifications
			select {
			case notification := <-fakeSess.notificationChannel:
				t.Errorf("unexpected notification received: %v", notification)
			default:
				// Channel empty as expected
			}
			return true
		})
	}

	t.Run("all sessions", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")
		ctx := contextPrepare(t.Context(), server)
		_ = server.HandleMessage(ctx, []byte(`{
				"jsonrpc": "2.0",
				"id": 1,
				"method": "initialize"
			}`))
		validate(t, ctx, server)
	})
}

func TestMCPServer_PromptHandling(t *testing.T) {
	server := NewMCPServer("test-server", "1.0.0",
		WithPromptCapabilities(true),
	)

	// Add a test prompt
	testPrompt := mcp.Prompt{
		Name:        "test-prompt",
		Description: "A test prompt",
		Arguments: []mcp.PromptArgument{
			{
				Name:        "arg1",
				Description: "First argument",
			},
		},
	}

	server.AddPrompt(
		testPrompt,
		func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return &mcp.GetPromptResult{
				Messages: []mcp.PromptMessage{
					{
						Role: mcp.RoleAssistant,
						Content: mcp.TextContent{
							Type: "text",
							Text: "Test prompt with arg1: " + request.Params.Arguments["arg1"],
						},
					},
				},
			}, nil
		},
	)

	tests := []struct {
		name     string
		message  string
		validate func(t *testing.T, response mcp.JSONRPCMessage)
	}{
		{
			name: "List prompts",
			message: `{
                "jsonrpc": "2.0",
                "id": 1,
                "method": "prompts/list"
            }`,
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				assert.True(t, ok)

				result, ok := resp.Result.(mcp.ListPromptsResult)
				assert.True(t, ok)
				assert.Len(t, result.Prompts, 1)
				assert.Equal(t, "test-prompt", result.Prompts[0].Name)
				assert.Equal(t, "A test prompt", result.Prompts[0].Description)
			},
		},
		{
			name: "Get prompt",
			message: `{
                "jsonrpc": "2.0",
                "id": 1,
                "method": "prompts/get",
                "params": {
                    "name": "test-prompt",
                    "arguments": {
                        "arg1": "test-value"
                    }
                }
            }`,
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				assert.True(t, ok)

				result, ok := resp.Result.(mcp.GetPromptResult)
				assert.True(t, ok)
				assert.Len(t, result.Messages, 1)
				textContent, ok := result.Messages[0].Content.(mcp.TextContent)
				assert.True(t, ok)
				assert.Equal(
					t,
					"Test prompt with arg1: test-value",
					textContent.Text,
				)
			},
		},
		{
			name: "Get prompt with missing argument",
			message: `{
                "jsonrpc": "2.0",
                "id": 1,
                "method": "prompts/get",
                "params": {
                    "name": "test-prompt",
                    "arguments": {}
                }
            }`,
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				assert.True(t, ok)

				result, ok := resp.Result.(mcp.GetPromptResult)
				assert.True(t, ok)
				assert.Len(t, result.Messages, 1)
				textContent, ok := result.Messages[0].Content.(mcp.TextContent)
				assert.True(t, ok)
				assert.Equal(t, "Test prompt with arg1: ", textContent.Text)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := server.HandleMessage(
				t.Context(),
				[]byte(tt.message),
			)
			tt.validate(t, response)
		})
	}
}

func TestMCPServer_Prompts(t *testing.T) {
	tests := []struct {
		name                  string
		action                func(*testing.T, *MCPServer, chan mcp.JSONRPCNotification)
		expectedNotifications int
		validate              func(*testing.T, []mcp.JSONRPCNotification, mcp.JSONRPCMessage)
	}{
		{
			name: "DeletePrompts sends single notifications/prompts/list_changed",
			action: func(t *testing.T, server *MCPServer, notificationChannel chan mcp.JSONRPCNotification) {
				err := server.RegisterSession(t.Context(), &fakeSession{
					sessionID:           "test",
					notificationChannel: notificationChannel,
					initialized:         true,
				})
				require.NoError(t, err)
				server.AddPrompt(
					mcp.Prompt{
						Name:        "test-prompt-1",
						Description: "A test prompt",
						Arguments: []mcp.PromptArgument{
							{
								Name:        "arg1",
								Description: "First argument",
							},
						},
					},
					nil,
				)
				server.DeletePrompts("test-prompt-1")
			},
			expectedNotifications: 2,
			validate: func(t *testing.T, notifications []mcp.JSONRPCNotification, promptsList mcp.JSONRPCMessage) {
				// One for AddPrompt
				assert.Equal(t, mcp.MethodNotificationPromptsListChanged, notifications[0].Method)
				// One for DeletePrompts
				assert.Equal(t, mcp.MethodNotificationPromptsListChanged, notifications[1].Method)

				// Expect a successful response with an empty list of prompts
				resp, ok := promptsList.(mcp.JSONRPCResponse)
				assert.True(t, ok, "Expected JSONRPCResponse, got %T", promptsList)

				result, ok := resp.Result.(mcp.ListPromptsResult)
				assert.True(t, ok, "Expected ListPromptsResult, got %T", resp.Result)

				assert.Empty(t, result.Prompts, "Expected empty prompts list")
			},
		},
		{
			name: "DeletePrompts removes the first prompt and retains the other",
			action: func(t *testing.T, server *MCPServer, notificationChannel chan mcp.JSONRPCNotification) {
				err := server.RegisterSession(t.Context(), &fakeSession{
					sessionID:           "test",
					notificationChannel: notificationChannel,
					initialized:         true,
				})
				require.NoError(t, err)
				server.AddPrompt(
					mcp.Prompt{
						Name:        "test-prompt-1",
						Description: "A test prompt",
						Arguments: []mcp.PromptArgument{
							{
								Name:        "arg1",
								Description: "First argument",
							},
						},
					},
					nil,
				)
				server.AddPrompt(
					mcp.Prompt{
						Name:        "test-prompt-2",
						Description: "A test prompt",
						Arguments: []mcp.PromptArgument{
							{
								Name:        "arg1",
								Description: "First argument",
							},
						},
					},
					nil,
				)
				// Remove non-existing prompts
				server.DeletePrompts("test-prompt-1")
			},
			expectedNotifications: 3,
			validate: func(t *testing.T, notifications []mcp.JSONRPCNotification, promptsList mcp.JSONRPCMessage) {
				// first notification expected for AddPrompt test-prompt-1
				assert.Equal(t, mcp.MethodNotificationPromptsListChanged, notifications[0].Method)
				// second notification expected for AddPrompt test-prompt-2
				assert.Equal(t, mcp.MethodNotificationPromptsListChanged, notifications[1].Method)
				// second notification expected for DeletePrompts test-prompt-1
				assert.Equal(t, mcp.MethodNotificationPromptsListChanged, notifications[2].Method)

				// Confirm the prompt list does not change
				prompts := promptsList.(mcp.JSONRPCResponse).Result.(mcp.ListPromptsResult).Prompts
				assert.Len(t, prompts, 1)
				assert.Equal(t, "test-prompt-2", prompts[0].Name)
			},
		},
		{
			name: "DeletePrompts with non-existent prompts does nothing and not receives notifications from MCPServer",
			action: func(t *testing.T, server *MCPServer, notificationChannel chan mcp.JSONRPCNotification) {
				err := server.RegisterSession(t.Context(), &fakeSession{
					sessionID:           "test",
					notificationChannel: notificationChannel,
					initialized:         true,
				})
				require.NoError(t, err)
				server.AddPrompt(
					mcp.Prompt{
						Name:        "test-prompt-1",
						Description: "A test prompt",
						Arguments: []mcp.PromptArgument{
							{
								Name:        "arg1",
								Description: "First argument",
							},
						},
					},
					nil,
				)
				server.AddPrompt(
					mcp.Prompt{
						Name:        "test-prompt-2",
						Description: "A test prompt",
						Arguments: []mcp.PromptArgument{
							{
								Name:        "arg1",
								Description: "First argument",
							},
						},
					},
					nil,
				)
				// Remove non-existing prompts
				server.DeletePrompts("test-prompt-3", "test-prompt-4")
			},
			expectedNotifications: 2,
			validate: func(t *testing.T, notifications []mcp.JSONRPCNotification, promptsList mcp.JSONRPCMessage) {
				// first notification expected for AddPrompt test-prompt-1
				assert.Equal(t, mcp.MethodNotificationPromptsListChanged, notifications[0].Method)
				// second notification expected for AddPrompt test-prompt-2
				assert.Equal(t, mcp.MethodNotificationPromptsListChanged, notifications[1].Method)

				// Confirm the prompt list does not change
				prompts := promptsList.(mcp.JSONRPCResponse).Result.(mcp.ListPromptsResult).Prompts
				assert.Len(t, prompts, 2)
				assert.Equal(t, "test-prompt-1", prompts[0].Name)
				assert.Equal(t, "test-prompt-2", prompts[1].Name)
			},
		},
		{
			name: "SetPrompts sends single notifications/prompts/list_changed with one active session",
			action: func(t *testing.T, server *MCPServer, notificationChannel chan mcp.JSONRPCNotification) {
				err := server.RegisterSession(t.Context(), &fakeSession{
					sessionID:           "test",
					notificationChannel: notificationChannel,
					initialized:         true,
				})
				require.NoError(t, err)
				server.SetPrompts(ServerPrompt{
					Prompt: mcp.Prompt{
						Name:        "test-prompt-1",
						Description: "A test prompt",
						Arguments: []mcp.PromptArgument{
							{
								Name:        "arg1",
								Description: "First argument",
							},
						},
					},
					Handler: nil,
				}, ServerPrompt{
					Prompt: mcp.Prompt{
						Name:        "test-prompt-2",
						Description: "Another test prompt",
						Arguments: []mcp.PromptArgument{
							{
								Name:        "arg2",
								Description: "Second argument",
							},
						},
					},
					Handler: nil,
				})
			},
			expectedNotifications: 1,
			validate: func(t *testing.T, notifications []mcp.JSONRPCNotification, promptsList mcp.JSONRPCMessage) {
				assert.Equal(t, mcp.MethodNotificationPromptsListChanged, notifications[0].Method)
				prompts := promptsList.(mcp.JSONRPCResponse).Result.(mcp.ListPromptsResult).Prompts
				assert.Len(t, prompts, 2)
				assert.Equal(t, "test-prompt-1", prompts[0].Name)
				assert.Equal(t, "test-prompt-2", prompts[1].Name)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			server := NewMCPServer("test-server", "1.0.0", WithPromptCapabilities(true))
			_ = server.HandleMessage(ctx, []byte(`{
				"jsonrpc": "2.0",
				"id": 1,
				"method": "initialize"
			}`))
			notificationChannel := make(chan mcp.JSONRPCNotification, 100)
			notifications := make([]mcp.JSONRPCNotification, 0)
			tt.action(t, server, notificationChannel)
			for done := false; !done; {
				select {
				case serverNotification := <-notificationChannel:
					notifications = append(notifications, serverNotification)
					if len(notifications) == tt.expectedNotifications {
						done = true
					}
				case <-time.After(1 * time.Second):
					done = true
				}
			}
			assert.Len(t, notifications, tt.expectedNotifications)
			promptsList := server.HandleMessage(ctx, []byte(`{
				"jsonrpc": "2.0",
				"id": 1,
				"method": "prompts/list"
			}`))
			tt.validate(t, notifications, promptsList)
		})
	}
}

func TestMCPServer_Resources(t *testing.T) {
	tests := []struct {
		name                  string
		action                func(*testing.T, *MCPServer, chan mcp.JSONRPCNotification)
		expectedNotifications int
		validate              func(*testing.T, []mcp.JSONRPCNotification, mcp.JSONRPCMessage)
	}{
		{
			name: "DeleteResources sends single notifications/resources/list_changed",
			action: func(t *testing.T, server *MCPServer, notificationChannel chan mcp.JSONRPCNotification) {
				err := server.RegisterSession(t.Context(), &fakeSession{
					sessionID:           "test",
					notificationChannel: notificationChannel,
					initialized:         true,
				})
				require.NoError(t, err)
				server.AddResource(
					mcp.Resource{
						URI:  "test://test-resource-1",
						Name: "Test Resource 1",
					},
					func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
						return []mcp.ResourceContents{}, nil
					},
				)
				server.DeleteResources("test://test-resource-1")
			},
			expectedNotifications: 2,
			validate: func(t *testing.T, notifications []mcp.JSONRPCNotification, resourcesList mcp.JSONRPCMessage) {
				// One for AddResource
				assert.Equal(t, mcp.MethodNotificationResourcesListChanged, notifications[0].Method)
				// One for DeleteResources
				assert.Equal(t, mcp.MethodNotificationResourcesListChanged, notifications[1].Method)

				// Expect a successful response with an empty list of resources
				resp, ok := resourcesList.(mcp.JSONRPCResponse)
				assert.True(t, ok, "Expected JSONRPCResponse, got %T", resourcesList)

				result, ok := resp.Result.(mcp.ListResourcesResult)
				assert.True(t, ok, "Expected ListResourcesResult, got %T", resp.Result)

				assert.Empty(t, result.Resources, "Expected empty resources list")
			},
		},
		{
			name: "DeleteResources removes the first resource and retains the other",
			action: func(t *testing.T, server *MCPServer, notificationChannel chan mcp.JSONRPCNotification) {
				err := server.RegisterSession(t.Context(), &fakeSession{
					sessionID:           "test",
					notificationChannel: notificationChannel,
					initialized:         true,
				})
				require.NoError(t, err)
				server.AddResource(
					mcp.Resource{
						URI:  "test://test-resource-1",
						Name: "Test Resource 1",
					},
					func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
						return []mcp.ResourceContents{}, nil
					},
				)
				server.AddResource(
					mcp.Resource{
						URI:  "test://test-resource-2",
						Name: "Test Resource 2",
					},
					func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
						return []mcp.ResourceContents{}, nil
					},
				)
				server.DeleteResources("test://test-resource-1")
			},
			expectedNotifications: 3,
			validate: func(t *testing.T, notifications []mcp.JSONRPCNotification, resourcesList mcp.JSONRPCMessage) {
				// first notification expected for AddResource test-resource-1
				assert.Equal(t, mcp.MethodNotificationResourcesListChanged, notifications[0].Method)
				// second notification expected for AddResource test-resource-2
				assert.Equal(t, mcp.MethodNotificationResourcesListChanged, notifications[1].Method)
				// third notification expected for DeleteResources test-resource-1
				assert.Equal(t, mcp.MethodNotificationResourcesListChanged, notifications[2].Method)

				// Confirm the resource list contains only test-resource-2
				resources := resourcesList.(mcp.JSONRPCResponse).Result.(mcp.ListResourcesResult).Resources
				assert.Len(t, resources, 1)
				assert.Equal(t, "test://test-resource-2", resources[0].URI)
			},
		},
		{
			name: "DeleteResources with non-existent resources does nothing and not receives notifications from MCPServer",
			action: func(t *testing.T, server *MCPServer, notificationChannel chan mcp.JSONRPCNotification) {
				err := server.RegisterSession(t.Context(), &fakeSession{
					sessionID:           "test",
					notificationChannel: notificationChannel,
					initialized:         true,
				})
				require.NoError(t, err)
				server.AddResource(
					mcp.Resource{
						URI:  "test://test-resource-1",
						Name: "Test Resource 1",
					},
					func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
						return []mcp.ResourceContents{}, nil
					},
				)
				server.AddResource(
					mcp.Resource{
						URI:  "test://test-resource-2",
						Name: "Test Resource 2",
					},
					func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
						return []mcp.ResourceContents{}, nil
					},
				)
				// Remove non-existing resources
				server.DeleteResources("test://test-resource-3", "test://test-resource-4")
			},
			expectedNotifications: 2,
			validate: func(t *testing.T, notifications []mcp.JSONRPCNotification, resourcesList mcp.JSONRPCMessage) {
				// first notification expected for AddResource test-resource-1
				assert.Equal(t, mcp.MethodNotificationResourcesListChanged, notifications[0].Method)
				// second notification expected for AddResource test-resource-2
				assert.Equal(t, mcp.MethodNotificationResourcesListChanged, notifications[1].Method)

				// Confirm the resource list does not change
				resources := resourcesList.(mcp.JSONRPCResponse).Result.(mcp.ListResourcesResult).Resources
				assert.Len(t, resources, 2)
				// Resources are sorted by name
				assert.Equal(t, "test://test-resource-1", resources[0].URI)
				assert.Equal(t, "test://test-resource-2", resources[1].URI)
			},
		},
		{
			name: "SetResources sends single notifications/resources/list_changed with one active session",
			action: func(t *testing.T, server *MCPServer, notificationChannel chan mcp.JSONRPCNotification) {
				err := server.RegisterSession(t.Context(), &fakeSession{
					sessionID:           "test",
					notificationChannel: notificationChannel,
					initialized:         true,
				})
				require.NoError(t, err)
				server.SetResources(ServerResource{
					Resource: mcp.Resource{
						URI:  "test://test-resource-1",
						Name: "Test Resource 1",
					},
					Handler: func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
						return []mcp.ResourceContents{}, nil
					},
				}, ServerResource{
					Resource: mcp.Resource{
						URI:  "test://test-resource-2",
						Name: "Test Resource 2",
					},
					Handler: func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
						return []mcp.ResourceContents{}, nil
					},
				})
			},
			expectedNotifications: 1,
			validate: func(t *testing.T, notifications []mcp.JSONRPCNotification, resourcesList mcp.JSONRPCMessage) {
				assert.Equal(t, mcp.MethodNotificationResourcesListChanged, notifications[0].Method)
				resources := resourcesList.(mcp.JSONRPCResponse).Result.(mcp.ListResourcesResult).Resources
				assert.Len(t, resources, 2)
				// Resources are sorted by name
				assert.Equal(t, "test://test-resource-1", resources[0].URI)
				assert.Equal(t, "test://test-resource-2", resources[1].URI)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			server := NewMCPServer("test-server", "1.0.0", WithResourceCapabilities(true, true))
			_ = server.HandleMessage(ctx, []byte(`{
				"jsonrpc": "2.0",
				"id": 1,
				"method": "initialize"
			}`))
			notificationChannel := make(chan mcp.JSONRPCNotification, 100)
			notifications := make([]mcp.JSONRPCNotification, 0)
			tt.action(t, server, notificationChannel)
			for done := false; !done; {
				select {
				case serverNotification := <-notificationChannel:
					notifications = append(notifications, serverNotification)
					if len(notifications) == tt.expectedNotifications {
						done = true
					}
				case <-time.After(1 * time.Second):
					done = true
				}
			}
			assert.Len(t, notifications, tt.expectedNotifications)
			resourcesList := server.HandleMessage(ctx, []byte(`{
				"jsonrpc": "2.0",
				"id": 1,
				"method": "resources/list"
			}`))
			tt.validate(t, notifications, resourcesList)
		})
	}
}

func TestMCPServer_HandleInvalidMessages(t *testing.T) {
	var errs []error
	hooks := &Hooks{}
	hooks.AddOnError(
		func(ctx context.Context, id any, method mcp.MCPMethod, message any, err error) {
			errs = append(errs, err)
		},
	)

	server := NewMCPServer("test-server", "1.0.0", WithHooks(hooks))

	tests := []struct {
		name        string
		message     string
		expectedErr int
		validateErr func(t *testing.T, err error)
	}{
		{
			name:        "Invalid JSON",
			message:     `{"jsonrpc": "2.0", "id": 1, "method": "initialize"`,
			expectedErr: mcp.PARSE_ERROR,
		},
		{
			name:        "Invalid method",
			message:     `{"jsonrpc": "2.0", "id": 1, "method": "nonexistent"}`,
			expectedErr: mcp.METHOD_NOT_FOUND,
		},
		{
			name:        "Invalid parameters",
			message:     `{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": "invalid"}`,
			expectedErr: mcp.INVALID_REQUEST,
			validateErr: func(t *testing.T, err error) {
				unparsableErr := &UnparsableMessageError{}
				ok := errors.As(err, &unparsableErr)
				assert.True(t, ok, "Error should be UnparsableMessageError")
				assert.Equal(t, mcp.MethodInitialize, unparsableErr.GetMethod())
				assert.Equal(
					t,
					json.RawMessage(
						`{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": "invalid"}`,
					),
					unparsableErr.GetMessage(),
				)
			},
		},
		{
			name:        "Missing JSONRPC version",
			message:     `{"id": 1, "method": "initialize"}`,
			expectedErr: mcp.INVALID_REQUEST,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs = nil // Reset errors for each test case

			response := server.HandleMessage(
				t.Context(),
				[]byte(tt.message),
			)
			assert.NotNil(t, response)

			errorResponse, ok := response.(mcp.JSONRPCError)
			assert.True(t, ok)
			assert.Equal(t, tt.expectedErr, errorResponse.Error.Code)

			if tt.validateErr != nil {
				require.Len(t, errs, 1, "Expected exactly one error")
				tt.validateErr(t, errs[0])
			}
		})
	}
}

func TestMCPServer_HandleMessage_DoesNotAnswerErrorResponse(t *testing.T) {
	server := NewMCPServer("test-server", "1.0.0")

	// A client that cannot serve a server-initiated request (for example a
	// keep-alive ping) answers it with a JSON-RPC error response.
	response := server.HandleMessage(t.Context(), []byte(
		`{"jsonrpc":"2.0","id":7,"error":{"code":-32601,"message":"Method not found"}}`,
	))

	assert.Nil(t, response, "a JSON-RPC response must not be answered")

	// A request stays a request when it carries an extra "error" member.
	response = server.HandleMessage(t.Context(), []byte(
		`{"jsonrpc":"2.0","id":8,"method":"ping","error":true}`,
	))
	_, ok := response.(mcp.JSONRPCResponse)
	assert.True(t, ok, "expected a ping result, got %T", response)
}

func TestMCPServer_HandleUndefinedHandlers(t *testing.T) {
	var errs []error
	type beforeResult struct {
		method  mcp.MCPMethod
		message any
	}
	type afterResult struct {
		method  mcp.MCPMethod
		message any
		result  any
	}
	var beforeResults []beforeResult
	var afterResults []afterResult
	hooks := &Hooks{}
	hooks.AddOnError(
		func(ctx context.Context, id any, method mcp.MCPMethod, message any, err error) {
			errs = append(errs, err)
		},
	)
	hooks.AddBeforeAny(func(ctx context.Context, id any, method mcp.MCPMethod, message any) {
		beforeResults = append(beforeResults, beforeResult{method, message})
	})
	hooks.AddOnSuccess(
		func(ctx context.Context, id any, method mcp.MCPMethod, message any, result any) {
			afterResults = append(afterResults, afterResult{method, message, result})
		},
	)

	server := NewMCPServer("test-server", "1.0.0",
		WithResourceCapabilities(true, true),
		WithPromptCapabilities(true),
		WithToolCapabilities(true),
		WithHooks(hooks),
	)

	// Add a test tool to enable tool capabilities
	server.AddTool(mcp.Tool{
		Name:        "test-tool",
		Description: "Test tool",
		InputSchema: mcp.ToolInputSchema{
			Type:       "object",
			Properties: map[string]any{},
		},
		Annotations: mcp.ToolAnnotation{
			Title:           "test-tool",
			ReadOnlyHint:    mcp.ToBoolPtr(true),
			DestructiveHint: mcp.ToBoolPtr(false),
			IdempotentHint:  mcp.ToBoolPtr(false),
			OpenWorldHint:   mcp.ToBoolPtr(false),
		},
	}, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{}, nil
	})

	tests := []struct {
		name              string
		message           string
		expectedErr       int
		validateCallbacks func(t *testing.T, err error, beforeResults beforeResult)
	}{
		{
			name: "Undefined tool",
			message: `{
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "tools/call",
                    "params": {
                        "name": "undefined-tool",
                        "arguments": {}
                    }
                }`,
			expectedErr: mcp.INVALID_PARAMS,
			validateCallbacks: func(t *testing.T, err error, beforeResults beforeResult) {
				assert.Equal(t, mcp.MethodToolsCall, beforeResults.method)
				assert.True(t, errors.Is(err, ErrToolNotFound))
			},
		},
		{
			name: "Undefined prompt",
			message: `{
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "prompts/get",
                    "params": {
                        "name": "undefined-prompt",
                        "arguments": {}
                    }
                }`,
			expectedErr: mcp.INVALID_PARAMS,
			validateCallbacks: func(t *testing.T, err error, beforeResults beforeResult) {
				assert.Equal(t, mcp.MethodPromptsGet, beforeResults.method)
				assert.True(t, errors.Is(err, ErrPromptNotFound))
			},
		},
		{
			name: "Undefined resource",
			message: `{
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "resources/read",
                    "params": {
                        "uri": "undefined-resource"
                    }
                }`,
			expectedErr: mcp.RESOURCE_NOT_FOUND,
			validateCallbacks: func(t *testing.T, err error, beforeResults beforeResult) {
				assert.Equal(t, mcp.MethodResourcesRead, beforeResults.method)
				assert.True(t, errors.Is(err, ErrResourceNotFound))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs = nil // Reset errors for each test case
			beforeResults = nil
			response := server.HandleMessage(
				t.Context(),
				[]byte(tt.message),
			)
			assert.NotNil(t, response)

			errorResponse, ok := response.(mcp.JSONRPCError)
			assert.True(t, ok)
			assert.Equal(t, tt.expectedErr, errorResponse.Error.Code)

			if tt.validateCallbacks != nil {
				require.Len(t, errs, 1, "Expected exactly one error")
				require.Len(t, beforeResults, 1, "Expected exactly one before result")
				require.Len(
					t,
					afterResults,
					0,
					"Expected no after results because these calls generate errors",
				)
				tt.validateCallbacks(t, errs[0], beforeResults[0])
			}
		})
	}
}

func TestMCPServer_HandleMethodsWithoutCapabilities(t *testing.T) {
	var errs []error
	hooks := &Hooks{}
	hooks.AddOnError(
		func(ctx context.Context, id any, method mcp.MCPMethod, message any, err error) {
			errs = append(errs, err)
		},
	)
	hooksOption := WithHooks(hooks)

	tests := []struct {
		name        string
		message     string
		options     []ServerOption
		expectedErr int
		errString   string
	}{
		{
			name: "Tools without capabilities",
			message: `{
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "tools/call",
                    "params": {
                        "name": "test-tool"
                    }
                }`,
			options:     []ServerOption{hooksOption}, // No capabilities at all
			expectedErr: mcp.METHOD_NOT_FOUND,
			errString:   "tools",
		},
		{
			name: "Prompts without capabilities",
			message: `{
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "prompts/get",
                    "params": {
                        "name": "test-prompt"
                    }
                }`,
			options:     []ServerOption{hooksOption}, // No capabilities at all
			expectedErr: mcp.METHOD_NOT_FOUND,
			errString:   "prompts",
		},
		{
			name: "Resources without capabilities",
			message: `{
                    "jsonrpc": "2.0",
                    "id": 1,
                    "method": "resources/read",
                    "params": {
                        "uri": "test-resource"
                    }
                }`,
			options:     []ServerOption{hooksOption}, // No capabilities at all
			expectedErr: mcp.METHOD_NOT_FOUND,
			errString:   "resources",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs = nil // Reset errors for each test case

			server := NewMCPServer("test-server", "1.0.0", tt.options...)
			response := server.HandleMessage(
				t.Context(),
				[]byte(tt.message),
			)
			assert.NotNil(t, response)

			errorResponse, ok := response.(mcp.JSONRPCError)
			assert.True(t, ok)
			assert.Equal(t, tt.expectedErr, errorResponse.Error.Code)

			require.Len(t, errs, 1, "Expected exactly one error")
			assert.True(
				t,
				errors.Is(errs[0], ErrUnsupported),
				"Error should be ErrUnsupported but was %v",
				errs[0],
			)
			assert.Contains(t, errs[0].Error(), tt.errString)
		})
	}
}

func TestMCPServer_Instructions(t *testing.T) {
	tests := []struct {
		name         string
		instructions string
		validate     func(t *testing.T, response mcp.JSONRPCMessage)
	}{
		{
			name:         "No instructions",
			instructions: "",
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				assert.True(t, ok)

				initResult, ok := resp.Result.(mcp.InitializeResult)
				assert.True(t, ok)
				assert.Equal(t, "", initResult.Instructions)
			},
		},
		{
			name:         "With instructions",
			instructions: "These are test instructions for the client.",
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				assert.True(t, ok)

				initResult, ok := resp.Result.(mcp.InitializeResult)
				assert.True(t, ok)
				assert.Equal(
					t,
					"These are test instructions for the client.",
					initResult.Instructions,
				)
			},
		},
		{
			name:         "With multiline instructions",
			instructions: "Line 1\nLine 2\nLine 3",
			validate: func(t *testing.T, response mcp.JSONRPCMessage) {
				resp, ok := response.(mcp.JSONRPCResponse)
				assert.True(t, ok)

				initResult, ok := resp.Result.(mcp.InitializeResult)
				assert.True(t, ok)
				assert.Equal(t, "Line 1\nLine 2\nLine 3", initResult.Instructions)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var server *MCPServer
			if tt.instructions == "" {
				server = NewMCPServer("test-server", "1.0.0")
			} else {
				server = NewMCPServer("test-server", "1.0.0", WithInstructions(tt.instructions))
			}

			message := mcp.JSONRPCRequest{
				JSONRPC: "2.0",
				ID:      mcp.NewRequestId(int64(1)),
				Request: mcp.Request{
					Method: "initialize",
				},
			}
			messageBytes, err := json.Marshal(message)
			assert.NoError(t, err)

			response := server.HandleMessage(t.Context(), messageBytes)
			tt.validate(t, response)
		})
	}
}

func TestMCPServer_ResourceTemplates(t *testing.T) {
	server := NewMCPServer("test-server", "1.0.0",
		WithResourceCapabilities(true, true),
	)

	server.AddResourceTemplate(
		mcp.NewResourceTemplate(
			"test://{a}/test-resource{/b*}",
			"My Resource",
		),
		func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			a := request.Params.Arguments["a"].([]string)
			b := request.Params.Arguments["b"].([]string)
			// Validate that the template arguments are passed correctly to the handler
			assert.Equal(t, []string{"something"}, a)
			assert.Equal(t, []string{"a", "b", "c"}, b)
			return []mcp.ResourceContents{
				mcp.TextResourceContents{
					URI:      "test://something/test-resource/a/b/c",
					MIMEType: "text/plain",
					Text:     "test content: " + a[0],
				},
			}, nil
		},
	)

	listMessage := `{
		"jsonrpc": "2.0",
		"id": 1,
		"method": "resources/templates/list"
	}`

	message := `{
		"jsonrpc": "2.0",
		"id": 2,
		"method": "resources/read",
		"params": {
			"uri": "test://something/test-resource/a/b/c"
		}
	}`

	t.Run("Get resource template", func(t *testing.T) {
		response := server.HandleMessage(
			t.Context(),
			[]byte(listMessage),
		)
		assert.NotNil(t, response)

		resp, ok := response.(mcp.JSONRPCResponse)
		assert.True(t, ok)
		listResult, ok := resp.Result.(mcp.ListResourceTemplatesResult)
		assert.True(t, ok)
		assert.Len(t, listResult.ResourceTemplates, 1)
		assert.Equal(t, "My Resource", listResult.ResourceTemplates[0].Name)
		template, err := json.Marshal(listResult.ResourceTemplates[0])
		assert.NoError(t, err)

		// Need to serialize the json to map[string]string to validate the URITemplate is correctly marshalled
		var resourceTemplate map[string]string
		err = json.Unmarshal(template, &resourceTemplate)
		assert.NoError(t, err)

		assert.Equal(t, "test://{a}/test-resource{/b*}", resourceTemplate["uriTemplate"])

		response = server.HandleMessage(
			t.Context(),
			[]byte(message),
		)

		assert.NotNil(t, response)

		resp, ok = response.(mcp.JSONRPCResponse)
		assert.True(t, ok)
		// Validate that the resource values are returned correctly
		result, ok := resp.Result.(mcp.ReadResourceResult)
		assert.True(t, ok)
		assert.Len(t, result.Contents, 1)
		resultContent, ok := result.Contents[0].(mcp.TextResourceContents)
		assert.True(t, ok)
		assert.Equal(t, "test://something/test-resource/a/b/c", resultContent.URI)
		assert.Equal(t, "text/plain", resultContent.MIMEType)
		assert.Equal(t, "test content: something", resultContent.Text)
	})

	server.AddResourceTemplates(
		ServerResourceTemplate{
			Template: mcp.NewResourceTemplate(
				"test://test-another-resource-1",
				"Another Resource 1",
			),
			Handler: func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
				return []mcp.ResourceContents{}, nil
			},
		},
		ServerResourceTemplate{
			Template: mcp.NewResourceTemplate(
				"test://test-another-resource-2",
				"Another Resource 2",
			),
			Handler: func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
				return []mcp.ResourceContents{}, nil
			},
		},
	)

	t.Run("Check bulk add resource templates", func(t *testing.T) {
		assert.Equal(t, 3, len(server.resourceTemplates))
	})

	t.Run("Get resource template again", func(t *testing.T) {
		response := server.HandleMessage(
			t.Context(),
			[]byte(listMessage),
		)
		assert.NotNil(t, response)

		resp, ok := response.(mcp.JSONRPCResponse)
		assert.True(t, ok)
		listResult, ok := resp.Result.(mcp.ListResourceTemplatesResult)
		assert.True(t, ok)
		assert.Len(t, listResult.ResourceTemplates, 3)

		// resource templates are stored in a map, so the order is not guaranteed
		for _, rt := range listResult.ResourceTemplates {
			assert.True(t, slices.Contains([]string{
				"My Resource",
				"Another Resource 1",
				"Another Resource 2",
			}, rt.Name))
		}
	})
}

func createTestServer() *MCPServer {
	server := NewMCPServer("test-server", "1.0.0",
		WithResourceCapabilities(true, true),
		WithPromptCapabilities(true),
		WithPaginationLimit(2),
	)

	server.AddResource(
		mcp.Resource{
			URI:  "resource://testresource",
			Name: "My Resource",
		},
		func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			return []mcp.ResourceContents{
				mcp.TextResourceContents{
					URI:      "resource://testresource",
					MIMEType: "text/plain",
					Text:     "test content",
				},
			}, nil
		},
	)

	server.AddTool(
		mcp.Tool{
			Name:        "test-tool",
			Description: "Test tool",
		},
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					mcp.TextContent{
						Type: "text",
						Text: "test result",
					},
				},
			}, nil
		},
	)

	return server
}

type fakeSession struct {
	sessionID           string
	notificationChannel chan mcp.JSONRPCNotification
	initialized         bool
}

func (f fakeSession) SessionID() string {
	return f.sessionID
}

func (f fakeSession) NotificationChannel() chan<- mcp.JSONRPCNotification {
	return f.notificationChannel
}

func (f fakeSession) Initialize() {
}

func (f fakeSession) Initialized() bool {
	return f.initialized
}

var _ ClientSession = fakeSession{}

func TestMCPServer_WithHooks(t *testing.T) {
	// Create hook counters to verify calls
	var (
		beforeAnyCount               int
		onSuccessCount               int
		onErrorCount                 int
		beforePingCount              int
		afterPingCount               int
		beforeToolsCount             int
		afterToolsCount              int
		onRequestInitializationCount int
	)

	// Collectors for message and result types
	var beforeAnyMessages []any
	var onSuccessData []struct {
		msg any
		res any
	}
	var beforePingMessages []*mcp.PingRequest
	var afterPingData []struct {
		msg *mcp.PingRequest
		res *mcp.EmptyResult
	}

	// Initialize hook handlers
	hooks := &Hooks{}

	// Register "any" hooks with type verification
	hooks.AddBeforeAny(func(ctx context.Context, id any, method mcp.MCPMethod, message any) {
		beforeAnyCount++
		// Only collect ping messages for our test
		if method == mcp.MethodPing {
			beforeAnyMessages = append(beforeAnyMessages, message)
		}
	})

	hooks.AddOnSuccess(
		func(ctx context.Context, id any, method mcp.MCPMethod, message any, result any) {
			onSuccessCount++
			// Only collect ping responses for our test
			if method == mcp.MethodPing {
				onSuccessData = append(onSuccessData, struct {
					msg any
					res any
				}{message, result})
			}
		},
	)

	hooks.AddOnError(
		func(ctx context.Context, id any, method mcp.MCPMethod, message any, err error) {
			onErrorCount++
		},
	)

	// Register method-specific hooks with type verification
	hooks.AddBeforePing(func(ctx context.Context, id any, message *mcp.PingRequest) {
		beforePingCount++
		beforePingMessages = append(beforePingMessages, message)
	})

	hooks.AddAfterPing(
		func(ctx context.Context, id any, message *mcp.PingRequest, result *mcp.EmptyResult) {
			afterPingCount++
			afterPingData = append(afterPingData, struct {
				msg *mcp.PingRequest
				res *mcp.EmptyResult
			}{message, result})
		},
	)

	hooks.AddBeforeListTools(func(ctx context.Context, id any, message *mcp.ListToolsRequest) {
		beforeToolsCount++
	})

	hooks.AddAfterListTools(
		func(ctx context.Context, id any, message *mcp.ListToolsRequest, result *mcp.ListToolsResult) {
			afterToolsCount++
		},
	)

	hooks.AddOnRequestInitialization(func(ctx context.Context, id any, message any) error {
		onRequestInitializationCount++
		return nil
	})

	// Create a server with the hooks
	server := NewMCPServer(
		"test-server",
		"1.0.0",
		WithHooks(hooks),
		WithToolCapabilities(true),
	)

	// Add a test tool
	server.AddTool(
		mcp.NewTool("test-tool"),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		},
	)

	// Initialize the server
	_ = server.HandleMessage(t.Context(), []byte(`{
		"jsonrpc": "2.0",
		"id": 1,
		"method": "initialize"
	}`))

	// Test 1: Verify ping method hooks
	pingResponse := server.HandleMessage(t.Context(), []byte(`{
		"jsonrpc": "2.0",
		"id": 2,
		"method": "ping"
	}`))

	// Verify success response
	assert.IsType(t, mcp.JSONRPCResponse{}, pingResponse)

	// Test 2: Verify tools/list method hooks
	toolsListResponse := server.HandleMessage(t.Context(), []byte(`{
		"jsonrpc": "2.0",
		"id": 3,
		"method": "tools/list"
	}`))

	// Verify success response
	assert.IsType(t, mcp.JSONRPCResponse{}, toolsListResponse)

	// Test 3: Verify error hooks with invalid tool
	errorResponse := server.HandleMessage(t.Context(), []byte(`{
		"jsonrpc": "2.0",
		"id": 4,
		"method": "tools/call",
		"params": {
			"name": "non-existent-tool"
		}
	}`))

	// Verify error response
	assert.IsType(t, mcp.JSONRPCError{}, errorResponse)

	// Verify hook counts

	// Method-specific hooks should be called exactly once
	assert.Equal(t, 1, beforePingCount, "beforePing should be called once")
	assert.Equal(t, 1, afterPingCount, "afterPing should be called once")
	assert.Equal(t, 1, beforeToolsCount, "beforeListTools should be called once")
	assert.Equal(t, 1, afterToolsCount, "afterListTools should be called once")
	// General hooks should be called for all methods
	// beforeAny is called for all 4 methods (initialize, ping, tools/list, tools/call)
	assert.Equal(t, 4, beforeAnyCount, "beforeAny should be called for each method")
	// onRequestInitialization is called for all 4 methods (initialize, ping, tools/list, tools/call)
	assert.Equal(
		t,
		4,
		onRequestInitializationCount,
		"onRequestInitializationCount should be called for each method",
	)
	// onSuccess is called for all 3 success methods (initialize, ping, tools/list)
	assert.Equal(
		t,
		3,
		onSuccessCount,
		"onSuccess should be called after all successful invocations",
	)

	// Error hook should be called once for the failed tools/call
	assert.Equal(t, 1, onErrorCount, "onError should be called once")

	// Verify type matching between BeforeAny and BeforePing
	require.Len(t, beforePingMessages, 1, "Expected one BeforePing message")
	require.Len(t, beforeAnyMessages, 1, "Expected one BeforeAny Ping message")
	assert.IsType(
		t,
		beforePingMessages[0],
		beforeAnyMessages[0],
		"BeforeAny message should be same type as BeforePing message",
	)

	// Verify type matching between OnSuccess and AfterPing
	require.Len(t, afterPingData, 1, "Expected one AfterPing message/result pair")
	require.Len(t, onSuccessData, 1, "Expected one OnSuccess Ping message/result pair")
	assert.IsType(
		t,
		afterPingData[0].msg,
		onSuccessData[0].msg,
		"OnSuccess message should be same type as AfterPing message",
	)
	assert.IsType(
		t,
		afterPingData[0].res,
		onSuccessData[0].res,
		"OnSuccess result should be same type as AfterPing result",
	)
}

// TestMCPServer_GetHooks verifies GetHooks returns nil when no hooks are
// configured and returns the same pointer passed to WithHooks when set.
func TestMCPServer_GetHooks(t *testing.T) {
	hooks := &Hooks{}
	hooks.AddBeforeAny(func(ctx context.Context, id any, method mcp.MCPMethod, message any) {})

	tests := []struct {
		name      string
		server    *MCPServer
		wantHooks *Hooks
		wantLen   int
	}{
		{
			name:      "no hooks configured returns nil",
			server:    NewMCPServer("test", "1.0.0"),
			wantHooks: nil,
			wantLen:   0,
		},
		{
			name:      "with hooks configured returns same pointer",
			server:    NewMCPServer("test", "1.0.0", WithHooks(hooks)),
			wantHooks: hooks,
			wantLen:   1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.server.GetHooks()
			if tc.wantHooks == nil {
				assert.Nil(t, got)
				return
			}
			require.Same(t, tc.wantHooks, got)
			assert.Len(t, got.OnBeforeAny, tc.wantLen)
		})
	}
}

// TestMCPServer_GetHooks_Composable verifies that third-party libraries can
// append hooks via GetHooks without replacing existing registrations, and that
// all composed hooks execute in registration order.
func TestMCPServer_GetHooks_Composable(t *testing.T) {
	hooks := &Hooks{}
	var callOrder []string

	hooks.AddBeforeAny(func(ctx context.Context, id any, method mcp.MCPMethod, message any) {
		callOrder = append(callOrder, "original")
	})

	s := NewMCPServer("test", "1.0.0", WithHooks(hooks))

	// Simulate a third-party library getting hooks and appending
	existing := s.GetHooks()
	existing.AddBeforeAny(func(ctx context.Context, id any, method mcp.MCPMethod, message any) {
		callOrder = append(callOrder, "third-party")
	})

	assert.Len(t, existing.OnBeforeAny, 2)

	// Trigger hooks via a ping request
	_ = s.HandleMessage(t.Context(), []byte(`{
		"jsonrpc": "2.0",
		"id": 1,
		"method": "initialize"
	}`))
	_ = s.HandleMessage(t.Context(), []byte(`{
		"jsonrpc": "2.0",
		"id": 2,
		"method": "ping"
	}`))

	assert.Equal(t, []string{"original", "third-party", "original", "third-party"}, callOrder)
}

func TestMCPServer_SessionHooks(t *testing.T) {
	var (
		registerCalled   bool
		unregisterCalled bool

		registeredContext   context.Context
		unregisteredContext context.Context

		registeredSession   ClientSession
		unregisteredSession ClientSession
	)

	hooks := &Hooks{}
	hooks.AddOnRegisterSession(func(ctx context.Context, session ClientSession) {
		registerCalled = true
		registeredContext = ctx
		registeredSession = session
	})
	hooks.AddOnUnregisterSession(func(ctx context.Context, session ClientSession) {
		unregisterCalled = true
		unregisteredContext = ctx
		unregisteredSession = session
	})

	server := NewMCPServer(
		"test-server",
		"1.0.0",
		WithHooks(hooks),
	)

	testSession := &fakeSession{
		sessionID:           "test-session-id",
		notificationChannel: make(chan mcp.JSONRPCNotification, 5),
		initialized:         false,
	}

	ctx := context.WithoutCancel(t.Context())
	err := server.RegisterSession(ctx, testSession)
	require.NoError(t, err)

	assert.True(t, registerCalled, "Register session hook was not called")
	assert.Equal(t, testSession.SessionID(), registeredSession.SessionID(),
		"Register hook received wrong session")

	server.UnregisterSession(ctx, testSession.SessionID())

	assert.True(t, unregisterCalled, "Unregister session hook was not called")
	assert.Equal(t, testSession.SessionID(), unregisteredSession.SessionID(),
		"Unregister hook received wrong session")

	assert.Equal(t, ctx, unregisteredContext, "Unregister hook received wrong context")
	assert.Equal(t, ctx, registeredContext, "Register hook received wrong context")
}

func TestMCPServer_SessionHooks_NilHooks(t *testing.T) {
	server := NewMCPServer("test-server", "1.0.0")

	testSession := &fakeSession{
		sessionID:           "test-session-id",
		notificationChannel: make(chan mcp.JSONRPCNotification, 5),
		initialized:         false,
	}

	ctx := context.WithoutCancel(t.Context())
	err := server.RegisterSession(ctx, testSession)
	require.NoError(t, err)

	server.UnregisterSession(ctx, testSession.SessionID())
}

func TestMCPServer_WithRecover(t *testing.T) {
	panicToolHandler := func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		panic("test panic")
	}

	server := NewMCPServer(
		"test-server",
		"1.0.0",
		WithRecovery(),
	)

	server.AddTool(
		mcp.NewTool("panic-tool"),
		panicToolHandler,
	)

	response := server.HandleMessage(t.Context(), []byte(`{
		"jsonrpc": "2.0",
		"id": 4,
		"method": "tools/call",
		"params": {
			"name": "panic-tool"
		}
	}`))

	errorResponse, ok := response.(mcp.JSONRPCError)

	require.True(t, ok)
	assert.Equal(t, mcp.INTERNAL_ERROR, errorResponse.Error.Code)
	assert.Equal(
		t,
		"panic recovered in panic-tool tool handler: test panic",
		errorResponse.Error.Message,
	)
	assert.Nil(t, errorResponse.Error.Data)
}

func TestMCPServer_ToolHandlerPreservesJSONRPCError(t *testing.T) {
	elicitation := mcp.ElicitationParams{
		Mode:          "url",
		Message:       "Authorize access",
		ElicitationID: "authorization",
		URL:           "https://example.com/authorize",
	}
	handlerErr := mcp.URLElicitationRequiredError{
		Elicitations: []mcp.ElicitationParams{elicitation},
	}

	server := NewMCPServer("test-server", "1.0.0")
	server.AddTool(
		mcp.NewTool("authorize"),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return nil, fmt.Errorf("tool call failed: %w", handlerErr)
		},
	)

	response := server.HandleMessage(t.Context(), []byte(`{
		"jsonrpc": "2.0",
		"id": 4,
		"method": "tools/call",
		"params": {
			"name": "authorize"
		}
	}`))

	errorResponse, ok := response.(mcp.JSONRPCError)
	require.True(t, ok)
	assert.Equal(t, mcp.JSONRPC_VERSION, errorResponse.JSONRPC)
	assert.Equal(t, float64(4), errorResponse.ID.Value())
	assert.Equal(t, mcp.URL_ELICITATION_REQUIRED, errorResponse.Error.Code)
	assert.Equal(t, "tool call failed: "+handlerErr.Error(), errorResponse.Error.Message)
	assert.Equal(t, map[string]any{
		"elicitations": []mcp.ElicitationParams{elicitation},
	}, errorResponse.Error.Data)
}

func TestMCPServer_ToolHandlerErrorDefaultsToInternalError(t *testing.T) {
	handlerErr := errors.New("tool call failed")

	server := NewMCPServer("test-server", "1.0.0")
	server.AddTool(
		mcp.NewTool("fail"),
		func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return nil, handlerErr
		},
	)

	response := server.HandleMessage(t.Context(), []byte(`{
		"jsonrpc": "2.0",
		"id": 5,
		"method": "tools/call",
		"params": {
			"name": "fail"
		}
	}`))

	errorResponse, ok := response.(mcp.JSONRPCError)
	require.True(t, ok)
	assert.Equal(t, mcp.JSONRPC_VERSION, errorResponse.JSONRPC)
	assert.Equal(t, float64(5), errorResponse.ID.Value())
	assert.Equal(t, mcp.INTERNAL_ERROR, errorResponse.Error.Code)
	assert.Equal(t, handlerErr.Error(), errorResponse.Error.Message)
	assert.Nil(t, errorResponse.Error.Data)
}

func getTools(length int) []mcp.Tool {
	list := make([]mcp.Tool, 0, 10000)
	for i := range length {
		list = append(list, mcp.Tool{
			Name:        fmt.Sprintf("tool%d", i),
			Description: fmt.Sprintf("tool%d", i),
		})
	}
	return list
}

func listByPaginationForReflect[T any](
	_ context.Context,
	s *MCPServer,
	cursor mcp.Cursor,
	allElements []T,
) ([]T, mcp.Cursor, error) {
	startPos := 0
	if cursor != "" {
		c, err := base64.StdEncoding.DecodeString(string(cursor))
		if err != nil {
			return nil, "", err
		}
		cString := string(c)
		startPos = sort.Search(len(allElements), func(i int) bool {
			return reflect.ValueOf(allElements[i]).FieldByName("Name").String() > cString
		})
	}
	endPos := len(allElements)
	if s.paginationLimit != nil {
		if len(allElements) > startPos+*s.paginationLimit {
			endPos = startPos + *s.paginationLimit
		}
	}
	elementsToReturn := allElements[startPos:endPos]
	// set the next cursor
	nextCursor := func() mcp.Cursor {
		if s.paginationLimit != nil && len(elementsToReturn) >= *s.paginationLimit {
			nc := reflect.ValueOf(elementsToReturn[len(elementsToReturn)-1]).
				FieldByName("Name").
				String()
			toString := base64.StdEncoding.EncodeToString([]byte(nc))
			return mcp.Cursor(toString)
		}
		return ""
	}()
	return elementsToReturn, nextCursor, nil
}

func BenchmarkMCPServer_Pagination(b *testing.B) {
	list := getTools(10000)
	ctx := b.Context()
	server := createTestServer()
	for b.Loop() {
		_, _, _ = listByPagination(ctx, server, "dG9vbDY1NA==", list)
	}
}

func BenchmarkMCPServer_PaginationForReflect(b *testing.B) {
	list := getTools(10000)
	ctx := b.Context()
	server := createTestServer()
	for b.Loop() {
		_, _, _ = listByPaginationForReflect(ctx, server, "dG9vbDY1NA==", list)
	}
}

func TestMCPServer_ToolCapabilitiesBehavior(t *testing.T) {
	tests := []struct {
		name           string
		serverOptions  []ServerOption
		validateServer func(t *testing.T, s *MCPServer)
	}{
		{
			name:          "no tool capabilities provided",
			serverOptions: []ServerOption{
				// No WithToolCapabilities
			},
			validateServer: func(t *testing.T, s *MCPServer) {
				s.capabilitiesMu.RLock()
				defer s.capabilitiesMu.RUnlock()

				require.NotNil(t, s.capabilities.tools, "tools capability should be initialized")
				assert.True(
					t,
					s.capabilities.tools.listChanged,
					"listChanged should be true when no capabilities were provided",
				)
			},
		},
		{
			name: "tools.listChanged set to false",
			serverOptions: []ServerOption{
				WithToolCapabilities(false),
			},
			validateServer: func(t *testing.T, s *MCPServer) {
				s.capabilitiesMu.RLock()
				defer s.capabilitiesMu.RUnlock()

				require.NotNil(t, s.capabilities.tools, "tools capability should be initialized")
				assert.False(
					t,
					s.capabilities.tools.listChanged,
					"listChanged should remain false when explicitly set to false",
				)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := NewMCPServer("test-server", "1.0.0", tt.serverOptions...)
			server.AddTool(mcp.NewTool("test-tool"), nil)
			tt.validateServer(t, server)
		})
	}
}

func TestMCPServer_ProtocolNegotiation(t *testing.T) {
	tests := []struct {
		name            string
		clientVersion   string
		expectedVersion string
	}{
		{
			name:            "Server supports client version - should respond with same version",
			clientVersion:   "2024-11-05",
			expectedVersion: "2024-11-05", // Server must respond with client's version if supported
		},
		{
			// initialize was removed in 2026-07-28, so the handshake can
			// never negotiate the latest version: it is capped at the newest
			// legacy revision.
			name:            "Client requests latest legacy - should respond with same version",
			clientVersion:   mcp.LATEST_LEGACY_PROTOCOL_VERSION,
			expectedVersion: mcp.LATEST_LEGACY_PROTOCOL_VERSION,
		},
		{
			name:            "Client requests modern version over initialize - should be capped at latest legacy",
			clientVersion:   mcp.LATEST_PROTOCOL_VERSION,
			expectedVersion: mcp.LATEST_LEGACY_PROTOCOL_VERSION,
		},
		{
			name:            "Client requests unsupported future version - should respond with server's latest legacy",
			clientVersion:   "2027-01-01",                       // Future unsupported version
			expectedVersion: mcp.LATEST_LEGACY_PROTOCOL_VERSION, // Server responds with its latest legacy version
		},
		{
			name:            "Client requests unsupported old version - should respond with server's latest legacy",
			clientVersion:   "2023-01-01",                       // Very old unsupported version
			expectedVersion: mcp.LATEST_LEGACY_PROTOCOL_VERSION, // Server responds with its latest legacy version
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := NewMCPServer("test-server", "1.0.0")

			params := struct {
				ProtocolVersion string                 `json:"protocolVersion"`
				ClientInfo      mcp.Implementation     `json:"clientInfo"`
				Capabilities    mcp.ClientCapabilities `json:"capabilities"`
			}{
				ProtocolVersion: tt.clientVersion,
				ClientInfo: mcp.Implementation{
					Name:    "test-client",
					Version: "1.0.0",
				},
			}

			// Create initialize request with specific protocol version
			initRequest := mcp.JSONRPCRequest{
				JSONRPC: "2.0",
				ID:      mcp.NewRequestId(int64(1)),
				Request: mcp.Request{
					Method: "initialize",
				},
				Params: params,
			}

			messageBytes, err := json.Marshal(initRequest)
			assert.NoError(t, err)

			response := server.HandleMessage(t.Context(), messageBytes)
			assert.NotNil(t, response)

			resp, ok := response.(mcp.JSONRPCResponse)
			assert.True(t, ok)

			initResult, ok := resp.Result.(mcp.InitializeResult)
			assert.True(t, ok)

			assert.Equal(
				t,
				tt.expectedVersion,
				initResult.ProtocolVersion,
				"Protocol version should follow MCP spec negotiation rules",
			)
		})
	}
}

func TestMCPServer_GetTool(t *testing.T) {
	t.Run("ExistingTool", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		expectedTool := mcp.Tool{
			Name:        "test-tool",
			Description: "A test tool",
			InputSchema: mcp.ToolInputSchema{
				Type: "object",
				Properties: map[string]any{
					"input": map[string]any{
						"type":        "string",
						"description": "Test input",
					},
				},
			},
		}

		expectedHandler := func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					mcp.TextContent{
						Type: "text",
						Text: "test result",
					},
				},
			}, nil
		}

		server.AddTool(expectedTool, expectedHandler)

		tool := server.GetTool("test-tool")

		assert.NotNil(t, tool)
		assert.Equal(t, expectedTool, tool.Tool)
		assert.NotNil(t, tool.Handler)
	})

	t.Run("NonExistingTool", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		tool := server.GetTool("non-existing-tool")

		assert.Nil(t, tool) // GetTool returns nil when tool doesn't exist
	})

	t.Run("EmptyServer", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		tool := server.GetTool("any-tool")

		assert.Nil(t, tool) // GetTool returns nil when no tools are registered
	})

	t.Run("MultipleToolsGetSpecific", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		tools := []mcp.Tool{
			{Name: "tool1", Description: "First tool"},
			{Name: "tool2", Description: "Second tool"},
			{Name: "tool3", Description: "Third tool"},
		}

		// Add all tools
		for _, tool := range tools {
			server.AddTool(tool, nil)
		}

		// Get specific tool
		tool := server.GetTool("tool2")

		assert.NotNil(t, tool)
		assert.Equal(t, "tool2", tool.Tool.Name)
		assert.Equal(t, "Second tool", tool.Tool.Description)
	})

	t.Run("WithComplexToolSchema", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		complexTool := mcp.Tool{
			Name:        "complex-tool",
			Description: "A complex tool with detailed schema",
			InputSchema: mcp.ToolInputSchema{
				Type: "object",
				Properties: map[string]any{
					"stringParam": map[string]any{
						"type":        "string",
						"description": "A string parameter",
						"enum":        []string{"option1", "option2", "option3"},
					},
					"numberParam": map[string]any{
						"type":        "number",
						"description": "A number parameter",
						"minimum":     0,
						"maximum":     100,
					},
				},
				Required: []string{"stringParam", "numberParam"},
			},
			Annotations: mcp.ToolAnnotation{
				Title:           "Complex Tool",
				DestructiveHint: mcp.ToBoolPtr(true),
			},
		}

		handler := func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		}

		server.AddTool(complexTool, handler)

		tool := server.GetTool("complex-tool")

		assert.NotNil(t, tool)
		assert.Equal(t, complexTool, tool.Tool)
		assert.NotNil(t, tool.Handler)

		// Verify the complex schema is preserved
		assert.Equal(t, "object", tool.Tool.InputSchema.Type)
		assert.Contains(t, tool.Tool.InputSchema.Properties, "stringParam")
		assert.Contains(t, tool.Tool.InputSchema.Properties, "numberParam")
		assert.Equal(t, []string{"stringParam", "numberParam"}, tool.Tool.InputSchema.Required)

		// Verify annotations
		assert.Equal(t, "Complex Tool", tool.Tool.Annotations.Title)
		assert.NotNil(t, tool.Tool.Annotations.DestructiveHint)
		assert.True(t, *tool.Tool.Annotations.DestructiveHint)
	})

	t.Run("CaseSensitivity", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		expectedTool := mcp.Tool{
			Name:        "Test-Tool",
			Description: "A case-sensitive test tool",
		}

		server.AddTool(expectedTool, nil)

		// Exact match should work
		tool := server.GetTool("Test-Tool")
		assert.NotNil(t, tool)
		assert.Equal(t, "Test-Tool", tool.Tool.Name)

		// Different case should not match
		tool = server.GetTool("test-tool")
		assert.Nil(t, tool)

		tool = server.GetTool("TEST-TOOL")
		assert.Nil(t, tool)
	})

	t.Run("ConcurrentAccess", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Add some tools for concurrent access testing
		for i := range 10 {
			server.AddTool(mcp.Tool{
				Name:        fmt.Sprintf("tool-%d", i),
				Description: fmt.Sprintf("Tool %d", i),
			}, nil)
		}

		numGoroutines := 100
		results := make(chan *ServerTool, numGoroutines)
		var wg sync.WaitGroup

		// Test concurrent reads
		for i := range numGoroutines {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				toolName := fmt.Sprintf("tool-%d", id%10) // Access tools cyclically
				tool := server.GetTool(toolName)
				results <- tool
			}(i)
		}

		wg.Wait()
		close(results)

		// Verify all results are valid
		validResults := 0
		for tool := range results {
			if tool != nil {
				validResults++
				assert.Contains(t, tool.Tool.Name, "tool-")
			}
		}

		// All results should be valid since we're accessing existing tools
		assert.Equal(t, numGoroutines, validResults)
	})

	t.Run("ReturnsCopyNotReference", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		originalTool := mcp.Tool{
			Name:        "test-tool",
			Description: "Original description",
		}

		server.AddTool(originalTool, nil)

		// Get the tool twice
		tool1 := server.GetTool("test-tool")
		tool2 := server.GetTool("test-tool")

		assert.NotNil(t, tool1)
		assert.NotNil(t, tool2)

		// Both should have the same content
		assert.Equal(t, tool1.Tool, tool2.Tool)

		// But they should be different memory addresses (copies)
		assert.NotSame(t, tool1, tool2, "GetTool should return copies, not shared references")

		// Modifying one should not affect the other or the server's copy
		tool1.Tool.Description = "Modified description"

		tool3 := server.GetTool("test-tool")
		assert.NotNil(t, tool3)
		assert.Equal(t, "Original description", tool3.Tool.Description, "Server's copy should be unchanged")
		assert.Equal(t, "Original description", tool2.Tool.Description, "Other copy should be unchanged")
	})

	t.Run("EmptyToolName", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Add a tool with non-empty name
		server.AddTool(mcp.Tool{Name: "valid-tool", Description: "Valid tool"}, nil)

		// Request with empty string should return nil
		tool := server.GetTool("")
		assert.Nil(t, tool)
	})

	t.Run("NilAfterToolDeletion", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Add a tool
		server.AddTool(mcp.Tool{Name: "temp-tool", Description: "Temporary tool"}, nil)

		// Verify it exists
		tool := server.GetTool("temp-tool")
		assert.NotNil(t, tool)

		// Delete the tool
		server.DeleteTools("temp-tool")

		// Now it should return nil
		tool = server.GetTool("temp-tool")
		assert.Nil(t, tool)
	})
}

func TestMCPServer_ListTools(t *testing.T) {
	t.Run("EmptyServer", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		tools := server.ListTools()

		assert.Nil(t, tools)
	})

	t.Run("SingleTool", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		expectedTool := mcp.Tool{
			Name:        "test-tool",
			Description: "A test tool",
			InputSchema: mcp.ToolInputSchema{
				Type: "object",
				Properties: map[string]any{
					"input": map[string]any{
						"type":        "string",
						"description": "Test input",
					},
				},
			},
		}

		expectedHandler := func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{
					mcp.TextContent{
						Type: "text",
						Text: "test result",
					},
				},
			}, nil
		}

		server.AddTool(expectedTool, expectedHandler)

		tools := server.ListTools()

		assert.NotNil(t, tools)
		assert.Len(t, tools, 1)

		serverTool, exists := tools["test-tool"]
		assert.True(t, exists)
		assert.Equal(t, expectedTool, serverTool.Tool)
		assert.NotNil(t, serverTool.Handler)
	})

	t.Run("MultipleTools", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		tools := []struct {
			tool    mcp.Tool
			handler ToolHandlerFunc
		}{
			{
				tool: mcp.Tool{
					Name:        "tool1",
					Description: "First tool",
					InputSchema: mcp.ToolInputSchema{Type: "object"},
				},
				handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{}, nil
				},
			},
			{
				tool: mcp.Tool{
					Name:        "tool2",
					Description: "Second tool",
					InputSchema: mcp.ToolInputSchema{Type: "object"},
				},
				handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{}, nil
				},
			},
			{
				tool: mcp.Tool{
					Name:        "tool3",
					Description: "Third tool",
					InputSchema: mcp.ToolInputSchema{Type: "object"},
				},
				handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{}, nil
				},
			},
		}

		// Add tools one by one
		for _, tool := range tools {
			server.AddTool(tool.tool, tool.handler)
		}

		retrievedTools := server.ListTools()

		assert.NotNil(t, retrievedTools)
		assert.Len(t, retrievedTools, 3)

		// Verify each tool exists with correct data
		for _, expectedTool := range tools {
			serverTool, exists := retrievedTools[expectedTool.tool.Name]
			assert.True(t, exists, "Tool %s should exist", expectedTool.tool.Name)
			assert.Equal(t, expectedTool.tool, serverTool.Tool)
			assert.NotNil(t, serverTool.Handler)
		}
	})

	t.Run("AfterToolDeletion", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Add multiple tools
		server.AddTool(mcp.Tool{Name: "tool1", Description: "Tool 1"}, nil)
		server.AddTool(mcp.Tool{Name: "tool2", Description: "Tool 2"}, nil)
		server.AddTool(mcp.Tool{Name: "tool3", Description: "Tool 3"}, nil)

		// Verify all tools exist
		tools := server.ListTools()
		assert.NotNil(t, tools)
		assert.Len(t, tools, 3)

		// Delete one tool
		server.DeleteTools("tool2")

		// Verify tool is removed
		tools = server.ListTools()
		assert.NotNil(t, tools)
		assert.Len(t, tools, 2)

		_, exists := tools["tool1"]
		assert.True(t, exists)
		_, exists = tools["tool2"]
		assert.False(t, exists)
		_, exists = tools["tool3"]
		assert.True(t, exists)
	})

	t.Run("SetToolsReplacesExisting", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Add initial tools
		server.AddTool(mcp.Tool{Name: "old-tool1", Description: "Old Tool 1"}, nil)
		server.AddTool(mcp.Tool{Name: "old-tool2", Description: "Old Tool 2"}, nil)

		// Verify initial tools
		tools := server.ListTools()
		assert.NotNil(t, tools)
		assert.Len(t, tools, 2)

		// Set new tools (should replace existing)
		newTools := []ServerTool{
			{
				Tool: mcp.Tool{Name: "new-tool1", Description: "New Tool 1"},
				Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{}, nil
				},
			},
			{
				Tool: mcp.Tool{Name: "new-tool2", Description: "New Tool 2"},
				Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{}, nil
				},
			},
		}
		server.SetTools(newTools...)

		// Verify only new tools exist
		tools = server.ListTools()
		assert.NotNil(t, tools)
		assert.Len(t, tools, 2)

		_, exists := tools["old-tool1"]
		assert.False(t, exists)
		_, exists = tools["old-tool2"]
		assert.False(t, exists)
		_, exists = tools["new-tool1"]
		assert.True(t, exists)
		_, exists = tools["new-tool2"]
		assert.True(t, exists)
	})

	t.Run("ConcurrentAccess", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Pre-add some tools to test concurrent reads
		for i := range 50 {
			server.AddTool(mcp.Tool{
				Name:        fmt.Sprintf("pre-tool-%d", i),
				Description: fmt.Sprintf("Pre-added tool %d", i),
			}, nil)
		}

		numGoroutines := 100
		results := make(chan map[string]*ServerTool, numGoroutines)
		var wg sync.WaitGroup

		// Test concurrent reads (no race conditions in test logic)
		for i := range numGoroutines {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				tools := server.ListTools()
				results <- tools
			}(i)
		}

		wg.Wait()
		close(results)

		// Collect all results
		var allResults []map[string]*ServerTool
		for result := range results {
			allResults = append(allResults, result)
		}

		// Verify that no data races occurred and all results are valid
		for i, result := range allResults {
			assert.NotNil(t, result, "Result %d should not be nil", i)
			assert.Equal(t, 50, len(result), "All concurrent reads should return same number of tools")
		}
	})

	t.Run("ConsistentResults", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Add a tool
		server.AddTool(mcp.Tool{
			Name:        "test-tool",
			Description: "Test tool",
		}, nil)

		// Get tools multiple times
		tools1 := server.ListTools()
		tools2 := server.ListTools()
		tools3 := server.ListTools()

		assert.NotNil(t, tools1)
		assert.NotNil(t, tools2)
		assert.NotNil(t, tools3)

		// All should have the same tool
		assert.Len(t, tools1, 1)
		assert.Len(t, tools2, 1)
		assert.Len(t, tools3, 1)

		assert.Contains(t, tools1, "test-tool")
		assert.Contains(t, tools2, "test-tool")
		assert.Contains(t, tools3, "test-tool")

		// Verify tool content is the same
		assert.Equal(t, tools1["test-tool"].Tool, tools2["test-tool"].Tool)
		assert.Equal(t, tools2["test-tool"].Tool, tools3["test-tool"].Tool)
	})

	t.Run("ReturnsCopiesNotReferences", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Add a tool
		server.AddTool(mcp.Tool{
			Name:        "test-tool",
			Description: "Test tool",
		}, nil)

		// Get tools twice
		tools1 := server.ListTools()
		tools2 := server.ListTools()

		assert.NotNil(t, tools1)
		assert.NotNil(t, tools2)

		// They should NOT be the same reference (different memory addresses)
		// This verifies that ListTools returns copies, not shared references
		if len(tools1) > 0 && len(tools2) > 0 {
			assert.NotEqual(t,
				reflect.ValueOf(tools1).Pointer(),
				reflect.ValueOf(tools2).Pointer(),
				"ListTools should return copies, not shared references")
		}

		// Modifying one should not affect the other
		delete(tools1, "test-tool")
		assert.Len(t, tools1, 0, "Modified copy should be empty")
		assert.Len(t, tools2, 1, "Original copy should be unchanged")
		assert.Contains(t, tools2, "test-tool", "Original copy should still contain the tool")

		// Server should still have the tool
		tools3 := server.ListTools()
		assert.NotNil(t, tools3)
		assert.Len(t, tools3, 1)
		assert.Contains(t, tools3, "test-tool")
	})
}

// TestMCPServer_ListResources verifies ListResources returns correct copies of registered resources.
func TestMCPServer_ListResources(t *testing.T) {
	t.Run("EmptyServer", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		resources := server.ListResources()

		assert.Nil(t, resources)
	})

	t.Run("SingleResource", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0",
			WithResourceCapabilities(false, false),
		)

		expectedResource := mcp.Resource{
			URI:         "test://resource-1",
			Name:        "Test Resource 1",
			Description: "A test resource",
			MIMEType:    "text/plain",
		}

		expectedHandler := func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			return []mcp.ResourceContents{
				mcp.TextResourceContents{
					URI:  request.Params.URI,
					Text: "test content",
				},
			}, nil
		}

		server.AddResource(expectedResource, expectedHandler)

		resources := server.ListResources()

		assert.NotNil(t, resources)
		assert.Len(t, resources, 1)

		serverResource, exists := resources["test://resource-1"]
		assert.True(t, exists)
		assert.Equal(t, expectedResource, serverResource.Resource)
		assert.NotNil(t, serverResource.Handler)
	})

	t.Run("MultipleResources", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0",
			WithResourceCapabilities(false, false),
		)

		resourceDefs := []struct {
			resource mcp.Resource
			handler  ResourceHandlerFunc
		}{
			{
				resource: mcp.Resource{URI: "test://resource-1", Name: "Resource 1"},
				handler: func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
					return nil, nil
				},
			},
			{
				resource: mcp.Resource{URI: "test://resource-2", Name: "Resource 2"},
				handler: func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
					return nil, nil
				},
			},
			{
				resource: mcp.Resource{URI: "test://resource-3", Name: "Resource 3"},
				handler: func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
					return nil, nil
				},
			},
		}

		for _, rd := range resourceDefs {
			server.AddResource(rd.resource, rd.handler)
		}

		resources := server.ListResources()

		assert.NotNil(t, resources)
		assert.Len(t, resources, 3)

		for _, expected := range resourceDefs {
			serverResource, exists := resources[expected.resource.URI]
			assert.True(t, exists, "Resource %s should exist", expected.resource.URI)
			assert.Equal(t, expected.resource, serverResource.Resource)
			assert.NotNil(t, serverResource.Handler)
		}
	})

	t.Run("AfterResourceDeletion", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0",
			WithResourceCapabilities(false, false),
		)

		server.AddResource(mcp.Resource{URI: "test://r1", Name: "R1"}, nil)
		server.AddResource(mcp.Resource{URI: "test://r2", Name: "R2"}, nil)
		server.AddResource(mcp.Resource{URI: "test://r3", Name: "R3"}, nil)

		resources := server.ListResources()
		assert.NotNil(t, resources)
		assert.Len(t, resources, 3)

		server.DeleteResources("test://r2")

		resources = server.ListResources()
		assert.NotNil(t, resources)
		assert.Len(t, resources, 2)

		_, exists := resources["test://r1"]
		assert.True(t, exists)
		_, exists = resources["test://r2"]
		assert.False(t, exists)
		_, exists = resources["test://r3"]
		assert.True(t, exists)
	})

	t.Run("SetResourcesReplacesExisting", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0",
			WithResourceCapabilities(false, false),
		)

		server.AddResource(mcp.Resource{URI: "test://old-1", Name: "Old 1"}, nil)
		server.AddResource(mcp.Resource{URI: "test://old-2", Name: "Old 2"}, nil)

		resources := server.ListResources()
		assert.Len(t, resources, 2)

		server.SetResources(
			ServerResource{
				Resource: mcp.Resource{URI: "test://new-1", Name: "New 1"},
				Handler: func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
					return nil, nil
				},
			},
			ServerResource{
				Resource: mcp.Resource{URI: "test://new-2", Name: "New 2"},
				Handler: func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
					return nil, nil
				},
			},
		)

		resources = server.ListResources()
		assert.NotNil(t, resources)
		assert.Len(t, resources, 2)

		_, exists := resources["test://old-1"]
		assert.False(t, exists)
		_, exists = resources["test://old-2"]
		assert.False(t, exists)
		_, exists = resources["test://new-1"]
		assert.True(t, exists)
		_, exists = resources["test://new-2"]
		assert.True(t, exists)
	})

	t.Run("ConcurrentAccess", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0",
			WithResourceCapabilities(false, false),
		)

		for i := range 50 {
			uri := fmt.Sprintf("test://resource-%d", i)
			server.AddResource(mcp.Resource{URI: uri, Name: uri}, nil)
		}

		numGoroutines := 100
		results := make(chan map[string]*ServerResource, numGoroutines)
		var wg sync.WaitGroup

		for i := range numGoroutines {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				resources := server.ListResources()
				results <- resources
			}(i)
		}

		wg.Wait()
		close(results)

		var allResults []map[string]*ServerResource
		for result := range results {
			allResults = append(allResults, result)
		}

		for i, result := range allResults {
			assert.NotNil(t, result, "Result %d should not be nil", i)
			assert.Equal(t, 50, len(result), "All concurrent reads should return same number of resources")
		}
	})

	t.Run("ConsistentResults", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0",
			WithResourceCapabilities(false, false),
		)

		server.AddResource(mcp.Resource{URI: "test://resource", Name: "Test Resource"}, nil)

		resources1 := server.ListResources()
		resources2 := server.ListResources()
		resources3 := server.ListResources()

		assert.NotNil(t, resources1)
		assert.NotNil(t, resources2)
		assert.NotNil(t, resources3)

		assert.Len(t, resources1, 1)
		assert.Len(t, resources2, 1)
		assert.Len(t, resources3, 1)

		assert.Contains(t, resources1, "test://resource")
		assert.Contains(t, resources2, "test://resource")
		assert.Contains(t, resources3, "test://resource")

		assert.Equal(t, resources1["test://resource"].Resource, resources2["test://resource"].Resource)
		assert.Equal(t, resources2["test://resource"].Resource, resources3["test://resource"].Resource)
	})

	t.Run("ReturnsCopiesNotReferences", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0",
			WithResourceCapabilities(false, false),
		)

		server.AddResource(mcp.Resource{URI: "test://resource", Name: "Test Resource"}, nil)

		resources1 := server.ListResources()
		resources2 := server.ListResources()

		assert.NotNil(t, resources1)
		assert.NotNil(t, resources2)

		delete(resources1, "test://resource")
		assert.Len(t, resources1, 0, "Modified copy should be empty")
		assert.Len(t, resources2, 1, "Original copy should be unchanged")
		assert.Contains(t, resources2, "test://resource")

		resources3 := server.ListResources()
		assert.NotNil(t, resources3)
		assert.Len(t, resources3, 1)
		assert.Contains(t, resources3, "test://resource")
	})
}

// TestMCPServer_ListPrompts verifies ListPrompts returns correct copies of registered prompts.
func TestMCPServer_ListPrompts(t *testing.T) {
	t.Run("EmptyServer", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		prompts := server.ListPrompts()

		assert.Nil(t, prompts)
	})

	t.Run("SinglePrompt", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0",
			WithPromptCapabilities(false),
		)

		expectedPrompt := mcp.Prompt{
			Name:        "test-prompt",
			Description: "A test prompt",
			Arguments: []mcp.PromptArgument{
				{
					Name:        "arg1",
					Description: "First argument",
					Required:    true,
				},
			},
		}

		expectedHandler := func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return &mcp.GetPromptResult{
				Description: "test result",
				Messages: []mcp.PromptMessage{
					{
						Role:    mcp.RoleUser,
						Content: mcp.TextContent{Type: "text", Text: "test"},
					},
				},
			}, nil
		}

		server.AddPrompt(expectedPrompt, expectedHandler)

		prompts := server.ListPrompts()

		assert.NotNil(t, prompts)
		assert.Len(t, prompts, 1)

		serverPrompt, exists := prompts["test-prompt"]
		assert.True(t, exists)
		assert.Equal(t, expectedPrompt, serverPrompt.Prompt)
		assert.NotNil(t, serverPrompt.Handler)
	})

	t.Run("MultiplePrompts", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0",
			WithPromptCapabilities(false),
		)

		promptDefs := []struct {
			prompt  mcp.Prompt
			handler PromptHandlerFunc
		}{
			{
				prompt: mcp.Prompt{Name: "prompt-1", Description: "First prompt"},
				handler: func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
					return &mcp.GetPromptResult{}, nil
				},
			},
			{
				prompt: mcp.Prompt{Name: "prompt-2", Description: "Second prompt"},
				handler: func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
					return &mcp.GetPromptResult{}, nil
				},
			},
			{
				prompt: mcp.Prompt{Name: "prompt-3", Description: "Third prompt"},
				handler: func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
					return &mcp.GetPromptResult{}, nil
				},
			},
		}

		for _, pd := range promptDefs {
			server.AddPrompt(pd.prompt, pd.handler)
		}

		prompts := server.ListPrompts()

		assert.NotNil(t, prompts)
		assert.Len(t, prompts, 3)

		for _, expected := range promptDefs {
			serverPrompt, exists := prompts[expected.prompt.Name]
			assert.True(t, exists, "Prompt %s should exist", expected.prompt.Name)
			assert.Equal(t, expected.prompt, serverPrompt.Prompt)
			assert.NotNil(t, serverPrompt.Handler)
		}
	})

	t.Run("AfterPromptDeletion", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0",
			WithPromptCapabilities(false),
		)

		server.AddPrompt(mcp.Prompt{Name: "p1", Description: "P1"}, nil)
		server.AddPrompt(mcp.Prompt{Name: "p2", Description: "P2"}, nil)
		server.AddPrompt(mcp.Prompt{Name: "p3", Description: "P3"}, nil)

		prompts := server.ListPrompts()
		assert.NotNil(t, prompts)
		assert.Len(t, prompts, 3)

		server.DeletePrompts("p2")

		prompts = server.ListPrompts()
		assert.NotNil(t, prompts)
		assert.Len(t, prompts, 2)

		_, exists := prompts["p1"]
		assert.True(t, exists)
		_, exists = prompts["p2"]
		assert.False(t, exists)
		_, exists = prompts["p3"]
		assert.True(t, exists)
	})

	t.Run("SetPromptsReplacesExisting", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0",
			WithPromptCapabilities(false),
		)

		server.AddPrompt(mcp.Prompt{Name: "old-1", Description: "Old 1"}, nil)
		server.AddPrompt(mcp.Prompt{Name: "old-2", Description: "Old 2"}, nil)

		prompts := server.ListPrompts()
		assert.Len(t, prompts, 2)

		server.SetPrompts(
			ServerPrompt{
				Prompt: mcp.Prompt{Name: "new-1", Description: "New 1"},
				Handler: func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
					return &mcp.GetPromptResult{}, nil
				},
			},
			ServerPrompt{
				Prompt: mcp.Prompt{Name: "new-2", Description: "New 2"},
				Handler: func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
					return &mcp.GetPromptResult{}, nil
				},
			},
		)

		prompts = server.ListPrompts()
		assert.NotNil(t, prompts)
		assert.Len(t, prompts, 2)

		_, exists := prompts["old-1"]
		assert.False(t, exists)
		_, exists = prompts["old-2"]
		assert.False(t, exists)
		_, exists = prompts["new-1"]
		assert.True(t, exists)
		_, exists = prompts["new-2"]
		assert.True(t, exists)
	})

	t.Run("ConcurrentAccess", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0",
			WithPromptCapabilities(false),
		)

		for i := range 50 {
			name := fmt.Sprintf("prompt-%d", i)
			server.AddPrompt(mcp.Prompt{Name: name, Description: name}, nil)
		}

		numGoroutines := 100
		results := make(chan map[string]*ServerPrompt, numGoroutines)
		var wg sync.WaitGroup

		for i := range numGoroutines {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				prompts := server.ListPrompts()
				results <- prompts
			}(i)
		}

		wg.Wait()
		close(results)

		var allResults []map[string]*ServerPrompt
		for result := range results {
			allResults = append(allResults, result)
		}

		for i, result := range allResults {
			assert.NotNil(t, result, "Result %d should not be nil", i)
			assert.Equal(t, 50, len(result), "All concurrent reads should return same number of prompts")
		}
	})

	t.Run("ConsistentResults", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0",
			WithPromptCapabilities(false),
		)

		server.AddPrompt(mcp.Prompt{Name: "test-prompt", Description: "Test Prompt"}, nil)

		prompts1 := server.ListPrompts()
		prompts2 := server.ListPrompts()
		prompts3 := server.ListPrompts()

		assert.NotNil(t, prompts1)
		assert.NotNil(t, prompts2)
		assert.NotNil(t, prompts3)

		assert.Len(t, prompts1, 1)
		assert.Len(t, prompts2, 1)
		assert.Len(t, prompts3, 1)

		assert.Contains(t, prompts1, "test-prompt")
		assert.Contains(t, prompts2, "test-prompt")
		assert.Contains(t, prompts3, "test-prompt")

		assert.Equal(t, prompts1["test-prompt"].Prompt, prompts2["test-prompt"].Prompt)
		assert.Equal(t, prompts2["test-prompt"].Prompt, prompts3["test-prompt"].Prompt)
	})

	t.Run("ReturnsCopiesNotReferences", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0",
			WithPromptCapabilities(false),
		)

		server.AddPrompt(mcp.Prompt{Name: "test-prompt", Description: "Test Prompt"}, nil)

		prompts1 := server.ListPrompts()
		prompts2 := server.ListPrompts()

		assert.NotNil(t, prompts1)
		assert.NotNil(t, prompts2)

		delete(prompts1, "test-prompt")
		assert.Len(t, prompts1, 0, "Modified copy should be empty")
		assert.Len(t, prompts2, 1, "Original copy should be unchanged")
		assert.Contains(t, prompts2, "test-prompt")

		prompts3 := server.ListPrompts()
		assert.NotNil(t, prompts3)
		assert.Len(t, prompts3, 1)
		assert.Contains(t, prompts3, "test-prompt")
	})
}

func TestMCPServer_HandleListTools_IncludesTaskTools(t *testing.T) {
	t.Run("list includes both regular and task tools", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Add regular tools
		regularTool := mcp.Tool{
			Name:        "regular-tool",
			Description: "A regular tool",
			InputSchema: mcp.ToolInputSchema{Type: "object"},
		}
		server.AddTool(regularTool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{
				Content: []mcp.Content{mcp.TextContent{Type: "text", Text: "regular"}},
			}, nil
		})

		// Add task tool using AddTaskTool
		server.AddTaskTool(mcp.Tool{
			Name:        "task-tool",
			Description: "A task-augmented tool",
			InputSchema: mcp.ToolInputSchema{Type: "object"},
			Execution: &mcp.ToolExecution{
				TaskSupport: mcp.TaskSupportRequired,
			},
		}, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			return &mcp.CreateTaskResult{
				Task: mcp.Task{
					TaskId: "task-1",
					Status: mcp.TaskStatusWorking,
				},
			}, nil
		})

		// Create a list tools request
		request := mcp.ListToolsRequest{}

		// Call handleListTools
		result, err := server.handleListTools(t.Context(), 1, request)

		// Verify both tools are included
		require.Nil(t, err)
		require.NotNil(t, result)
		assert.Len(t, result.Tools, 2)

		// Verify tools are sorted by name
		assert.Equal(t, "regular-tool", result.Tools[0].Name)
		assert.Equal(t, "task-tool", result.Tools[1].Name)

		// Verify task tool has execution metadata
		assert.NotNil(t, result.Tools[1].Execution)
		assert.Equal(t, mcp.TaskSupportRequired, result.Tools[1].Execution.TaskSupport)
	})

	t.Run("list with only task tools", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Add only task tools using AddTaskTools
		server.AddTaskTools(
			ServerTaskTool{
				Tool: mcp.Tool{
					Name:        "task-tool-1",
					Description: "First task tool",
					InputSchema: mcp.ToolInputSchema{Type: "object"},
					Execution: &mcp.ToolExecution{
						TaskSupport: mcp.TaskSupportRequired,
					},
				},
				Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
					return &mcp.CreateTaskResult{
						Task: mcp.Task{
							TaskId: "task-1",
							Status: mcp.TaskStatusWorking,
						},
					}, nil
				},
			},
			ServerTaskTool{
				Tool: mcp.Tool{
					Name:        "task-tool-2",
					Description: "Second task tool",
					InputSchema: mcp.ToolInputSchema{Type: "object"},
					Execution: &mcp.ToolExecution{
						TaskSupport: mcp.TaskSupportOptional,
					},
				},
				Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
					return &mcp.CreateTaskResult{
						Task: mcp.Task{
							TaskId: "task-2",
							Status: mcp.TaskStatusWorking,
						},
					}, nil
				},
			},
		)

		// Create a list tools request
		request := mcp.ListToolsRequest{}

		// Call handleListTools
		result, err := server.handleListTools(t.Context(), 1, request)

		// Verify both task tools are included
		require.Nil(t, err)
		require.NotNil(t, result)
		assert.Len(t, result.Tools, 2)

		// Verify correct ordering
		assert.Equal(t, "task-tool-1", result.Tools[0].Name)
		assert.Equal(t, "task-tool-2", result.Tools[1].Name)
	})

	t.Run("empty list when no tools", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Create a list tools request
		request := mcp.ListToolsRequest{}

		// Call handleListTools
		result, err := server.handleListTools(t.Context(), 1, request)

		// Verify empty list
		require.Nil(t, err)
		require.NotNil(t, result)
		assert.Len(t, result.Tools, 0)
	})

	t.Run("sorted alphabetically with mixed tools", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Add tools in non-alphabetical order
		server.AddTool(mcp.Tool{
			Name:        "zebra-tool",
			Description: "Last alphabetically",
			InputSchema: mcp.ToolInputSchema{Type: "object"},
		}, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		})

		server.AddTaskTool(mcp.Tool{
			Name:        "alpha-task",
			Description: "First alphabetically",
			InputSchema: mcp.ToolInputSchema{Type: "object"},
			Execution: &mcp.ToolExecution{
				TaskSupport: mcp.TaskSupportRequired,
			},
		}, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			return &mcp.CreateTaskResult{
				Task: mcp.Task{
					TaskId: "task-alpha",
					Status: mcp.TaskStatusWorking,
				},
			}, nil
		})

		server.AddTool(mcp.Tool{
			Name:        "middle-tool",
			Description: "Middle alphabetically",
			InputSchema: mcp.ToolInputSchema{Type: "object"},
		}, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		})

		// Create a list tools request
		request := mcp.ListToolsRequest{}

		// Call handleListTools
		result, err := server.handleListTools(t.Context(), 1, request)

		// Verify correct alphabetical ordering
		require.Nil(t, err)
		require.NotNil(t, result)
		assert.Len(t, result.Tools, 3)
		assert.Equal(t, "alpha-task", result.Tools[0].Name)
		assert.Equal(t, "middle-tool", result.Tools[1].Name)
		assert.Equal(t, "zebra-tool", result.Tools[2].Name)
	})
}

func TestMCPServer_AddTaskTool(t *testing.T) {
	t.Run("add single task tool", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Create a task tool
		tool := mcp.Tool{
			Name:        "async-tool",
			Description: "A task-augmented tool",
			InputSchema: mcp.ToolInputSchema{Type: "object"},
			Execution: &mcp.ToolExecution{
				TaskSupport: mcp.TaskSupportRequired,
			},
		}

		handler := func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			return &mcp.CreateTaskResult{
				Task: mcp.Task{
					TaskId: "test-task",
					Status: mcp.TaskStatusWorking,
				},
			}, nil
		}

		// Add the task tool using AddTaskTool
		server.AddTaskTool(tool, handler)

		// Verify the tool is registered
		server.toolsMu.RLock()
		registeredTool, exists := server.taskTools["async-tool"]
		server.toolsMu.RUnlock()

		assert.True(t, exists)
		assert.Equal(t, "async-tool", registeredTool.Tool.Name)
		assert.Equal(t, "A task-augmented tool", registeredTool.Tool.Description)
		assert.NotNil(t, registeredTool.Tool.Execution)
		assert.Equal(t, mcp.TaskSupportRequired, registeredTool.Tool.Execution.TaskSupport)
		assert.NotNil(t, registeredTool.Handler)
	})

	t.Run("add multiple task tools", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Create task tools
		tool1 := ServerTaskTool{
			Tool: mcp.Tool{
				Name:        "task-tool-1",
				Description: "First task tool",
				InputSchema: mcp.ToolInputSchema{Type: "object"},
				Execution: &mcp.ToolExecution{
					TaskSupport: mcp.TaskSupportRequired,
				},
			},
			Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
				return &mcp.CreateTaskResult{}, nil
			},
		}

		tool2 := ServerTaskTool{
			Tool: mcp.Tool{
				Name:        "task-tool-2",
				Description: "Second task tool",
				InputSchema: mcp.ToolInputSchema{Type: "object"},
				Execution: &mcp.ToolExecution{
					TaskSupport: mcp.TaskSupportOptional,
				},
			},
			Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
				return &mcp.CreateTaskResult{}, nil
			},
		}

		// Add multiple task tools using AddTaskTools
		server.AddTaskTools(tool1, tool2)

		// Verify both tools are registered
		server.toolsMu.RLock()
		registeredTool1, exists1 := server.taskTools["task-tool-1"]
		registeredTool2, exists2 := server.taskTools["task-tool-2"]
		totalCount := len(server.taskTools)
		server.toolsMu.RUnlock()

		assert.True(t, exists1)
		assert.True(t, exists2)
		assert.Equal(t, 2, totalCount)
		assert.Equal(t, "task-tool-1", registeredTool1.Tool.Name)
		assert.Equal(t, "task-tool-2", registeredTool2.Tool.Name)
	})

	t.Run("task tools appear in list_tools", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Add a task tool
		server.AddTaskTool(
			mcp.Tool{
				Name:        "my-async-tool",
				Description: "Async operation",
				InputSchema: mcp.ToolInputSchema{Type: "object"},
				Execution: &mcp.ToolExecution{
					TaskSupport: mcp.TaskSupportRequired,
				},
			},
			func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
				return &mcp.CreateTaskResult{}, nil
			},
		)

		// List tools
		result, err := server.handleListTools(t.Context(), 1, mcp.ListToolsRequest{})

		// Verify the task tool appears in the list
		require.Nil(t, err)
		require.NotNil(t, result)
		assert.Len(t, result.Tools, 1)
		assert.Equal(t, "my-async-tool", result.Tools[0].Name)
		assert.NotNil(t, result.Tools[0].Execution)
		assert.Equal(t, mcp.TaskSupportRequired, result.Tools[0].Execution.TaskSupport)
	})

	t.Run("implicit tool capabilities registration", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Capabilities should be nil initially
		server.capabilitiesMu.RLock()
		initialTools := server.capabilities.tools
		server.capabilitiesMu.RUnlock()
		assert.Nil(t, initialTools)

		// Add a task tool
		server.AddTaskTool(
			mcp.Tool{
				Name:        "test-tool",
				Description: "Test tool",
				InputSchema: mcp.ToolInputSchema{Type: "object"},
				Execution: &mcp.ToolExecution{
					TaskSupport: mcp.TaskSupportRequired,
				},
			},
			func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
				return &mcp.CreateTaskResult{}, nil
			},
		)

		// Tool capabilities should now be registered with listChanged=true
		server.capabilitiesMu.RLock()
		toolsCapabilities := server.capabilities.tools
		server.capabilitiesMu.RUnlock()

		assert.NotNil(t, toolsCapabilities)
		assert.True(t, toolsCapabilities.listChanged)
	})
}

func TestMCPServer_ToolNameCollisionValidation(t *testing.T) {
	t.Run("panic when adding regular tool with same name as task tool", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// First, add a task tool
		taskTool := mcp.Tool{
			Name:        "duplicate-name",
			Description: "Task tool",
			Execution: &mcp.ToolExecution{
				TaskSupport: mcp.TaskSupportRequired,
			},
		}
		server.AddTaskTool(taskTool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			return &mcp.CreateTaskResult{}, nil
		})

		// Attempt to add a regular tool with the same name
		regularTool := mcp.Tool{
			Name:        "duplicate-name",
			Description: "Regular tool",
		}

		// Should panic
		assert.Panics(t, func() {
			server.AddTool(regularTool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{}, nil
			})
		}, "Expected panic when adding regular tool with same name as task tool")

		// Verify only the task tool exists
		server.toolsMu.RLock()
		_, taskExists := server.taskTools["duplicate-name"]
		_, regularExists := server.tools["duplicate-name"]
		server.toolsMu.RUnlock()

		assert.True(t, taskExists, "Task tool should still exist")
		assert.False(t, regularExists, "Regular tool should not have been added")
	})

	t.Run("panic when adding task tool with same name as regular tool", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// First, add a regular tool
		regularTool := mcp.Tool{
			Name:        "duplicate-name",
			Description: "Regular tool",
		}
		server.AddTool(regularTool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		})

		// Attempt to add a task tool with the same name
		taskTool := mcp.Tool{
			Name:        "duplicate-name",
			Description: "Task tool",
			Execution: &mcp.ToolExecution{
				TaskSupport: mcp.TaskSupportRequired,
			},
		}

		// Should panic
		assert.Panics(t, func() {
			server.AddTaskTool(taskTool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
				return &mcp.CreateTaskResult{}, nil
			})
		}, "Expected panic when adding task tool with same name as regular tool")

		// Verify only the regular tool exists
		server.toolsMu.RLock()
		_, regularExists := server.tools["duplicate-name"]
		_, taskExists := server.taskTools["duplicate-name"]
		server.toolsMu.RUnlock()

		assert.True(t, regularExists, "Regular tool should still exist")
		assert.False(t, taskExists, "Task tool should not have been added")
	})

	t.Run("panic when adding multiple tools with collision via AddTools", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Add a task tool first
		server.AddTaskTool(
			mcp.Tool{Name: "collision-tool", Description: "Task tool"},
			func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
				return &mcp.CreateTaskResult{}, nil
			},
		)

		// Attempt to add multiple regular tools, one with collision
		tools := []ServerTool{
			{
				Tool: mcp.Tool{Name: "ok-tool", Description: "No collision"},
				Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{}, nil
				},
			},
			{
				Tool: mcp.Tool{Name: "collision-tool", Description: "Colliding tool"},
				Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return &mcp.CallToolResult{}, nil
				},
			},
		}

		// Should panic
		assert.Panics(t, func() {
			server.AddTools(tools...)
		}, "Expected panic when adding tools with collision")
	})

	t.Run("panic when adding multiple task tools with collision via AddTaskTools", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Add a regular tool first
		server.AddTool(
			mcp.Tool{Name: "collision-tool", Description: "Regular tool"},
			func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{}, nil
			},
		)

		// Attempt to add multiple task tools, one with collision
		taskTools := []ServerTaskTool{
			{
				Tool: mcp.Tool{
					Name:        "ok-task-tool",
					Description: "No collision",
					Execution:   &mcp.ToolExecution{TaskSupport: mcp.TaskSupportRequired},
				},
				Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
					return &mcp.CreateTaskResult{}, nil
				},
			},
			{
				Tool: mcp.Tool{
					Name:        "collision-tool",
					Description: "Colliding task tool",
					Execution:   &mcp.ToolExecution{TaskSupport: mcp.TaskSupportRequired},
				},
				Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
					return &mcp.CreateTaskResult{}, nil
				},
			},
		}

		// Should panic
		assert.Panics(t, func() {
			server.AddTaskTools(taskTools...)
		}, "Expected panic when adding task tools with collision")
	})

	t.Run("no collision when tools have different names", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")

		// Add a regular tool
		server.AddTool(
			mcp.Tool{Name: "regular-tool", Description: "Regular tool"},
			func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{}, nil
			},
		)

		// Add a task tool with different name - should not panic
		assert.NotPanics(t, func() {
			server.AddTaskTool(
				mcp.Tool{
					Name:        "task-tool",
					Description: "Task tool",
					Execution:   &mcp.ToolExecution{TaskSupport: mcp.TaskSupportRequired},
				},
				func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
					return &mcp.CreateTaskResult{}, nil
				},
			)
		}, "Should not panic when tools have different names")

		// Verify both tools exist
		server.toolsMu.RLock()
		_, regularExists := server.tools["regular-tool"]
		_, taskExists := server.taskTools["task-tool"]
		server.toolsMu.RUnlock()

		assert.True(t, regularExists)
		assert.True(t, taskExists)
	})
}

type promptCompletionProviderFunc func(ctx context.Context, promptName string, argument mcp.CompleteArgument, context mcp.CompleteContext) (*mcp.Completion, error)

func (fn promptCompletionProviderFunc) CompletePromptArgument(ctx context.Context, promptName string, argument mcp.CompleteArgument, context mcp.CompleteContext) (*mcp.Completion, error) {
	return fn(ctx, promptName, argument, context)
}

type resourceCompletionProviderFunc func(ctx context.Context, uri string, argument mcp.CompleteArgument, context mcp.CompleteContext) (*mcp.Completion, error)

func (fn resourceCompletionProviderFunc) CompleteResourceArgument(ctx context.Context, uri string, argument mcp.CompleteArgument, context mcp.CompleteContext) (*mcp.Completion, error) {
	return fn(ctx, uri, argument, context)
}

func TestMCPServer_Complete(t *testing.T) {
	t.Run("Capability not enabled", func(t *testing.T) {
		message := `{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "completion/complete",
			"params": {
				"ref": {
					"type": "ref/prompt",
					"name": "code_review"
				},
				"argument": {
					"name": "language",
					"value": "py"
				}
			}
		}`

		server := NewMCPServer("test-server", "1.0.0")
		response := server.HandleMessage(t.Context(), []byte(message))
		assert.Equal(t, mcp.JSONRPCError{
			JSONRPC: mcp.JSONRPC_VERSION,
			ID:      mcp.NewRequestId(float64(1)),
			Error:   mcp.NewJSONRPCErrorDetails(mcp.METHOD_NOT_FOUND, "completions not supported", nil),
		}, response)
	})

	t.Run("Invalid ref type", func(t *testing.T) {
		invalidRefTypeMessage := `{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "completion/complete",
			"params": {
				"ref": {
					"type": "ref/invalid",
					"name": "unknown"
				},
				"argument": {
					"name": "language",
					"value": "py"
				}
			}
		}`

		server := NewMCPServer("test-server", "1.0.0", WithCompletions())
		response := server.HandleMessage(t.Context(), []byte(invalidRefTypeMessage))
		assert.Equal(t, mcp.JSONRPCError{
			JSONRPC: mcp.JSONRPC_VERSION,
			ID:      mcp.NewRequestId(float64(1)),
			Error:   mcp.NewJSONRPCErrorDetails(mcp.INVALID_REQUEST, "unparsable completion/complete request: unknown reference type: ref/invalid", nil),
		}, response)
	})

	t.Run("Default completion providers", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0",
			WithCompletions(),
		)

		t.Run("Prompt reference", func(t *testing.T) {
			promptMessage := `{
				"jsonrpc": "2.0",
				"id": 1,
				"method": "completion/complete",
				"params": {
					"ref": {
						"type": "ref/prompt",
						"name": "code_review"
					},
					"argument": {
						"name": "language",
						"value": "py"
					}
				}
			}`
			response := server.HandleMessage(t.Context(), []byte(promptMessage))
			assert.Equal(t, mcp.JSONRPCResponse{
				JSONRPC: mcp.JSONRPC_VERSION,
				ID:      mcp.NewRequestId(float64(1)),
				Result: mcp.CompleteResult{
					Completion: mcp.Completion{
						Values: []string{},
					},
				},
			}, response)
		})

		t.Run("Resource reference", func(t *testing.T) {
			resourceMessage := `{
				"jsonrpc": "2.0",
				"id": 1,
				"method": "completion/complete",
				"params": {
					"ref": {
						"type": "ref/resource",
						"uri": "language://{language}/code_review"
					},
					"argument": {
						"name": "language",
						"value": "ja"
					}
				}
			}`
			response := server.HandleMessage(t.Context(), []byte(resourceMessage))
			assert.Equal(t, mcp.JSONRPCResponse{
				JSONRPC: mcp.JSONRPC_VERSION,
				ID:      mcp.NewRequestId(float64(1)),
				Result: mcp.CompleteResult{
					Completion: mcp.Completion{
						Values: []string{},
					},
				},
			}, response)
		})
	})

	t.Run("Custom completion providers", func(t *testing.T) {
		t.Run("Prompt reference", func(t *testing.T) {
			message := `{
				"jsonrpc": "2.0",
				"id": 1,
				"method": "completion/complete",
				"params": {
					"ref": {
						"type": "ref/prompt",
						"name": "code_review"
					},
					"argument": {
						"name": "language",
						"value": "py"
					}
				}
			}`
			server := NewMCPServer("test-server", "1.0.0",
				WithCompletions(),
				WithPromptCompletionProvider(
					promptCompletionProviderFunc(func(
						ctx context.Context,
						promptName string,
						argument mcp.CompleteArgument,
						context mcp.CompleteContext,
					) (*mcp.Completion, error) {
						assert.Equal(t, "code_review", promptName)
						assert.Equal(t, "py", argument.Value)
						return &mcp.Completion{
							Values: []string{"python", "pytorch", "pyside"},
						}, nil
					}),
				),
			)
			response := server.HandleMessage(t.Context(), []byte(message))
			assert.Equal(t, mcp.JSONRPCResponse{
				JSONRPC: mcp.JSONRPC_VERSION,
				ID:      mcp.NewRequestId(float64(1)),
				Result: mcp.CompleteResult{
					Completion: mcp.Completion{
						Values: []string{"python", "pytorch", "pyside"},
					},
				},
			}, response)
		})

		t.Run("Resource reference", func(t *testing.T) {
			message := `{
				"jsonrpc": "2.0",
				"id": 1,
				"method": "completion/complete",
				"params": {
					"ref": {
						"type": "ref/resource",
						"uri": "action://{language}/{ide}/code_review"
					},
					"argument": {
						"name": "ide",
						"value": "c"
					},
					"context": {
						"arguments": {
							"language": "javascript"
						}
					}
				}
			}`
			server := NewMCPServer("test-server", "1.0.0",
				WithCompletions(),
				WithResourceCompletionProvider(
					resourceCompletionProviderFunc(func(
						ctx context.Context,
						uri string,
						argument mcp.CompleteArgument,
						context mcp.CompleteContext,
					) (*mcp.Completion, error) {
						assert.Equal(t, "action://{language}/{ide}/code_review", uri)
						assert.Equal(t, "c", argument.Value)
						assert.Equal(t, map[string]string{
							"language": "javascript",
						}, context.Arguments)
						return &mcp.Completion{
							Values:  []string{"cursor", "code"},
							Total:   10,
							HasMore: true,
						}, nil
					}),
				),
			)
			response := server.HandleMessage(t.Context(), []byte(message))
			assert.Equal(t, mcp.JSONRPCResponse{
				JSONRPC: mcp.JSONRPC_VERSION,
				ID:      mcp.NewRequestId(float64(1)),
				Result: mcp.CompleteResult{
					Completion: mcp.Completion{
						Values:  []string{"cursor", "code"},
						Total:   10,
						HasMore: true,
					},
				},
			}, response)
		})

		t.Run("Completion value limit", func(t *testing.T) {
			values := make([]string, 150)
			for i := range values {
				values[i] = fmt.Sprintf("value-%d", i)
			}
			message := `{
				"jsonrpc": "2.0",
				"id": 1,
				"method": "completion/complete",
				"params": {
					"ref": {"type": "ref/prompt", "name": "code_review"},
					"argument": {"name": "language", "value": ""}
				}
			}`
			tests := []struct {
				name        string
				valueCount  int
				total       int
				wantTotal   int
				wantHasMore bool
			}{
				{name: "exactly 100 values", valueCount: 100},
				{name: "101 values without total", valueCount: 101, wantTotal: 101, wantHasMore: true},
				{name: "150 values without total", valueCount: 150, wantTotal: 150, wantHasMore: true},
				{name: "preserves larger reported total", valueCount: 150, total: 500, wantTotal: 500, wantHasMore: true},
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					server := NewMCPServer("test-server", "1.0.0",
						WithCompletions(),
						WithPromptCompletionProvider(
							promptCompletionProviderFunc(func(
								context.Context, string, mcp.CompleteArgument, mcp.CompleteContext,
							) (*mcp.Completion, error) {
								return &mcp.Completion{Values: values[:tt.valueCount], Total: tt.total}, nil
							}),
						),
					)
					response := server.HandleMessage(t.Context(), []byte(message))
					assert.Equal(t, mcp.JSONRPCResponse{
						JSONRPC: mcp.JSONRPC_VERSION,
						ID:      mcp.NewRequestId(float64(1)),
						Result: mcp.CompleteResult{
							Completion: mcp.Completion{
								Values:  values[:100],
								Total:   tt.wantTotal,
								HasMore: tt.wantHasMore,
							},
						},
					}, response)
				})
			}
		})
	})
}

func TestMCPServer_TaskSupportValidation(t *testing.T) {
	t.Run("tool with TaskSupportRequired fails without task param", func(t *testing.T) {
		server := NewMCPServer("test", "1.0.0")

		// Add a tool with TaskSupportRequired
		tool := mcp.NewTool("required_task_tool",
			mcp.WithDescription("A tool that requires task augmentation"),
			mcp.WithTaskSupport(mcp.TaskSupportRequired),
		)
		server.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("success"), nil
		})

		// Try to call the tool without task param
		response := server.HandleMessage(t.Context(), []byte(`{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "tools/call",
			"params": {
				"name": "required_task_tool"
			}
		}`))

		// Should return an error
		errorResp, ok := response.(mcp.JSONRPCError)
		require.True(t, ok, "Expected JSONRPCError response, got: %T", response)
		assert.Equal(t, mcp.METHOD_NOT_FOUND, errorResp.Error.Code)
		assert.Contains(t, errorResp.Error.Message, "requires task augmentation")
	})

	t.Run("tool with TaskSupportRequired succeeds with task param", func(t *testing.T) {
		server := NewMCPServer("test", "1.0.0")

		// Add a tool with TaskSupportRequired
		tool := mcp.NewTool("required_task_tool",
			mcp.WithDescription("A tool that requires task augmentation"),
			mcp.WithTaskSupport(mcp.TaskSupportRequired),
		)
		server.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("success"), nil
		})

		// Create request with task param
		response := server.HandleMessage(t.Context(), []byte(`{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "tools/call",
			"params": {
				"name": "required_task_tool",
				"task": {
					"ttl": 3600
				}
			}
		}`))

		// Should return CreateTaskResult with task as direct field (spec-compliant)
		successResp, ok := response.(mcp.JSONRPCResponse)
		require.True(t, ok, "Expected JSONRPCResponse, got: %T", response)

		result, ok := successResp.Result.(*mcp.CreateTaskResult)
		require.True(t, ok, "Expected *mcp.CreateTaskResult, got: %T", successResp.Result)

		// Verify task was created with correct structure
		require.NotNil(t, result.Task, "Task field should not be nil")
		assert.NotEmpty(t, result.Task.TaskId)
	})

	t.Run("tool with TaskSupportOptional works without task param", func(t *testing.T) {
		server := NewMCPServer("test", "1.0.0")

		// Add a tool with TaskSupportOptional
		tool := mcp.NewTool("optional_task_tool",
			mcp.WithDescription("A tool with optional task augmentation"),
			mcp.WithTaskSupport(mcp.TaskSupportOptional),
		)
		server.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("success"), nil
		})

		// Call without task param
		response := server.HandleMessage(t.Context(), []byte(`{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "tools/call",
			"params": {
				"name": "optional_task_tool"
			}
		}`))

		// Should succeed
		resp, ok := response.(mcp.JSONRPCResponse)
		require.True(t, ok, "Expected JSONRPCResponse, got: %T", response)
		result, ok := resp.Result.(*mcp.CallToolResult)
		require.True(t, ok, "Expected CallToolResult, got: %T", resp.Result)
		assert.Len(t, result.Content, 1)
	})

	t.Run("tool with TaskSupportOptional works with task param", func(t *testing.T) {
		server := NewMCPServer("test", "1.0.0")

		// Add a tool with TaskSupportOptional
		tool := mcp.NewTool("optional_task_tool",
			mcp.WithDescription("A tool with optional task augmentation"),
			mcp.WithTaskSupport(mcp.TaskSupportOptional),
		)
		server.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("success"), nil
		})

		// Call with task param
		response := server.HandleMessage(t.Context(), []byte(`{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "tools/call",
			"params": {
				"name": "optional_task_tool",
				"task": {
					"ttl": 3600
				}
			}
		}`))

		// Should return CreateTaskResult with task as direct field (spec-compliant)
		successResp, ok := response.(mcp.JSONRPCResponse)
		require.True(t, ok, "Expected JSONRPCResponse, got: %T", response)

		result, ok := successResp.Result.(*mcp.CreateTaskResult)
		require.True(t, ok, "Expected *mcp.CreateTaskResult, got: %T", successResp.Result)

		// Verify task was created with correct structure
		require.NotNil(t, result.Task, "Task field should not be nil")
		assert.NotEmpty(t, result.Task.TaskId)
	})

	t.Run("tool with TaskSupportForbidden works without task param", func(t *testing.T) {
		server := NewMCPServer("test", "1.0.0")

		// Add a regular tool (default TaskSupportForbidden)
		tool := mcp.NewTool("regular_tool",
			mcp.WithDescription("A regular tool"),
		)
		server.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("success"), nil
		})

		// Call without task param
		response := server.HandleMessage(t.Context(), []byte(`{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "tools/call",
			"params": {
				"name": "regular_tool"
			}
		}`))

		// Should succeed
		resp, ok := response.(mcp.JSONRPCResponse)
		require.True(t, ok, "Expected JSONRPCResponse, got: %T", response)
		result, ok := resp.Result.(*mcp.CallToolResult)
		require.True(t, ok, "Expected CallToolResult, got: %T", resp.Result)
		assert.Len(t, result.Content, 1)
	})

	t.Run("tool with TaskSupportForbidden works with task param", func(t *testing.T) {
		server := NewMCPServer("test", "1.0.0")

		// Add a regular tool (default TaskSupportForbidden)
		tool := mcp.NewTool("regular_tool",
			mcp.WithDescription("A regular tool"),
		)
		server.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("success"), nil
		})

		// Call with task param (should still work, just ignores the task param for now)
		response := server.HandleMessage(t.Context(), []byte(`{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "tools/call",
			"params": {
				"name": "regular_tool",
				"task": {
					"ttl": 3600
				}
			}
		}`))

		// Should succeed (for now - task param is just ignored)
		_, ok := response.(mcp.JSONRPCResponse)
		require.True(t, ok, "Expected JSONRPCResponse, got: %T", response)
	})

	t.Run("tool without Execution field works normally", func(t *testing.T) {
		server := NewMCPServer("test", "1.0.0")

		// Add a tool without any task support configuration
		tool := mcp.NewTool("simple_tool",
			mcp.WithDescription("A simple tool"),
		)
		server.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("success"), nil
		})

		// Call without task param
		response := server.HandleMessage(t.Context(), []byte(`{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "tools/call",
			"params": {
				"name": "simple_tool"
			}
		}`))

		// Should succeed
		resp, ok := response.(mcp.JSONRPCResponse)
		require.True(t, ok, "Expected JSONRPCResponse, got: %T", response)
		result, ok := resp.Result.(*mcp.CallToolResult)
		require.True(t, ok, "Expected CallToolResult, got: %T", resp.Result)
		assert.Len(t, result.Content, 1)
	})
}

func TestMCPServer_HybridModeDetection(t *testing.T) {
	t.Run("TaskSupportOptional without task param executes synchronously", func(t *testing.T) {
		server := NewMCPServer("test", "1.0.0")

		// Add a tool with TaskSupportOptional
		tool := mcp.NewTool("hybrid_tool",
			mcp.WithDescription("A tool with optional task augmentation"),
			mcp.WithTaskSupport(mcp.TaskSupportOptional),
		)
		server.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("sync result"), nil
		})

		// Call without task param - should execute synchronously
		response := server.HandleMessage(t.Context(), []byte(`{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "tools/call",
			"params": {
				"name": "hybrid_tool"
			}
		}`))

		// Should succeed with immediate CallToolResult
		resp, ok := response.(mcp.JSONRPCResponse)
		require.True(t, ok, "Expected JSONRPCResponse, got: %T", response)
		result, ok := resp.Result.(*mcp.CallToolResult)
		require.True(t, ok, "Expected *CallToolResult for sync execution, got: %T", resp.Result)
		assert.Len(t, result.Content, 1)
		textContent, ok := result.Content[0].(mcp.TextContent)
		require.True(t, ok)
		assert.Equal(t, "sync result", textContent.Text)
	})

	t.Run("TaskSupportOptional with task param routes to task execution", func(t *testing.T) {
		server := NewMCPServer("test", "1.0.0")

		// Add a tool with TaskSupportOptional
		tool := mcp.NewTool("hybrid_tool",
			mcp.WithDescription("A tool with optional task augmentation"),
			mcp.WithTaskSupport(mcp.TaskSupportOptional),
		)
		server.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("should not see this"), nil
		})

		// Call with task param - should execute as task
		response := server.HandleMessage(t.Context(), []byte(`{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "tools/call",
			"params": {
				"name": "hybrid_tool",
				"task": {
					"ttl": 3600
				}
			}
		}`))

		// Should return CreateTaskResult with task as direct field (spec-compliant)
		successResp, ok := response.(mcp.JSONRPCResponse)
		require.True(t, ok, "Expected JSONRPCResponse, got: %T", response)

		// Response should have CreateTaskResult with task field
		result, ok := successResp.Result.(*mcp.CreateTaskResult)
		require.True(t, ok, "Expected result to be *mcp.CreateTaskResult, got: %T", successResp.Result)

		// Verify task field exists
		require.NotNil(t, result.Task, "Expected task field in result")

		// Verify task has required fields
		assert.NotEmpty(t, result.Task.TaskId, "Expected taskId in task")
		assert.Equal(t, mcp.TaskStatusWorking, result.Task.Status, "Expected status to be working")
		assert.NotEmpty(t, result.Task.CreatedAt, "Expected createdAt in task")
	})

	t.Run("TaskSupportRequired with task param routes to task execution", func(t *testing.T) {
		server := NewMCPServer("test", "1.0.0")

		// Add a tool with TaskSupportRequired
		tool := mcp.NewTool("task_only_tool",
			mcp.WithDescription("A tool that requires task augmentation"),
			mcp.WithTaskSupport(mcp.TaskSupportRequired),
		)
		server.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("should not see this"), nil
		})

		// Call with task param - should execute as task
		response := server.HandleMessage(t.Context(), []byte(`{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "tools/call",
			"params": {
				"name": "task_only_tool",
				"task": {
					"ttl": 3600
				}
			}
		}`))

		// Should return CreateTaskResult with task as direct field (spec-compliant)
		successResp, ok := response.(mcp.JSONRPCResponse)
		require.True(t, ok, "Expected JSONRPCResponse, got: %T", response)

		// Response should have CreateTaskResult with task field
		result, ok := successResp.Result.(*mcp.CreateTaskResult)
		require.True(t, ok, "Expected result to be *mcp.CreateTaskResult, got: %T", successResp.Result)

		// Verify task field exists
		require.NotNil(t, result.Task, "Expected task field in result")

		// Verify task has required fields
		assert.NotEmpty(t, result.Task.TaskId, "Expected taskId in task")
		assert.Equal(t, mcp.TaskStatusWorking, result.Task.Status, "Expected status to be working")
		assert.NotEmpty(t, result.Task.CreatedAt, "Expected createdAt in task")
	})

	t.Run("TaskSupportForbidden with task param executes synchronously", func(t *testing.T) {
		server := NewMCPServer("test", "1.0.0")

		// Add a regular tool (TaskSupportForbidden)
		tool := mcp.NewTool("regular_tool",
			mcp.WithDescription("A regular tool"),
			mcp.WithTaskSupport(mcp.TaskSupportForbidden),
		)
		server.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("sync result"), nil
		})

		// Call with task param - should still execute synchronously (task param ignored)
		response := server.HandleMessage(t.Context(), []byte(`{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "tools/call",
			"params": {
				"name": "regular_tool",
				"task": {
					"ttl": 3600
				}
			}
		}`))

		// Should succeed with immediate CallToolResult
		resp, ok := response.(mcp.JSONRPCResponse)
		require.True(t, ok, "Expected JSONRPCResponse, got: %T", response)
		result, ok := resp.Result.(*mcp.CallToolResult)
		require.True(t, ok, "Expected CallToolResult, got: %T", resp.Result)
		assert.Len(t, result.Content, 1)
	})

	t.Run("tool without Execution field with task param executes synchronously", func(t *testing.T) {
		server := NewMCPServer("test", "1.0.0")

		// Add a tool without Execution configuration
		tool := mcp.NewTool("simple_tool",
			mcp.WithDescription("A simple tool"),
		)
		server.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("sync result"), nil
		})

		// Call with task param - should still execute synchronously (no task support)
		response := server.HandleMessage(t.Context(), []byte(`{
			"jsonrpc": "2.0",
			"id": 1,
			"method": "tools/call",
			"params": {
				"name": "simple_tool",
				"task": {
					"ttl": 3600
				}
			}
		}`))

		// Should succeed with immediate CallToolResult
		resp, ok := response.(mcp.JSONRPCResponse)
		require.True(t, ok, "Expected JSONRPCResponse, got: %T", response)
		result, ok := resp.Result.(*mcp.CallToolResult)
		require.True(t, ok, "Expected CallToolResult, got: %T", resp.Result)
		assert.Len(t, result.Content, 1)
	})
}

func TestServerTaskTool_TypeDefinitions(t *testing.T) {
	t.Run("TaskToolHandlerFunc type exists", func(t *testing.T) {
		// Verify that TaskToolHandlerFunc type can be created
		var handler TaskToolHandlerFunc = func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			return &mcp.CreateTaskResult{
				Task: mcp.Task{
					TaskId: "test-task",
					Status: mcp.TaskStatusWorking,
				},
			}, nil
		}
		assert.NotNil(t, handler)
	})

	t.Run("ServerTaskTool type exists and can be created", func(t *testing.T) {
		tool := mcp.NewTool("test-task-tool",
			mcp.WithDescription("A test task tool"),
			mcp.WithTaskSupport(mcp.TaskSupportRequired),
		)

		handler := func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CreateTaskResult, error) {
			return &mcp.CreateTaskResult{
				Task: mcp.Task{
					TaskId: "test-task",
					Status: mcp.TaskStatusWorking,
				},
			}, nil
		}

		serverTaskTool := ServerTaskTool{
			Tool:    tool,
			Handler: handler,
		}

		assert.Equal(t, "test-task-tool", serverTaskTool.Tool.Name)
		assert.NotNil(t, serverTaskTool.Handler)
		assert.Equal(t, mcp.TaskSupportRequired, serverTaskTool.Tool.Execution.TaskSupport)
	})

	t.Run("taskTools map is initialized in NewMCPServer", func(t *testing.T) {
		server := NewMCPServer("test-server", "1.0.0")
		assert.NotNil(t, server)
		assert.NotNil(t, server.taskTools)
		assert.Equal(t, 0, len(server.taskTools))
	})
}

func TestMCPServer_Use_AppliesMiddlewareToToolCall(t *testing.T) {
	called := 0
	countingMW := func(next ToolHandlerFunc) ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			called++
			return next(ctx, req)
		}
	}

	s := NewMCPServer("test", "1.0.0")
	s.AddTool(mcp.NewTool("echo"), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	s.Use(countingMW)

	resp := s.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)) //nolint:lll
	_, ok := resp.(mcp.JSONRPCResponse)
	require.True(t, ok)
	assert.Equal(t, 1, called)
}

func TestMCPServer_Use_MultipleMiddlewaresExecuteInOrder(t *testing.T) {
	var order []string
	make := func(label string) ToolHandlerMiddleware {
		return func(next ToolHandlerFunc) ToolHandlerFunc {
			return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				order = append(order, label)
				return next(ctx, req)
			}
		}
	}

	s := NewMCPServer("test", "1.0.0")
	s.AddTool(mcp.NewTool("echo"), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	s.Use(make("first"), make("second"))

	resp := s.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{}}}`)) //nolint:lll
	_, ok := resp.(mcp.JSONRPCResponse)
	require.True(t, ok)
	// first registered runs outermost, so executes first
	assert.Equal(t, []string{"first", "second"}, order)
}

func TestMCPServer_Use_ConcurrentSafe(t *testing.T) {
	s := NewMCPServer("test", "1.0.0")
	s.AddTool(mcp.NewTool("echo"), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			s.Use(func(next ToolHandlerFunc) ToolHandlerFunc {
				return next
			})
		})
	}
	wg.Wait()
}

func TestMCPServer_Use_MiddlewareAppliedToRegularToolAsTask(t *testing.T) {
	// executeRegularToolAsTask runs in a goroutine; use a channel to confirm
	// the middleware ran before the test exits.
	mwCalled := make(chan struct{}, 1)
	countingMW := func(next ToolHandlerFunc) ToolHandlerFunc {
		return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			mwCalled <- struct{}{}
			return next(ctx, req)
		}
	}

	s := NewMCPServer("test", "1.0.0")
	tool := mcp.NewTool("hybrid_tool",
		mcp.WithDescription("hybrid"),
		mcp.WithTaskSupport(mcp.TaskSupportOptional),
	)
	s.AddTool(tool, func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	s.Use(countingMW)

	// task param causes handleToolCall to route into executeRegularToolAsTask
	s.HandleMessage(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hybrid_tool","task":{"ttl":3600}}}`)) //nolint:lll

	select {
	case <-mwCalled:
		// middleware ran in executeRegularToolAsTask path — pass
	case <-time.After(2 * time.Second):
		t.Fatal("middleware was not called within executeRegularToolAsTask")
	}
}
