package storetest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
)

// RunCoalescing exercises store.WithCoalescing. It is separate from Run so that
// a store that does not support the option can still use Run.
func RunCoalescing(t *testing.T, cfg Config) {
	t.Helper()
	t.Run("KeepsEveryEventWithinBuffer", func(t *testing.T) { testCoalescingKeepsEveryEventWithinBuffer(t, cfg) })
	t.Run("MergesPerKey", func(t *testing.T) { testCoalescingMergesPerKey(t, cfg) })
	t.Run("Converges", func(t *testing.T) { testCoalescingConverges(t, cfg) })
}

// Merging starts only past BufferSize. Below it, no value may be left out.
func testCoalescingKeepsEveryEventWithinBuffer(t *testing.T, cfg Config) {
	const n = 40
	write, read := openPair(t, cfg)
	ch := watchCtx(t, cfg, read, "k", store.WithCoalescing[Value](), store.WithBufferSize[Value](n))
	for i := range n {
		mustSet(t, write, "k", "a", Value{N: i})
	}
	for i, ev := range recvN(t, cfg, ch, n) {
		if ev.Object.N != i {
			t.Fatalf("event %d carries N=%d", i, ev.Object.N)
		}
	}
}

// The consumer does not read until every write is done, so all but the first
// few events must have been merged.
func testCoalescingMergesPerKey(t *testing.T, cfg Config) {
	write, read := openPair(t, cfg)
	ctx := context.Background()
	for _, k := range []string{"stays", "goes", "back"} {
		mustSet(t, write, "k", k, Value{N: 1})
	}
	ch := watchCtx(t, cfg, read, "k", store.WithCoalescing[Value](), store.WithBufferSize[Value](2))
	del := func(k string) {
		t.Helper()
		if existed, _, err := write.Delete(ctx, "k", k); err != nil || !existed {
			t.Fatalf("Delete(%q) = %v, %v", k, existed, err)
		}
	}
	// Fills the channel, the event being sent, and the buffer.
	const filler = 10
	for i := range filler {
		mustSet(t, write, "k", fmt.Sprintf("filler%d", i), Value{})
	}
	for i := 2; i <= 30; i++ {
		mustSet(t, write, "k", "stays", Value{N: i})
	}
	mustSet(t, write, "k", "temp", Value{})
	del("temp")
	mustSet(t, write, "k", "goes", Value{N: 2})
	del("goes")
	del("back")
	mustSet(t, write, "k", "back", Value{N: 2})
	mustSet(t, write, "k", "last", Value{N: 1})

	// Let the watch receive everything before the first read. Events of a remote
	// or shared store can still be on their way after the write returned.
	time.Sleep(cfg.settleDelay())
	var got []string
	for {
		ev := recv(t, cfg, ch)
		if ev.EventType == store.EventTypeError {
			t.Fatalf("watch ended: %v", ev.Err)
		}
		if len(ev.Name) >= 6 && ev.Name[:6] == "filler" {
			continue
		}
		got = append(got, fmt.Sprintf("%s %s %d", ev.EventType, ev.Name, ev.Object.N))
		if ev.Name == "last" {
			break
		}
	}
	want := []string{"update stays 30", "delete temp 0", "delete goes 2", "update back 2", "create last 1"}
	if !slices.Equal(got, want) {
		t.Errorf("events %q, want %q", got, want)
	}
	expectNoEvent(t, cfg, ch)
}

// Concurrent writers use every kind of write while a consumer with a tiny
// buffer reads in bursts. It must end with exactly the store's state. With
// replay it also reads keys from the store directly, as a consumer of several
// kinds does, so events can be older or newer than what it knows.
func testCoalescingConverges(t *testing.T, cfg Config) {
	const (
		nWriters  = 4
		perWriter = 60
		nKeys     = 12
	)
	for _, replay := range []bool{false, true} {
		t.Run(fmt.Sprintf("replay=%v", replay), func(t *testing.T) {
			write, read := openPair(t, cfg)
			ctx := context.Background()
			opts := []store.WatchOption[Value]{store.WithCoalescing[Value](), store.WithBufferSize[Value](3)}
			if replay {
				initial := map[string]Value{}
				for i := range nKeys {
					initial[fmt.Sprintf("k%d", i)] = Value{N: -1}
				}
				if err := write.SetMany(ctx, "k", initial); err != nil {
					t.Fatal(err)
				}
				opts = append(opts, store.WithInitialReplay[Value]())
			}
			ch := watchCtx(t, cfg, read, "k", opts...)

			var wg sync.WaitGroup
			t.Cleanup(wg.Wait) // before the stores close, also when the test fails early
			for w := range nWriters {
				s := targetsOf(write, read)[w%len(targetsOf(write, read))]
				wg.Add(1)
				go func() {
					defer wg.Done()
					r := rand.New(rand.NewPCG(uint64(w), 7))
					for i := range perWriter {
						key := func() string { return fmt.Sprintf("k%d", r.IntN(nKeys)) }
						v := Value{Name: fmt.Sprint(w), N: i}
						var err error
						switch r.IntN(5) {
						case 0, 1:
							_, err = s.Set(ctx, "k", key(), v)
						case 2:
							_, _, err = s.Delete(ctx, "k", key())
						case 3:
							err = s.SetMany(ctx, "k", map[string]Value{key(): v, key(): v, key(): v})
						case 4:
							u, ok := s.(store.Updater[Value])
							if !ok {
								_, err = s.SetFn(ctx, "k", key(), func(Value) (Value, error) { return v, nil })
								if errors.Is(err, store.ErrKeyNotFound) {
									err = nil
								}
								break
							}
							err = u.Update(ctx, func(tx store.Tx[Value]) error {
								_, _, derr := tx.Delete("k", key())
								_, serr := tx.Set("k", key(), v)
								return errors.Join(derr, serr)
							})
						}
						if err != nil {
							t.Error(err)
						}
					}
				}()
			}
			written := make(chan struct{})
			go func() { wg.Wait(); close(written) }()

			view := map[string]Value{}
			apply := func(ev *store.Event[Value]) {
				if ev == nil || ev.EventType == store.EventTypeError {
					t.Fatalf("watch ended: %+v", ev)
				}
				// An update for an unknown key is allowed. A remote watch merges
				// on both sides: the server can send only the delete of a key
				// the consumer never saw, and the client then takes the create
				// after it for an update.
				if _, has := view[ev.Name]; !replay && has && ev.EventType == store.EventTypeCreate {
					t.Fatalf("create for %s, which the consumer already has", ev.Name)
				}
				if ev.EventType == store.EventTypeDelete {
					delete(view, ev.Name)
				} else {
					view[ev.Name] = ev.Object
				}
			}
			for n, writing := 0, true; writing; n++ {
				if n%20 == 19 {
					time.Sleep(5 * time.Millisecond)
				}
				if replay && n%3 == 0 {
					k := fmt.Sprintf("k%d", n%nKeys)
					if v, ok, err := read.Get(ctx, "k", k); err != nil {
						t.Fatal(err)
					} else if ok {
						view[k] = v
					} else {
						delete(view, k)
					}
				}
				select {
				case ev := <-ch:
					apply(ev)
				case <-written:
					writing = false
				}
			}
			want, err := read.List(ctx, "k")
			if err != nil {
				t.Fatal(err)
			}
			deadline := time.After(cfg.eventDelay())
			for !maps.Equal(view, want) {
				select {
				case ev := <-ch:
					apply(ev)
				case <-deadline:
					t.Fatalf("consumer did not converge:\n%s", stateDiff("consumer", "store", view, want))
				}
			}
			// Whatever is still queued must leave the state as it is.
			quiet := time.After(cfg.settleDelay())
			for {
				select {
				case ev := <-ch:
					apply(ev)
					continue
				case <-quiet:
				}
				break
			}
			if !maps.Equal(view, want) {
				t.Errorf("state changed after the writers stopped:\n%s", stateDiff("consumer", "store", view, want))
			}
		})
	}
}
