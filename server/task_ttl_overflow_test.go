package server

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScheduleTaskCleanup_IgnoresOverflowingTTL(t *testing.T) {
	const maxDurationMS = int64(math.MaxInt64) / int64(time.Millisecond)

	tests := []struct {
		name  string
		ttlMs int64
	}{
		{
			name:  "one millisecond past time.Duration max",
			ttlMs: maxDurationMS + 1,
		},
		{
			name:  "wraps to small positive duration",
			ttlMs: 18_446_744_073_710,
		},
		{
			name:  "math.MaxInt64 wraps negative",
			ttlMs: math.MaxInt64,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
			const taskID = "overflow-ttl-direct"
			entry, err := s.createTask(t.Context(), taskID, "work", nil, nil)
			require.NoError(t, err)

			s.scheduleTaskCleanup(taskID, entry, tt.ttlMs)

			task, _, err := s.getTask(t.Context(), taskID)
			require.NoError(t, err)
			assert.Equal(t, taskID, task.TaskId)
		})
	}
}

func TestCreateTask_OverflowingTTLDoesNotExpireTask(t *testing.T) {
	tests := []struct {
		name  string
		ttlMs int64
	}{
		{
			name:  "wraps to sub-millisecond positive duration",
			ttlMs: 18_446_744_073_710,
		},
		{
			name:  "math.MaxInt64 wraps negative",
			ttlMs: math.MaxInt64,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewMCPServer("test", "1.0.0", WithTaskCapabilities(true, true, true))
			const taskID = "overflow-ttl-create"
			ttl := tt.ttlMs
			_, err := s.createTask(t.Context(), taskID, "work", &ttl, nil)
			require.NoError(t, err)

			assert.Never(t, func() bool {
				_, _, err := s.getTask(t.Context(), taskID)
				return err != nil
			}, 50*time.Millisecond, 5*time.Millisecond, "task with overflowing TTL must not expire immediately")
		})
	}
}
