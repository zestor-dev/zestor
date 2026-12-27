package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/postgres"
)

func openWith[T any](t *testing.T, conn string, so store.StoreOptions[T]) store.Store[T] {
	t.Helper()
	s, err := postgres.NewWithStoreOptions(context.Background(), postgres.Options{
		ConnString: conn, Codec: &codec.JSON{}, Namespace: nextNamespace(),
	}, so)
	if err != nil {
		reportPostgresErr(t, err)
	}
	return s
}

// A batch larger than one statement holds, with new, changed, and unchanged
// keys: the right events come out, in key order across the statements.
func TestSetManyAcrossStatements(t *testing.T) {
	const n = 2500
	ctx := context.Background()
	key := func(i int) string { return fmt.Sprintf("k%05d", i) }
	for name, cmp := range map[string]store.CompareFunc[int]{
		"bytes":     nil,
		"CompareFn": func(a, b int) bool { return a == b },
	} {
		t.Run(name, func(t *testing.T) {
			s := openWith(t, getPostgresConn(), store.StoreOptions[int]{CompareFn: cmp})
			defer s.Close()
			// Key i exists unless i%3 == 0, and changes unless i%3 == 1.
			old, vals := map[string]int{}, map[string]int{}
			for i := range n {
				vals[key(i)] = i
				switch i % 3 {
				case 1:
					old[key(i)] = i
				case 2:
					old[key(i)] = -i
				}
			}
			if err := s.SetMany(ctx, "k", old); err != nil {
				t.Fatal(err)
			}
			wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			ch, err := s.Watch(wctx, "k", store.WithBufferSize[int](n))
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SetMany(ctx, "k", vals); err != nil {
				t.Fatal(err)
			}
			for i := range n {
				want := store.EventTypeCreate
				switch i % 3 {
				case 1:
					continue
				case 2:
					want = store.EventTypeUpdate
				}
				ev, ok := <-ch
				if !ok || ev.Name != key(i) || ev.EventType != want || ev.Object != i {
					t.Fatalf("event for %s: got %+v, want %s", key(i), ev, want)
				}
			}
			got, err := s.List(ctx, "k")
			if err != nil || len(got) != n {
				t.Fatalf("%d keys stored, %v", len(got), err)
			}
			for k, v := range vals {
				if got[k] != v {
					t.Fatalf("%s = %d, want %d", k, got[k], v)
				}
			}
			// Nothing changes, so nothing is sent before the marker.
			if err := s.SetMany(ctx, "k", vals); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Set(ctx, "k", "marker", 1); err != nil {
				t.Fatal(err)
			}
			if ev := <-ch; ev == nil || ev.Name != "marker" {
				t.Errorf("rewriting equal values sent %+v", ev)
			}
		})
	}
}

// Values too large to share a statement still go out in one transaction.
func TestSetManyLargeValues(t *testing.T) {
	ctx := context.Background()
	s := openWith(t, getPostgresConn(), store.StoreOptions[string]{})
	defer s.Close()
	vals := map[string]string{}
	for i := range 5 {
		vals[fmt.Sprint(i)] = strings.Repeat(fmt.Sprint(i), 6<<20)
	}
	vals["alone"] = strings.Repeat("x", 17<<20)
	if err := s.SetMany(ctx, "k", vals); err != nil {
		t.Fatal(err)
	}
	for k, want := range vals {
		if got, _, err := s.Get(ctx, "k", k); err != nil || got != want {
			t.Errorf("%s: %d bytes, %v; want %d", k, len(got), err, len(want))
		}
	}
}

// PostgreSQL cannot store a NUL in a name. The statement fails, which must
// undo the statements before it and leave the store usable.
func TestFailedBatchWritesNothing(t *testing.T) {
	ctx := context.Background()
	s := openWith(t, getPostgresConn(), store.StoreOptions[int]{})
	defer s.Close()
	vals := map[string]int{"z\x00": 1}
	for i := range 1500 {
		vals[fmt.Sprintf("k%05d", i)] = i
	}
	var pgErr *pgconn.PgError
	if err := s.SetMany(ctx, "k", vals); !errors.As(err, &pgErr) {
		t.Errorf("SetMany = %v, want a PostgreSQL error", err)
	}
	if _, err := s.Set(ctx, "k", "z\x00", 1); !errors.As(err, &pgErr) {
		t.Errorf("Set = %v, want a PostgreSQL error", err)
	}
	if n, err := s.Count(ctx, "k"); n != 0 || err != nil {
		t.Errorf("%d keys stored, %v", n, err)
	}
	if res, err := s.Set(ctx, "k", "a", 1); res != store.SetCreated || err != nil {
		t.Errorf("Set after a failure = %v, %v", res, err)
	}
}

// Connection poolers often need a mode without prepared statements.
func TestWritesInEveryExecMode(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{"cache_describe", "describe_exec", "exec", "simple_protocol"} {
		t.Run(mode, func(t *testing.T) {
			conn := getPostgresConn()
			sep := "?"
			if strings.Contains(conn, "?") {
				sep = "&"
			}
			s := openWith(t, conn+sep+"default_query_exec_mode="+mode, store.StoreOptions[string]{})
			defer s.Close()
			odd := `it's "odd" \ {,}`
			for _, want := range []store.SetResult{store.SetCreated, store.SetUnchanged} {
				if res, err := s.Set(ctx, "k", odd, odd); res != want || err != nil {
					t.Fatalf("Set = %v, %v; want %v", res, err, want)
				}
			}
			if res, err := s.Set(ctx, "k", odd, "2"); res != store.SetUpdated || err != nil {
				t.Fatalf("Set = %v, %v", res, err)
			}
			if err := s.SetMany(ctx, "k", map[string]string{odd: odd, "b": odd}); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SetFn(ctx, "k", "b", func(v string) (string, error) { return v + "!", nil }); err != nil {
				t.Fatal(err)
			}
			if existed, prev, err := s.Delete(ctx, "k", "b"); !existed || prev != odd+"!" || err != nil {
				t.Fatalf("Delete = %v, %q, %v", existed, prev, err)
			}
			if got, err := s.List(ctx, "k"); err != nil || len(got) != 1 || got[odd] != odd {
				t.Fatalf("List = %q, %v", got, err)
			}
		})
	}
}

// With the database gone, the listener backs off for up to 5 s between
// attempts. Close must not sit through that.
func TestCloseDoesNotWaitForReconnect(t *testing.T) {
	cfg, err := pgconn.ParseConfig(getPostgresConn())
	if err != nil {
		t.Fatal(err)
	}
	host := net.JoinHostPort(cfg.Host, fmt.Sprint(cfg.Port))
	if c, err := net.DialTimeout("tcp", host, time.Second); err != nil {
		reportPostgresErr(t, err)
	} else {
		c.Close()
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", host)
			if err != nil {
				c.Close()
				return
			}
			context.AfterFunc(ctx, func() { c.Close(); up.Close() })
			go func() { _, _ = io.Copy(up, c) }()
			go func() { _, _ = io.Copy(c, up) }()
		}
	}()
	s := openWith(t, fmt.Sprintf("postgres://%s:%s@%s/%s?sslmode=disable",
		cfg.User, cfg.Password, l.Addr(), cfg.Database), store.StoreOptions[int]{})
	l.Close()
	cancel()
	// Long enough for the wait between attempts to reach 1.6 s or more.
	time.Sleep(1700 * time.Millisecond)
	start := time.Now()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("Close took %v", d)
	}
}

// A CompareFn decides alone: a write it calls a change is stored and sent even
// if the bytes are the same.
func TestCompareFnOverrulesEqualBytes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s := openWith(t, getPostgresConn(), store.StoreOptions[int]{CompareFn: func(a, b int) bool { return false }})
	defer s.Close()
	ch, err := s.Watch(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []store.EventType{store.EventTypeCreate, store.EventTypeUpdate} {
		if err := s.SetMany(ctx, "k", map[string]int{"a": 1}); err != nil {
			t.Fatal(err)
		}
		if ev := <-ch; ev == nil || ev.EventType != want {
			t.Fatalf("got %+v, want %s", ev, want)
		}
	}
	if res, err := s.Set(ctx, "k", "a", 1); res != store.SetUpdated || err != nil {
		t.Errorf("Set = %v, %v", res, err)
	}
}
