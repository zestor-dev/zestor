package watchhub

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
)

func ev(n int) *store.Event[int] {
	return &store.Event[int]{Kind: "k", Name: strconv.Itoa(n), EventType: store.EventTypeCreate, Object: n}
}

// A send already in progress counts toward the cap. One more live event
// overflows the watch instead of filling a second queue.
func TestInFlightCountsTowardCapacity(t *testing.T) {
	h := New[int]()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer h.Close()

	ch, err := h.Subscribe(ctx, "k", &store.WatchCfg[int]{BufferSize: 1}, Hooks[int]{})
	if err != nil {
		t.Fatal(err)
	}
	h.Publish("k", ev(1))
	// Do not read: event 1 occupies the delivery channel, and the next live
	// events fill the buffer and then overflow.
	h.Publish("k", ev(2), ev(3), ev(4))

	var data int
	deadline := time.After(2 * time.Second)
	for {
		select {
		case got, ok := <-ch:
			if !ok {
				t.Fatal("channel closed without overflow")
			}
			if got.Err != nil {
				if !errors.Is(got.Err, store.ErrWatchOverflow) {
					t.Fatalf("terminal err=%v, want overflow", got.Err)
				}
				if data == 0 {
					t.Fatal("overflow delivered no data events")
				}
				return
			}
			data++
		case <-deadline:
			t.Fatal("slow consumer never overflowed")
		}
	}
}

// A consumer that has read every event is not behind. Publishing the next
// event immediately after those reads must not overflow the watch.
func TestCaughtUpConsumerDoesNotOverflow(t *testing.T) {
	const trials = 2000
	for i := 0; i < trials; i++ {
		h := New[int]()
		ctx, cancel := context.WithCancel(context.Background())
		ch, err := h.Subscribe(ctx, "k", &store.WatchCfg[int]{BufferSize: 1}, Hooks[int]{})
		if err != nil {
			cancel()
			h.Close()
			t.Fatal(err)
		}
		h.Publish("k", ev(1))
		deadline := time.Now().Add(time.Second)
		for len(ch) == 0 && time.Now().Before(deadline) {
			time.Sleep(0)
		}
		h.Publish("k", ev(2))
		got1, ok := <-ch
		if !ok || got1.Err != nil || got1.Object != 1 {
			cancel()
			h.Close()
			t.Fatalf("trial %d event 1: ok=%v got=%+v", i, ok, got1)
		}
		got2, ok := <-ch
		if !ok || got2.Err != nil || got2.Object != 2 {
			cancel()
			h.Close()
			t.Fatalf("trial %d event 2: ok=%v got=%+v", i, ok, got2)
		}
		h.Publish("k", ev(3))
		select {
		case got3, ok := <-ch:
			if !ok || got3.Err != nil || got3.Object != 3 {
				cancel()
				h.Close()
				t.Fatalf("trial %d event 3: ok=%v got=%+v", i, ok, got3)
			}
		case <-time.After(time.Second):
			cancel()
			h.Close()
			t.Fatalf("trial %d: event 3 was not delivered", i)
		}
		cancel()
		h.Close()
	}
}

// The initial snapshot is not lag, so it is delivered whole even when it is
// larger than the buffer and the consumer has not read anything yet.
func TestFailDeliversQueuedEventsThenCloses(t *testing.T) {
	h := New[int]()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer h.Close()

	ch, err := h.Subscribe(ctx, "k", &store.WatchCfg[int]{BufferSize: 4}, Hooks[int]{})
	if err != nil {
		t.Fatal(err)
	}
	filtered, err := h.Subscribe(ctx, "k", &store.WatchCfg[int]{
		BufferSize: 4,
		EventTypes: map[store.EventType]struct{}{store.EventTypeDelete: {}},
	}, Hooks[int]{})
	if err != nil {
		t.Fatal(err)
	}
	h.Publish("k", ev(1))
	h.Fail("k", store.ErrDecode)

	got, ok := <-ch
	if !ok || got.Err != nil || got.Object != 1 {
		t.Fatalf("queued event: ok=%v got=%v", ok, got)
	}
	got, ok = <-ch
	if !ok || !errors.Is(got.Err, store.ErrDecode) {
		t.Fatalf("terminal event: ok=%v got=%v", ok, got)
	}
	if _, ok = <-ch; ok {
		t.Fatal("channel stayed open after ErrDecode")
	}
	got, ok = <-filtered
	if !ok || !errors.Is(got.Err, store.ErrDecode) {
		t.Fatalf("filtered watcher: ok=%v got=%v", ok, got)
	}
}

func TestLiveQueueCap(t *testing.T) {
	if got := liveQueueCap(4); got != 4096 {
		t.Fatalf("liveQueueCap(4)=%d, want 4096", got)
	}
	if got := liveQueueCap(128); got != 4096 {
		t.Fatalf("liveQueueCap(128)=%d, want 4096", got)
	}
	if got := liveQueueCap(200); got != 6400 {
		t.Fatalf("liveQueueCap(200)=%d, want 6400", got)
	}
}

func TestReplayGraceThenBufferOverflow(t *testing.T) {
	h := New[int]()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer h.Close()

	const replayN = 8
	ch, err := h.Subscribe(ctx, "k", &store.WatchCfg[int]{BufferSize: 4, Initial: true}, Hooks[int]{
		Snapshot: func() ([]*store.Event[int], error) {
			out := make([]*store.Event[int], replayN)
			for i := range replayN {
				out[i] = ev(i)
			}
			return out, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stay under the safety cap, but above BufferSize. Replay must still
	// complete; overflow is decided afterwards.
	for i := range 20 {
		h.Publish("k", ev(100+i))
	}

	for i := range replayN {
		select {
		case got, ok := <-ch:
			if !ok || got == nil || got.Err != nil || !got.Replay || got.Object != i {
				t.Fatalf("replay event %d: ok=%v got=%+v", i, ok, got)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out at replay event %d", i)
		}
	}

	var live int
	deadline := time.After(2 * time.Second)
	for {
		select {
		case got, ok := <-ch:
			if !ok {
				t.Fatal("channel closed without overflow")
			}
			if got.Err != nil {
				if !errors.Is(got.Err, store.ErrWatchOverflow) {
					t.Fatalf("terminal err=%v, want overflow", got.Err)
				}
				if live == 0 {
					t.Fatal("overflow delivered no live events after replay")
				}
				return
			}
			if got.Replay {
				t.Fatal("live event marked replay")
			}
			live++
		case <-deadline:
			t.Fatal("watch never overflowed after replay")
		}
	}
}

func TestReplaySafetyCapBoundsIncoming(t *testing.T) {
	h := New[int]()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer h.Close()

	ch, err := h.Subscribe(ctx, "k", &store.WatchCfg[int]{BufferSize: 4, Initial: true}, Hooks[int]{
		Snapshot: func() ([]*store.Event[int], error) {
			out := make([]*store.Event[int], 4)
			for i := range 4 {
				out[i] = ev(i)
			}
			return out, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	cap := liveQueueCap(4)
	for i := range cap + 500 {
		h.Publish("k", ev(1000+i))
	}

	h.mu.Lock()
	var queued int
	var capped bool
	for s := range h.subs["k"] {
		s.mu.Lock()
		queued = len(s.incoming)
		capped = s.queueCapped
		s.mu.Unlock()
	}
	h.mu.Unlock()
	if queued > cap {
		t.Fatalf("incoming queued %d live events, cap is %d", queued, cap)
	}
	if !capped {
		t.Fatal("safety cap did not trip")
	}

	var replay, live int
	deadline := time.After(3 * time.Second)
	for {
		select {
		case got, ok := <-ch:
			if !ok {
				t.Fatal("channel closed without overflow")
			}
			if got.Err != nil {
				if !errors.Is(got.Err, store.ErrWatchOverflow) {
					t.Fatalf("terminal err=%v, want overflow", got.Err)
				}
				if replay != 4 {
					t.Fatalf("replay delivered %d events, want 4", replay)
				}
				return
			}
			if got.Replay {
				replay++
				continue
			}
			live++
		case <-deadline:
			t.Fatalf("watch stuck after replay=%d live=%d", replay, live)
		}
	}
}

func TestReplayDoesNotCountTowardCapacity(t *testing.T) {
	h := New[int]()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer h.Close()

	const n = 10
	ch, err := h.Subscribe(ctx, "k", &store.WatchCfg[int]{BufferSize: 4, Initial: true}, Hooks[int]{
		Snapshot: func() ([]*store.Event[int], error) {
			out := make([]*store.Event[int], n)
			for i := range n {
				out[i] = ev(i)
			}
			return out, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		select {
		case got, ok := <-ch:
			if !ok || got == nil || got.Err != nil || got.Object != i || !got.Replay {
				t.Fatalf("replay event %d: ok=%v got=%+v", i, ok, got)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out at replay event %d", i)
		}
	}
}
