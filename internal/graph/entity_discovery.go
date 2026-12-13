package graph

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Search-only candidates never affect canonical keys or get-by-name selectors.
// Each suggestion is checked against the live scoped entity and alias list.
// Every partition has independent admission, timeout backoff and refresh.
// Evict the least recently requested partition at the resident bound.
type entityNameCache struct {
	mu         sync.Mutex
	partitions map[string]*entityPartition
	generation uint64
}
type entityPartition struct {
	used     uint64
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

func (c *entityNameCache) partition(domain string) *entityPartition {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.partitions == nil {
		c.partitions = make(map[string]*entityPartition)
	}
	p := c.partitions[domain]
	if p == nil {
		if len(c.partitions) >= 4 {
			var oldest string
			var age uint64
			for key, entry := range c.partitions {
				if age == 0 || entry.used < age {
					oldest, age = key, entry.used
				}
			}
			delete(c.partitions, oldest)
			slog.Debug("entity index eviction", "partitions", len(c.partitions))
		}
		p = &entityPartition{}
		c.partitions[domain] = p
	}
	c.generation++
	p.used = c.generation
	return p
}
func (c *entityNameCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.partitions)
}

func (s *Store) entityNameSnapshot(ctx context.Context, domain string) (snapshot *entityNames) {
	c := s.entityNames.partition(domain)
	start := time.Now()
	if v := c.current.Load(); v != nil && time.Now().Before(v.until) {
		slog.DebugContext(ctx, "entity name index reused", "fresh_for", time.Until(v.until), "labels", len(v.labels))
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
	recs, err := s.runRead(ctx, `MATCH (e:Entity {domain:$domain})
 UNWIND [e.name] + coalesce(e.aliases, []) AS label
 RETURN e.id AS id,e.domain AS domain,left(label,257) AS value LIMIT $cap`, map[string]any{"cap": maxLabels + 1, "domain": domain})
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
	v.indexes = indexNames(ctx, len(fields), func(i int) namedFields { return fields[i] }, true, 8<<20)
	if ctx.Err() != nil {
		return nil
	}
	v.until = time.Now().Add(time.Minute)
	c.current.Store(v)
	bytes := 0
	if idx := v.indexes[domain]; idx != nil {
		bytes = idx.estimatedBytes
	}
	slog.DebugContext(ctx, "entity name index", "estimated_matcher_bytes", bytes, "labels", len(v.labels), "build_duration", time.Since(start), "partial", v.indexes == nil)
	return v
}

func (s *Store) expandEntityNames(ctx context.Context, q string, scope Scope, base []EntitySearchRow, limit int) []EntitySearchRow {
	ctx, cancel := context.WithTimeoutCause(ctx, 150*time.Millisecond, errEntityDiscoveryBudget)
	defer cancel()
	words := ProductSearchTokens(FoldProductSearchText(q))
	if len(words) == 0 || len(words) > 32 {
		return base
	}
	domains := scope.Domains
	if scope.All() {
		// The domain directory is bounded. Never scan every entity to enumerate it.
		rows, err := s.runRead(ctx, `MATCH (d:Domain) RETURN d.id AS domain ORDER BY domain LIMIT 64`, nil)
		if err != nil {
			return base
		}
		for _, r := range rows {
			domains = append(domains, getString(r, "domain"))
		}
		for _, r := range base {
			if !slices.Contains(domains, r.Domain) {
				domains = append(domains, r.Domain)
			}
		}
	}
	type choice struct {
		match nameMatch
		label entityLabel
	}
	var candidates []choice
	for _, domain := range domains {
		if ctx.Err() != nil {
			break
		}
		v := s.entityNameSnapshot(ctx, domain)
		if v == nil || v.exact == nil {
			continue
		}
		hits := map[int]nameMatch{}
		for _, i := range v.exact[strings.Join(words, " ")] {
			hits[i] = nameMatch{row: i, rank: 4}
		}
		if idx := v.indexes[domain]; idx != nil {
			remaining := 4096
			idx.match(ctx, words, hits, &remaining)
		}
		for hit := range maps.Values(hits) {
			candidates = append(candidates, choice{hit, v.labels[hit.row]})
		}
	}
	if len(candidates) == 0 {
		return base
	}
	slices.SortFunc(candidates, func(a, b choice) int {
		return cmp.Or(a.match.compare(b.match), cmp.Compare(a.label.id, b.label.id), cmp.Compare(a.label.text, b.label.text))
	})
	lookups := make([]map[string]any, 0, min(len(candidates), 60))
	for _, hit := range candidates[:min(len(candidates), 60)] {
		l := hit.label
		lookups = append(lookups, map[string]any{"id": l.id, "domain": l.domain, "value": l.text, "rank": hit.match.rank})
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
		r.VerifiedName = true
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
