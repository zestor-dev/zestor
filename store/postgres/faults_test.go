package postgres

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
)

// openFault opens a store in a schema of its own, so that a test can break the
// tables without disturbing the others.
func openFault(t *testing.T, c codec.Codec, so store.StoreOptions[int]) store.Store[int] {
	t.Helper()
	ctx := context.Background()
	conn := postgresTestConn()
	admin, err := pgx.Connect(ctx, conn)
	if err != nil {
		if os.Getenv("POSTGRES_REQUIRE") != "" || os.Getenv("POSTGRES_CONN") != "" {
			t.Fatal(err)
		}
		t.Skipf("postgres unavailable: %v", err)
	}
	schema := "fault_" + strings.ReplaceAll(time.Now().Format("150405.000000000"), ".", "_")
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	sep := "?"
	if strings.Contains(conn, "?") {
		sep = "&"
	}
	s, err := NewWithStoreOptions(ctx, Options{ConnString: conn + sep + "search_path=" + schema, Codec: c}, so)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = s.Close()
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		_ = admin.Close(ctx)
	})
	if _, err := s.Set(ctx, "k", "a", 1); err != nil {
		t.Fatal(err)
	}
	return s
}

func exec(t *testing.T, s store.Store[int], query string) {
	t.Helper()
	if _, err := s.(*storePG[int]).pool.Exec(context.Background(), query); err != nil {
		t.Fatal(err)
	}
}

func corrupt(t *testing.T, s store.Store[int]) {
	exec(t, s, `UPDATE zestor_kv SET value = '{'`)
}

// refuseWrites fails the write to the outbox, the last statement of every
// write, so that the change to zestor_kv before it has to be undone.
func refuseWrites(t *testing.T, s store.Store[int]) (allow func()) {
	exec(t, s, `CREATE FUNCTION refuse() RETURNS TRIGGER AS $$ BEGIN RAISE EXCEPTION 'refused'; END; $$ LANGUAGE plpgsql`)
	exec(t, s, `CREATE TRIGGER refuse BEFORE INSERT ON zestor_outbox FOR EACH ROW EXECUTE PROCEDURE refuse()`)
	return func() { exec(t, s, `DROP TRIGGER refuse ON zestor_outbox`) }
}

func hideTable(t *testing.T, s store.Store[int]) (restore func()) {
	exec(t, s, `ALTER TABLE zestor_kv RENAME TO hidden`)
	return func() { exec(t, s, `ALTER TABLE hidden RENAME TO zestor_kv`) }
}

// calls has every method of the store, on key "a" of kind "k".
func calls(s store.Store[int]) map[string]func(ctx context.Context) error {
	p, u := s.(store.Pager[int]), s.(store.Updater[int])
	return map[string]func(ctx context.Context) error{
		"Get":        func(ctx context.Context) error { _, _, err := s.Get(ctx, "k", "a"); return err },
		"List":       func(ctx context.Context) error { _, err := s.List(ctx, "k"); return err },
		"Count":      func(ctx context.Context) error { _, err := s.Count(ctx, "k"); return err },
		"Keys":       func(ctx context.Context) error { _, err := s.Keys(ctx, "k"); return err },
		"Values":     func(ctx context.Context) error { _, err := s.Values(ctx, "k"); return err },
		"GetAll":     func(ctx context.Context) error { _, err := s.GetAll(ctx); return err },
		"ListPage":   func(ctx context.Context) error { _, err := p.ListPage(ctx, "k", nil, 1); return err },
		"KeysPage":   func(ctx context.Context) error { _, err := p.KeysPage(ctx, "k", nil, 1); return err },
		"GetAllPage": func(ctx context.Context) error { _, err := p.GetAllPage(ctx, nil, 1); return err },
		"Dump":       func(ctx context.Context) error { return s.(store.Dumper).Dump(ctx, io.Discard) },
		"Watch": func(ctx context.Context) error {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			_, err := s.Watch(ctx, "k", store.WithInitialReplay[int]())
			return err
		},
		"Set":     func(ctx context.Context) error { _, err := s.Set(ctx, "k", "a", 2); return err },
		"SetMany": func(ctx context.Context) error { return s.SetMany(ctx, "k", map[string]int{"a": 2, "b": 2}) },
		"SetFn": func(ctx context.Context) error {
			_, err := s.SetFn(ctx, "k", "a", func(int) (int, error) { return 2, nil })
			return err
		},
		"Delete": func(ctx context.Context) error { _, _, err := s.Delete(ctx, "k", "a"); return err },
		"Update/Get": func(ctx context.Context) error {
			return u.Update(ctx, func(tx store.Tx[int]) error { _, _, err := tx.Get("k", "a"); return err })
		},
		"Update/List": func(ctx context.Context) error {
			return u.Update(ctx, func(tx store.Tx[int]) error { _, err := tx.List("k"); return err })
		},
		"Update/Set": func(ctx context.Context) error {
			return u.Update(ctx, func(tx store.Tx[int]) error { _, err := tx.Set("k", "a", 2); return err })
		},
		"Update/Delete": func(ctx context.Context) error {
			return u.Update(ctx, func(tx store.Tx[int]) error { _, _, err := tx.Delete("k", "a"); return err })
		},
	}
}

var writes = []string{"Set", "SetMany", "SetFn", "Delete", "Update/Set", "Update/Delete"}

// failingCodec cannot encode 2.
type failingCodec struct{ codec.JSON }

var errEncode = errors.New("cannot encode")

func (c *failingCodec) Marshal(v any) ([]byte, error) {
	if v == 2 {
		return nil, errEncode
	}
	return c.JSON.Marshal(v)
}

type fullWriter struct{}

func (fullWriter) Write([]byte) (int, error) { return 0, io.ErrShortWrite }

// intact checks that kind k holds only a=1, and that the store still writes.
func intact(t *testing.T, s store.Store[int]) {
	t.Helper()
	ctx := context.Background()
	if got, err := s.List(ctx, "k"); err != nil || len(got) != 1 || got["a"] != 1 {
		t.Errorf("after the failure the kind holds %v, %v; want a=1", got, err)
	}
	if _, err := s.Set(ctx, "after", "x", 1); err != nil {
		t.Errorf("the store no longer writes: %v", err)
	}
}

func TestCancelledContextStopsEveryMethod(t *testing.T) {
	s := openFault(t, &codec.JSON{}, store.StoreOptions[int]{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for name, call := range calls(s) {
		if err := call(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("%s = %v", name, err)
		}
	}
	intact(t, s)
}

// A stored value that no longer decodes fails every method that returns it,
// and none of them touches it. Writing a new value repairs it.
func TestUndecodableValue(t *testing.T) {
	ctx := context.Background()
	for name := range calls(openFault(t, &codec.JSON{}, store.StoreOptions[int]{})) {
		t.Run(name, func(t *testing.T) {
			s := openFault(t, &codec.JSON{}, store.StoreOptions[int]{})
			corrupt(t, s)
			err := calls(s)[name](ctx)
			switch name {
			case "Count", "Keys", "KeysPage", "Dump":
				if err != nil {
					t.Errorf("does not need the value, but failed: %v", err)
				}
			case "Set", "SetMany", "Update/Set":
				if err != nil {
					t.Fatalf("cannot replace the value: %v", err)
				}
				if v, _, err := s.Get(ctx, "k", "a"); v != 2 || err != nil {
					t.Errorf("a = %d, %v", v, err)
				}
				return
			default:
				if err == nil {
					t.Error("no error")
				}
			}
			if n, err := s.Count(ctx, "k"); n != 1 || err != nil {
				t.Errorf("%d keys, %v", n, err)
			}
		})
	}
	// A CompareFn has to see the old value.
	s := openFault(t, &codec.JSON{}, store.StoreOptions[int]{CompareFn: func(a, b int) bool { return a == b }})
	corrupt(t, s)
	for _, name := range writes {
		if err := calls(s)[name](ctx); err == nil {
			t.Errorf("%s with a CompareFn succeeded", name)
		}
	}
}

func TestUnencodableValueWritesNothing(t *testing.T) {
	for _, cmp := range []store.CompareFunc[int]{nil, func(a, b int) bool { return a == b }} {
		s := openFault(t, &failingCodec{}, store.StoreOptions[int]{CompareFn: cmp})
		for _, name := range []string{"Set", "SetMany", "SetFn", "Update/Set"} {
			if err := calls(s)[name](context.Background()); !errors.Is(err, errEncode) {
				t.Errorf("%s = %v", name, err)
			}
		}
		intact(t, s)
	}
}

// The database refuses the statement that writes. Nothing may be stored, no
// event sent, and no lock or transaction left behind.
func TestFailedWriteLeavesNothingBehind(t *testing.T) {
	ctx := context.Background()
	for _, cmp := range []store.CompareFunc[int]{nil, func(a, b int) bool { return a == b }} {
		s := openFault(t, &codec.JSON{}, store.StoreOptions[int]{CompareFn: cmp})
		ch, err := s.Watch(t.Context(), "k")
		if err != nil {
			t.Fatal(err)
		}
		allow := refuseWrites(t, s)
		for _, name := range writes {
			if err := calls(s)[name](ctx); err == nil || !strings.Contains(err.Error(), "refused") {
				t.Errorf("%s = %v", name, err)
			}
		}
		allow()
		intact(t, s)
		if _, err := s.Set(ctx, "k", "marker", 1); err != nil {
			t.Fatal(err)
		}
		if ev := <-ch; ev.Name != "marker" {
			t.Errorf("a failed write sent %+v", ev)
		}
	}
}

// Without its table every method reports the database's error.
func TestMissingTable(t *testing.T) {
	ctx := context.Background()
	s := openFault(t, &codec.JSON{}, store.StoreOptions[int]{})
	restore := hideTable(t, s)
	for name, call := range calls(s) {
		if err := call(ctx); err == nil {
			t.Errorf("%s succeeded without a table", name)
		}
	}
	restore()
	intact(t, s)
}

func TestDumpReportsWriteErrors(t *testing.T) {
	s := openFault(t, &codec.JSON{}, store.StoreOptions[int]{})
	if err := s.(store.Dumper).Dump(context.Background(), fullWriter{}); !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("Dump = %v", err)
	}
}
