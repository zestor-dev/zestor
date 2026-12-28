package postgres

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
)

// openAgain opens another store on the tables of s, as another process would.
func openAgain(t *testing.T, s *storePG[int], retention time.Duration) *storePG[int] {
	t.Helper()
	other, err := New[int](context.Background(), Options{
		ConnString: s.pool.Config().ConnString(), Codec: &codec.JSON{}, OutboxRetention: retention,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	return other.(*storePG[int])
}

func openPG(t *testing.T) *storePG[int] {
	return openFault(t, &codec.JSON{}, store.StoreOptions[int]{}).(*storePG[int])
}

func set(t *testing.T, s store.Store[int], kind string, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if _, err := s.Set(context.Background(), kind, k, int(time.Now().UnixNano())); err != nil {
			t.Fatal(err)
		}
	}
}

func watch(t *testing.T, s store.Store[int], kind string, opts ...store.WatchOption[int]) <-chan *store.Event[int] {
	t.Helper()
	ch, err := s.Watch(t.Context(), kind, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

func next(t *testing.T, ch <-chan *store.Event[int]) *store.Event[int] {
	t.Helper()
	select {
	case ev := <-ch: // nil if closed
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
		return nil
	}
}

func wantEvents(t *testing.T, ch <-chan *store.Event[int], keys ...string) {
	t.Helper()
	for _, k := range keys {
		if ev := next(t, ch); ev == nil || ev.Err != nil || ev.Name != k {
			t.Fatalf("got %+v, want an event for %s", ev, k)
		}
	}
}

func wantGap(t *testing.T, ch <-chan *store.Event[int]) {
	t.Helper()
	if ev := next(t, ch); ev == nil || !errors.Is(ev.Err, store.ErrWatchOverflow) {
		t.Fatalf("got %+v, want ErrWatchOverflow", ev)
	}
	if ev := next(t, ch); ev != nil {
		t.Fatalf("got %+v after the error, want a closed channel", ev)
	}
}

// pause stops s from reading the outbox for kind until the result is called.
func pause(s *storePG[int], kind string) (resume func()) {
	c := s.cursor(kind)
	c.mu.Lock()
	return c.mu.Unlock
}

// One process prunes rows another has not read. The other must not go on as if
// nothing was missing, and a fresh watch must rebuild the whole state.
func TestPostgresRetentionGap(t *testing.T) {
	slow := openPG(t)
	other := openAgain(t, slow, 50*time.Millisecond) // prunes on its own
	ch := watch(t, slow, "k")
	unrelated := watch(t, slow, "unrelated")

	set(t, other, "k", "A")
	wantEvents(t, ch, "A")
	resume := pause(slow, "k")
	set(t, other, "k", "B")
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := slow.pool.QueryRow(t.Context(), `SELECT count(*) FROM zestor_outbox WHERE key = 'B'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("B was never pruned")
		}
		time.Sleep(10 * time.Millisecond)
	}
	set(t, other, "k", "C")
	resume()
	wantGap(t, ch)

	list, err := slow.List(t.Context(), "k")
	if err != nil {
		t.Fatal(err)
	}
	fresh := watch(t, slow, "k", store.WithInitialReplay[int]())
	mirror := map[string]int{}
	for range list {
		ev := next(t, fresh)
		if ev == nil || ev.Err != nil {
			t.Fatalf("replay sent %+v", ev)
		}
		mirror[ev.Name] = ev.Object
	}
	if !maps.Equal(mirror, list) {
		t.Errorf("the fresh watch has %v, the store %v", mirror, list)
	}
	set(t, slow, "k", "D")
	wantEvents(t, fresh, "D")
	set(t, slow, "unrelated", "x")
	wantEvents(t, unrelated, "x")
}

// Rows deleted by hand count as well, from a session that knows nothing about
// the store. Only unread ones end a watch.
func TestDeletedOutboxRows(t *testing.T) {
	s := openPG(t)
	var schema string
	if err := s.pool.QueryRow(t.Context(), `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	admin, err := pgx.Connect(t.Context(), postgresTestConn())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	deleteAll := func() {
		t.Helper()
		if _, err := admin.Exec(t.Context(), `DELETE FROM `+schema+`.zestor_outbox`); err != nil {
			t.Fatal(err)
		}
	}

	ch, second := watch(t, s, "k"), watch(t, s, "l")
	set(t, s, "k", "a", "b")
	set(t, s, "l", "a")
	wantEvents(t, ch, "a", "b")
	wantEvents(t, second, "a")
	deleteAll() // everything was read
	set(t, s, "k", "c")
	wantEvents(t, ch, "c")

	resume := pause(s, "k")
	set(t, s, "k", "d", "e")
	deleteAll() // including the last row: nothing is left to read
	resume()
	s.triggerDrain(s.listenCtx, "k")
	wantGap(t, ch)
	set(t, s, "l", "b")
	wantEvents(t, second, "b")
}

// Rows deleted before a watch started are not owed to it.
func TestWatchAfterDeletedRows(t *testing.T) {
	s := openPG(t)
	set(t, s, "k", "b", "c")
	exec(t, s, `DELETE FROM zestor_outbox`)
	for name, st := range map[string]*storePG[int]{"same store": s, "new store": openAgain(t, s, 0)} {
		t.Run(name, func(t *testing.T) {
			ch, replay := watch(t, st, "k"), watch(t, st, "k", store.WithInitialReplay[int]())
			wantEvents(t, replay, "a", "b", "c")
			set(t, st, "k", "a")
			wantEvents(t, ch, "a")
			wantEvents(t, replay, "a")
		})
	}
}

// Ids recorded for rows of an outbox that started over would hide new events.
func TestOutboxStartsOver(t *testing.T) {
	for name, reset := range map[string][]string{
		"truncated": {`TRUNCATE zestor_outbox RESTART IDENTITY`},
		"recreated": {`DROP TABLE zestor_outbox`},
	} {
		t.Run(name, func(t *testing.T) {
			s := openPG(t)
			for i := range 20 {
				set(t, s, "k", fmt.Sprint(i))
			}
			exec(t, s, `DELETE FROM zestor_outbox`)
			for _, q := range reset {
				exec(t, s, q)
			}
			again := openAgain(t, s, 0)
			ch := watch(t, again, "k")
			set(t, again, "k", "x", "y")
			wantEvents(t, ch, "x", "y")
		})
	}
}

// The first store of this version adds a table and triggers while processes of
// the version before are writing.
func TestUpgradeAddsPrunedTable(t *testing.T) {
	s := openPG(t)
	exec(t, s, `DROP TRIGGER trg_zestor_outbox_pruned_v1 ON zestor_outbox`)
	exec(t, s, `DROP TRIGGER trg_zestor_outbox_truncated_v1 ON zestor_outbox`)
	exec(t, s, `DROP FUNCTION zestor_outbox_pruned_v1()`)
	exec(t, s, `DROP TABLE zestor_outbox_pruned`)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 4)
	for i := range cap(done) {
		go func() {
			for n := 0; ; n++ {
				if ctx.Err() != nil {
					done <- nil
					return
				}
				var err error
				if i%2 == 0 {
					_, err = s.Set(context.Background(), "w", fmt.Sprint(i), n)
				} else {
					err = s.SetMany(context.Background(), "w", map[string]int{"m": n, "n": n})
				}
				if err != nil {
					done <- err
					return
				}
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	stores := make(chan error, 3)
	for range cap(stores) { // processes that start together
		go func() {
			o, err := New[int](context.Background(), Options{ConnString: s.pool.Config().ConnString(), Codec: &codec.JSON{}})
			if err == nil {
				err = o.Close()
			}
			stores <- err
		}()
	}
	for range cap(stores) {
		if err := <-stores; err != nil {
			t.Errorf("open: %v", err)
		}
	}
	cancel()
	for range cap(done) {
		if err := <-done; err != nil {
			t.Errorf("a write during the upgrade: %v", err)
		}
	}

	ch := watch(t, s, "k")
	resume := pause(s, "k")
	set(t, s, "k", "b")
	exec(t, s, `DELETE FROM zestor_outbox`)
	set(t, s, "k", "c")
	resume()
	wantGap(t, ch)
}
