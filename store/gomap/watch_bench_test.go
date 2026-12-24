package gomap_test

import (
	"context"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
)

func BenchmarkIndexedSet(b *testing.B) {
	s := benchIndexedStore(b)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if _, err := s.Set(ctx, "k", "k00000", benchVal{Name: "s", N: i + 1}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWatchDeliver(b *testing.B) {
	benchWatchDeliver(b, benchStore(b))
}

func BenchmarkIndexedWatchDeliver(b *testing.B) {
	benchWatchDeliver(b, benchIndexedStore(b))
}

func BenchmarkWatchDeliverFanout8(b *testing.B) {
	benchWatchFanout(b, benchStore(b), 8)
}

func BenchmarkIndexedWatchDeliverFanout8(b *testing.B) {
	benchWatchFanout(b, benchIndexedStore(b), 8)
}

func BenchmarkWatchReplay10k(b *testing.B) {
	benchWatchReplay(b, benchStore(b))
}

func BenchmarkIndexedWatchReplay10k(b *testing.B) {
	benchWatchReplay(b, benchIndexedStore(b))
}

func benchWatchDeliver(b *testing.B, s store.Store[benchVal]) {
	b.Helper()
	ch := startBenchWatch(b, s)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if _, err := s.Set(context.Background(), "k", "k00000", benchVal{Name: "s", N: i + 1}); err != nil {
			b.Fatal(err)
		}
		recvBenchEvent(b, ch)
	}
}

func benchWatchFanout(b *testing.B, s store.Store[benchVal], n int) {
	b.Helper()
	chs := make([]<-chan *store.Event[benchVal], n)
	for i := range chs {
		chs[i] = startBenchWatch(b, s)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if _, err := s.Set(context.Background(), "k", "k00000", benchVal{Name: "s", N: i + 1}); err != nil {
			b.Fatal(err)
		}
		for _, ch := range chs {
			recvBenchEvent(b, ch)
		}
	}
}

func benchWatchReplay(b *testing.B, s store.Store[benchVal]) {
	b.Helper()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ctx, cancel := context.WithCancel(context.Background())
		ch, err := s.Watch(ctx, "k", store.WithInitialReplay[benchVal]())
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
