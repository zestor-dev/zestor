package watchhub

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/zestor-dev/zestor/store"
)

// These tests run in a synctest bubble. synctest.Wait returns once every
// goroutine is blocked, so a watch can be ended at an exact point of its
// delivery. A delivery goroutine that never ends fails the test.

func subscribe(t *testing.T, h *Hub[int], cfg *store.WatchCfg[int], hooks Hooks[int]) (<-chan *store.Event[int], context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := h.Subscribe(ctx, "k", cfg, hooks)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	return ch, cancel
}

// rest reads until the channel closes. It splits off the terminal error.
func rest(ch <-chan *store.Event[int]) (got []int, end error) {
	for e := range ch {
		if e.Err != nil {
			end = e.Err
			continue
		}
		got = append(got, e.Object)
	}
	return got, end
}

func TestSubscribeRejects(t *testing.T) {
	h := New[int]()
	ctx := context.Background()
	if _, err := h.Subscribe(ctx, "", nil, Hooks[int]{}); !errors.Is(err, store.ErrKindRequired) {
		t.Errorf("empty kind: %v", err)
	}
	broken := errors.New("broken")
	_, err := h.Subscribe(ctx, "k", &store.WatchCfg[int]{Initial: true}, Hooks[int]{
		Snapshot: func() ([]*store.Event[int], error) { return nil, broken },
	})
	if !errors.Is(err, broken) || h.Watching("k") {
		t.Errorf("failed snapshot: %v, watching %v", err, h.Watching("k"))
	}
	h.Close()
	h.Close() // a second Close does nothing
	if _, err := h.Subscribe(ctx, "k", nil, Hooks[int]{}); !errors.Is(err, store.ErrClosed) {
		t.Errorf("closed hub: %v", err)
	}
}

func TestKinds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := New[int]()
		if got := h.Kinds(); len(got) != 0 {
			t.Errorf("Kinds() = %q without watches", got)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		for _, kind := range []string{"a", "b", "b"} {
			if _, err := h.Subscribe(ctx, kind, nil, Hooks[int]{}); err != nil {
				t.Fatal(err)
			}
		}
		got := h.Kinds()
		slices.Sort(got)
		if !slices.Equal(got, []string{"a", "b"}) {
			t.Errorf("Kinds() = %q", got)
		}
		h.Close()
		if got := h.Kinds(); got != nil {
			t.Errorf("Kinds() = %q after Close", got)
		}
	})
}

func TestFailEdgeCases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := New[int]()
		ch, cancel := subscribe(t, h, nil, Hooks[int]{})
		defer cancel()
		h.Publish("k") // no events
		h.Fail("k", nil)
		h.Publish("k", ev(1), ev(2), ev(3))
		first, second := errors.New("first"), errors.New("second")
		h.Fail("k", first)
		h.Fail("k", second)
		got, end := rest(ch)
		if !slices.Equal(got, []int{1, 2, 3}) || end != first {
			t.Errorf("got %v and %v, want the three events and the first error", got, end)
		}
		h.Close()
		h.Fail("k", second) // a closed hub has nobody to tell
	})
}

// The consumer has read nothing beyond the point named, and the watch is
// blocked sending there. Cancelling must close the channel without an error.
// Closing the hub cannot report ErrClosed, because the channel is full, but it
// must still end the watch.
func TestEndWhileBlocked(t *testing.T) {
	type watch struct {
		cfg     store.WatchCfg[int]
		hooks   Hooks[int]
		publish int
		fail    bool
		read    int
		// left is how many events the channel still holds when the watch ends.
		left int
	}
	points := map[string]watch{
		"idle":                    {cfg: store.WatchCfg[int]{BufferSize: 8}, left: 0},
		"on a replayed event":     {cfg: store.WatchCfg[int]{BufferSize: 8, Initial: true}, hooks: snapshotHooks(5), left: 1},
		"on a live event":         {cfg: store.WatchCfg[int]{BufferSize: 8}, publish: 5, left: 1},
		"on a merged event":       {cfg: store.WatchCfg[int]{BufferSize: 1, Coalesce: true}, publish: 5, left: 1},
		"on replay while merging": {cfg: store.WatchCfg[int]{BufferSize: 1, Coalesce: true, Initial: true}, hooks: snapshotHooks(5), publish: 5, left: 1},
		"on the overflow error":   {cfg: store.WatchCfg[int]{BufferSize: 1}, publish: 5, read: 1, left: 1},
		"on the failure":          {cfg: store.WatchCfg[int]{BufferSize: 8}, publish: 2, fail: true, read: 1, left: 1},
	}
	for name, p := range points {
		for _, how := range []string{"cancel", "close"} {
			t.Run(how+" "+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := New[int]()
					ch, cancel := subscribe(t, h, &p.cfg, p.hooks)
					defer cancel()
					synctest.Wait()
					for i := range p.publish {
						h.Publish("k", ev(100+i))
						synctest.Wait()
					}
					if p.fail {
						h.Fail("k", store.ErrDecode)
					}
					synctest.Wait()
					for range p.read {
						<-ch
						synctest.Wait()
					}
					if how == "cancel" {
						cancel()
						synctest.Wait()
					} else {
						h.Close()
					}
					got, end := rest(ch)
					if len(got) != p.left {
						t.Errorf("channel held %v, want %d events", got, p.left)
					}
					// Only an idle watch has room for the error.
					var want error
					if how == "close" && name == "idle" {
						want = store.ErrClosed
					}
					if end != want {
						t.Errorf("ended with %v, want %v", end, want)
					}
					if h.Watching("k") {
						t.Error("still registered")
					}
					h.Close()
				})
			})
		}
	}
}

// A watch both cancelled and closed ends as cancelled.
func TestCloseAfterCancelReportsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		s := &sub[int]{kind: "k", ch: make(chan *store.Event[int], 1)}
		s.reportClosed(ctx)
		if len(s.ch) != 0 {
			t.Error("reported ErrClosed to a cancelled watch")
		}
	})
}

// Events published before Fail happened, so they are delivered even if there are
// more of them than fit: neither overflow nor merging may replace them.
func TestFailKeepsEventsOverCapacity(t *testing.T) {
	for _, merge := range []bool{false, true} {
		s := &sub[int]{capacity: 1, coalesce: merge, notify: make(chan struct{}, 1)}
		for i := range 5 {
			s.enqueue(upd("a", i))
		}
		s.fail(store.ErrDecode)
		s.enqueue(upd("a", 99))
		s.admit()
		if len(s.pending) != 5 || s.merged != nil || s.overflowed {
			t.Errorf("coalesce %v: %d pending, merging %v, overflowed %v", merge, len(s.pending), s.merged != nil, s.overflowed)
		}
	}
}

func TestTerminalErrorIsNeverFiltered(t *testing.T) {
	s := &sub[int]{eventTypes: map[store.EventType]struct{}{}}
	if !s.wants(store.EventTypeError) || s.wants(store.EventTypeCreate) {
		t.Error("an empty filter must drop data events and keep the terminal error")
	}
}

// Merging starts with the first event over capacity, not before. The channel
// holds one event on top of the buffer.
func TestCoalescingThreshold(t *testing.T) {
	for _, tc := range []struct {
		publish int
		merging bool
	}{{5, false}, {6, true}} {
		synctest.Test(t, func(t *testing.T) {
			h := New[int]()
			defer h.Close()
			ch, cancel := subscribe(t, h, &store.WatchCfg[int]{BufferSize: 4, Coalesce: true}, Hooks[int]{})
			defer cancel()
			for i := range tc.publish {
				h.Publish("k", upd("a", i))
				synctest.Wait()
			}
			if s := only(h); (s.merged != nil) != tc.merging {
				t.Errorf("%d events: merging %v, want %v", tc.publish, s.merged != nil, tc.merging)
			}
			var got []int
			for len(got) == 0 || got[len(got)-1] != tc.publish-1 {
				got = append(got, (<-ch).Object)
			}
			want := []int{0, 1, 2, 3, 4}
			if tc.merging {
				want = []int{0, 1, 5} // the channel, the event being sent, the merged rest
			}
			if !slices.Equal(got, want) {
				t.Errorf("%d events: got %v, want %v", tc.publish, got, want)
			}
			synctest.Wait()
			if only(h).merged != nil {
				t.Error("still merging after everything was read")
			}
		})
	}
}
