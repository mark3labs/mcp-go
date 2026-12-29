package mcp

import (
	"encoding/json"
	"strconv"
	"testing"
)

func BenchmarkInputResponsesDecodeFor(b *testing.B) {
	for _, size := range []int{1, 8, 64} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			requests := make(InputRequests, size)
			responses := make(InputResponses, size)
			var answer InputResponse
			if err := json.Unmarshal([]byte(`{"roots":[{"uri":"file:///work"}]}`), &answer); err != nil {
				b.Fatal(err)
			}
			for i := range size {
				id := strconv.Itoa(i)
				requests[id] = NewRootsInputRequest()
				responses[id] = answer
			}

			b.ReportAllocs()
			for b.Loop() {
				if err := responses.DecodeFor(requests); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
