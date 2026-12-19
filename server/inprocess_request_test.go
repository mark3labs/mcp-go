package server

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mark3labs/mcp-go/mcp"
)

func newInProcessRequest(t *testing.T, deliver func(mcp.JSONRPCNotification)) (srv *MCPServer, ctx context.Context, end func()) {
	t.Helper()
	srv = NewMCPServer("test", "1.0.0")
	session := NewInProcessSession("request-order", nil)
	session.Initialize()
	ctx, end = session.RequestContext(srv.WithContext(t.Context(), session), deliver)
	return srv, ctx, end
}

func TestInProcessSession_RequestNotificationsAreDeliveredOneAtATime(t *testing.T) {
	const senders, each = 4, 200
	var delivering atomic.Int32
	got := make(map[int][]int, senders)
	srv, ctx, end := newInProcessRequest(t, func(n mcp.JSONRPCNotification) {
		assert.Equal(t, int32(1), delivering.Add(1), "deliver ran on two goroutines at once")
		sender := n.Params.AdditionalFields["sender"].(int)
		got[sender] = append(got[sender], n.Params.AdditionalFields["seq"].(int))
		delivering.Add(-1)
	})

	var wg sync.WaitGroup
	for sender := range senders {
		wg.Go(func() {
			for seq := range each {
				assert.NoError(t, srv.SendNotificationToClient(ctx, "notifications/test", map[string]any{"sender": sender, "seq": seq}))
			}
		})
	}
	wg.Wait()
	end()

	want := make([]int, each)
	for seq := range each {
		want[seq] = seq
	}
	for sender := range senders {
		require.Equal(t, want, got[sender], "sender %d", sender)
	}
}

func TestInProcessSession_RequestEndWaitsForAcceptedNotifications(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseDeliver := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseDeliver)

	var mu sync.Mutex
	var got []string
	srv, ctx, end := newInProcessRequest(t, func(n mcp.JSONRPCNotification) {
		if n.Method == "notifications/first" {
			close(entered)
			<-release
		}
		mu.Lock()
		defer mu.Unlock()
		got = append(got, n.Method)
	})

	go func() { _ = srv.SendNotificationToClient(ctx, "notifications/first", nil) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first notification was not delivered")
	}

	queued := make(chan error, 1)
	go func() { queued <- srv.SendNotificationToClient(ctx, "notifications/second", nil) }()
	select {
	case err := <-queued:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("send waited for the delivery in progress")
	}

	ended := make(chan struct{})
	go func() {
		defer close(ended)
		end()
	}()
	select {
	case <-ended:
		t.Fatal("end returned before the accepted notifications were delivered")
	case <-time.After(50 * time.Millisecond):
	}

	releaseDeliver()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("end did not return after delivery finished")
	}
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, []string{"notifications/first", "notifications/second"}, got)
}
