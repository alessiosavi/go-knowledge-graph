package conversation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

const (
	sqliteMaintenanceInterval = time.Minute
	sqliteMaintenanceRetry    = 5 * time.Second
	sqliteVacuumPages         = 1024
	sqliteReclaimPasses       = 8
)

var errCheckpointBusy = errors.New("conversation WAL checkpoint blocked by another connection")

// PhysicalBytes accounts for both files that can contain database pages. The
// shared-memory index is recreated by SQLite and is outside this limit.
func (s *SQLite) PhysicalBytes() (int64, error) {
	db, err := os.Stat(s.opts.Path)
	if err != nil {
		return 0, err
	}
	wal, err := stateFileSize(s.opts.Path + "-wal")
	return db.Size() + wal, err
}

func stateFileSize(path string) (int64, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func (s *SQLite) writePayload(ctx context.Context, run func(*sql.Tx) error) error {
	return sqliteCapacity(sqliteTransaction(ctx, s.writer, run))
}

func (s *SQLite) admit(size int64) error {
	if size >= s.opts.MaxBytes {
		return ErrCapacity
	}
	if s.opts.MinFreeBytes > 0 {
		free, err := s.opts.FreeBytes(filepath.Dir(s.opts.Path))
		if err != nil {
			return fmt.Errorf("measure conversation disk headroom: %w", err)
		}
		if free < s.opts.MinFreeBytes {
			return ErrCapacity
		}
	}
	physical, err := s.PhysicalBytes()
	if err != nil || physical < s.opts.MaxBytes {
		return err
	}
	return ErrCapacity
}

func sqliteCheckpoint(ctx context.Context, conn *sql.Conn) error {
	var busy, frames, checkpointed int
	err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &checkpointed)
	if err == nil && busy != 0 {
		return errCheckpointBusy
	}
	return err
}

func vacuumSQLitePages(ctx context.Context, conn *sql.Conn) error {
	query := fmt.Sprintf("PRAGMA incremental_vacuum(%d)", sqliteVacuumPages)
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		// SQLite yields a row for each reclaimed page. Step to completion
		// before checkpointing the resulting page moves.
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return sqliteCheckpoint(ctx, conn)
}

func (s *SQLite) reclaim(ctx context.Context, conn *sql.Conn) (bool, error) {
	// If another connection pins the WAL, deleting additional records
	// would grow the WAL without relieving physical pressure.
	if err := sqliteCheckpoint(ctx, conn); err != nil {
		return false, err
	}
	for i := 0; i < sqliteReclaimPasses; i++ {
		physical, err := s.PhysicalBytes()
		if err != nil {
			return false, err
		}
		var freePages int
		if err := conn.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&freePages); err != nil {
			return false, err
		}
		switch {
		case freePages > 0:
			if err := vacuumSQLitePages(ctx, conn); err != nil {
				return false, err
			}
			if physical < s.opts.MaxBytes {
				return true, nil
			}
		case physical < s.opts.MaxBytes:
			return true, nil
		default:
			var evicted string
			err := sqliteTransaction(ctx, conn, func(tx *sql.Tx) error {
				return tx.QueryRowContext(ctx, `DELETE FROM conversations WHERE id = (
					SELECT id FROM conversations ORDER BY last_used_at, id LIMIT 1
				) RETURNING id`).Scan(&evicted)
			})
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			s.notifyMaintenanceDelete(evicted)
			if err := sqliteCheckpoint(ctx, conn); err != nil {
				return false, err
			}
		}
	}
	physical, err := s.PhysicalBytes()
	return physical < s.opts.MaxBytes, err
}

// RunMaintenance periodically truncates the WAL and reclaims pages. A pinned
// WAL or a partially reclaimed store gets a shorter retry. The caller cancels
// and joins this loop before closing the store.
func (s *SQLite) RunMaintenance(ctx context.Context) {
	timer := time.NewTimer(sqliteMaintenanceInterval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		pass, cancel := context.WithTimeout(ctx, 3*time.Second)
		ok, err := s.maintain(pass)
		cancel()
		if err != nil && !errors.Is(err, errCheckpointBusy) && ctx.Err() == nil {
			slog.WarnContext(ctx, "agent: SQLite conversation maintenance failed", "err", err)
		}
		if err != nil || !ok {
			timer.Reset(sqliteMaintenanceRetry)
		} else {
			timer.Reset(sqliteMaintenanceInterval)
		}
	}
}

func (s *SQLite) maintain(ctx context.Context) (bool, error) {
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if err := s.expireMarkers(ctx, conn); err != nil {
		return false, err
	}
	return s.reclaim(ctx, conn)
}

func (s *SQLite) onMaintenanceDelete(invalidate func(string)) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	s.cacheInvalidators = append(s.cacheInvalidators, invalidate)
}

func (s *SQLite) notifyMaintenanceDelete(conversationID string) {
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	for _, invalidate := range s.cacheInvalidators {
		invalidate(conversationID)
	}
}
