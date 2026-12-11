package conversation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	sqlite3 "modernc.org/sqlite/lib"
)

func (s *SQLite) Create(ctx context.Context, conv Conversation, first ResponseRecord) error {
	if first.ID == "" || conv.ID == "" || conv.Access.Domain == "" ||
		first.ConversationID != conv.ID || first.PreviousID != "" || first.Access != conv.Access || first.User != conv.User {
		return ErrConflict
	}
	payload, err := encodeSQLiteRecord(first)
	if err != nil {
		return err
	}
	return s.writePayload(ctx, "", payload.bytes(), func(tx *sql.Tx, admission error) error {
		now := s.opts.Now()
		if err := s.checkFence(ctx, tx, first, now); err != nil {
			return err
		}
		var deleted bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_deletions
			WHERE id = ? AND expires_at > ?)`, conv.ID, now.UnixNano()).Scan(&deleted); err != nil {
			return err
		}
		if deleted {
			return ErrConversationDeleted
		}
		if admission != nil {
			return admission
		}
		revision, err := sqliteRevision(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO conversations (id, caller_source, caller_name, domain,
			user_key, created_at, last_used_at, revision) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			conv.ID, conv.Access.Principal.Source, conv.Access.Principal.Name, conv.Access.Domain, conv.User,
			now.UnixNano(), now.UnixNano(), revision)
		if err != nil {
			return sqliteConflict(err)
		}
		if err := insertSQLiteResponse(ctx, tx, first, payload, now); err != nil {
			return err
		}
		return s.checkCreateAge(first, s.opts.Now())
	})
}

func (s *SQLite) Append(ctx context.Context, rec ResponseRecord) error {
	if rec.ID == "" {
		return ErrConflict
	}
	payload, err := encodeSQLiteRecord(rec)
	if err != nil {
		return err
	}
	return s.writePayload(ctx, rec.ConversationID, payload.bytes(), func(tx *sql.Tx, admission error) error {
		now := s.opts.Now()
		c, err := s.appendTarget(ctx, tx, rec, now)
		if err != nil {
			return err
		}
		if err := s.checkFence(ctx, tx, rec, now); err != nil {
			return err
		}
		if admission != nil {
			return admission
		}
		if err := insertSQLiteResponse(ctx, tx, rec, payload, now); err != nil {
			return err
		}
		revision, err := sqliteRevision(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE conversations SET last_used_at = ?, revision = ? WHERE id = ?",
			now.UnixNano(), revision, c.ConversationID)
		return err
	})
}

func (s *SQLite) appendTarget(ctx context.Context, tx *sql.Tx, rec ResponseRecord, now time.Time) (sqliteConversation, error) {
	var c sqliteConversation
	var deleted bool
	err := tx.QueryRowContext(ctx, `SELECT id, domain, user_key, revision, caller_source, caller_name,
		EXISTS(SELECT 1 FROM conversation_deletions WHERE id = c.id AND expires_at > ?)
		FROM conversations c WHERE id = ? AND last_used_at > ?`, now.UnixNano(), rec.ConversationID,
		now.Add(-s.opts.Retention).UnixNano()).Scan(&c.ConversationID, &c.Domain, &c.User, &c.Revision, &c.Source, &c.Name, &deleted)
	if errors.Is(err, sql.ErrNoRows) || deleted {
		return sqliteConversation{}, ErrConversationDeleted
	}
	if err != nil {
		return sqliteConversation{}, err
	}
	var parentExists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM responses WHERE id = ? AND conversation_id = ?)",
		rec.PreviousID, c.ConversationID).Scan(&parentExists); err != nil {
		return sqliteConversation{}, err
	}
	if !parentExists || rec.Access != c.access() || rec.User != c.User {
		return sqliteConversation{}, ErrNotFound
	}
	return c, nil
}

func (s *SQLite) checkFence(ctx context.Context, tx *sql.Tx, rec ResponseRecord, now time.Time) error {
	if rec.User != "" {
		started := int64(math.MinInt64)
		if !rec.StartedAt.IsZero() {
			started = rec.StartedAt.UnixNano()
		}
		var fenced bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM forget_fences
			WHERE caller_source = ? AND caller_name = ? AND user_key = ? AND forgotten_at >= ? AND expires_at > ?)`,
			rec.Access.Principal.Source, rec.Access.Principal.Name, rec.User, started, now.UnixNano()).Scan(&fenced)
		if err != nil {
			return err
		}
		if fenced {
			return ErrConversationDeleted
		}
	}
	return s.checkCreateAge(rec, now)
}

func (s *SQLite) checkCreateAge(rec ResponseRecord, now time.Time) error {
	if rec.PreviousID == "" && !rec.StartedAt.IsZero() && now.Sub(rec.StartedAt) >= s.opts.CreateWindow {
		return context.DeadlineExceeded
	}
	return nil
}

func insertSQLiteResponse(ctx context.Context, tx *sql.Tx, rec ResponseRecord, payload sqlitePayload, now time.Time) error {
	var deleted bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM response_deletions WHERE id = ? AND expires_at > ?)",
		rec.ID, now.UnixNano()).Scan(&deleted); err != nil {
		return err
	}
	if deleted {
		return ErrConflict
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO responses (id, conversation_id, previous_id, metadata, rendered,
		turn, authorization_scope, checkpoint) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.ConversationID, rec.PreviousID, payload.metadata, payload.rendered, payload.turn, payload.scope, payload.checkpoint)
	return sqliteConflict(err)
}

func sqliteConflict(err error) error {
	switch sqliteErrorCode(err) {
	case sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY, sqlite3.SQLITE_CONSTRAINT_UNIQUE:
		return fmt.Errorf("%w: %w", ErrConflict, err)
	default:
		return err
	}
}

func sqliteRevision(ctx context.Context, tx *sql.Tx) (uint64, error) {
	var revision uint64
	err := tx.QueryRowContext(ctx, "UPDATE revision_counter SET revision = revision + 1 RETURNING revision").Scan(&revision)
	return revision, err
}

func (s *SQLite) CheckWrite(ctx context.Context, rec ResponseRecord) error {
	return s.renewLease(ctx, func(tx *sql.Tx, now time.Time) (string, error) {
		if err := s.checkFence(ctx, tx, rec, now); err != nil || rec.PreviousID == "" {
			return "", err
		}
		c, err := s.appendTarget(ctx, tx, rec, now)
		return c.ConversationID, err
	})
}

func (s *SQLite) Touch(ctx context.Context, access Access, id string) error {
	return s.renewLease(ctx, func(tx *sql.Tx, now time.Time) (string, error) {
		c, err := s.lookup(ctx, tx, access, id, now)
		return c.ConversationID, err
	})
}

func (s *SQLite) renewLease(ctx context.Context, check func(*sql.Tx, time.Time) (string, error)) error {
	var checked bool
	err := sqliteTransaction(ctx, s.writer, func(tx *sql.Tx) error {
		now := s.opts.Now()
		id, err := check(tx, now)
		if err != nil || id == "" {
			return err
		}
		checked = true
		_, err = tx.ExecContext(ctx, "UPDATE conversations SET last_used_at = ? WHERE id = ?", now.UnixNano(), id)
		return err
	})
	// Once access and fences have been verified, disk exhaustion may
	// prevent renewing the lease without preventing an unstored response.
	if checked && errors.Is(sqliteCapacity(err), ErrCapacity) {
		return nil
	}
	return err
}

func (s *SQLite) SaveCheckpoint(ctx context.Context, conversationID, id string, checkpoint Checkpoint) error {
	data, err := json.Marshal(checkpoint)
	if err != nil {
		return err
	}
	return s.writePayload(ctx, conversationID, int64(len(data)), func(tx *sql.Tx, admission error) error {
		var exists bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM responses r
			JOIN conversations c ON c.id = r.conversation_id WHERE r.id = ? AND c.id = ? AND c.last_used_at > ?)`,
			id, conversationID, s.opts.Now().Add(-s.opts.Retention).UnixNano()).Scan(&exists)
		if err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		if admission != nil {
			return admission
		}
		if _, err := tx.ExecContext(ctx, "UPDATE responses SET checkpoint = ? WHERE id = ?", data, id); err != nil {
			return err
		}
		revision, err := sqliteRevision(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE conversations SET revision = ? WHERE id = ?", revision, conversationID)
		return err
	})
}

func (s *SQLite) Delete(ctx context.Context, access Access, id string) error {
	return sqliteTransaction(ctx, s.writer, func(tx *sql.Tx) error {
		now := s.opts.Now()
		var marker Access
		err := tx.QueryRowContext(ctx, `SELECT caller_source, caller_name, domain FROM response_deletions
			WHERE id = ? AND expires_at > ?`, id, now.UnixNano()).
			Scan(&marker.Principal.Source, &marker.Principal.Name, &marker.Domain)
		if err == nil && matches(access, marker) {
			return nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		c, err := s.lookup(ctx, tx, access, id, now)
		if err != nil {
			return err
		}
		_, err = deleteSQLiteConversations(ctx, tx, now, "c.id = ?", c.ConversationID)
		return err
	})
}

func (s *SQLite) DeleteUser(ctx context.Context, principal Principal, user string) error {
	if user == "" {
		return ErrConflict
	}
	return sqliteTransaction(ctx, s.writer, func(tx *sql.Tx) error {
		now := s.opts.Now()
		count, err := deleteSQLiteConversations(ctx, tx, now, "c.user_key = ? AND c.caller_source = ? AND c.caller_name = ?",
			user, principal.Source, principal.Name)
		if err != nil {
			return err
		}
		duration := s.opts.CreateWindow
		if count > 0 {
			duration = deletionRetention
		}
		_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO forget_fences (caller_source, caller_name, user_key, matched,
			forgotten_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`, principal.Source, principal.Name, user, count > 0,
			now.UnixNano(), now.Add(duration).UnixNano())
		return err
	})
}

// deleteSQLiteConversations hard-deletes payloads and keeps only scoped
// response markers and conversation tombstones. Predicates are internal SQL
// fragments and all user-supplied values are bound separately.
func deleteSQLiteConversations(ctx context.Context, tx *sql.Tx, now time.Time, predicate string, args ...any) (int64, error) {
	expires := now.Add(deletionRetention).UnixNano()
	markerArgs := append([]any{expires}, args...)
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO conversation_deletions
		SELECT c.id, ? FROM conversations c WHERE `+predicate, markerArgs...); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO response_deletions
		SELECT r.id, c.caller_source, c.caller_name, c.domain, ? FROM conversations c
		JOIN responses r ON r.conversation_id = c.id WHERE `+predicate, markerArgs...); err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM conversations AS c WHERE "+predicate, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s *SQLite) Expire(ctx context.Context, idleBefore time.Time) (int, error) {
	const batch = 64
	count := 0
	for {
		result, err := s.writer.ExecContext(ctx, `DELETE FROM conversations WHERE id IN (
			SELECT id FROM conversations WHERE last_used_at <= ? ORDER BY last_used_at, id LIMIT ?
		)`, idleBefore.UnixNano(), batch)
		if err != nil {
			return count, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return count, err
		}
		count += int(n)
		if n < batch {
			break
		}
	}
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		return count, err
	}
	defer conn.Close()
	if err := s.expireMarkers(ctx, conn); err != nil {
		return count, err
	}
	// A pinned WAL is reclaimed by the periodic maintenance loop.
	err = sqliteVacuum(ctx, conn)
	if errors.Is(err, errCheckpointBusy) {
		err = nil
	}
	return count, err
}

func (s *SQLite) expireMarkers(ctx context.Context, conn *sql.Conn) error {
	now := s.opts.Now().UnixNano()
	for _, table := range []string{"forget_fences", "response_deletions", "conversation_deletions"} {
		if _, err := conn.ExecContext(ctx, "DELETE FROM "+table+" WHERE expires_at <= ?", now); err != nil {
			return err
		}
	}
	return nil
}
