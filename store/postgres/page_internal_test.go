package postgres

import (
	"context"
	"os"
	"slices"
	"strings"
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

func TestKindKeyCollationIsC(t *testing.T) {
	s := openPageStore(t)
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
	if got["kind"] != "C" || got["key"] != "C" {
		t.Fatalf("collation kind=%q key=%q, want C", got["kind"], got["key"])
	}
}

func TestPageQueriesSeekPrimaryKey(t *testing.T) {
	s := openPageStore(t)
	seedPageRows(t, s, 5000)
	after := "k02500"

	listPlan := explainPlan(t, s, listPageAfterQuery, s.ns, "k", after, 100)
	if !strings.Contains(listPlan, "zestor_kv_pkey") {
		t.Fatalf("ListPage did not use the primary key:\n%s", listPlan)
	}
	if strings.Contains(listPlan, "Sort") {
		t.Fatalf("ListPage sorted instead of walking the primary key:\n%s", listPlan)
	}

	allPlan := explainPlan(t, s, allPageAfterQuery, s.ns, "k", after, 100)
	if !strings.Contains(allPlan, "zestor_kv_pkey") {
		t.Fatalf("GetAllPage did not use the primary key:\n%s", allPlan)
	}
	if strings.Contains(allPlan, "Sort") {
		t.Fatalf("GetAllPage sorted instead of walking the primary key:\n%s", allPlan)
	}
	if strings.Contains(allPlan, "Rows Removed by Filter") {
		t.Fatalf("GetAllPage filtered instead of seeking:\n%s", allPlan)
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

func TestSchemaMigratesKindKeyToCCollation(t *testing.T) {
	s := openPageStore(t)
	ctx := context.Background()
	if _, err := s.Set(ctx, "k", "a", "a"); err != nil {
		t.Fatal(err)
	}

	// Restore the pre-migration collation, then open a second store so
	// ensureSchema has to rewrite the columns.
	if _, err := s.pool.Exec(ctx, `
ALTER TABLE zestor_kv
  ALTER COLUMN kind TYPE TEXT,
  ALTER COLUMN key TYPE TEXT`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = s.pool.Exec(context.Background(), `
ALTER TABLE zestor_kv
  ALTER COLUMN kind TYPE TEXT COLLATE "C",
  ALTER COLUMN key TYPE TEXT COLLATE "C"`)
	})

	migrated := openPageStore(t)
	var coll string
	if err := migrated.pool.QueryRow(ctx, `
SELECT c.collname
  FROM pg_attribute a
  JOIN pg_collation c ON c.oid = a.attcollation
 WHERE a.attrelid = 'zestor_kv'::regclass
   AND a.attname = 'key'`).Scan(&coll); err != nil {
		t.Fatal(err)
	}
	if coll != "C" {
		t.Fatalf("key collation after reopen = %q, want C", coll)
	}
	if _, err := migrated.Set(ctx, "k", "B", "B"); err != nil {
		t.Fatal(err)
	}
	if _, err := migrated.Set(ctx, "k", "a", "a"); err != nil {
		t.Fatal(err)
	}
	got, err := migrated.KeysPage(ctx, "k", nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"B", "a"}) {
		t.Fatalf("KeysPage after migration = %v, want [B a]", got)
	}
}
