package gomap_test

import (
	"context"
	"fmt"
	"runtime"
	"testing"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
)

func openCompare(b *testing.B, indexed bool) store.Store[benchVal] {
	b.Helper()
	if indexed {
		return gomap.NewIndexedMemStore[benchVal](store.StoreOptions[benchVal]{})
	}
	return gomap.NewMemStore[benchVal](store.StoreOptions[benchVal]{})
}

func seedKind(b *testing.B, s store.Store[benchVal], n int) {
	b.Helper()
	vals := make(map[string]benchVal, n)
	for i := range n {
		vals[fmt.Sprintf("k%06d", i)] = benchVal{Name: "s"}
	}
	if err := s.SetMany(context.Background(), "k", vals); err != nil {
		b.Fatal(err)
	}
}

func benchBoth(b *testing.B, name string, n int, fn func(b *testing.B, s store.Store[benchVal])) {
	b.Helper()
	for _, indexed := range []bool{false, true} {
		label := "gomap"
		if indexed {
			label = "indexed"
		}
		b.Run(label+"/"+name, func(b *testing.B) {
			s := openCompare(b, indexed)
			b.Cleanup(func() { _ = s.Close() })
			seedKind(b, s, n)
			fn(b, s)
		})
	}
}

func BenchmarkCompareGet(b *testing.B) {
	benchBoth(b, "10k", 10_000, func(b *testing.B, s store.Store[benchVal]) {
		ctx := context.Background()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if _, _, err := s.Get(ctx, "k", "k000000"); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkCompareSetUpdate(b *testing.B) {
	benchBoth(b, "10k", 10_000, func(b *testing.B, s store.Store[benchVal]) {
		ctx := context.Background()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; b.Loop(); i++ {
			if _, err := s.Set(ctx, "k", "k000000", benchVal{Name: "s", N: i}); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkCompareInsertMiddle(b *testing.B) {
	for _, n := range []int{10_000, 100_000} {
		benchBoth(b, fmt.Sprintf("%dk", n/1000), n, func(b *testing.B, s store.Store[benchVal]) {
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; b.Loop(); i++ {
				key := fmt.Sprintf("k%06d-new-%d", n/2, i)
				if _, err := s.Set(ctx, "k", key, benchVal{Name: "s"}); err != nil {
					b.Fatal(err)
				}
				if _, _, err := s.Delete(ctx, "k", key); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCompareList(b *testing.B) {
	benchBoth(b, "10k", 10_000, func(b *testing.B, s store.Store[benchVal]) {
		ctx := context.Background()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			got, err := s.List(ctx, "k")
			if err != nil {
				b.Fatal(err)
			}
			if len(got) != 10_000 {
				b.Fatalf("List len=%d", len(got))
			}
		}
	})
}

func BenchmarkCompareListPage100(b *testing.B) {
	for _, n := range []int{10_000, 100_000} {
		benchBoth(b, fmt.Sprintf("%dk", n/1000), n, func(b *testing.B, s store.Store[benchVal]) {
			p := s.(store.Pager[benchVal])
			ctx := context.Background()
			after := fmt.Sprintf("k%06d", n/2)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				got, err := p.ListPage(ctx, "k", &after, 100)
				if err != nil {
					b.Fatal(err)
				}
				if len(got) != 100 {
					b.Fatalf("ListPage len=%d", len(got))
				}
			}
		})
	}
}

func BenchmarkCompareKeysPage100(b *testing.B) {
	benchBoth(b, "10k", 10_000, func(b *testing.B, s store.Store[benchVal]) {
		p := s.(store.Pager[benchVal])
		ctx := context.Background()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			got, err := p.KeysPage(ctx, "k", nil, 100)
			if err != nil {
				b.Fatal(err)
			}
			if len(got) != 100 {
				b.Fatalf("KeysPage len=%d", len(got))
			}
		}
	})
}

func BenchmarkCompareWalkPages(b *testing.B) {
	for _, n := range []int{10_000, 100_000} {
		benchBoth(b, fmt.Sprintf("%dk", n/1000), n, func(b *testing.B, s store.Store[benchVal]) {
			p := s.(store.Pager[benchVal])
			ctx := context.Background()
			const page = 500
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				var after *string
				got := 0
				for {
					rows, err := p.ListPage(ctx, "k", after, page)
					if err != nil {
						b.Fatal(err)
					}
					got += len(rows)
					if len(rows) < page {
						break
					}
					last := rows[len(rows)-1].Key
					after = &last
				}
				if got != n {
					b.Fatalf("walked %d, want %d", got, n)
				}
			}
		})
	}
}

func BenchmarkCompareGetAllPage100(b *testing.B) {
	benchBoth(b, "10k", 10_000, func(b *testing.B, s store.Store[benchVal]) {
		p := s.(store.Pager[benchVal])
		ctx := context.Background()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			got, err := p.GetAllPage(ctx, nil, 100)
			if err != nil {
				b.Fatal(err)
			}
			if len(got) != 100 {
				b.Fatalf("GetAllPage len=%d", len(got))
			}
		}
	})
}

func heapAfterSeed(n int, indexed bool) uint64 {
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	var s store.Store[benchVal]
	if indexed {
		s = gomap.NewIndexedMemStore[benchVal](store.StoreOptions[benchVal]{})
	} else {
		s = gomap.NewMemStore[benchVal](store.StoreOptions[benchVal]{})
	}
	vals := make(map[string]benchVal, n)
	for i := range n {
		vals[fmt.Sprintf("k%06d", i)] = benchVal{Name: "s"}
	}
	if err := s.SetMany(context.Background(), "k", vals); err != nil {
		panic(err)
	}
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	_ = s.Close()
	if after.HeapAlloc < before.HeapAlloc {
		return 0
	}
	return after.HeapAlloc - before.HeapAlloc
}

func BenchmarkCompareRetainedHeap(b *testing.B) {
	for _, n := range []int{10_000, 100_000} {
		for _, indexed := range []bool{false, true} {
			label := "gomap"
			if indexed {
				label = "indexed"
			}
			b.Run(fmt.Sprintf("%s/%dk", label, n/1000), func(b *testing.B) {
				var total uint64
				b.ResetTimer()
				for b.Loop() {
					total += heapAfterSeed(n, indexed)
				}
				b.ReportMetric(float64(total)/float64(b.N), "heap-B")
				b.ReportMetric(float64(total)/float64(b.N)/float64(n), "heap-B/key")
			})
		}
	}
}
