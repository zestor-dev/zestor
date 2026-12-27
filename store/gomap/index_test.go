package gomap_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/gomap"
	"github.com/zestor-dev/zestor/store/storetest"
)

func indexedStore(t *testing.T) store.Store[storetest.Value] {
	t.Helper()
	s := gomap.NewIndexedMemStore[storetest.Value](store.StoreOptions[storetest.Value]{})
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestIndexedConformance(t *testing.T) {
	cfg := storetest.Config{
		New: func(t *testing.T) store.Store[storetest.Value] {
			return gomap.NewIndexedMemStore[storetest.Value](store.StoreOptions[storetest.Value]{})
		},
		NewWithOptions: func(t *testing.T, opts store.StoreOptions[storetest.Value]) store.Store[storetest.Value] {
			return gomap.NewIndexedMemStore[storetest.Value](opts)
		},
		EventDelay:  time.Second,
		SettleDelay: 100 * time.Millisecond,
	}
	storetest.Run(t, cfg)
	t.Run("Coalescing", func(t *testing.T) { storetest.RunCoalescing(t, cfg) })
}

func TestIndexedPagesMatchScanPages(t *testing.T) {
	ctx := context.Background()
	plain := gomap.NewMemStore[storetest.Value](store.StoreOptions[storetest.Value]{})
	indexed := indexedStore(t)
	t.Cleanup(func() { _ = plain.Close() })

	for _, s := range []store.Store[storetest.Value]{plain, indexed} {
		for i := range 20 {
			key := fmt.Sprintf("k%02d", i)
			if _, err := s.Set(ctx, "k", key, storetest.Value{Name: key, N: i}); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := s.Delete(ctx, "k", "k05"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Set(ctx, "other", "a", storetest.Value{Name: "other"}); err != nil {
			t.Fatal(err)
		}
	}

	pp := plain.(store.Pager[storetest.Value])
	ip := indexed.(store.Pager[storetest.Value])
	var after *string
	for {
		want, err := pp.ListPage(ctx, "k", after, 4)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ip.ListPage(ctx, "k", after, 4)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("ListPage len=%d, want %d", len(got), len(want))
		}
		for i := range want {
			if got[i].Key != want[i].Key || got[i].Value != want[i].Value {
				t.Fatalf("ListPage[%d]=%+v, want %+v", i, got[i], want[i])
			}
		}
		if len(want) < 4 {
			break
		}
		last := want[len(want)-1].Key
		after = &last
	}

	hole := "k05"
	wantKeys, err := pp.KeysPage(ctx, "k", &hole, 3)
	if err != nil {
		t.Fatal(err)
	}
	gotKeys, err := ip.KeysPage(ctx, "k", &hole, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gotKeys, wantKeys) {
		t.Fatalf("KeysPage after missing key = %v, want %v", gotKeys, wantKeys)
	}

	wantAll, err := pp.GetAllPage(ctx, nil, 6)
	if err != nil {
		t.Fatal(err)
	}
	gotAll, err := ip.GetAllPage(ctx, nil, 6)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotAll) != len(wantAll) {
		t.Fatalf("GetAllPage len=%d, want %d", len(gotAll), len(wantAll))
	}
	for i := range wantAll {
		if gotAll[i] != wantAll[i] {
			t.Fatalf("GetAllPage[%d]=%+v, want %+v", i, gotAll[i], wantAll[i])
		}
	}
}

func TestIndexedWritePathKeepsPagesInOrder(t *testing.T) {
	ctx := context.Background()
	s := indexedStore(t)
	p := s.(store.Pager[storetest.Value])

	if err := s.SetMany(ctx, "k", map[string]storetest.Value{
		"c": {Name: "c"},
		"a": {Name: "a"},
		"b": {Name: "b"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(ctx, "k", "b", storetest.Value{Name: "b2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(ctx, "k", "b", storetest.Value{Name: "b2"}); err != nil {
		t.Fatal(err)
	}
	changed, err := s.SetFn(ctx, "k", "a", func(v storetest.Value) (storetest.Value, error) {
		v.N = 1
		return v, nil
	})
	if err != nil || !changed {
		t.Fatalf("SetFn: changed=%v err=%v", changed, err)
	}
	if _, _, err := s.Delete(ctx, "k", "c"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(ctx, "k", "d", storetest.Value{Name: "d"}); err != nil {
		t.Fatal(err)
	}

	keys, err := p.KeysPage(ctx, "k", nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, []string{"a", "b", "d"}) {
		t.Fatalf("KeysPage = %v, want [a b d]", keys)
	}
	got, _, err := s.Get(ctx, "k", "b")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "b2" {
		t.Fatalf("updated value = %+v", got)
	}
}

func TestIndexedSetManyPanicCompareDoesNotHideKeys(t *testing.T) {
	ctx := context.Background()
	s := gomap.NewIndexedMemStore[storetest.Value](store.StoreOptions[storetest.Value]{
		CompareFn: func(_, next storetest.Value) bool {
			if next.N < 0 {
				panic("compare")
			}
			return false
		},
	})
	t.Cleanup(func() { _ = s.Close() })
	for _, key := range []string{"a", "b", "d"} {
		if _, err := s.Set(ctx, "k", key, storetest.Value{Name: key}); err != nil {
			t.Fatal(err)
		}
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected CompareFn to panic")
			}
		}()
		_ = s.SetMany(ctx, "k", map[string]storetest.Value{
			"a": {Name: "a2", N: 1},
			"c": {Name: "c", N: 1},
			"d": {Name: "d", N: -1},
		})
	}()

	p := s.(store.Pager[storetest.Value])
	keys, err := p.KeysPage(ctx, "k", nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, []string{"a", "b", "d"}) {
		t.Fatalf("KeysPage = %v, want [a b d]", keys)
	}
	if _, ok, err := s.Get(ctx, "k", "c"); err != nil || ok {
		t.Fatalf("Get c: ok=%v err=%v, want missing", ok, err)
	}
	got, _, err := s.Get(ctx, "k", "a")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "a" {
		t.Fatalf("a = %+v, want unchanged", got)
	}
}

func TestIndexedRejectedWriteDoesNotIndexKey(t *testing.T) {
	ctx := context.Background()
	s := gomap.NewIndexedMemStore[storetest.Value](store.StoreOptions[storetest.Value]{
		ValidateFns: map[string]store.ValidateFunc[storetest.Value]{
			"k": func(v storetest.Value) error {
				if v.Name == "" {
					return errors.New("name required")
				}
				return nil
			},
		},
	})
	t.Cleanup(func() { _ = s.Close() })

	if _, err := s.Set(ctx, "k", "bad", storetest.Value{}); err == nil {
		t.Fatal("expected validation error")
	}
	if err := s.SetMany(ctx, "k", map[string]storetest.Value{
		"ok":  {Name: "ok"},
		"bad": {},
	}); err == nil {
		t.Fatal("expected SetMany validation error")
	}
	p := s.(store.Pager[storetest.Value])
	keys, err := p.KeysPage(ctx, "k", nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("rejected writes left indexed keys %v", keys)
	}
}

func TestIndexedDeleteLastKeyDropsKind(t *testing.T) {
	ctx := context.Background()
	s := indexedStore(t)
	p := s.(store.Pager[storetest.Value])

	if _, err := s.Set(ctx, "k", "a", storetest.Value{Name: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Delete(ctx, "k", "a"); err != nil {
		t.Fatal(err)
	}
	keys, err := p.KeysPage(ctx, "k", nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("deleted kind still pages %v", keys)
	}
	if _, err := s.Set(ctx, "k", "b", storetest.Value{Name: "b"}); err != nil {
		t.Fatal(err)
	}
	keys, err = p.KeysPage(ctx, "k", nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, []string{"b"}) {
		t.Fatalf("recreated kind pages %v, want [b]", keys)
	}
}

func TestIndexedEmptyAndMissingKindPages(t *testing.T) {
	ctx := context.Background()
	s := indexedStore(t)
	p := s.(store.Pager[storetest.Value])

	keys, err := p.KeysPage(ctx, "missing", nil, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 0 {
		t.Fatalf("missing kind KeysPage = %v", keys)
	}
	rows, err := p.ListPage(ctx, "missing", nil, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("missing kind ListPage = %v", rows)
	}
	all, err := p.GetAllPage(ctx, nil, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 0 {
		t.Fatalf("empty store GetAllPage = %v", all)
	}
}

func TestIndexedGetAllPageWalkAndMissingKindCursor(t *testing.T) {
	ctx := context.Background()
	s := indexedStore(t)
	p := s.(store.Pager[storetest.Value])

	for _, kv := range []struct{ kind, key string }{
		{"b", "2"}, {"a", "2"}, {"a", "1"}, {"c", "1"},
	} {
		if _, err := s.Set(ctx, kv.kind, kv.key, storetest.Value{Name: kv.kind + kv.key}); err != nil {
			t.Fatal(err)
		}
	}

	var got []string
	var cur *store.PageCursor
	for {
		rows, err := p.GetAllPage(ctx, cur, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			got = append(got, row.Kind+"/"+row.Key)
		}
		if len(rows) < 2 {
			break
		}
		last := rows[len(rows)-1]
		cur = &store.PageCursor{Kind: last.Kind, Key: last.Key}
	}
	want := []string{"a/1", "a/2", "b/2", "c/1"}
	if !slices.Equal(got, want) {
		t.Fatalf("GetAllPage walk = %v, want %v", got, want)
	}

	missing := &store.PageCursor{Kind: "aa", Key: "z"}
	rows, err := p.GetAllPage(ctx, missing, 10)
	if err != nil {
		t.Fatal(err)
	}
	got = got[:0]
	for _, row := range rows {
		got = append(got, row.Kind+"/"+row.Key)
	}
	if !slices.Equal(got, []string{"b/2", "c/1"}) {
		t.Fatalf("GetAllPage after missing kind = %v", got)
	}
}

func TestIndexedPageLimitAndKindErrors(t *testing.T) {
	ctx := context.Background()
	s := indexedStore(t)
	p := s.(store.Pager[storetest.Value])

	if _, err := p.ListPage(ctx, "k", nil, 0); !errors.Is(err, store.ErrPageLimit) {
		t.Fatalf("ListPage limit 0: %v", err)
	}
	if _, err := p.KeysPage(ctx, "k", nil, -1); !errors.Is(err, store.ErrPageLimit) {
		t.Fatalf("KeysPage limit -1: %v", err)
	}
	if _, err := p.GetAllPage(ctx, nil, 0); !errors.Is(err, store.ErrPageLimit) {
		t.Fatalf("GetAllPage limit 0: %v", err)
	}
	if _, err := p.ListPage(ctx, "", nil, 1); !errors.Is(err, store.ErrKindRequired) {
		t.Fatalf("ListPage empty kind: %v", err)
	}
	if _, err := p.KeysPage(ctx, "", nil, 1); !errors.Is(err, store.ErrKindRequired) {
		t.Fatalf("KeysPage empty kind: %v", err)
	}
}

func TestIndexedConcurrentWritesAndPages(t *testing.T) {
	ctx := context.Background()
	s := indexedStore(t)
	p := s.(store.Pager[storetest.Value])

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := range 50 {
				key := fmt.Sprintf("k%02d", (i*50+j)%40)
				if _, err := s.Set(ctx, "k", key, storetest.Value{Name: key, N: j}); err != nil {
					t.Errorf("Set: %v", err)
					return
				}
				if j%3 == 0 {
					if _, _, err := s.Delete(ctx, "k", key); err != nil {
						t.Errorf("Delete: %v", err)
						return
					}
				}
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 50 {
			if _, err := p.ListPage(ctx, "k", nil, 10); err != nil {
				t.Errorf("ListPage: %v", err)
				return
			}
			if _, err := p.GetAllPage(ctx, nil, 10); err != nil {
				t.Errorf("GetAllPage: %v", err)
				return
			}
		}
	}()
	wg.Wait()

	listed, err := s.List(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	var after *string
	var keys []string
	for {
		page, err := p.KeysPage(ctx, "k", after, 7)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, page...)
		if len(page) < 7 {
			break
		}
		last := page[len(page)-1]
		after = &last
	}
	if len(keys) != len(listed) {
		t.Fatalf("paged %d keys, List has %d", len(keys), len(listed))
	}
	if !slices.IsSorted(keys) {
		t.Fatalf("paged keys are not sorted: %v", keys)
	}
	for _, key := range keys {
		if _, ok := listed[key]; !ok {
			t.Fatalf("paged key %q missing from List", key)
		}
	}
}

func TestIndexedHugeLimitReturnsAllKeys(t *testing.T) {
	ctx := context.Background()
	s := indexedStore(t)
	p := s.(store.Pager[storetest.Value])
	for _, key := range []string{"b", "a"} {
		if _, err := s.Set(ctx, "k", key, storetest.Value{Name: key}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := p.KeysPage(ctx, "k", nil, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("KeysPage = %v, want [a b]", got)
	}
}

func TestIndexedMaxIntLimitAfterCursor(t *testing.T) {
	ctx := context.Background()
	s := indexedStore(t)
	p := s.(store.Pager[storetest.Value])
	for _, key := range []string{"a", "b", "c"} {
		if _, err := s.Set(ctx, "k", key, storetest.Value{Name: key}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Set(ctx, "z", "a", storetest.Value{Name: "z"}); err != nil {
		t.Fatal(err)
	}

	after := "a"
	keys, err := p.KeysPage(ctx, "k", &after, math.MaxInt)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, []string{"b", "c"}) {
		t.Fatalf("KeysPage MaxInt after cursor = %v, want [b c]", keys)
	}

	page, err := p.ListPage(ctx, "k", &after, math.MaxInt)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 2 || page[0].Key != "b" || page[1].Key != "c" {
		t.Fatalf("ListPage MaxInt after cursor = %+v", page)
	}

	rows, err := p.GetAllPage(ctx, &store.PageCursor{Kind: "k", Key: "a"}, math.MaxInt)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(rows))
	for i, row := range rows {
		got[i] = row.Kind + "/" + row.Key
	}
	if !slices.Equal(got, []string{"k/b", "k/c", "z/a"}) {
		t.Fatalf("GetAllPage MaxInt after cursor = %v", got)
	}
}
