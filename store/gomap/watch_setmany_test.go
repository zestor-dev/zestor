package gomap_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
	"github.com/zestor-dev/zestor/store/storetest"
)

func TestSetManyLargerThanDefaultBufferDoesNotOverflowReader(t *testing.T) {
	s := gomap.NewMemStore[storetest.Value](store.StoreOptions[storetest.Value]{})
	t.Cleanup(func() { _ = s.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, err := s.Watch(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}

	const n = store.DefaultWatchBufferSize + 1
	done := make(chan error, 1)
	go func() {
		got := 0
		for ev := range ch {
			if ev.Err != nil {
				done <- fmt.Errorf("after %d events: %w", got, ev.Err)
				return
			}
			got++
			if got == n {
				done <- nil
				return
			}
		}
		done <- fmt.Errorf("watch closed after %d events", got)
	}()
	time.Sleep(20 * time.Millisecond)

	values := make(map[string]storetest.Value, n)
	for i := range n {
		key := fmt.Sprintf("k%03d", i)
		values[key] = storetest.Value{Name: key, N: i}
	}
	if err := s.SetMany(context.Background(), "k", values); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SetMany events")
	}
}
