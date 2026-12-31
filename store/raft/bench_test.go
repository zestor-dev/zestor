package raft

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
)

func benchSet(b *testing.B, s store.Store[V], writers int) {
	ctx := context.Background()
	var n atomic.Int64
	done := make(chan error, writers)
	b.ResetTimer()
	for range writers {
		go func() {
			for {
				i := int(n.Add(1))
				if i > b.N {
					done <- nil
					return
				}
				if _, err := s.Set(ctx, "k", fmt.Sprint(i%1000), V{N: i}); err != nil {
					done <- err
					return
				}
			}
		}()
	}
	for range writers {
		if err := <-done; err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStore(b *testing.B) {
	def := func(c *Config) { c.Heartbeat = 0 }
	ctx := context.Background()
	g := gomap.NewMemStore(none())
	b.Run("gomap/Set/1", func(b *testing.B) { benchSet(b, g, 1) })
	b.Run("gomap/Get", func(b *testing.B) {
		for b.Loop() {
			_, _, _ = g.Get(ctx, "k", "1")
		}
	})
	one := leaderOf(b, realCluster(b, 1, nil, def))
	b.Run("1node/Set/1", func(b *testing.B) { benchSet(b, one, 1) })
	l := leaderOf(b, realCluster(b, 3, nil, def))
	for _, w := range []int{1, 16, 256} {
		b.Run(fmt.Sprintf("3nodes/Set/%d", w), func(b *testing.B) { benchSet(b, l, w) })
	}
	b.Run("3nodes/SetFn", func(b *testing.B) {
		for i := range b.N {
			if _, err := l.SetFn(ctx, "k", "1", func(v V) (V, error) { v.N = -i - 1; return v, nil }); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("3nodes/SetMany1000", func(b *testing.B) {
		for i := range b.N {
			m := map[string]V{}
			for k := range 1000 {
				m[fmt.Sprint(k)] = V{N: i*1000 + k + 7}
			}
			if err := l.SetMany(ctx, "k", m); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("3nodes/Get", func(b *testing.B) {
		for b.Loop() {
			_, _, _ = l.Get(ctx, "k", "1")
		}
	})
	b.Run("3nodes/SyncGet", func(b *testing.B) {
		for b.Loop() {
			if err := l.Sync(ctx); err != nil {
				b.Fatal(err)
			}
			_, _, _ = l.Get(ctx, "k", "1")
		}
	})
}

// How long until another node leads and has caught up, with default timers.
func TestMeasureFailover(t *testing.T) {
	if os.Getenv("MEASURE") == "" {
		t.Skip("a measurement")
	}
	for _, how := range []string{"close", "transfer"} {
		var ds []time.Duration
		for range 8 {
			ss := realCluster(t, 3, nil, func(c *Config) { c.Heartbeat = 0 })
			l := leaderOf(t, ss)
			_, _ = l.Set(context.Background(), "k", "a", V{})
			time.Sleep(300 * time.Millisecond)
			rest := slices.DeleteFunc(slices.Clone(ss), func(s *Store[V]) bool { return s == l })
			start := time.Now()
			if how == "close" {
				go l.Close()
			} else if err := l.TransferLeadership(ctxT(t, 5*time.Second)); err != nil {
				t.Fatal(err)
			}
			n := leaderOf(t, rest)
			for {
				if _, err := n.Set(context.Background(), "k", "a", V{N: 1}); !errors.Is(err, ErrNotLeader) {
					break
				}
				n = leaderOf(t, rest)
			}
			ds = append(ds, time.Since(start).Round(time.Millisecond))
			for _, s := range ss {
				_ = s.Close()
			}
		}
		slices.Sort(ds)
		t.Logf("%s: first write after %v", how, ds)
	}
}

var jsonCodec = &codec.JSON{}

type nullSink struct{ io.Writer }

func (nullSink) Close() error  { return nil }
func (nullSink) Cancel() error { return nil }
func (nullSink) ID() string    { return "" }

func heap() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func TestMeasureSizes(t *testing.T) {
	if os.Getenv("MEASURE") == "" {
		t.Skip("a measurement")
	}
	for _, n := range []int{10_000, 100_000, 1_000_000} {
		vals := map[string]V{}
		for i := range n {
			vals[fmt.Sprintf("key-%d", i)] = V{Name: "some-instance-name", N: i}
		}
		h0 := heap()
		g := gomap.NewIndexedMemStore(none())
		_ = g.SetMany(context.Background(), "k", vals)
		h1 := heap()
		s := newStore(none(), jsonCodec)
		ops := make([]op, 0, n)
		for k, v := range vals {
			raw, _ := s.codec.Marshal(v)
			ops = append(ops, op{Kind: "k", Key: k, Raw: raw})
		}
		var res result[V]
		if err := s.apply(ops, false, &res); err != nil {
			t.Fatal(err)
		}
		ops = nil
		h2 := heap()
		at := time.Now()
		sn, _ := fsm[V]{s}.Snapshot()
		stall := time.Since(at)
		at = time.Now()
		_ = sn.Persist(nullSink{io.Discard})
		enc := time.Since(at)
		t.Logf("%8d keys: gomap %d MB, replicated %d MB, snapshot blocks writes %v, encoding %v", n, (h1-h0)>>20, (h2-h1)>>20, stall.Round(10*time.Microsecond), enc.Round(time.Millisecond))
		runtime.KeepAlive(g)
		runtime.KeepAlive(s)
	}
}
