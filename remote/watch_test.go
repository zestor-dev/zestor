package remote_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
	"github.com/zestor-dev/zestor/store/storetest"
)

func TestWatchDeliversQueuedEventsBeforeTerminalError(t *testing.T) {
	for _, p := range protocols {
		t.Run(p.name, func(t *testing.T) {
			ctx := context.Background()
			s := gomap.NewMemStore[storetest.Value](store.StoreOptions[storetest.Value]{})
			open := serve(t, s, p)
			client := open()
			t.Cleanup(func() { _ = client.Close() })

			const n = 8
			for i := range n {
				key := fmt.Sprintf("k%d", i)
				if _, err := s.Set(ctx, "k", key, storetest.Value{Name: key, N: i}); err != nil {
					t.Fatal(err)
				}
			}

			wctx, cancel := context.WithCancel(ctx)
			t.Cleanup(cancel)
			ch, err := client.Watch(wctx, "k", store.WithInitialReplay[storetest.Value]())
			if err != nil {
				t.Fatal(err)
			}

			// Leave the replay unread so the client queues it, then end the
			// server watch. Those queued events must still be delivered.
			time.Sleep(500 * time.Millisecond)
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			// Wait until the client has observed the stream end while the
			// replay is still unread. Reading immediately can drain the queue
			// before finish marks the watch ended, which hides the drop.
			time.Sleep(200 * time.Millisecond)

			got := make([]string, 0, n)
			deadline := time.After(3 * time.Second)
			var term error
		loop:
			for {
				select {
				case ev, ok := <-ch:
					if !ok {
						break loop
					}
					if ev.Err != nil {
						term = ev.Err
						break loop
					}
					got = append(got, ev.Name)
				case <-deadline:
					t.Fatal("timed out waiting for the watch to end")
				}
			}
			if len(got) != n {
				t.Fatalf("delivered %d queued events %v, want %d before the terminal error", len(got), got, n)
			}
			if term == nil {
				t.Fatal("watch ended without a terminal error")
			}
			if !errors.Is(term, store.ErrClosed) {
				t.Fatalf("terminal error = %v, want ErrClosed", term)
			}
		})
	}
}

func TestWatchDeliversQueuedLiveEventsBeforeDisconnect(t *testing.T) {
	ctx := context.Background()
	s := gomap.NewMemStore[storetest.Value](store.StoreOptions[storetest.Value]{})
	open := serve(t, s, protocols[0])
	client := open()
	t.Cleanup(func() { _ = client.Close() })

	wctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	ch, err := client.Watch(wctx, "k")
	if err != nil {
		t.Fatal(err)
	}

	const n = 5
	for i := range n {
		key := fmt.Sprintf("k%d", i)
		if _, err := s.Set(ctx, "k", key, storetest.Value{Name: key, N: i}); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(500 * time.Millisecond)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)

	got := 0
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				if got != n {
					t.Fatalf("delivered %d live events, want %d", got, n)
				}
				return
			}
			if ev.Err != nil {
				if got != n {
					t.Fatalf("delivered %d live events before %v, want %d", got, ev.Err, n)
				}
				return
			}
			got++
		case <-deadline:
			t.Fatal("timed out waiting for the watch to end")
		}
	}
}

func TestWatchReplayFinishesBeforeLiveOverflow(t *testing.T) {
	ctx := context.Background()
	s := gomap.NewMemStore[storetest.Value](store.StoreOptions[storetest.Value]{})
	open := serve(t, s, protocols[0])
	client := open()
	t.Cleanup(func() { _ = client.Close() })

	const n = 8
	for i := range n {
		key := fmt.Sprintf("k%d", i)
		if _, err := s.Set(ctx, "k", key, storetest.Value{Name: key, N: i}); err != nil {
			t.Fatal(err)
		}
	}

	wctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	const buffer = 1
	ch, err := client.Watch(wctx, "k", store.WithInitialReplay[storetest.Value](), store.WithBufferSize[storetest.Value](buffer))
	if err != nil {
		t.Fatal(err)
	}

	// Leave the snapshot unread, then write more live events than BufferSize.
	// Replay must still arrive in full before overflow. BufferSize 1 may
	// deliver one live event, or two because the delivery channel holds one
	// event past that count.
	for i := 1; i <= 3; i++ {
		key := fmt.Sprintf("live%d", i)
		if _, err := s.Set(ctx, "k", key, storetest.Value{Name: key, N: i}); err != nil {
			t.Fatal(err)
		}
	}

	var replay, live int
	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("channel closed after replay=%d live=%d, want overflow after the snapshot", replay, live)
			}
			if ev.Err != nil {
				if !errors.Is(ev.Err, store.ErrWatchOverflow) {
					t.Fatalf("terminal error = %v, want overflow", ev.Err)
				}
				if replay != n {
					t.Fatalf("replay delivered %d events, want %d before overflow", replay, n)
				}
				if live < 1 || live > buffer+1 {
					t.Fatalf("live delivered %d events, want 1..%d before overflow", live, buffer+1)
				}
				return
			}
			if ev.Replay {
				if live != 0 {
					t.Fatal("replay event arrived after a live event")
				}
				replay++
				continue
			}
			live++
		case <-deadline:
			t.Fatal("timed out waiting for replay and overflow")
		}
	}
}
