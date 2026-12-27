package watchhub

import (
	"context"
	"errors"
	"maps"
	"math/rand/v2"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
)

func upd(key string, n int) *store.Event[int] {
	return &store.Event[int]{Kind: "k", Name: key, EventType: store.EventTypeUpdate, Object: n}
}

func take(t *testing.T, ch <-chan *store.Event[int]) *store.Event[int] {
	t.Helper()
	select {
	case e, ok := <-ch:
		if !ok {
			t.Fatal("channel closed")
		}
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	return nil
}

func only(h *Hub[int]) *sub[int] {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.subs["k"] {
		return s
	}
	return nil
}

// waiting blocks until the delivery goroutine has admitted everything
// published, and returns how much is queued.
func waiting(t *testing.T, s *sub[int]) (queued int, merging bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		s.mu.Lock()
		incoming := len(s.incoming)
		queued, merging = len(s.pending), s.merged != nil
		if merging {
			queued = s.merged.Len()
		}
		s.mu.Unlock()
		if incoming == 0 {
			return queued, merging
		}
	}
	t.Fatal("published events were never admitted")
	return 0, false
}

func coalescing(t *testing.T, buffer int, initial bool, hooks Hooks[int]) (*Hub[int], <-chan *store.Event[int], context.CancelFunc) {
	t.Helper()
	h := New[int]()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	t.Cleanup(h.Close)
	ch, err := h.Subscribe(ctx, "k", &store.WatchCfg[int]{BufferSize: buffer, Coalesce: true, Initial: initial}, hooks)
	if err != nil {
		t.Fatal(err)
	}
	return h, ch, cancel
}

func TestCoalescingBoundsAStuckConsumer(t *testing.T) {
	h, ch, _ := coalescing(t, 8, false, Hooks[int]{})
	const keys = 10
	for i := range 100_000 {
		h.Publish("k", upd(strconv.Itoa(i%keys), i))
	}
	if n, merging := waiting(t, only(h)); !merging || n > keys {
		t.Fatalf("%d events queued (merging %v), want at most %d", n, merging, keys)
	}
	last := map[string]int{}
	for {
		e := take(t, ch)
		if e.Object < last[e.Name] {
			t.Fatalf("%s went back from %d to %d", e.Name, last[e.Name], e.Object)
		}
		last[e.Name] = e.Object
		if len(last) == keys && e.Object >= 100_000-keys {
			done := true
			for _, v := range last {
				done = done && v >= 100_000-keys
			}
			if done {
				return
			}
		}
	}
}

// Merging ends once the consumer has caught up, and every event is delivered
// again.
func TestCoalescingStopsAfterCatchingUp(t *testing.T) {
	h, ch, _ := coalescing(t, 8, false, Hooks[int]{})
	for round := range 3 {
		for i := range 100 {
			h.Publish("k", upd("a", i))
		}
		for take(t, ch).Object != 99 {
		}
		for i := range 8 {
			h.Publish("k", upd("a", 1000+i))
		}
		for i := range 8 {
			if e := take(t, ch); e.Object != 1000+i {
				t.Fatalf("round %d: event %d carries %d after catching up", round, i, e.Object)
			}
		}
	}
}

func TestCoalescingDuringReplay(t *testing.T) {
	h, ch, _ := coalescing(t, 2, true, snapshotHooks(50))
	for i := range 500 {
		h.Publish("k", upd(strconv.Itoa(i%50), 1000+i))
	}
	for i := range 50 {
		if e := take(t, ch); !e.Replay || e.Object != i {
			t.Fatalf("replay event %d = %+v", i, e)
		}
	}
	for i := range 50 {
		if e := take(t, ch); e.Replay || e.Object != 1450+i {
			t.Fatalf("live event %d = %+v, want only the latest value %d", i, e, 1450+i)
		}
	}
}

func TestCoalescingEndsLikeAnyWatch(t *testing.T) {
	fill := func(h *Hub[int]) {
		for i := range 100 {
			h.Publish("k", upd(strconv.Itoa(i%20), i))
		}
	}
	t.Run("cancel", func(t *testing.T) {
		h, ch, cancel := coalescing(t, 1, false, Hooks[int]{})
		fill(h)
		cancel()
		for range ch {
		}
		for end := time.Now().Add(5 * time.Second); h.Watching("k"); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the cancelled watch is still registered")
			}
		}
	})
	t.Run("close", func(t *testing.T) {
		h, ch, _ := coalescing(t, 1, false, Hooks[int]{})
		fill(h)
		h.Close()
		for range ch {
		}
	})
	t.Run("fail", func(t *testing.T) {
		h, ch, _ := coalescing(t, 1, false, Hooks[int]{})
		fill(h)
		h.Fail("k", store.ErrDecode)
		h.Publish("k", upd("late", 1))
		last := map[string]int{}
		var err error
		for e := range ch {
			if err = e.Err; err == nil {
				last[e.Name] = e.Object
			}
		}
		if !errors.Is(err, store.ErrDecode) {
			t.Errorf("ended with %v, want ErrDecode", err)
		}
		if _, late := last["late"]; late || len(last) != 20 {
			t.Errorf("%d keys delivered before the error (late: %v), want 20", len(last), late)
		}
		for k, v := range last {
			if v < 80 {
				t.Errorf("%s = %d, want its last value", k, v)
			}
		}
	})
}

// Watches that merge and one that does not share the published events. Run
// with -race: merging must not write to them.
func TestCoalescingWatchersAreIndependent(t *testing.T) {
	h := New[int]()
	defer h.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const n = 20_000
	state := map[string]int{}
	var evs []*store.Event[int]
	r := rand.New(rand.NewPCG(1, 2))
	for i := range n {
		k := strconv.Itoa(r.IntN(30))
		_, has := state[k]
		e := &store.Event[int]{Kind: "k", Name: k, EventType: store.EventTypeCreate, Object: i}
		switch {
		case has && r.IntN(3) == 0:
			e.EventType = store.EventTypeDelete
			delete(state, k)
		case has:
			e.EventType = store.EventTypeUpdate
			state[k] = i
		default:
			state[k] = i
		}
		evs = append(evs, e)
	}
	var wg sync.WaitGroup
	for w := range 5 {
		cfg := &store.WatchCfg[int]{BufferSize: 1 << w, Coalesce: true}
		if w == 4 {
			cfg = &store.WatchCfg[int]{BufferSize: n}
		}
		ch, err := h.Subscribe(ctx, "k", cfg, Hooks[int]{})
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			view := map[string]int{}
			seen := 0
			timeout := time.After(20 * time.Second)
			for e := range ch {
				seen++
				if e.Err != nil {
					t.Errorf("watcher %d: %v", w, e.Err)
					return
				}
				if _, has := view[e.Name]; has && e.EventType == store.EventTypeCreate || !has && e.EventType == store.EventTypeUpdate {
					t.Errorf("watcher %d: %s for %s, has it: %v", w, e.EventType, e.Name, has)
					return
				}
				if e.EventType == store.EventTypeDelete {
					delete(view, e.Name)
				} else {
					view[e.Name] = e.Object
				}
				if w == 4 && seen < n {
					continue
				}
				if e.Name == "end" {
					break
				}
				select {
				case <-timeout:
					t.Errorf("watcher %d timed out", w)
					return
				default:
				}
				if w == 4 && seen == n+1 {
					break
				}
			}
			delete(view, "end")
			if !maps.Equal(view, state) {
				t.Errorf("watcher %d ended with %v, want %v", w, view, state)
			}
		}()
	}
	for _, e := range evs {
		h.Publish("k", e)
	}
	h.Publish("k", &store.Event[int]{Kind: "k", Name: "end", EventType: store.EventTypeCreate})
	wg.Wait()
}
