package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/zestor-dev/zestor/store"
	"github.com/zestor-dev/zestor/store/internal/txn"
)

var _ store.Updater[struct{}] = (*storePG[struct{}])(nil)

// txBackend serves the reads of one Update from its SQL transaction.
type txBackend[T any] struct {
	ctx context.Context
	s   *storePG[T]
	tx  pgx.Tx
}

func (b txBackend[T]) Get(kind, key string) (e txn.Entry[T], ok bool, err error) {
	err = b.tx.QueryRow(b.ctx, `SELECT value FROM zestor_kv WHERE ns_id=$1 AND kind=$2 AND key=$3`,
		b.s.ns, kind, key).Scan(&e.Raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return e, false, nil
	}
	if err != nil {
		return e, false, err
	}
	return e, true, unmarshalAs(b.s.codec, e.Raw, &e.Value)
}

func (b txBackend[T]) List(kind string) (map[string]txn.Entry[T], error) {
	rows, err := b.tx.Query(b.ctx, `SELECT key, value FROM zestor_kv WHERE ns_id=$1 AND kind=$2`, b.s.ns, kind)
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

// Update implements store.Updater. The namespace lock is held while fn runs, so
// no other process can write between fn's reads and the commit. Watchers are
// served from the outbox, in the order the rows are inserted here.
func (s *storePG[T]) Update(ctx context.Context, fn func(tx store.Tx[T]) error) error {
	ctx, cancel, err := s.guard(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	ptx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = ptx.Rollback(ctx) }()
	if err := s.lockOutbox(ctx, ptx); err != nil {
		return err
	}
	tx := txn.New[T](txBackend[T]{ctx, s, ptx})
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
	if len(changes) > 0 {
		batch := &pgx.Batch{}
		for _, c := range changes {
			if c.Type == store.EventTypeDelete {
				batch.Queue(deleteStmt, s.ns, c.Kind, c.Key, string(store.EventTypeDelete))
			} else {
				batch.Queue(setManyForceStmt, s.ns, c.Kind, c.Key, c.Entry.Raw)
			}
		}
		if err := ptx.SendBatch(ctx, batch).Close(); err != nil {
			return err
		}
	}
	return ptx.Commit(ctx)
}
