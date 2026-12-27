package watchhub

import (
	"context"
	"fmt"
	"testing"

	"github.com/zestor-dev/zestor/store"
)

// BenchmarkPublishToStuckConsumer is what a writer pays per event while a
// consumer does not read at all: merging into 1 to 10,000 waiting keys.
func BenchmarkPublishToStuckConsumer(b *testing.B) {
	for _, keys := range []int{1, 100, 10_000} {
		b.Run(fmt.Sprintf("keys=%d", keys), func(b *testing.B) {
			h := New[int]()
			defer h.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if _, err := h.Subscribe(ctx, "k", &store.WatchCfg[int]{BufferSize: 1, Coalesce: true}, Hooks[int]{}); err != nil {
				b.Fatal(err)
			}
			evs := make([]*store.Event[int], keys)
			for i := range evs {
				evs[i] = upd(fmt.Sprint(i), i)
			}
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				h.Publish("k", evs[i%keys])
			}
		})
	}
}
