package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zestor-dev/zestor/codec"
	"github.com/zestor-dev/zestor/store"
)

func TestGetAllPageSeeksPrimaryKey(t *testing.T) {
	ctx := context.Background()
	st, err := New[string](ctx, Options{
		DSN:   "file:" + filepath.Join(t.TempDir(), "zestor.db"),
		Codec: &codec.JSON{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := st.(*sqLiteStore[string])

	for _, kind := range []string{"a", "k", "z"} {
		for i := 0; i < 200; i++ {
			if _, err := s.Set(ctx, kind, fmt.Sprintf("k%03d", i), "v"); err != nil {
				t.Fatal(err)
			}
		}
	}

	rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+allPageAfterQuery, "k", "k100", 10)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(detail)
		plan.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	got := plan.String()
	if !strings.Contains(got, "(kind,key)>(?,?)") {
		t.Fatalf("GetAllPage did not seek the primary key:\n%s", got)
	}
	if strings.Contains(got, "SCAN ") {
		t.Fatalf("GetAllPage scanned instead of seeking:\n%s", got)
	}

	page, err := s.GetAllPage(ctx, &store.PageCursor{Kind: "k", Key: "k100"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 2 || page[0].Kind != "k" || page[0].Key != "k101" {
		t.Fatalf("GetAllPage = %+v", page)
	}
}

func TestDumpUndecodableValue(t *testing.T) {
	ctx := context.Background()
	st, err := New[int](ctx, Options{
		DSN:   "file:" + filepath.Join(t.TempDir(), "zestor.db"),
		Codec: &codec.JSON{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := st.(*sqLiteStore[int])
	if _, err := s.db.ExecContext(ctx, `INSERT INTO zestor_kv(kind, key, value) VALUES(?,?,?)`, "k", "bad", []byte{0xff}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := s.Dump(ctx, &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "k/bad") || !strings.Contains(buf.String(), "<undecodable>") {
		t.Errorf("Dump() = %q, want the key and an undecodable marker", buf.String())
	}
}

// busy_timeout is per connection. Setting it once through the *sql.DB reaches
// whichever pooled connection served that call and no other, so every
// connection the pool opens has to be checked.
func TestBusyTimeoutAppliesToEveryConnection(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "zestor.db")

	for _, tc := range []struct{ name, dsn string }{
		{"FileURI", "file:" + path},
		{"FileURIWithQuery", "file:" + path + "?_pragma=foreign_keys(1)"},
		{"PlainPath", path},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := New[int](ctx, Options{
				DSN:         tc.dsn,
				Codec:       &codec.JSON{},
				BusyTimeout: 1234 * time.Millisecond,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer st.Close()
			db := st.(*sqLiteStore[int]).db

			// Hold the connections simultaneously so the pool must open new ones.
			const n = 4
			conns := make([]*sql.Conn, 0, n)
			defer func() {
				for _, c := range conns {
					_ = c.Close()
				}
			}()
			for range n {
				c, err := db.Conn(ctx)
				if err != nil {
					t.Fatalf("Conn: %v", err)
				}
				conns = append(conns, c)
			}
			for i, c := range conns {
				var ms int
				if err := c.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&ms); err != nil {
					t.Fatalf("PRAGMA busy_timeout: %v", err)
				}
				if ms != 1234 {
					t.Errorf("connection %d has busy_timeout=%d, want 1234", i, ms)
				}
			}
		})
	}
}
