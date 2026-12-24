package postgres

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
)

func postgresTestConn() string {
	if conn := strings.TrimSpace(os.Getenv("POSTGRES_CONN")); conn != "" {
		return conn
	}
	return "postgresql://postgres:postgres@127.0.0.1:5432/postgres?sslmode=disable"
}

func openPageStore(t *testing.T) *storePG[string] {
	t.Helper()
	ns := time.Now().UnixNano()
	st, err := New[string](context.Background(), Options{
		ConnString: postgresTestConn(),
		Codec:      &codec.JSON{},
		Namespace:  ns,
		Timeout:    30 * time.Second,
	})
	if err != nil {
		if os.Getenv("POSTGRES_REQUIRE") != "" || os.Getenv("POSTGRES_CONN") != "" {
			t.Fatalf("postgres required but unreachable: %v", err)
		}
		t.Skipf("postgres unavailable: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st.(*storePG[string])
}

func seedPageRows(t *testing.T, s *storePG[string], n int) {
	t.Helper()
	_, err := s.pool.Exec(context.Background(), `
INSERT INTO zestor_kv(ns_id, kind, key, value)
SELECT $1, k.kind, 'k' || lpad(i::text, 5, '0'), convert_to('"v"', 'UTF8')
  FROM generate_series(0, $2) AS i
  CROSS JOIN (VALUES ('a'), ('k'), ('z')) AS k(kind)`, s.ns, n-1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(context.Background(), `ANALYZE zestor_kv`); err != nil {
		t.Fatal(err)
	}
}

func explainPlan(t *testing.T, s *storePG[string], query string, args ...any) string {
	t.Helper()
	rows, err := s.pool.Query(context.Background(), "EXPLAIN "+query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func kindKeyCollation(t *testing.T, s *storePG[string]) map[string]string {
	t.Helper()
	rows, err := s.pool.Query(context.Background(), `
SELECT a.attname, c.collname
  FROM pg_attribute a
  JOIN pg_collation c ON c.oid = a.attcollation
 WHERE a.attrelid = 'zestor_kv'::regclass
   AND a.attname IN ('kind', 'key')
   AND NOT a.attisdropped
 ORDER BY a.attname`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var name, coll string
		if err := rows.Scan(&name, &coll); err != nil {
			t.Fatal(err)
		}
		got[name] = coll
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestOpenDoesNotChangeKindKeyCollation(t *testing.T) {
	s := openPageStore(t)
	before := kindKeyCollation(t, s)
	_ = openPageStore(t)
	after := kindKeyCollation(t, s)
	if before["kind"] != after["kind"] || before["key"] != after["key"] {
		t.Fatalf("opening a store changed collation: before=%v after=%v", before, after)
	}
}

func TestPageQueriesSeekPageIndex(t *testing.T) {
	s := openPageStore(t)
	seedPageRows(t, s, 5000)
	after := "k02500"

	listPlan := explainPlan(t, s, listPageAfterQuery, s.ns, "k", after, 100)
	if !strings.Contains(listPlan, "idx_kv_page") {
		t.Fatalf("ListPage did not use idx_kv_page:\n%s", listPlan)
	}
	if strings.Contains(listPlan, "Sort") {
		t.Fatalf("ListPage sorted instead of walking idx_kv_page:\n%s", listPlan)
	}

	allPlan := explainPlan(t, s, allPageAfterQuery, s.ns, "k", after, 100)
	if !strings.Contains(allPlan, "idx_kv_page") {
		t.Fatalf("GetAllPage did not use idx_kv_page:\n%s", allPlan)
	}
	if strings.Contains(allPlan, "Sort") {
		t.Fatalf("GetAllPage sorted instead of walking idx_kv_page:\n%s", allPlan)
	}

	p := store.Pager[string](s)
	page, err := p.ListPage(context.Background(), "k", &after, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 3 || page[0].Key != "k02501" {
		t.Fatalf("ListPage after %q = %+v", after, page)
	}
	rows, err := p.GetAllPage(context.Background(), &store.PageCursor{Kind: "k", Key: after}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || rows[0].Kind != "k" || rows[0].Key != "k02501" {
		t.Fatalf("GetAllPage after (%q,%q) = %+v", "k", after, rows)
	}
}

func TestPageOrderIsBytewise(t *testing.T) {
	s := openPageStore(t)
	ctx := context.Background()
	for _, key := range []string{"a", "B", "_"} {
		if _, err := s.Set(ctx, "k", key, key); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.KeysPage(ctx, "k", nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"B", "_", "a"}
	if !slices.Equal(got, want) {
		t.Fatalf("KeysPage = %v, want %v", got, want)
	}
}

func pageIndexValid(t *testing.T, s *storePG[string]) bool {
	t.Helper()
	var valid *bool
	if err := s.pool.QueryRow(context.Background(), `
SELECT (SELECT indisvalid FROM pg_catalog.pg_index
         WHERE indexrelid = to_regclass('idx_kv_page'))`).Scan(&valid); err != nil {
		t.Fatal(err)
	}
	return valid != nil && *valid
}

func dropPageIndex(t *testing.T, s *storePG[string]) {
	t.Helper()
	if _, err := s.pool.Exec(context.Background(), `DROP INDEX IF EXISTS idx_kv_page`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(), `
CREATE INDEX IF NOT EXISTS idx_kv_page ON zestor_kv (ns_id, kind COLLATE "C", key COLLATE "C")`)
	})
}

func TestSchemaCreatesPageIndexWithoutRewritingColumns(t *testing.T) {
	s := openPageStore(t)
	before := kindKeyCollation(t, s)
	dropPageIndex(t, s)

	migrated := openPageStore(t)
	if !pageIndexValid(t, migrated) {
		t.Fatal("opening a store did not create a valid idx_kv_page")
	}
	after := kindKeyCollation(t, migrated)
	if before["kind"] != after["kind"] || before["key"] != after["key"] {
		t.Fatalf("creating idx_kv_page changed collation: before=%v after=%v", before, after)
	}
}

func TestOpenRebuildsInvalidPageIndex(t *testing.T) {
	s := openPageStore(t)
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `
UPDATE pg_catalog.pg_index
   SET indisvalid = false
 WHERE indexrelid = 'idx_kv_page'::regclass`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(), `DROP INDEX IF EXISTS idx_kv_page`)
		_, _ = s.pool.Exec(context.Background(), `
CREATE INDEX IF NOT EXISTS idx_kv_page ON zestor_kv (ns_id, kind COLLATE "C", key COLLATE "C")`)
	})
	if pageIndexValid(t, s) {
		t.Fatal("idx_kv_page stayed valid after indisvalid was cleared")
	}

	migrated := openPageStore(t)
	if !pageIndexValid(t, migrated) {
		t.Fatal("opening a store did not rebuild an invalid idx_kv_page")
	}
}

func TestConcurrentOpenCreatesPageIndex(t *testing.T) {
	s := openPageStore(t)
	dropPageIndex(t, s)

	errCh := make(chan error, 2)
	var ns atomic.Int64
	ns.Store(time.Now().UnixNano())
	for range 2 {
		go func() {
			st, err := New[string](context.Background(), Options{
				ConnString: postgresTestConn(),
				Codec:      &codec.JSON{},
				Namespace:  ns.Add(1),
				Timeout:    30 * time.Second,
			})
			if st != nil {
				_ = st.Close()
			}
			errCh <- err
		}()
	}
	for range 2 {
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent open: %v", err)
		}
	}
	if !pageIndexValid(t, s) {
		t.Fatal("concurrent open left idx_kv_page missing or invalid")
	}
}

func TestWritesContinueWhilePageIndexBuilds(t *testing.T) {
	s := openPageStore(t)
	ctx := context.Background()
	seedPageRows(t, s, 20000)
	dropPageIndex(t, s)

	errCh := make(chan error, 1)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		n := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			n++
			if _, err := s.Set(ctx, "k", "live", fmt.Sprintf("%d", n)); err != nil {
				select {
				case errCh <- err:
				default:
				}
				return
			}
		}
	}()

	opened := openPageStore(t)
	close(stop)
	<-done
	if !pageIndexValid(t, opened) {
		t.Fatal("opening a store did not create a valid idx_kv_page")
	}
	select {
	case err := <-errCh:
		t.Fatalf("write failed while idx_kv_page was building: %v", err)
	default:
	}
}
