package remote_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
	"github.com/zestor-dev/zestor/store/storetest"
)

// watchSpy records how the server opens its watches.
type watchSpy struct {
	store.Store[storetest.Value]
	opened chan store.WatchCfg[storetest.Value]
}

func (s *watchSpy) Watch(ctx context.Context, kind string, opts ...store.WatchOption[storetest.Value]) (<-chan *store.Event[storetest.Value], error) {
	var cfg store.WatchCfg[storetest.Value]
	for _, o := range opts {
		o(&cfg)
	}
	s.opened <- cfg
	return s.Store.Watch(ctx, kind, opts...)
}

// The server has to merge as well. Events it cannot send, because the client's
// connection is slow, would otherwise overflow its own watch.
func TestCoalescingReachesTheServer(t *testing.T) {
	for _, p := range protocols {
		t.Run(p.name, func(t *testing.T) {
			spy := &watchSpy{
				Store:  gomap.NewMemStore[storetest.Value](store.StoreOptions[storetest.Value]{}),
				opened: make(chan store.WatchCfg[storetest.Value], 1),
			}
			client := serve(t, spy, p)()
			t.Cleanup(func() { _ = spy.Close() })
			for _, want := range []bool{true, false} {
				var opts []store.WatchOption[storetest.Value]
				if want {
					opts = append(opts, store.WithCoalescing[storetest.Value]())
				}
				ctx, cancel := context.WithCancel(context.Background())
				if _, err := client.Watch(ctx, "k", opts...); err != nil {
					t.Fatal(err)
				}
				if cfg := <-spy.opened; cfg.Coalesce != want {
					t.Errorf("server opened its watch with Coalesce=%v, want %v", cfg.Coalesce, want)
				}
				cancel()
			}
		})
	}
}

// Large values fill the connection faster than it drains, so the server falls
// behind too. The consumer must still end with the latest value of every key.
func TestCoalescingSurvivesABurst(t *testing.T) {
	const keys, rounds = 20, 200
	for _, p := range protocols {
		t.Run(p.name, func(t *testing.T) {
			s := gomap.NewMemStore[storetest.Value](store.StoreOptions[storetest.Value]{})
			client := serve(t, s, p)()
			t.Cleanup(func() { _ = s.Close() })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ch, err := client.Watch(ctx, "k", store.WithCoalescing[storetest.Value](), store.WithBufferSize[storetest.Value](4))
			if err != nil {
				t.Fatal(err)
			}
			big := strings.Repeat("x", 4<<10)
			for i := range rounds {
				for k := range keys {
					if _, err := s.Set(ctx, "k", fmt.Sprint(k), storetest.Value{Name: big, N: i}); err != nil {
						t.Fatal(err)
					}
				}
			}
			last := map[string]int{}
			done := 0
			for deadline := time.After(10 * time.Second); done < keys; {
				select {
				case ev := <-ch:
					if ev.Err != nil {
						t.Fatalf("watch ended: %v", ev.Err)
					}
					if ev.Object.N < last[ev.Name] {
						t.Fatalf("key %s went back from %d to %d", ev.Name, last[ev.Name], ev.Object.N)
					}
					last[ev.Name] = ev.Object.N
					if ev.Object.N == rounds-1 {
						done++
					}
				case <-deadline:
					t.Fatalf("%d of %d keys reached the last value", done, keys)
				}
			}
		})
	}
}
