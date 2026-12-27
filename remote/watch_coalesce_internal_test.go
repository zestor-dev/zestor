package remote

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
)

func newCoalescingWatch(t *testing.T, capacity int) *watch[int] {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	w := &watch[int]{
		kind:     "k",
		ctx:      ctx,
		cancel:   cancel,
		capacity: capacity,
		coalesce: true,
		wants:    func(store.EventType) bool { return true },
		out:      make(chan *store.Event[int], 1),
		notify:   make(chan struct{}, 1),
		stop:     make(chan struct{}),
	}
	t.Cleanup(func() { cancel(); w.wg.Wait() })
	return w
}

func (w *watch[T]) start() {
	w.wg.Add(1)
	go w.deliver()
}

func pushAll(t *testing.T, w *watch[int], evs ...*store.Event[int]) {
	t.Helper()
	for _, ev := range evs {
		if !w.push(ev) {
			t.Fatalf("push of %s refused", ev.Name)
		}
	}
}

func event(et store.EventType, name string, v int) *store.Event[int] {
	return &store.Event[int]{Kind: "k", Name: name, EventType: et, Object: v}
}

func replayed(name string, v int) *store.Event[int] {
	ev := event(store.EventTypeCreate, name, v)
	ev.Replay = true
	return ev
}

// drain reads until the channel closes, or until n events if n is positive.
func drain(t *testing.T, w *watch[int], n int) (got []string, end error) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for n <= 0 || len(got) < n {
		select {
		case ev, ok := <-w.out:
			if !ok {
				return got, end
			}
			if ev.Err != nil {
				end = ev.Err
				continue
			}
			got = append(got, fmt.Sprintf("%s %s %d", ev.EventType, ev.Name, ev.Object))
		case <-deadline:
			t.Fatalf("timed out after %q", got)
		}
	}
	return got, end
}

// Everything is queued before delivery starts, so what is merged is exact.
func TestCoalescingMergesBehindReplayAndDrainsBeforeTheEnd(t *testing.T) {
	w := newCoalescingWatch(t, 1)
	pushAll(t, w,
		replayed("a", 1), replayed("b", 1),
		event(store.EventTypeUpdate, "a", 2), event(store.EventTypeUpdate, "a", 3),
		event(store.EventTypeDelete, "b", 1), event(store.EventTypeCreate, "c", 1),
	)
	w.finish(ErrDisconnected)
	w.start()
	got, end := drain(t, w, 0)
	want := []string{"create a 1", "create b 1", "update a 3", "delete b 1", "create c 1"}
	if !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	if !errors.Is(end, ErrDisconnected) {
		t.Errorf("ended with %v, want ErrDisconnected", end)
	}
}

func TestCoalescingKeepsEverythingUpToCapacity(t *testing.T) {
	w := newCoalescingWatch(t, 3)
	pushAll(t, w, event(store.EventTypeCreate, "a", 1), event(store.EventTypeUpdate, "a", 2), event(store.EventTypeUpdate, "a", 3))
	w.start()
	got, _ := drain(t, w, 3)
	if want := []string{"create a 1", "update a 2", "update a 3"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
}

// A consumer that never reads must cost one event per key, whether it is stuck
// in the replay or after it. Once it catches up, merging must stop.
func TestCoalescingBoundsAStuckConsumer(t *testing.T) {
	const keys, capacity = 10, 4
	for _, replay := range []int{0, 50} {
		t.Run(fmt.Sprintf("replay=%d", replay), func(t *testing.T) {
			w := newCoalescingWatch(t, capacity)
			for i := range replay {
				pushAll(t, w, replayed(fmt.Sprintf("r%d", i), 0))
			}
			w.start()
			for i := range 5000 {
				pushAll(t, w, event(store.EventTypeUpdate, fmt.Sprintf("k%d", i%keys), i))
			}
			waiting := func() (live, queued int, merging bool) {
				w.mu.Lock()
				defer w.mu.Unlock()
				return w.live, len(w.queue), w.merged != nil
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				live, queued, merging := waiting()
				if merging && live <= keys+1 && queued <= replay {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%d live and %d queued events wait, merging %v", live, queued, merging)
				}
				time.Sleep(time.Millisecond)
			}

			last := map[string]int{}
			for len(last) < keys || slices.Min(values(last)) < 5000-keys {
				select {
				case ev := <-w.out:
					if !ev.Replay {
						last[ev.Name] = ev.Object
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("stopped at %v", last)
				}
			}
			for {
				live, _, merging := waiting()
				if live == 0 && !merging {
					break
				}
				if time.Now().After(deadline.Add(5 * time.Second)) {
					t.Fatalf("caught up, but live=%d merging=%v", live, merging)
				}
				time.Sleep(time.Millisecond)
			}
			// Within capacity again, so every value has to arrive.
			for i := range capacity {
				pushAll(t, w, event(store.EventTypeUpdate, "a", i))
			}
			got, _ := drain(t, w, capacity)
			if want := []string{"update a 0", "update a 1", "update a 2", "update a 3"}; !slices.Equal(got, want) {
				t.Errorf("events %q, want %q", got, want)
			}
		})
	}
}

func values(m map[string]int) []int {
	var out []int
	for _, v := range m {
		out = append(out, v)
	}
	return out
}
