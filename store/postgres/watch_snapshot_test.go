package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zestor-dev/zestor/store"
)

// Watch reads its outbox cursor and then the snapshot. A write that committed
// between the two used to be in the replay and ahead of the cursor, so it was
// delivered a second time as a live event. The test forces that interleaving
// by locking zestor_kv, which stalls the snapshot after the cursor is read.
func TestWriteDuringWatchIsDeliveredOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		// existing starts another watcher first. leaves ends it while the new
		// Watch is still waiting for its snapshot.
		existing, leaves bool
	}{
		{name: "first watcher"},
		{name: "existing watcher", existing: true},
		{name: "existing watcher leaves", existing: true, leaves: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			ns := nextNamespace()
			s := newStore[int](t, ns)
			defer s.Close()
			if _, err := s.Set(ctx, "k", "a", 1); err != nil {
				t.Fatal(err)
			}

			var other <-chan *store.Event[int]
			otherCtx, stopOther := context.WithCancel(ctx)
			defer stopOther()
			if tc.existing {
				var err error
				if other, err = s.Watch(otherCtx, "k"); err != nil {
					t.Fatal(err)
				}
			}

			conn, err := pgx.Connect(ctx, getPostgresConn())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(context.Background())
			tx, err := conn.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			if _, err := tx.Exec(ctx, `LOCK TABLE zestor_kv IN ACCESS EXCLUSIVE MODE`); err != nil {
				t.Fatal(err)
			}

			type result struct {
				ch  <-chan *store.Event[int]
				err error
			}
			done := make(chan result, 1)
			go func() {
				ch, err := s.Watch(ctx, "k", store.WithInitialReplay[int]())
				done <- result{ch, err}
			}()
			for waiting := false; !waiting; {
				if err := tx.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM pg_locks
                WHERE relation = 'zestor_kv'::regclass AND NOT granted
                  AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				time.Sleep(5 * time.Millisecond)
			}

			if tc.leaves {
				stopOther()
				for range other {
				}
				// The channel closes just before the hub forgets the watcher.
				time.Sleep(50 * time.Millisecond)
			}

			if _, err := tx.Exec(ctx,
				`UPDATE zestor_kv SET value=$2, version=version+1 WHERE ns_id=$1 AND kind='k' AND key='a'`,
				ns, []byte("2")); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO zestor_outbox(ns_id,kind,key,etype,value) VALUES($1,'k','a','update',$2)`,
				ns, []byte("2")); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}

			res := <-done
			if res.err != nil {
				t.Fatal(res.err)
			}
			wantEvent(t, res.ch, 1, true)
			wantEvent(t, res.ch, 2, false)
			if tc.existing && !tc.leaves {
				wantEvent(t, other, 2, false)
			}

			// The next event has to be the next write, not a repeat.
			if _, err := s.Set(ctx, "k", "a", 3); err != nil {
				t.Fatal(err)
			}
			wantEvent(t, res.ch, 3, false)
			if tc.existing && !tc.leaves {
				wantEvent(t, other, 3, false)
			}
		})
	}
}

func wantEvent(t *testing.T, ch <-chan *store.Event[int], value int, replay bool) {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatalf("watch closed, want value %d", value)
		}
		if ev.Err != nil || ev.Object != value || ev.Replay != replay {
			t.Fatalf("got value=%d replay=%v err=%v, want value=%d replay=%v",
				ev.Object, ev.Replay, ev.Err, value, replay)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("no event within 10s, want value %d", value)
	}
}
