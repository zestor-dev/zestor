package sqlite

import (
	"context"
	"database/sql"
)

// writeTx is a transaction that only its owner ends.
//
// database/sql rolls a transaction back when the context given to BeginTx ends,
// from a goroutine nobody can wait for. The write that was running could then
// fail with "transaction has already been committed or rolled back", not the
// context's error. And writeMu could be released with the file still locked, so
// that an unrelated write that came next failed with SQLITE_BUSY.
type writeTx struct {
	*sql.Tx
	conn   *sql.Conn
	cancel context.CancelFunc
}

// begin starts a write transaction. ctx can end the wait for the lock on the
// file, and any statement that is given it, but not the transaction. The caller
// holds writeMu, and calls end before releasing it.
func (s *sqLiteStore[T]) begin(ctx context.Context) (*writeTx, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	txCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, cancel)
	tx, err := conn.BeginTx(txCtx, nil)
	t := &writeTx{Tx: tx, conn: conn, cancel: cancel}
	if !stop() {
		err = ctx.Err()
	}
	if err != nil {
		t.end()
		return nil, err
	}
	return t, nil
}

// commit fails with ctx's error if ctx has ended.
func (t *writeTx) commit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return t.Commit()
}

// end rolls back unless commit succeeded. When it returns, the file is not
// locked by t: closing conn waits for a rollback that is already running.
func (t *writeTx) end() {
	if t.Tx != nil {
		_ = t.Rollback()
	}
	t.cancel()
	_ = t.conn.Close()
}
