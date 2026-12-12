package graph

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Search-only candidates never affect canonical keys or get-by-name selectors.
// Each suggestion is checked against the live scoped entity and alias list.
type entityNameCache struct {
	current  atomic.Pointer[entityNames]
	building sync.Mutex
}
type entityLabel struct{ id, domain, text string }
type entityNames struct {
	until   time.Time
	labels  []entityLabel
	exact   map[string][]int
	indexes map[string]*nameIndex
}

var errEntityDiscoveryBudget = errors.New("entity discovery time budget exhausted")

func (s *Store) entityNameSnapshot(ctx context.Context) (snapshot *entityNames) {
	c := &s.entityNames
	if v := c.current.Load(); v != nil && time.Now().Before(v.until) {
		return v
	}
	if !c.building.TryLock() {
		return nil
	}
	defer c.building.Unlock()
	if v := c.current.Load(); v != nil && time.Now().Before(v.until) {
		return v
	}
	// A slow index build should back off just like a store failure. A
	// shorter caller deadline or disconnect must not affect other callers.
	defer func() {
		if snapshot == nil && (ctx.Err() == nil || errors.Is(context.Cause(ctx), errEntityDiscoveryBudget)) {
			c.current.Store(&entityNames{until: time.Now().Add(30 * time.Second)})
		}
	}()
	if ctx.Err() != nil {
		return nil
	}
	const maxLabels = 16000
	recs, err := s.runRead(ctx, `MATCH (e:Entity)
 UNWIND [e.name] + coalesce(e.aliases, []) AS label
 RETURN e.id AS id,e.domain AS domain,left(label,257) AS value LIMIT $cap`, map[string]any{"cap": maxLabels + 1})
	if err != nil || len(recs) > maxLabels {
		return nil
	}
	v := &entityNames{exact: make(map[string][]int)}
	fields := make([]namedFields, 0, len(recs))
	for _, r := range recs {
		if ctx.Err() != nil {
			return nil
		}
		l := entityLabel{getString(r, "id"), getString(r, "domain"), getString(r, "value")}
		if l.id == "" || len(l.text) > 256 {
			continue
		}
		words := ProductSearchTokens(FoldProductSearchText(l.text))
		if len(words) == 0 {
			continue
		}
		key := strings.Join(words, " ")
		v.exact[key] = append(v.exact[key], len(fields))
		fields = append(fields, namedFields{domain: l.domain, primary: words})
		v.labels = append(v.labels, l)
	}
	v.indexes = indexNames(ctx, len(fields), func(i int) namedFields { return fields[i] }, s.vocabulary, 24<<20)
	if ctx.Err() != nil {
		return nil
	}
	v.until = time.Now().Add(time.Minute)
	c.current.Store(v)
	return v
}

func (s *Store) expandEntityNames(ctx context.Context, q string, scope Scope, base []EntitySearchRow, limit int) []EntitySearchRow {
	ctx, cancel := context.WithTimeoutCause(ctx, 150*time.Millisecond, errEntityDiscoveryBudget)
	defer cancel()
	words := ProductSearchTokens(FoldProductSearchText(q))
	if len(words) == 0 || len(words) > 32 {
		return base
	}
	v := s.entityNameSnapshot(ctx)
	if v == nil || v.exact == nil {
		return base
	}
	hits := map[int]nameMatch{}
	for _, i := range v.exact[strings.Join(words, " ")] {
		if scope.Contains(v.labels[i].domain) {
			hits[i] = nameMatch{row: i, rank: 4}
		}
	}
	domains := scope.Domains
	if scope.All() {
		domains = slices.Sorted(maps.Keys(v.indexes))
	}
	remaining := 4096
	for _, domain := range domains {
		if idx := v.indexes[domain]; idx != nil && !idx.match(ctx, words, hits, &remaining) {
			return base
		}
	}
	if len(hits) == 0 {
		return base
	}
	candidates := slices.Collect(maps.Values(hits))
	slices.SortFunc(candidates, func(a, b nameMatch) int {
		return cmp.Or(a.compare(b), cmp.Compare(v.labels[a.row].id, v.labels[b.row].id), cmp.Compare(a.row, b.row))
	})
	lookups := make([]map[string]any, 0, min(len(candidates), 60))
	for _, hit := range candidates[:min(len(candidates), 60)] {
		l := v.labels[hit.row]
		lookups = append(lookups, map[string]any{"id": l.id, "domain": l.domain, "value": l.text, "rank": hit.rank})
	}
	recs, err := s.runRead(ctx, `UNWIND $labels AS l
 MATCH (e:Entity {id:l.id})
 WHERE e.domain=l.domain AND (e.name=l.value OR l.value IN coalesce(e.aliases, []))
 RETURN e.id AS id,e.domain AS domain,e.name AS name,e.type AS type,
 coalesce(e.mention_count,0) AS mention_count,l.rank AS tier
 ORDER BY tier DESC,mention_count DESC,id`, map[string]any{"labels": lookups})
	if err != nil || ctx.Err() != nil {
		return base
	}
	out := make([]EntitySearchRow, 0, len(base)+len(recs))
	seen := map[string]bool{}
	add := func(row EntitySearchRow) {
		if scope.Contains(row.Domain) && !seen[row.ID] && len(out) < limit {
			out = append(out, row)
			seen[row.ID] = true
		}
	}
	for _, row := range base {
		if strings.EqualFold(row.Name, strings.TrimSpace(q)) {
			add(row)
		}
	}
	split := 0
	for split < len(recs) && getInt(recs[split], "tier") == 4 {
		split++
	}
	live := entitySearchRows(recs)
	for _, r := range live[:split] {
		add(r)
	}
	if len(base) > 0 {
		add(base[0])
	}
	for _, r := range live[split:] {
		add(r)
	}
	for _, r := range base {
		add(r)
	}
	return out
}
