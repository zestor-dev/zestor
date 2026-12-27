package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/internal/txn"
)

var _ store.Updater[struct{}] = (*sqLiteStore[struct{}])(nil)

// txBackend serves the reads of one Update from its SQL transaction.
type txBackend[T any] struct {
	ctx context.Context
	s   *sqLiteStore[T]
	tx  *sql.Tx
}

func (b txBackend[T]) Get(kind, key string) (e txn.Entry[T], ok bool, err error) {
	err = b.tx.QueryRowContext(b.ctx, getQuery, kind, key).Scan(&e.Raw)
	if errors.Is(err, sql.ErrNoRows) {
		return e, false, nil
	}
	if err != nil {
		return e, false, err
	}
	return e, true, unmarshalAs(b.s.codec, e.Raw, &e.Value)
}

func (b txBackend[T]) List(kind string) (map[string]txn.Entry[T], error) {
	rows, err := b.tx.QueryContext(b.ctx, listQuery, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]txn.Entry[T]{}
	for rows.Next() {
		var k string
		var e txn.Entry[T]
		if err := rows.Scan(&k, &e.Raw); err != nil {
			return nil, err
		}
		if err := unmarshalAs(b.s.codec, e.Raw, &e.Value); err != nil {
			return nil, err
		}
		out[k] = e
	}
	return out, rows.Err()
}

func (b txBackend[T]) Prepare(kind string, v T) (txn.Entry[T], error) {
	if err := b.s.validate(kind, v); err != nil {
		return txn.Entry[T]{}, err
	}
	raw, err := b.s.codec.Marshal(v)
	return txn.Entry[T]{Value: v, Raw: raw}, err
}

func (b txBackend[T]) Same(prev, next txn.Entry[T]) (bool, error) {
	return b.s.unchanged(prev.Raw, next.Raw, next.Value)
}

// Update implements store.Updater.
func (s *sqLiteStore[T]) Update(ctx context.Context, fn func(tx store.Tx[T]) error) error {
	if err := s.guard(ctx); err != nil {
		return err
	}
	defer s.done()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	stx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = stx.Rollback() }()
	tx := txn.New[T](txBackend[T]{ctx, s, stx})
	defer tx.End()
	if err := fn(tx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	changes, err := tx.Changes()
	if err != nil {
		return err
	}
	up, err := stx.PrepareContext(ctx, upsertQuery)
	if err != nil {
		return err
	}
	defer up.Close()
	for _, c := range changes {
		if c.Type == store.EventTypeDelete {
			_, err = stx.ExecContext(ctx, deleteQuery, c.Kind, c.Key)
		} else {
			_, err = up.ExecContext(ctx, c.Kind, c.Key, c.Entry.Raw)
		}
		if err != nil {
			return err
		}
	}
	// If another process committed since fn's first read, SQLite fails the first
	// write above with SQLITE_BUSY, so a decision made on old data is not stored.
	if err := stx.Commit(); err != nil {
		return err
	}
	txn.Events(changes, s.hub.Publish)
	return nil
}
