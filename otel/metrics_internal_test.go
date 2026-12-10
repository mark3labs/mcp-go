package otel

import (
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/server"
)

func TestRecordToolClearsTimerBeforeEmptyNameGuard(t *testing.T) {
	m := &serverMetrics{inflight: make(map[string]time.Time)}
	ctx := t.Context()

	m.start(ctx, inflightTool, 7)
	if got := len(m.inflight); got != 1 {
		t.Fatalf("expected 1 in-flight entry, got %d", got)
	}

	m.recordTool(ctx, 7, "", outcomeError)

	if got := len(m.inflight); got != 0 {
		t.Fatalf("empty-name call left %d in-flight entries behind", got)
	}
}

func TestContextAttrsReadsProtocolVersionWithoutSession(t *testing.T) {
	ctx := server.WithRequestProtocolInfo(t.Context(), &server.RequestProtocolInfo{
		ProtocolVersion: "2026-07-28",
	})

	var got string
	for _, kv := range contextAttrs(ctx) {
		if string(kv.Key) == attrProtocolVersion {
			got = kv.Value.AsString()
		}
	}
	if got != "2026-07-28" {
		t.Fatalf("protocol version attribute = %q, want %q", got, "2026-07-28")
	}
}
