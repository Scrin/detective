package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// runLockKey is the advisory lock a `detective run` holds on its database, so one runner writes it at a time.
const runLockKey int64 = 0x0de7ec7140002

// lockTimeout bounds each attempt to take or check the lock: a connection to a host that vanished can otherwise wait
// as long as TCP does.
const lockTimeout = 10 * time.Second

// runLock is the runner's hold on runLockKey. A session's advisory lock lasts as long as its connection, so the hold
// is a connection of its own, outside the pool.
type runLock struct {
	mu   sync.Mutex
	conn *pgx.Conn
}

func (l *runLock) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), lockTimeout)
		defer cancel()
		_ = l.conn.Close(ctx)
		l.conn = nil
	}
}

// Lock takes the runner's lock, or checks that it still holds it, taking it again when its connection was lost. It
// returns "" while this store holds the lock. While another Detective holds it, it returns that one's application
// name for the log, and the caller waits and calls again. An error means the database couldn't be asked.
func (s *Store) Lock(ctx context.Context) (holder string, err error) {
	ctx, end := s.call(ctx, OpLock, "")
	defer end(&err)
	ctx, cancel := context.WithTimeout(ctx, lockTimeout)
	defer cancel()
	s.lock.mu.Lock()
	defer s.lock.mu.Unlock()
	if c := s.lock.conn; c != nil {
		if c.Ping(ctx) == nil {
			return "", nil
		}
		// The connection, and the lock with it, is gone: whoever asks first gets the lock now.
		_ = c.Close(ctx)
		s.lock.conn = nil
	}
	cc := s.conn.Copy()
	if err := s.setPassword(cc); err != nil {
		return "", err
	}
	conn, err := pgx.ConnectConfig(ctx, cc)
	if err != nil {
		return "", fmt.Errorf("store: %w", err)
	}
	var ok bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, runLockKey).Scan(&ok); err != nil {
		_ = conn.Close(ctx)
		return "", fmt.Errorf("store: %w", err)
	}
	if ok {
		s.lock.conn = conn
		return "", nil
	}
	defer func() { _ = conn.Close(ctx) }()
	holder, _ = lockHolder(ctx, conn)
	if holder == "" {
		holder = "another Detective"
	}
	return holder, nil
}

// lockHolder returns the application name of the Detective that holds the runner's lock on conn's database, or ""
// when none does. A bigint advisory lock shows in pg_locks, which lists every database's, as its high half in
// classid and its low half in objid. The holder's name can be hidden from other roles; then it's "a Detective".
func lockHolder(ctx context.Context, conn *pgx.Conn) (string, error) {
	var name *string
	err := conn.QueryRow(ctx, `SELECT a.application_name FROM pg_locks l LEFT JOIN pg_stat_activity a ON a.pid = l.pid
		WHERE l.locktype = 'advisory' AND l.granted AND l.objsubid = 1 AND (l.classid::bigint << 32 | l.objid::bigint) = $1
			AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())`,
		runLockKey).Scan(&name)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", nil
	case err != nil:
		return "", err
	case name == nil || *name == "":
		return "a Detective", nil
	}
	return *name, nil
}
