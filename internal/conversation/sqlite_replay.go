package conversation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
)

// Charge even short scopes for their slice headers and allocation overhead.
const replayRowOverhead = 96

// A checkpoint hides its ancestors' turns, but their scope still applies.
const sqliteReplayPath = `WITH RECURSIVE path(id, previous_id, depth, hidden, has_checkpoint) AS (
	SELECT id, previous_id, 0, 0, checkpoint IS NOT NULL FROM responses WHERE id = ?1
	UNION ALL
	SELECT r.id, r.previous_id, p.depth + 1, p.hidden OR p.has_checkpoint,
		CASE WHEN NOT (p.hidden OR p.has_checkpoint) THEN r.checkpoint IS NOT NULL ELSE 0 END
	FROM path p JOIN responses r ON r.id = p.previous_id WHERE r.conversation_id = ?2
)`

type sqliteReplayRow struct {
	scope, turn, checkpoint []byte
}

func (s *SQLite) Replay(ctx context.Context, access Access, id string) (Replay, error) {
	head, rows, _, err := s.readReplay(ctx, access, id, ReplayCursor{}, false)
	if err != nil {
		return Replay{}, err
	}
	return decodeSQLiteReplay(ctx, head, rows)
}

func (s *SQLite) ReplayPage(ctx context.Context, access Access, id string, after ReplayCursor) (ReplayPage, error) {
	head, rows, next, readErr := s.readReplay(ctx, access, id, after, true)
	if readErr != nil && (!errors.Is(readErr, ErrReplayLimit) || len(rows) == 0) {
		return ReplayPage{}, readErr
	}
	replay, err := decodeSQLiteReplay(ctx, head, rows)
	if err != nil {
		return ReplayPage{}, err
	}
	return ReplayPage{Replay: replay, Next: next}, readErr
}

func decodeSQLiteReplay(ctx context.Context, head Head, rows []sqliteReplayRow) (Replay, error) {
	replay := Replay{Head: head}
	scope := make(map[string]struct{})
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return Replay{}, err
		}
		var domains []string
		if err := json.Unmarshal(row.scope, &domains); err != nil {
			return Replay{}, err
		}
		for _, domain := range domains {
			scope[domain] = struct{}{}
		}
		if row.turn != nil {
			var turn Turn
			if err := json.Unmarshal(row.turn, &turn); err != nil {
				return Replay{}, err
			}
			replay.Turns = append(replay.Turns, turn)
		}
		if row.checkpoint != nil {
			if err := json.Unmarshal(row.checkpoint, &replay.Checkpoint); err != nil {
				return Replay{}, err
			}
		}
	}
	replay.AuthorizationScope = slices.Sorted(maps.Keys(scope))
	return replay, nil
}

func (s *SQLite) readReplay(ctx context.Context, access Access, id string, after ReplayCursor, paged bool) (Head, []sqliteReplayRow, ReplayCursor, error) {
	tx, err := s.readers.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Head{}, nil, ReplayCursor{}, err
	}
	defer tx.Rollback()
	c, err := s.lookup(ctx, tx, access, id, s.opts.Now())
	if err != nil {
		return Head{}, nil, ReplayCursor{}, err
	}
	// Budget BLOB lengths and overhead before selecting payloads, all in
	// the same snapshot. Scopes are read even for rows outside this page.
	const query = sqliteReplayPath + `, scopes AS (
		SELECT sum(?4 + length(r.authorization_scope)) AS bytes,
			max(CASE WHEN NOT p.hidden THEN p.depth END) AS oldest
		FROM path p JOIN responses r ON r.id = p.id
	), visible AS (
		SELECT p.id, sum(length(r.turn) + coalesce(length(r.checkpoint), 0)) OVER (
			ORDER BY p.depth DESC ROWS UNBOUNDED PRECEDING) AS bytes
		FROM path p JOIN responses r ON r.id = p.id
		WHERE NOT p.hidden AND (?5 = 0 OR p.depth < ?5)
	)
	SELECT p.depth, scopes.oldest, r.authorization_scope,
		CASE WHEN v.bytes <= ?3 - scopes.bytes THEN r.turn END,
		CASE WHEN v.bytes <= ?3 - scopes.bytes THEN r.checkpoint END
	FROM scopes, path p JOIN responses r ON r.id = p.id LEFT JOIN visible v ON v.id = p.id
	WHERE scopes.bytes <= ?3 AND (?6 OR coalesce((SELECT max(bytes) FROM visible), 0) <= ?3 - scopes.bytes)
	ORDER BY p.depth DESC`
	rows, err := tx.QueryContext(ctx, query, id, c.ConversationID, s.opts.ReplayMaxBytes, replayRowOverhead, after.before, paged)
	if err != nil {
		return Head{}, nil, ReplayCursor{}, err
	}
	defer rows.Close()
	var encoded []sqliteReplayRow
	last := -1
	var oldest int
	for rows.Next() {
		var depth int
		var row sqliteReplayRow
		if err := rows.Scan(&depth, &oldest, &row.scope, &row.turn, &row.checkpoint); err != nil {
			return Head{}, nil, ReplayCursor{}, err
		}
		if row.turn != nil {
			last = depth
		}
		encoded = append(encoded, row)
	}
	if err := rows.Err(); err != nil {
		return Head{}, nil, ReplayCursor{}, err
	}
	if len(encoded) != 0 && after.before != 0 && oldest != after.oldest {
		return Head{}, nil, ReplayCursor{}, ErrConflict
	}
	if last < 0 {
		// If scope fit but a single turn did not, the caller can still
		// check the lineage's authorization before reporting the limit.
		if len(encoded) != 0 {
			if err := tx.Commit(); err != nil {
				return Head{}, nil, ReplayCursor{}, err
			}
			return c.Head, encoded, ReplayCursor{}, ErrReplayLimit
		}
		return Head{}, nil, ReplayCursor{}, ErrReplayLimit
	}
	var next ReplayCursor
	if last > 0 {
		next = ReplayCursor{before: last, oldest: oldest}
	}
	return c.Head, encoded, next, tx.Commit()
}
