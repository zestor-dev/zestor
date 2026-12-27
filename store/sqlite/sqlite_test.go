package sqlite_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/sqlite"
	"github.com/zestor-dev/zestor/store/storetest"
)

func dsn(t *testing.T) string {
	t.Helper()
	return "file:" + filepath.Join(t.TempDir(), "zestor.db")
}

func conformanceConfig(options func(t *testing.T) sqlite.Options) storetest.Config {
	return storetest.Config{
		New: func(t *testing.T) store.Store[storetest.Value] {
			s, err := sqlite.New[storetest.Value](context.Background(), options(t))
			if err != nil {
				t.Fatalf("sqlite.New: %v", err)
			}
			return s
		},
		NewWithOptions: func(t *testing.T, so store.StoreOptions[storetest.Value]) store.Store[storetest.Value] {
			s, err := sqlite.NewWithStoreOptions(context.Background(), options(t), so)
			if err != nil {
				t.Fatalf("sqlite.NewWithStoreOptions: %v", err)
			}
			return s
		},
		EventDelay:  2 * time.Second,
		SettleDelay: 250 * time.Millisecond,
	}
}

func TestConformance(t *testing.T) {
	cfg := conformanceConfig(func(t *testing.T) sqlite.Options {
		return sqlite.Options{DSN: dsn(t), Codec: &codec.JSON{}, BusyTimeout: 5 * time.Second}
	})
	storetest.Run(t, cfg)
	t.Run("Coalescing", func(t *testing.T) { storetest.RunCoalescing(t, cfg) })
}

// An in-memory database is private to the connection that opened it, so the
// whole contract has to hold with the pool pinned to one connection.
func TestConformanceInMemory(t *testing.T) {
	cfg := conformanceConfig(func(*testing.T) sqlite.Options {
		return sqlite.Options{DSN: ":memory:", Codec: &codec.JSON{}}
	})
	storetest.Run(t, cfg)
	t.Run("Coalescing", func(t *testing.T) { storetest.RunCoalescing(t, cfg) })
}

func TestInMemoryConcurrentReaders(t *testing.T) {
	for _, dsn := range []string{":memory:", "file::memory:", "file:mem?mode=memory"} {
		t.Run(dsn, func(t *testing.T) {
			ctx := context.Background()
			s := newStore(t, dsn)
			if _, err := s.Set(ctx, "k", "a", Note{Title: "a"}); err != nil {
				t.Fatalf("Set: %v", err)
			}

			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if _, ok, err := s.Get(ctx, "k", "a"); err != nil || !ok {
						t.Errorf("concurrent Get: ok=%v err=%v — a pooled connection opened a different, empty database", ok, err)
					}
				}()
			}
			wg.Wait()
		})
	}
}

// --- sqlite-specific behaviour ----------------------------------------------

type Note struct {
	Title string `json:"title"`
	N     int    `json:"n"`
}

func newStore(t *testing.T, path string) store.Store[Note] {
	t.Helper()
	s, err := sqlite.New[Note](context.Background(), sqlite.Options{
		DSN:         path,
		Codec:       &codec.JSON{},
		BusyTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// SetMany looks up existing values in chunks. A batch spanning several chunks,
// mixing new, changed and unchanged keys, must still classify every key
// exactly as a single Set would.
func TestSetManyAcrossLookupChunks(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, dsn(t))

	const n = 1201
	seed := map[string]Note{}
	for i := 0; i < n; i += 2 {
		seed[fmt.Sprintf("k%04d", i)] = Note{Title: "seed", N: i}
	}
	if err := s.SetMany(ctx, "k", seed); err != nil {
		t.Fatalf("seed SetMany: %v", err)
	}

	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, err := s.Watch(watchCtx, "k", store.WithBufferSize[Note](2*n))
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	// Odd keys are new; even keys divisible by 4 change; other even keys are
	// written back unchanged.
	batch := map[string]Note{}
	wantCreates, wantUpdates := 0, 0
	for i := range n {
		k := fmt.Sprintf("k%04d", i)
		switch {
		case i%2 == 1:
			batch[k] = Note{Title: "new", N: i}
			wantCreates++
		case i%4 == 0:
			batch[k] = Note{Title: "changed", N: i}
			wantUpdates++
		default:
			batch[k] = seed[k]
		}
	}
	if err := s.SetMany(ctx, "k", batch); err != nil {
		t.Fatalf("SetMany: %v", err)
	}

	creates, updates := 0, 0
	for range wantCreates + wantUpdates {
		select {
		case ev := <-ch:
			switch ev.EventType {
			case store.EventTypeCreate:
				creates++
			case store.EventTypeUpdate:
				updates++
			default:
				t.Fatalf("unexpected %s event for %s (err %v)", ev.EventType, ev.Name, ev.Err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out after %d creates and %d updates", creates, updates)
		}
	}
	if creates != wantCreates || updates != wantUpdates {
		t.Errorf("got %d creates and %d updates, want %d and %d", creates, updates, wantCreates, wantUpdates)
	}
	select {
	case ev := <-ch:
		t.Errorf("unexpected extra %s event for %s: an unchanged key was rewritten", ev.EventType, ev.Name)
	case <-time.After(250 * time.Millisecond):
	}
	if c, _ := s.Count(ctx, "k"); c != n {
		t.Errorf("Count=%d, want %d", c, n)
	}
}

func TestSetManyEmpty(t *testing.T) {
	ctx := context.Background()
	s, err := sqlite.New[Note](ctx, sqlite.Options{DSN: dsn(t), Codec: &codec.JSON{}})
	if err != nil {
		t.Fatalf("sqlite.New: %v", err)
	}
	if err := s.SetMany(ctx, "k", nil); err != nil {
		t.Errorf("empty SetMany returned %v", err)
	}
	_ = s.Close()
	if err := s.SetMany(ctx, "k", nil); !errors.Is(err, store.ErrClosed) {
		t.Errorf("empty SetMany on a closed store returned %v, want ErrClosed", err)
	}
}

func TestNewValidatesOptions(t *testing.T) {
	ctx := context.Background()
	if _, err := sqlite.New[Note](ctx, sqlite.Options{Codec: &codec.JSON{}}); err == nil {
		t.Error("New without a DSN must fail")
	}
	if _, err := sqlite.New[Note](ctx, sqlite.Options{DSN: dsn(t)}); err == nil {
		t.Error("New without a Codec must fail")
	}
	if _, err := sqlite.New[Note](ctx, sqlite.Options{
		DSN:         dsn(t) + "?_pragma=busy_timeout(100)",
		Codec:       &codec.JSON{},
		BusyTimeout: time.Second,
	}); err == nil {
		t.Error("New with busy_timeout in both the DSN and Options.BusyTimeout must fail")
	}
}

func TestPersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	path := dsn(t)

	s := newStore(t, path)
	if _, err := s.Set(ctx, "notes", "a", Note{Title: "hello", N: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := newStore(t, path)
	got, ok, err := reopened.Get(ctx, "notes", "a")
	if err != nil || !ok {
		t.Fatalf("Get after reopen: err=%v ok=%v", err, ok)
	}
	if got.Title != "hello" {
		t.Errorf("Get after reopen returned %+v, want Title=hello", got)
	}
}

func TestDumpIncludesVersion(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, dsn(t))
	if _, err := s.Set(ctx, "notes", "a", Note{Title: "v1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(ctx, "notes", "a", Note{Title: "v2"}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := s.(store.Dumper).Dump(ctx, &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "notes/a v2") {
		t.Errorf("Dump() = %q, want it to report version 2", buf.String())
	}
	if !strings.Contains(buf.String(), "Title:v2") {
		t.Errorf("Dump() = %q, want the decoded value", buf.String())
	}
}

// failCodec marshals successfully until its budget runs out, then fails.
type failCodec struct{ budget atomic.Int64 }

func (c *failCodec) Marshal(v any) ([]byte, error) {
	if c.budget.Add(-1) < 0 {
		return nil, errors.New("codec budget exhausted")
	}
	return json.Marshal(v)
}

func (c *failCodec) Unmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }

// A write that fails partway through must roll its transaction back. Rollback
// used to be conditional on a named error that every `if err := ...` shadowed,
// so a failed write leaked the transaction, held the SQLite write lock forever,
// and wedged the store for the life of the process.
func TestFailedWriteRollsBack(t *testing.T) {
	ctx := context.Background()
	c := &failCodec{}
	c.budget.Store(1000)

	s, err := sqlite.New[Note](ctx, sqlite.Options{
		DSN:         dsn(t),
		Codec:       c,
		BusyTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if _, err := s.Set(ctx, "notes", "seed", Note{Title: "seed"}); err != nil {
		t.Fatal(err)
	}

	// Budget exactly one marshal so SetMany fails on its second key.
	c.budget.Store(1)
	err = s.SetMany(ctx, "notes", map[string]Note{"a": {Title: "a"}, "b": {Title: "b"}})
	if err == nil {
		t.Fatal("SetMany with a failing codec must return an error")
	}

	c.budget.Store(1000)
	done := make(chan error, 1)
	go func() {
		_, e := s.Set(ctx, "notes", "after", Note{Title: "after"})
		done <- e
	}()
	select {
	case e := <-done:
		if e != nil {
			t.Fatalf("a write after a failed SetMany errored (%v) — the failed transaction was not rolled back", e)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a write after a failed SetMany hung — the failed transaction still holds the write lock")
	}

	n, err := s.Count(ctx, "notes")
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("Count=%d after a rolled-back SetMany, want 2 (seed + after) — the failed batch was partially committed", n)
	}
}

// Stores decode into &v. When T is a message pointer, that is a pointer to a
// pointer, which the protobuf codec used to reject.
func TestProtobufPointerRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, err := sqlite.New[*wrapperspb.StringValue](ctx, sqlite.Options{
		DSN:   dsn(t),
		Codec: &codec.Protobuf{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	want := wrapperspb.String("protobuf")
	res, err := s.Set(ctx, "notes", "a", want)
	if err != nil {
		t.Fatal(err)
	}
	if res != store.SetCreated {
		t.Fatalf("Set = %s, want created", res)
	}
	got, ok, err := s.Get(ctx, "notes", "a")
	if err != nil || !ok {
		t.Fatalf("Get: ok=%v err=%v", ok, err)
	}
	if got.GetValue() != want.GetValue() {
		t.Fatalf("Get = %q, want %q", got.GetValue(), want.GetValue())
	}
	listed, err := s.List(ctx, "notes")
	if err != nil {
		t.Fatal(err)
	}
	if listed["a"].GetValue() != want.GetValue() {
		t.Fatalf("List = %q, want %q", listed["a"].GetValue(), want.GetValue())
	}
	res, err = s.Set(ctx, "notes", "a", wrapperspb.String("protobuf"))
	if err != nil {
		t.Fatal(err)
	}
	if res != store.SetUnchanged {
		t.Fatalf("second Set = %s, want unchanged", res)
	}
}

// A message with a map field used to encode differently from one call to the
// next, so rewriting an equal message was stored and sent to watchers.
func TestProtobufMapRewriteIsUnchanged(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := sqlite.New[*structpb.Struct](ctx, sqlite.Options{
		DSN:   dsn(t),
		Codec: &codec.Protobuf{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	msg := func(e int) *structpb.Struct {
		m, err := structpb.NewStruct(map[string]any{"a": 1, "b": 2, "c": 3, "d": 4, "e": e})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	if _, err := s.Set(ctx, "k", "a", msg(5)); err != nil {
		t.Fatal(err)
	}
	ch, err := s.Watch(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	for range 30 {
		res, err := s.Set(ctx, "k", "a", msg(5))
		if err != nil {
			t.Fatal(err)
		}
		if res != store.SetUnchanged {
			t.Fatalf("Set = %s, want unchanged", res)
		}
		if err := s.SetMany(ctx, "k", map[string]*structpb.Struct{"a": msg(5)}); err != nil {
			t.Fatal(err)
		}
		changed, err := s.SetFn(ctx, "k", "a", func(*structpb.Struct) (*structpb.Struct, error) {
			return msg(5), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if changed {
			t.Fatal("SetFn reported a change for an equal message")
		}
	}

	// The first event has to be the first real change.
	if _, err := s.Set(ctx, "k", "a", msg(6)); err != nil {
		t.Fatal(err)
	}
	ev, ok := <-ch
	if !ok || ev.Err != nil {
		t.Fatalf("watch ended: ok=%v event=%+v", ok, ev)
	}
	if got := ev.Object.GetFields()["e"].GetNumberValue(); got != 6 {
		t.Fatalf("first event has e=%v, want 6", got)
	}
}

type ptrNote struct {
	Title string `json:"title" yaml:"title"`
}

// A stored nil pointer must come back nil. Allocating before Unmarshal turns
// JSON or YAML null into a non-nil zero value, which is a different stored
// value from both a missing key and &ptrNote{}.
func TestNilPointerRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name  string
		codec codec.Codec
	}{
		{"JSON", &codec.JSON{}},
		{"YAML", &codec.YAML{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, err := sqlite.New[*ptrNote](ctx, sqlite.Options{
				DSN:         dsn(t),
				Codec:       tc.codec,
				BusyTimeout: 5 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })

			got, ok, err := s.Get(ctx, "notes", "missing")
			if err != nil || ok || got != nil {
				t.Fatalf("missing Get = %#v ok=%v err=%v, want nil, false, nil", got, ok, err)
			}

			if _, err := s.Set(ctx, "notes", "nil", nil); err != nil {
				t.Fatal(err)
			}
			got, ok, err = s.Get(ctx, "notes", "nil")
			if err != nil || !ok || got != nil {
				t.Fatalf("stored nil Get = %#v ok=%v err=%v, want nil, true, nil", got, ok, err)
			}

			if _, err := s.Set(ctx, "notes", "zero", &ptrNote{}); err != nil {
				t.Fatal(err)
			}
			got, ok, err = s.Get(ctx, "notes", "zero")
			if err != nil || !ok || got == nil || *got != (ptrNote{}) {
				t.Fatalf("zero Get = %#v ok=%v err=%v, want &ptrNote{}, true, nil", got, ok, err)
			}

			listed, err := s.List(ctx, "notes")
			if err != nil {
				t.Fatal(err)
			}
			if listed["nil"] != nil {
				t.Fatalf("List nil = %#v, want nil", listed["nil"])
			}
			if listed["zero"] == nil || *listed["zero"] != (ptrNote{}) {
				t.Fatalf("List zero = %#v, want &ptrNote{}", listed["zero"])
			}
		})
	}
}

// Watch's initial replay used to send from an unsynchronised goroutine while
// cancel() closed the same channel, which panicked the process. The watch hub
// makes the subscriber goroutine the only writer and closer of its channel.
func TestWatchReplayCancelRace(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, dsn(t))

	vals := make(map[string]Note, 200)
	for i := range 200 {
		vals[string(rune('a'+i%26))+string(rune('a'+i/26))] = Note{Title: "n", N: i}
	}
	if err := s.SetMany(ctx, "notes", vals); err != nil {
		t.Fatal(err)
	}

	for range 100 {
		wctx, cancel := context.WithCancel(ctx)
		if _, err := s.Watch(wctx, "notes",
			store.WithInitialReplay[Note](),
			store.WithBufferSize[Note](1024),
		); err != nil {
			cancel()
			t.Fatal(err)
		}
		cancel()
	}
}

func TestPageHugeLimitOnSmallStore(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, dsn(t))
	p := s.(store.Pager[Note])
	if _, err := s.Set(ctx, "k", "a", Note{Title: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(ctx, "k", "b", Note{Title: "b"}); err != nil {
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
	s := newStore(t, dsn(t))
	p := s.(store.Pager[Note])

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
