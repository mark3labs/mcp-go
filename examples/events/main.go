// Command events serves two event types over Streamable HTTP and subscribes to
// them by poll: an emit-only type fed by EmitEvent, and a check type that
// reads a counter from a cursor.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

type userKey struct{}

func newServer() *server.MCPServer {
	s := server.NewMCPServer("events-example", "1.0.0", server.WithEvents(server.EventsOptions{
		ListChanged:     true,
		DefaultNextPoll: time.Second,
		PrincipalFunc: func(ctx context.Context) (string, bool) {
			user, _ := ctx.Value(userKey{}).(string)
			return user, user != ""
		},
	}))

	s.AddEvent(server.ServerEvent{
		Event: mcp.EventDescriptor{
			Name:        "incident.created",
			Description: "A new incident",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"},"severity":{"type":"string"}}}`),
		},
		Match: func(_ server.EventContext, event server.EventInput, arguments map[string]any) bool {
			severity, _ := arguments["severity"].(string)
			return severity == "" || event.Data["severity"] == severity
		},
		OnSubscribe: func(_ context.Context, ec server.EventContext, _ map[string]any) error {
			if ec.Principal == "" {
				return server.NewHandlerError(mcp.ForbiddenError{Message: "sign in to subscribe"})
			}
			return nil
		},
	})

	var mu sync.Mutex
	head := 0
	s.AddEvent(server.ServerEvent{
		Event: mcp.EventDescriptor{Name: "counter.tick", Description: "The counter advanced"},
		Check: func(_ context.Context, request server.EventCheckRequest) (*server.EventResult, error) {
			mu.Lock()
			defer mu.Unlock()
			from := head
			if request.Cursor != nil {
				from, _ = strconv.Atoi(*request.Cursor)
			}
			result := &server.EventResult{NextPoll: time.Second}
			for n := from + 1; n <= head && len(result.Events) < request.MaxEvents; n++ {
				result.Events = append(result.Events, server.EventInput{EventID: "tick_" + strconv.Itoa(n), Data: map[string]any{"n": n}})
				from = n
			}
			result.HasMore = from < head
			cursor := strconv.Itoa(from)
			result.Cursor = &cursor
			return result, nil
		},
	})

	go func() {
		for i := 1; ; i++ {
			time.Sleep(500 * time.Millisecond)
			mu.Lock()
			head++
			mu.Unlock()
			severity := "P2"
			if i%2 == 0 {
				severity = "P1"
			}
			_ = s.EmitEvent(context.Background(), "incident.created", server.EventInput{
				EventID: "inc_" + strconv.Itoa(i),
				Data:    map[string]any{"id": i, "severity": severity},
			})
		}
	}()
	return s
}

func main() {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	handler := server.NewStreamableHTTPServer(newServer(), server.WithHTTPContextFunc(func(ctx context.Context, r *http.Request) context.Context {
		return context.WithValue(ctx, userKey{}, r.Header.Get("X-User"))
	}))
	go func() { _ = http.Serve(listener, handler) }()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tr, err := transport.NewStreamableHTTP("http://"+listener.Addr().String()+"/mcp", transport.WithHTTPHeaders(map[string]string{"X-User": "alice"}))
	if err != nil {
		log.Fatal(err)
	}
	c := client.NewClient(tr)
	if err := c.Start(ctx); err != nil {
		log.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{ClientInfo: mcp.Implementation{Name: "events-example", Version: "1.0.0"}}}); err != nil {
		log.Fatal(err)
	}

	subscriptions := []client.EventSubscriptionOptions{
		{Name: "incident.created", Arguments: map[string]any{"region": "eu-west", "severity": "P1"}},
		{Name: "counter.tick"},
	}
	for _, options := range subscriptions {
		sub, err := c.SubscribeToEvent(ctx, options)
		if err != nil {
			log.Fatal(err)
		}
		received := 0
		for event := range sub.Events() {
			fmt.Printf("%s %s %v\n", event.Name, event.EventID, event.Data)
			if received++; received == 3 {
				break
			}
		}
		sub.Close()
		if err := sub.Err(); err != nil {
			log.Fatal(err)
		}
	}
}
