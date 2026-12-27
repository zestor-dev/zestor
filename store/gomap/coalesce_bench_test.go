package gomap_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
)

func benchWatch(b *testing.B, s store.Store[benchVal], opts ...store.WatchOption[benchVal]) <-chan *store.Event[benchVal] {
	b.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	b.Cleanup(cancel)
	ch, err := s.Watch(ctx, "k", opts...)
	if err != nil {
		b.Fatal(err)
	}
	return ch
}

func emptyBenchStore(b *testing.B) store.Store[benchVal] {
	b.Helper()
	s := gomap.NewMemStore[benchVal](store.StoreOptions[benchVal]{})
	b.Cleanup(func() { _ = s.Close() })
	return s
}

func benchKeys(n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("k%05d", i)
	}
	return keys
}

func benchSet(b *testing.B, s store.Store[benchVal], key string, n int) {
	b.Helper()
	if _, err := s.Set(context.Background(), "k", key, benchVal{N: n}); err != nil {
		b.Fatal(err)
	}
}

// BenchmarkCoalescingKeepingUp is one write and its delivery to a consumer that
// never falls behind. The option should cost nothing.
func BenchmarkCoalescingKeepingUp(b *testing.B) {
	for name, opts := range map[string][]store.WatchOption[benchVal]{
		"off": nil,
		"on":  {store.WithCoalescing[benchVal]()},
	} {
		b.Run(name, func(b *testing.B) {
			s := emptyBenchStore(b)
			ch := benchWatch(b, s, opts...)
			b.ReportAllocs()
			for i := 1; b.Loop(); i++ {
				benchSet(b, s, "a", i)
				recvBenchEvent(b, ch)
			}
		})
	}
}

// BenchmarkCoalescingStuckSet is what a writer pays per Set while a consumer
// does not read at all, against the same Set without a watch.
func BenchmarkCoalescingStuckSet(b *testing.B) {
	for _, n := range []int{1, 100, 10_000} {
		for _, watched := range []bool{false, true} {
			b.Run(fmt.Sprintf("keys=%d/watch=%v", n, watched), func(b *testing.B) {
				s := emptyBenchStore(b)
				if watched {
					benchWatch(b, s, store.WithCoalescing[benchVal](), store.WithBufferSize[benchVal](1))
				}
				keys := benchKeys(n)
				b.ReportAllocs()
				for i := 0; b.Loop(); i++ {
					benchSet(b, s, keys[i%n], i+1)
				}
			})
		}
	}
}

// BenchmarkCoalescingBurst writes a burst while nobody reads, then reads until
// the consumer has the last value of every key. rounds is how often each of the
// 1,000 keys changes. Without the option every event has to be buffered.
func BenchmarkCoalescingBurst(b *testing.B) {
	const nKeys = 1000
	for _, rounds := range []int{1, 10, 100} {
		for _, coalesce := range []bool{false, true} {
			b.Run(fmt.Sprintf("rounds=%d/coalesce=%v", rounds, coalesce), func(b *testing.B) {
				s := emptyBenchStore(b)
				opts := []store.WatchOption[benchVal]{store.WithBufferSize[benchVal](rounds * nKeys)}
				if coalesce {
					opts = []store.WatchOption[benchVal]{store.WithCoalescing[benchVal]()}
				}
				ch := benchWatch(b, s, opts...)
				keys := benchKeys(nKeys)
				b.ReportAllocs()
				read, n := 0, 0
				for b.Loop() {
					for range rounds {
						n++
						for _, k := range keys {
							benchSet(b, s, k, n)
						}
					}
					for current := 0; current < nKeys; read++ {
						if recvBenchEvent(b, ch).Object.N == n {
							current++
						}
					}
				}
				b.ReportMetric(float64(read)/float64(b.N), "events/op")
			})
		}
	}
}

// BenchmarkCoalescingSetManyBurst is one bulk write of 10,000 keys and its
// delivery. Every key changes once, so merging has a cost and no benefit.
func BenchmarkCoalescingSetManyBurst(b *testing.B) {
	for _, coalesce := range []bool{false, true} {
		b.Run(fmt.Sprintf("coalesce=%v", coalesce), func(b *testing.B) {
			s := emptyBenchStore(b)
			opts := []store.WatchOption[benchVal]{store.WithBufferSize[benchVal](benchKindSize)}
			if coalesce {
				opts = []store.WatchOption[benchVal]{store.WithCoalescing[benchVal]()}
			}
			ch := benchWatch(b, s, opts...)
			keys := benchKeys(benchKindSize)
			b.ReportAllocs()
			for i := 1; b.Loop(); i++ {
				vals := make(map[string]benchVal, len(keys))
				for _, k := range keys {
					vals[k] = benchVal{N: i}
				}
				if err := s.SetMany(context.Background(), "k", vals); err != nil {
					b.Fatal(err)
				}
				for range keys {
					recvBenchEvent(b, ch)
				}
			}
		})
	}
}

// BenchmarkCoalescingStuckNeighbours is a write delivered to one consumer that
// keeps up, next to a number that are stuck.
func BenchmarkCoalescingStuckNeighbours(b *testing.B) {
	for _, n := range []int{0, 1, 8, 64} {
		b.Run(fmt.Sprintf("stuck=%d", n), func(b *testing.B) {
			s := emptyBenchStore(b)
			for range n {
				benchWatch(b, s, store.WithCoalescing[benchVal](), store.WithBufferSize[benchVal](1))
			}
			ch := benchWatch(b, s)
			b.ReportAllocs()
			for i := 1; b.Loop(); i++ {
				benchSet(b, s, "a", i)
				recvBenchEvent(b, ch)
			}
		})
	}
}
