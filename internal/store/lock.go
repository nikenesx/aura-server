package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// workerLockSQL names the advisory lock that makes one worker process the queue.
const workerLockSQL = `hashtext('aura-worker')`

// WorkerLock is the session-level advisory lock of the worker. It sits on a
// connection taken out of the pool for as long as the lock is held.
type WorkerLock struct {
	conn *pgxpool.Conn
}

// AcquireWorkerLock tries to become the one worker. During a deploy two API
// processes can overlap for a moment; only the one holding this lock may take
// jobs. ok is false when another process holds it.
func (s *DB) AcquireWorkerLock(ctx context.Context) (lock *WorkerLock, ok bool, err error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, false, err
	}
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(`+workerLockSQL+`)`).Scan(&ok); err != nil || !ok {
		conn.Release()
		return nil, false, err
	}
	return &WorkerLock{conn: conn}, true, nil
}

// Alive checks that the lock's connection still works. A lost connection means
// the lock is gone too, and another process may already be the worker.
func (l *WorkerLock) Alive(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var held bool
	err := l.conn.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND pid = pg_backend_pid() AND granted)`).Scan(&held)
	return err == nil && held
}

// Release gives the lock up. The connection is closed rather than returned to
// the pool if unlocking fails, so a lock can never leak into the pool.
func (l *WorkerLock) Release() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var unlocked bool
	if err := l.conn.QueryRow(ctx, `SELECT pg_advisory_unlock(`+workerLockSQL+`)`).Scan(&unlocked); err != nil || !unlocked {
		_ = l.conn.Conn().Close(ctx)
	}
	l.conn.Release()
}
