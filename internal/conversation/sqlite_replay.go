package conversation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
)

var errSQLiteReplayLimit = errors.New("conversation replay exceeds the SQLite read budget")

type sqliteReplayRow struct {
	scope, turn, checkpoint []byte
}

func (s *SQLite) Replay(ctx context.Context, access Access, id string) (Replay, error) {
	head, rows, err := s.readReplay(ctx, access, id)
	if err != nil {
		return Replay{}, err
	}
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
	slices.Reverse(replay.Turns)
	replay.AuthorizationScope = slices.Sorted(maps.Keys(scope))
	return replay, nil
}

func (s *SQLite) readReplay(ctx context.Context, access Access, id string) (Head, []sqliteReplayRow, error) {
	tx, err := s.readers.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Head{}, nil, err
	}
	defer tx.Rollback()
	c, err := s.lookup(ctx, tx, access, id, s.opts.Now())
	if err != nil {
		return Head{}, nil, err
	}
	// Count BLOB lengths in the same snapshot before selecting payloads.
	// SQLite can get a BLOB's length or null status without loading it.
	// A checkpoint hides its ancestors' turns, but their scope still applies.
	const query = `WITH RECURSIVE path(id, previous_id, depth, hidden, has_checkpoint) AS (
		SELECT id, previous_id, 0, 0, checkpoint IS NOT NULL FROM responses WHERE id = ?1
		UNION ALL
		SELECT r.id, r.previous_id, p.depth + 1, p.hidden OR p.has_checkpoint,
			CASE WHEN NOT (p.hidden OR p.has_checkpoint) THEN r.checkpoint IS NOT NULL ELSE 0 END
		FROM path p JOIN responses r ON r.id = p.previous_id WHERE r.conversation_id = ?2
	), budget AS (
		SELECT sum(?4 + length(r.authorization_scope) + CASE WHEN p.hidden THEN 0
			ELSE length(r.turn) + coalesce(length(r.checkpoint), 0) END) AS bytes
		FROM path p JOIN responses r ON r.id = p.id
	)
	SELECT r.authorization_scope, CASE WHEN NOT p.hidden THEN r.turn END,
		CASE WHEN NOT p.hidden THEN r.checkpoint END
	FROM budget, path p JOIN responses r ON r.id = p.id
	WHERE budget.bytes <= ?3 ORDER BY p.depth`
	// Charge even short scopes for their slice headers and allocation overhead.
	const rowOverhead = 96
	rows, err := tx.QueryContext(ctx, query, id, c.ConversationID, s.opts.ReplayMaxBytes, rowOverhead)
	if err != nil {
		return Head{}, nil, err
	}
	defer rows.Close()
	var encoded []sqliteReplayRow
	for rows.Next() {
		var row sqliteReplayRow
		if err := rows.Scan(&row.scope, &row.turn, &row.checkpoint); err != nil {
			return Head{}, nil, err
		}
		encoded = append(encoded, row)
	}
	if err := rows.Err(); err != nil {
		return Head{}, nil, err
	}
	if len(encoded) == 0 {
		return Head{}, nil, errSQLiteReplayLimit
	}
	return c.Head, encoded, tx.Commit()
}
