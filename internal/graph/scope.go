package graph

import (
	"context"
	"fmt"
	"slices"
)

// Scope selects a requested root and its sorted set of domains. The zero
// value selects all domains and has a nil Domains slice.
type Scope struct {
	Root    string
	Domains []string
}

// All reports whether the scope selects all domains.
func (s Scope) All() bool { return s.Root == "" }

// Contains reports whether slug is in the scope.
func (s Scope) Contains(slug string) bool { return s.All() || slices.Contains(s.Domains, slug) }

// Exact selects just slug, or all domains when slug is empty.
func Exact(slug string) Scope {
	if slug == "" {
		return Scope{}
	}
	return Scope{Root: slug, Domains: []string{slug}}
}

// ResolveScope includes the requested slug and its immediate children.
// Callers validate slug. An unknown slug still selects itself.
func (s *Store) ResolveScope(ctx context.Context, slug string) (Scope, error) {
	scope := Exact(slug)
	if scope.All() {
		return scope, nil
	}
	rows, err := s.runRead(ctx, `
MATCH (:Domain {id:$root})<-[:PART_OF]-(child:Domain)
WHERE child.id <> $root
RETURN DISTINCT child.id AS id`, map[string]any{"root": slug})
	if err != nil {
		return Scope{}, fmt.Errorf("graph: resolve scope: %w", err)
	}
	for _, row := range rows {
		scope.Domains = append(scope.Domains, getString(row, "id"))
	}
	slices.Sort(scope.Domains)
	return scope, nil
}
