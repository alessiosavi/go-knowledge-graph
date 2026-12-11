package graph

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

const deprecatedRouteMetaPrefix = "agent_deprecated_route:"

// DeprecatedRouteUsage summarizes recorded calls to a deprecated route.
type DeprecatedRouteUsage struct {
	LastCallAt time.Time `json:"last_call_at"`
	Count      int64     `json:"count"`
}

// AddDeprecatedRouteCalls adds a batch to the durable route counter.
func (s *Store) AddDeprecatedRouteCalls(ctx context.Context, route string, batch DeprecatedRouteUsage) error {
	return s.runWrite(ctx, `
MERGE (m:GkgMeta {id:$id})
SET m.count = coalesce(m.count, 0) + $count,
    m.last_call_at = CASE WHEN m.last_call_at > $at THEN m.last_call_at ELSE $at END`,
		map[string]any{"id": deprecatedRouteMetaPrefix + route, "count": batch.Count, "at": batch.LastCallAt.UnixMilli()})
}

// DeprecatedRoutes reads the persisted counters for the requested routes.
func (s *Store) DeprecatedRoutes(ctx context.Context, routes []string) (map[string]DeprecatedRouteUsage, error) {
	ids := make([]string, 0, len(routes))
	for _, route := range routes {
		ids = append(ids, deprecatedRouteMetaPrefix+route)
	}
	rows, err := s.runRead(ctx, `
UNWIND $ids AS id
MATCH (m:GkgMeta {id:id})
RETURN m.id AS id, m.count AS count, m.last_call_at AS last_call_at`, map[string]any{"ids": ids})
	if err != nil {
		return nil, err
	}
	usage := make(map[string]DeprecatedRouteUsage, len(rows))
	for _, row := range rows {
		at, noTime, atErr := neo4j.GetRecordValue[int64](row, "last_call_at")
		count, noCount, countErr := neo4j.GetRecordValue[int64](row, "count")
		if err := errors.Join(atErr, countErr); err != nil {
			return nil, fmt.Errorf("read deprecated route counter: %w", err)
		}
		if !noTime && !noCount {
			route := strings.TrimPrefix(getString(row, "id"), deprecatedRouteMetaPrefix)
			usage[route] = DeprecatedRouteUsage{LastCallAt: time.UnixMilli(at).UTC(), Count: count}
		}
	}
	return usage, nil
}
