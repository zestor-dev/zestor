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

func queuedLive(h *Hub[int]) (incoming, pending int, overflowed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs["k"] {
		s.mu.Lock()
		incoming = len(s.incoming)
		pending = len(s.pending)
		overflowed = s.overflowed
		s.mu.Unlock()
	}
	return incoming, pending, overflowed
}

func snapshotHooks(n int) Hooks[int] {
	return Hooks[int]{
		Snapshot: func() ([]*store.Event[int], error) {
			out := make([]*store.Event[int], n)
			for i := range n {
				out[i] = ev(i)
			}
			return out, nil
		},
	}
}

func TestReplayLiveBurstWithinBuffer(t *testing.T) {
	h := New[int]()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer h.Close()

	const replayN = 8
	ch, err := h.Subscribe(ctx, "k", &store.WatchCfg[int]{BufferSize: 8, Initial: true}, snapshotHooks(replayN))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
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
	for i := range 5 {
		select {
		case got, ok := <-ch:
			if !ok || got.Err != nil || got.Replay || got.Object != 100+i {
				t.Fatalf("live event %d: ok=%v got=%+v", i, ok, got)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out at live event %d", i)
		}
	}
}

func TestReplayLiveBurstOverflowsAndBoundsQueue(t *testing.T) {
	h := New[int]()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer h.Close()

	const (
		replayN = 8
		buffer  = 4
	)
	ch, err := h.Subscribe(ctx, "k", &store.WatchCfg[int]{BufferSize: buffer, Initial: true}, snapshotHooks(replayN))
	if err != nil {
		t.Fatal(err)
	}

	for i := range 200 {
		h.Publish("k", ev(1000+i))
	}

	deadline := time.Now().Add(time.Second)
	var incoming, pending int
	var overflowed bool
	for time.Now().Before(deadline) {
		incoming, pending, overflowed = queuedLive(h)
		if overflowed && incoming+pending <= buffer+1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !overflowed {
		t.Fatal("live burst during unread replay did not overflow")
	}
	if incoming+pending > buffer+1 {
		t.Fatalf("queued live events incoming=%d pending=%d, want at most %d", incoming, pending, buffer+1)
	}

	var replay, live int
	wait := time.After(2 * time.Second)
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
				if replay != replayN {
					t.Fatalf("replay delivered %d events, want %d", replay, replayN)
				}
				if live == 0 {
					t.Fatal("overflow delivered no live events after replay")
				}
				return
			}
			if got.Replay {
				replay++
				continue
			}
			live++
		case <-wait:
			t.Fatalf("watch stuck after replay=%d live=%d", replay, live)
		}
	}
}

func TestHugeBufferDoesNotDropLiveEventsDuringReplay(t *testing.T) {
	h := New[int]()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer h.Close()

	const (
		replayN = 6
		liveN   = 5000
	)
	ch, err := h.Subscribe(ctx, "k", &store.WatchCfg[int]{BufferSize: int(^uint(0) >> 1), Initial: true}, snapshotHooks(replayN))
	if err != nil {
		t.Fatal(err)
	}
	for i := range liveN {
		h.Publish("k", ev(2000+i))
	}

	for i := range replayN {
		select {
		case got, ok := <-ch:
			if !ok || got.Err != nil || !got.Replay || got.Object != i {
				t.Fatalf("replay event %d: ok=%v got=%+v", i, ok, got)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out at replay event %d", i)
		}
	}
	for i := range liveN {
		select {
		case got, ok := <-ch:
			if !ok || got.Err != nil || got.Replay || got.Object != 2000+i {
				t.Fatalf("live event %d: ok=%v got=%+v", i, ok, got)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out at live event %d", i)
		}
	}
	h.Publish("k", ev(9000))
	select {
	case got, ok := <-ch:
		if !ok || got.Err != nil || got.Object != 9000 {
			t.Fatalf("watch dropped a later live event: ok=%v got=%+v", ok, got)
		}
	case <-time.After(time.Second):
		t.Fatal("watch stopped delivering after a large BufferSize replay")
	}
}

func TestReplayOverflowDoesNotSkipTerminalError(t *testing.T) {
	h := New[int]()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer h.Close()

	ch, err := h.Subscribe(ctx, "k", &store.WatchCfg[int]{
		BufferSize: 2,
		Initial:    true,
		EventTypes: map[store.EventType]struct{}{store.EventTypeCreate: {}},
	}, snapshotHooks(4))
	if err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		h.Publish("k", ev(50+i))
	}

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
				return
			}
		case <-deadline:
			t.Fatal("filtered watch never reported overflow")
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
