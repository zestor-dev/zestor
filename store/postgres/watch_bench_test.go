package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
)

func BenchmarkWatchDeliver(b *testing.B) {
	s := benchStore(b)
	ch := startBenchWatch(b, s)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if _, err := s.Set(context.Background(), "k", "k00000", TestData{Name: "s", Value: i + 1}); err != nil {
			b.Fatal(err)
		}
		recvBenchEvent(b, ch)
	}
}

func BenchmarkWatchDeliverFanout8(b *testing.B) {
	s := benchStore(b)
	chs := make([]<-chan *store.Event[TestData], 8)
	for i := range chs {
		chs[i] = startBenchWatch(b, s)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if _, err := s.Set(context.Background(), "k", "k00000", TestData{Name: "s", Value: i + 1}); err != nil {
			b.Fatal(err)
		}
		for _, ch := range chs {
			recvBenchEvent(b, ch)
		}
	}
}

func BenchmarkWatchReplay10k(b *testing.B) {
	s := benchStore(b)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ctx, cancel := context.WithCancel(context.Background())
		ch, err := s.Watch(ctx, "k", store.WithInitialReplay[TestData]())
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

func startBenchWatch(b *testing.B, s store.Store[TestData]) <-chan *store.Event[TestData] {
	b.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	b.Cleanup(cancel)
	ch, err := s.Watch(ctx, "k")
	if err != nil {
		b.Fatal(err)
	}
	return ch
}

func recvBenchEvent(b *testing.B, ch <-chan *store.Event[TestData]) *store.Event[TestData] {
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
