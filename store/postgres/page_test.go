package postgres_test

import (
	"context"
	"math"
	"runtime"
	"slices"
	"testing"

	"github.com/zestor-dev/zestor/store"
)

func TestPageHugeLimitOnSmallStore(t *testing.T) {
	ctx := context.Background()
	s := newStore[TestData](t, nextNamespace())
	t.Cleanup(func() { _ = s.Close() })
	p := s.(store.Pager[TestData])
	if _, err := s.Set(ctx, "k", "a", TestData{Name: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(ctx, "k", "b", TestData{Name: "b"}); err != nil {
		t.Fatal(err)
	}

	const huge = 1 << 20
	page, err := p.ListPage(ctx, "k", nil, huge)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 2 {
		t.Fatalf("ListPage len=%d, want 2", len(page))
	}
	keys, err := p.KeysPage(ctx, "k", nil, huge)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, []string{"a", "b"}) {
		t.Fatalf("KeysPage = %v, want [a b]", keys)
	}
	all, err := p.GetAllPage(ctx, nil, huge)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("GetAllPage len=%d, want 2", len(all))
	}

	if _, err := p.ListPage(ctx, "k", nil, math.MaxInt); err != nil {
		t.Fatalf("ListPage MaxInt: %v", err)
	}
}

func TestPageHugeLimitDoesNotReserveLimit(t *testing.T) {
	ctx := context.Background()
	s := newStore[TestData](t, nextNamespace())
	t.Cleanup(func() { _ = s.Close() })
	p := s.(store.Pager[TestData])

	const huge = 1 << 20
	check := func(name string, fn func()) {
		t.Helper()
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		fn()
		runtime.ReadMemStats(&after)
		delta := after.TotalAlloc - before.TotalAlloc
		if delta > 1<<20 {
			t.Errorf("%s allocated %d bytes for an empty page with limit %d", name, delta, huge)
		}
	}
	check("ListPage", func() {
		got, err := p.ListPage(ctx, "k", nil, huge)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("ListPage len=%d, want 0", len(got))
		}
	})
	check("KeysPage", func() {
		got, err := p.KeysPage(ctx, "k", nil, huge)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("KeysPage len=%d, want 0", len(got))
		}
	})
	check("GetAllPage", func() {
		got, err := p.GetAllPage(ctx, nil, huge)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("GetAllPage len=%d, want 0", len(got))
		}
	})
}
