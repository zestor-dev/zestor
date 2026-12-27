package gomap_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
)

// These tests run in a synctest bubble. synctest.Wait returns once every
// goroutine is blocked, so what a consumer that is not reading has waiting is
// exact. A delivery goroutine that outlives its watch fails the test.

var errRejected = errors.New("rejected")

func eachStore(t *testing.T, f func(t *testing.T, s store.Store[int])) {
	for name, open := range map[string]func(store.StoreOptions[int]) store.Store[int]{
		"plain":   gomap.NewMemStore[int],
		"indexed": gomap.NewIndexedMemStore[int],
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := open(store.StoreOptions[int]{ValidateFns: map[string]store.ValidateFunc[int]{
					"k": func(v int) error {
						if v < 0 {
							return errRejected
						}
						return nil
					},
				}})
				defer s.Close()
				f(t, s)
			})
		})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func set(t *testing.T, s store.Store[int], key string, v int) {
	t.Helper()
	_, err := s.Set(context.Background(), "k", key, v)
	must(t, err)
}

func del(t *testing.T, s store.Store[int], key string) {
	t.Helper()
	_, _, err := s.Delete(context.Background(), "k", key)
	must(t, err)
}

func update(t *testing.T, s store.Store[int], fn func(tx store.Tx[int]) error) {
	t.Helper()
	must(t, s.(store.Updater[int]).Update(context.Background(), fn))
}

func watch(t *testing.T, s store.Store[int], opts ...store.WatchOption[int]) (<-chan *store.Event[int], context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := s.Watch(ctx, "k", opts...)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	return ch, cancel
}

// stuck watches with a buffer of 1 and fills it, so that every later event
// merges. unstick reads the filler and returns everything after it.
func stuck(t *testing.T, s store.Store[int], opts ...store.WatchOption[int]) (unstick func() []string) {
	t.Helper()
	opts = append(opts, store.WithCoalescing[int](), store.WithBufferSize[int](1))
	ch, cancel := watch(t, s, opts...)
	const filler = 3 // the channel, the event being sent, the buffer
	for i := range filler {
		set(t, s, fmt.Sprintf("~%d", i), 0)
		synctest.Wait()
	}
	return func() (got []string) {
		t.Helper()
		for {
			synctest.Wait()
			select {
			case ev := <-ch:
				if ev.Name[0] != '~' {
					got = append(got, format(ev))
				}
			default:
				cancel()
				synctest.Wait()
				if ev, ok := <-ch; ok {
					t.Errorf("event after the last one: %+v", ev)
				}
				return got
			}
		}
	}
}

func format(ev *store.Event[int]) string {
	if ev.Err != nil {
		return ev.Err.Error()
	}
	s := fmt.Sprintf("%s %s %d", ev.EventType, ev.Name, ev.Object)
	if ev.Replay {
		s = "replayed " + s
	}
	return s
}

// What a consumer that fell behind receives for each way of writing. The store
// holds a=1 and b=1 when the watch starts.
func TestCoalescingEveryWrite(t *testing.T) {
	ctx := context.Background()
	inc := func(v int) (int, error) { return v + 1, nil }
	tests := []struct {
		name string
		do   func(t *testing.T, s store.Store[int])
		want []string
	}{
		{"Set", func(t *testing.T, s store.Store[int]) {
			set(t, s, "a", 2)
			set(t, s, "a", 3)
			set(t, s, "new", 1)
			set(t, s, "new", 2)
		}, []string{"update a 3", "create new 2"}},
		{"SetFn", func(t *testing.T, s store.Store[int]) {
			for range 5 {
				_, err := s.SetFn(ctx, "k", "a", inc)
				must(t, err)
			}
		}, []string{"update a 6"}},
		{"SetMany", func(t *testing.T, s store.Store[int]) {
			must(t, s.SetMany(ctx, "k", map[string]int{"c": 1, "b": 2, "a": 2}))
			must(t, s.SetMany(ctx, "k", map[string]int{"d": 1, "c": 2, "a": 2}))
		}, []string{"update a 2", "update b 2", "create c 2", "create d 1"}},
		{"Delete", func(t *testing.T, s store.Store[int]) {
			set(t, s, "a", 5)
			del(t, s, "a")
			del(t, s, "b")
			del(t, s, "missing")
		}, []string{"delete a 5", "delete b 1"}},
		{"create then delete", func(t *testing.T, s store.Store[int]) {
			set(t, s, "new", 1)
			del(t, s, "new")
		}, []string{"delete new 1"}},
		{"create, delete, create", func(t *testing.T, s store.Store[int]) {
			set(t, s, "new", 1)
			del(t, s, "new")
			set(t, s, "new", 2)
		}, []string{"create new 2"}},
		{"delete then create", func(t *testing.T, s store.Store[int]) {
			del(t, s, "a")
			set(t, s, "a", 2)
		}, []string{"update a 2"}},
		{"delete then create with the same value", func(t *testing.T, s store.Store[int]) {
			del(t, s, "a")
			set(t, s, "a", 1)
		}, []string{"update a 1"}},
		{"Update", func(t *testing.T, s store.Store[int]) {
			update(t, s, func(tx store.Tx[int]) error {
				_, err := tx.Set("k", "b", 2)
				_, _, derr := tx.Delete("k", "a")
				_, cerr := tx.Set("k", "new", 1)
				return errors.Join(err, derr, cerr)
			})
			update(t, s, func(tx store.Tx[int]) error {
				_, err := tx.Set("k", "a", 9)
				_, _, derr := tx.Delete("k", "new")
				return errors.Join(err, derr)
			})
		}, []string{"update b 2", "update a 9", "delete new 1"}},
		{"writes that change nothing", func(t *testing.T, s store.Store[int]) {
			set(t, s, "a", 1)
			must(t, s.SetMany(ctx, "k", map[string]int{"a": 1, "b": 1}))
			_, err := s.SetFn(ctx, "k", "a", func(v int) (int, error) { return v, nil })
			must(t, err)
		}, nil},
		{"rejected writes", func(t *testing.T, s store.Store[int]) {
			set(t, s, "a", 2)
			_, serr := s.Set(ctx, "k", "a", -1)
			merr := s.SetMany(ctx, "k", map[string]int{"b": 2, "a": -1})
			_, ferr := s.SetFn(ctx, "k", "a", func(int) (int, error) { return -1, nil })
			_, gerr := s.SetFn(ctx, "k", "a", func(int) (int, error) { return 7, errRejected })
			uerr := s.(store.Updater[int]).Update(ctx, func(tx store.Tx[int]) error {
				_, err := tx.Set("k", "b", 9)
				return errors.Join(err, errRejected)
			})
			for i, err := range []error{serr, merr, ferr, gerr, uerr} {
				if !errors.Is(err, errRejected) {
					t.Errorf("write %d: %v, want a rejection", i, err)
				}
			}
		}, []string{"update a 2"}},
		{"another kind", func(t *testing.T, s store.Store[int]) {
			_, err := s.Set(ctx, "other", "a", 7)
			must(t, err)
		}, nil},
		{"a changing key keeps its place", func(t *testing.T, s store.Store[int]) {
			for i := 2; i < 50; i++ {
				set(t, s, "a", i)
				if i == 2 {
					set(t, s, "b", 2)
				}
			}
		}, []string{"update a 49", "update b 2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, s store.Store[int]) {
				must(t, s.SetMany(ctx, "k", map[string]int{"a": 1, "b": 1}))
				unstick := stuck(t, s)
				tt.do(t, s)
				if got := unstick(); !slices.Equal(got, tt.want) {
					t.Errorf("got %q, want %q", got, tt.want)
				}
			})
		})
	}
}

func TestCoalescingWithEventTypes(t *testing.T) {
	const c, u, d = store.EventTypeCreate, store.EventTypeUpdate, store.EventTypeDelete
	for _, tt := range []struct {
		types []store.EventType
		want  []string
	}{
		{[]store.EventType{c}, []string{"create new 1", "create back 2"}},
		{[]store.EventType{u}, []string{"update a 3", "update new 2"}},
		{[]store.EventType{d}, []string{"delete gone 1", "delete back 1"}},
		{[]store.EventType{c, d}, []string{"delete gone 1", "create new 1", "create back 2"}},
		{[]store.EventType{c, u}, []string{"update a 3", "create new 2", "create back 2"}},
		{[]store.EventType{u, d}, []string{"update a 3", "delete gone 1", "delete back 1", "update new 2"}},
		{[]store.EventType{c, u, d}, []string{"update a 3", "delete gone 1", "create new 2", "update back 2"}},
		{[]store.EventType{}, nil},
	} {
		t.Run(fmt.Sprint(tt.types), func(t *testing.T) {
			eachStore(t, func(t *testing.T, s store.Store[int]) {
				must(t, s.SetMany(context.Background(), "k", map[string]int{"a": 1, "gone": 1, "back": 1, "~0": 1, "~1": 1, "~2": 1}))
				ch, cancel := watch(t, s, store.WithCoalescing[int](), store.WithBufferSize[int](1), store.WithEventTypes[int](tt.types...))
				defer cancel()
				// Each of these is one event whatever the filter is.
				for i := range 3 {
					key := fmt.Sprintf("~%d", i)
					switch {
					case slices.Contains(tt.types, u):
						set(t, s, key, 2)
					case slices.Contains(tt.types, d):
						del(t, s, key)
					default:
						set(t, s, key+"+", 1)
					}
					synctest.Wait()
				}
				set(t, s, "a", 2)
				del(t, s, "gone")
				set(t, s, "new", 1)
				del(t, s, "back")
				set(t, s, "back", 2)
				set(t, s, "a", 3)
				set(t, s, "new", 2)
				var got []string
				for synctest.Wait(); len(ch) > 0; synctest.Wait() {
					if ev := <-ch; ev.Name[0] != '~' {
						got = append(got, format(ev))
					}
				}
				if !slices.Equal(got, tt.want) {
					t.Errorf("got %q, want %q", got, tt.want)
				}
			})
		})
	}
}

// A consumer that stays within its buffer must not be able to tell that
// coalescing is on, up to and including the last event that fits.
func TestCoalescingIsInvisibleWithinTheBuffer(t *testing.T) {
	for _, size := range []int{0, 1, 5} { // 0 is the default size
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			eachStore(t, func(t *testing.T, s store.Store[int]) {
				ch, cancel := watch(t, s, store.WithCoalescing[int](), store.WithBufferSize[int](size))
				defer cancel()
				room := size
				if size == 0 {
					room = store.DefaultWatchBufferSize
				}
				for round := range 3 {
					// The channel holds one more.
					for i := range room + 1 {
						set(t, s, "a", round*1000+i)
						synctest.Wait()
					}
					for i := range room + 1 {
						if ev := <-ch; ev.Object != round*1000+i {
							t.Fatalf("round %d: event %d carries %d", round, i, ev.Object)
						}
						synctest.Wait()
					}
					// One event too many merges. The next round shows that
					// catching up ends the merging.
					for i := range room + 10 {
						set(t, s, "a", 100_000+i)
						synctest.Wait()
					}
					n := 0
					for ; len(ch) > 0; synctest.Wait() {
						<-ch
						n++
					}
					if n != 3 {
						t.Fatalf("round %d: %d events for one key, want the channel, the one being sent, and the merged rest", round, n)
					}
				}
			})
		})
	}
}

func TestCoalescingBehindReplay(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Store[int]) {
		must(t, s.SetMany(context.Background(), "k", map[string]int{"a": 1, "b": 1, "c": 1}))
		ch, cancel := watch(t, s, store.WithCoalescing[int](), store.WithBufferSize[int](1), store.WithInitialReplay[int]())
		defer cancel()
		for i := range 10 {
			set(t, s, "c", 2+i)
			set(t, s, "new", i)
		}
		del(t, s, "a")
		var got []string
		for synctest.Wait(); len(ch) > 0; synctest.Wait() {
			got = append(got, format(<-ch))
		}
		want := []string{
			"replayed create a 1", "replayed create b 1", "replayed create c 1",
			"update c 11", "create new 9", "delete a 1",
		}
		if !slices.Equal(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})
}

// A consumer that never reads must not slow down writers or other watchers, or
// change what they see.
func TestCoalescingStuckConsumerAffectsNobodyElse(t *testing.T) {
	eachStore(t, func(t *testing.T, s store.Store[int]) {
		_, cancel := watch(t, s, store.WithCoalescing[int](), store.WithBufferSize[int](1))
		defer cancel()
		every, cancelEvery := watch(t, s)
		defer cancelEvery()
		small, cancelSmall := watch(t, s, store.WithBufferSize[int](1))
		defer cancelSmall()
		for i := range 500 {
			set(t, s, "a", i)
			if ev := <-every; ev.Object != i {
				t.Fatalf("event %d carries %d", i, ev.Object)
			}
		}
		// Without the option a slow watch still overflows.
		var end error
		for ev := range small {
			end = ev.Err
		}
		if !errors.Is(end, store.ErrWatchOverflow) {
			t.Errorf("watch without coalescing ended with %v", end)
		}
	})
}

func TestCoalescingEndsWithItsStoreOrContext(t *testing.T) {
	for _, how := range []string{"close", "cancel"} {
		t.Run(how, func(t *testing.T) {
			eachStore(t, func(t *testing.T, s store.Store[int]) {
				ch, cancel := watch(t, s, store.WithCoalescing[int](), store.WithBufferSize[int](1))
				defer cancel()
				for i := range 100 {
					set(t, s, fmt.Sprint(i), i)
				}
				synctest.Wait()
				if how == "close" {
					must(t, s.Close())
				} else {
					cancel()
				}
				synctest.Wait()
				n := 0
				for ev := range ch {
					if n++; ev.Err != nil {
						t.Errorf("a full channel cannot take an error, got %v", ev.Err)
					}
				}
				if n != 1 {
					t.Errorf("%d events left, want the one in the channel", n)
				}
			})
		})
	}
}

// The memory a stuck consumer holds depends on the number of keys, not on the
// number of writes.
func TestCoalescingMemoryIsBounded(t *testing.T) {
	s := gomap.NewMemStore[string](store.StoreOptions[string]{})
	defer s.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := s.Watch(ctx, "k", store.WithCoalescing[string](), store.WithBufferSize[string](1)); err != nil {
		t.Fatal(err)
	}
	const keys, size = 50, 4 << 10
	write := func(rounds int) uint64 {
		for i := range rounds * keys {
			if _, err := s.Set(ctx, "k", fmt.Sprint(i%keys), strings.Repeat("x", size-4)+fmt.Sprintf("%04d", i%9973)); err != nil {
				t.Fatal(err)
			}
		}
		// The last events may still be on their way into the queue.
		time.Sleep(50 * time.Millisecond)
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := write(10)
	after := write(400) // 80 MB of values
	if after > before+10*keys*size {
		t.Errorf("heap grew from %d to %d KB", before>>10, after>>10)
	}
}

// runScript turns each byte of script into a write or a read, on a store with
// one watch that receives every event and one that merges. It then compares
// both with the store and with each other.
func runScript(t *testing.T, s store.Store[int], script []byte, buffer int, replay bool) {
	t.Helper()
	ctx := context.Background()
	const nKeys = 5
	model := map[string]int{}
	if replay {
		model = map[string]int{"k0": 0, "k1": 0}
		must(t, s.SetMany(ctx, "k", model))
	}
	opts := []store.WatchOption[int]{store.WithBufferSize[int](1 << 20)}
	if replay {
		opts = append(opts, store.WithInitialReplay[int]())
	}
	every, cancelEvery := watch(t, s, opts...)
	defer cancelEvery()
	merged, cancelMerged := watch(t, s, append(opts, store.WithBufferSize[int](buffer), store.WithCoalescing[int]())...)
	defer cancelMerged()

	var gotAll, gotMerged []*store.Event[int]
	view := map[string]int{}
	read := func(ch <-chan *store.Event[int], into *[]*store.Event[int]) bool {
		select {
		case ev := <-ch:
			if ev.Err != nil {
				t.Fatalf("watch ended: %v", ev.Err)
			}
			*into = append(*into, ev)
			return true
		default:
			return false
		}
	}
	take := func() bool {
		if !read(merged, &gotMerged) {
			return false
		}
		ev := gotMerged[len(gotMerged)-1]
		_, has := view[ev.Name]
		switch ev.EventType {
		case store.EventTypeDelete:
			delete(view, ev.Name)
		case store.EventTypeCreate:
			if has {
				t.Fatalf("create for %s, which the consumer has", ev.Name)
			}
			view[ev.Name] = ev.Object
		case store.EventTypeUpdate:
			if !has {
				t.Fatalf("update for %s, which the consumer does not have", ev.Name)
			}
			view[ev.Name] = ev.Object
		}
		return true
	}

	n := 0
	for _, b := range script {
		key := fmt.Sprintf("k%d", int(b>>4)%nKeys)
		other := fmt.Sprintf("k%d", int(b>>5)%nKeys)
		n++
		switch b & 0xf {
		case 0, 1, 2, 3:
			set(t, s, key, n)
			model[key] = n
		case 4, 5:
			del(t, s, key)
			delete(model, key)
		case 6:
			must(t, s.SetMany(ctx, "k", map[string]int{key: n, other: n}))
			model[key], model[other] = n, n
		case 7:
			_, err := s.SetFn(ctx, "k", key, func(int) (int, error) { return n, nil })
			if _, ok := model[key]; ok {
				must(t, err)
				model[key] = n
			} else if !errors.Is(err, store.ErrKeyNotFound) {
				t.Fatalf("SetFn on a missing key: %v", err)
			}
		case 8, 9:
			update(t, s, func(tx store.Tx[int]) error {
				_, _, derr := tx.Delete("k", key)
				_, serr := tx.Set("k", other, n)
				return errors.Join(derr, serr)
			})
			delete(model, key)
			model[other] = n
		case 10: // settle without reading
			synctest.Wait()
		default:
			synctest.Wait()
			take()
		}
	}
	for synctest.Wait(); take(); synctest.Wait() {
	}
	for ; read(every, &gotAll); synctest.Wait() {
	}

	want, err := s.List(ctx, "k")
	must(t, err)
	if !maps.Equal(want, model) {
		t.Fatalf("store has %v, model %v", want, model)
	}
	if !maps.Equal(view, want) {
		t.Fatalf("consumer has %v, store has %v", view, want)
	}
	// Merging may only leave values out. It must not invent, repeat or reorder
	// what happened to a key.
	if len(gotMerged) > len(gotAll) {
		t.Fatalf("%d merged events for %d changes", len(gotMerged), len(gotAll))
	}
	for i := range nKeys {
		key := fmt.Sprintf("k%d", i)
		all := gotAll
		for _, ev := range gotMerged {
			if ev.Name != key {
				continue
			}
			j := slices.IndexFunc(all, func(a *store.Event[int]) bool {
				return a.Name == key && a.Object == ev.Object && a.Replay == ev.Replay &&
					(a.EventType == store.EventTypeDelete) == (ev.EventType == store.EventTypeDelete)
			})
			if j < 0 {
				t.Fatalf("%s %s %d is not in the rest of the full stream", ev.EventType, ev.Name, ev.Object)
			}
			all = all[j+1:]
		}
	}
}

func TestCoalescingRandomScripts(t *testing.T) {
	seeds := uint64(400)
	if testing.Short() {
		seeds = 100
	}
	for _, indexed := range []bool{false, true} {
		t.Run(fmt.Sprintf("indexed=%v", indexed), func(t *testing.T) {
			for seed := range seeds {
				r := rand.New(rand.NewPCG(seed, 3))
				script := make([]byte, r.IntN(150))
				for i := range script {
					script[i] = byte(r.Uint32())
				}
				scriptInBubble(t, script, 1+r.IntN(6), seed%2 == 0, indexed)
				if t.Failed() {
					t.Fatalf("seed %d", seed)
				}
			}
		})
	}
}

func scriptInBubble(t *testing.T, script []byte, buffer int, replay, indexed bool) {
	synctest.Test(t, func(t *testing.T) {
		open := gomap.NewMemStore[int]
		if indexed {
			open = gomap.NewIndexedMemStore[int]
		}
		s := open(store.StoreOptions[int]{})
		defer s.Close()
		runScript(t, s, script, buffer, replay)
	})
}

// Run with: go test -fuzz FuzzCoalescing ./store/gomap
func FuzzCoalescing(f *testing.F) {
	f.Add([]byte{0x00, 0x04, 0x00, 0x0b}, uint8(1), true, false)
	f.Add([]byte{0x00, 0x18, 0x26, 0x0b, 0x07, 0x44}, uint8(2), false, true)
	f.Fuzz(func(t *testing.T, script []byte, buffer uint8, replay, indexed bool) {
		if len(script) > 500 {
			t.Skip()
		}
		scriptInBubble(t, script, 1+int(buffer%8), replay, indexed)
	})
}
