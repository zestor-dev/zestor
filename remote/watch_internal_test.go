package remote

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
)

func TestDeliverDrainsQueueBeforeServerOverflow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	w := &watch[int]{
		kind:     "k",
		ctx:      ctx,
		cancel:   cancel,
		capacity: 8,
		out:      make(chan *store.Event[int], 1),
		notify:   make(chan struct{}, 1),
		stop:     make(chan struct{}),
	}
	w.wg.Add(1)
	go w.deliver()

	for i := 1; i <= 3; i++ {
		if !w.push(&store.Event[int]{Kind: "k", Name: "k", EventType: store.EventTypeCreate, Object: i}) {
			t.Fatalf("push %d failed", i)
		}
	}
	// The server reports overflow on the stream. finish keeps events already
	// received; deliver must hand those to the consumer before the error.
	w.finish(store.ErrWatchOverflow)

	var got []int
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev, ok := <-w.out:
			if !ok {
				t.Fatalf("channel closed after %v, want overflow after the queued events", got)
			}
			if ev.Err != nil {
				if !errors.Is(ev.Err, store.ErrWatchOverflow) {
					t.Fatalf("terminal error = %v, want overflow", ev.Err)
				}
				if len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 3 {
					t.Fatalf("delivered %v before overflow, want [1 2 3]", got)
				}
				return
			}
			got = append(got, ev.Object)
		case <-deadline:
			t.Fatal("timed out waiting for queued events and overflow")
		}
	}
}
