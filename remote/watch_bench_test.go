package remote_test

import (
	"context"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/remote"
	"github.com/zestor-dev/zestor/store"
)

func BenchmarkClientSet(b *testing.B) {
	benchClientSet(b, benchClient(b))
}

func BenchmarkGRPCClientSet(b *testing.B) {
	benchClientSet(b, benchGRPCClient(b))
}

func benchClientSet(b *testing.B, c *remote.Client[benchVal]) {
	b.Helper()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if _, err := c.Set(ctx, "k", "k00000", benchVal{Name: "s", N: i + 1}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkClientWatchDeliver(b *testing.B) {
	benchClientWatchDeliver(b, benchClient(b))
}

func BenchmarkGRPCClientWatchDeliver(b *testing.B) {
	benchClientWatchDeliver(b, benchGRPCClient(b))
}

func benchClientWatchDeliver(b *testing.B, c *remote.Client[benchVal]) {
	b.Helper()
	ch := startBenchWatch(b, c)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if _, err := c.Set(context.Background(), "k", "k00000", benchVal{Name: "s", N: i + 1}); err != nil {
			b.Fatal(err)
		}
		recvBenchEvent(b, ch)
	}
}

func BenchmarkClientWatchDeliverFanout8(b *testing.B) {
	benchClientWatchFanout(b, benchClient(b))
}

func BenchmarkGRPCClientWatchDeliverFanout8(b *testing.B) {
	benchClientWatchFanout(b, benchGRPCClient(b))
}

func benchClientWatchFanout(b *testing.B, c *remote.Client[benchVal]) {
	b.Helper()
	chs := make([]<-chan *store.Event[benchVal], 8)
	for i := range chs {
		chs[i] = startBenchWatch(b, c)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if _, err := c.Set(context.Background(), "k", "k00000", benchVal{Name: "s", N: i + 1}); err != nil {
			b.Fatal(err)
		}
		for _, ch := range chs {
			recvBenchEvent(b, ch)
		}
	}
}

func BenchmarkClientWatchReplay10k(b *testing.B) {
	benchClientWatchReplay(b, benchClient(b))
}

func BenchmarkGRPCClientWatchReplay10k(b *testing.B) {
	benchClientWatchReplay(b, benchGRPCClient(b))
}

func benchClientWatchReplay(b *testing.B, c *remote.Client[benchVal]) {
	b.Helper()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ctx, cancel := context.WithCancel(context.Background())
		ch, err := c.Watch(ctx, "k", store.WithInitialReplay[benchVal]())
		if err != nil {
			cancel()
			b.Fatal(err)
		}
		for range benchKindSize {
			ev := recvBenchEvent(b, ch)
			if !ev.Replay {
				cancel()
				b.Fatal("replay event was not marked replay")
			}
		}
		cancel()
		for range ch {
		}
	}
}

func startBenchWatch(b *testing.B, s store.Store[benchVal]) <-chan *store.Event[benchVal] {
	b.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	b.Cleanup(cancel)
	ch, err := s.Watch(ctx, "k")
	if err != nil {
		b.Fatal(err)
	}
	return ch
}

func recvBenchEvent(b *testing.B, ch <-chan *store.Event[benchVal]) *store.Event[benchVal] {
	b.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			b.Fatal("watch closed")
		}
		if ev.EventType == store.EventTypeError {
			b.Fatal(ev.Err)
		}
		return ev
	case <-time.After(5 * time.Second):
		b.Fatal("watch delivery timed out")
	}
	return nil
}
