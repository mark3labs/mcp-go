package mcptest

import (
	"sync"
	"testing"
)

// The server error logger writes to logBuffer from the server goroutine
// while the client transport exposes the same buffer as its stderr
// reader, so concurrent reads and writes must be safe.
func TestLogBufferConcurrentReadWrite(t *testing.T) {
	srv := NewUnstartedServer(t)
	defer srv.Close()

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 200 {
				_, _ = srv.logBuffer.Write([]byte("log line\n"))
			}
		}()
		go func() {
			defer wg.Done()
			buf := make([]byte, 64)
			for range 200 {
				// EOF just means the buffer was momentarily empty.
				_, _ = srv.logBuffer.Read(buf)
			}
		}()
	}
	wg.Wait()
}
