package graph

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/alessiosavi/go-knowledge-graph/internal/argerr"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

const nameCandidateLimit = 100

// EntityByName returns the highest ranked candidate in the first matching tier.
func (s *Store) EntityByName(ctx context.Context, name string) (EntityRef, error) {
	candidates, err := s.EntityCandidatesByName(ctx, name, Scope{})
	if err != nil {
		return EntityRef{}, err
	}
	if len(candidates) == 0 {
		return EntityRef{}, fmt.Errorf("graph: entity %q: %w", name, ErrNotFound)
	}
	return candidates[0].EntityRef, nil
}

// EntityCandidatesByName returns one hit per domain. Exact matches use the
// v4 name_key index (including document-scoped entities) or the legacy
// display-name scan. Each member of a scoped lookup falls back to its own
// verified advisory folds on an exact miss. An unscoped lookup keeps the
// graph-wide exact tier ahead of any fold hits.
func (s *Store) EntityCandidatesByName(ctx context.Context, name string, scope Scope) ([]EntityCandidate, error) {
	members := scope.Domains
	if scope.All() {
		members = []string{""}
	} else if !ValidDomain(scope.Root) {
		return nil, argerr.Errorf("graph: invalid domain slug %q", scope.Root)
	}
	rankUnion := len(members) > 1
	key, displayName := EntityKey(name), DisplayName(name)
	var candidates []EntityCandidate
	err := s.runReadTx(ctx, func(tx neo4j.ManagedTransaction) error {
		version, err := decodeExtractionSchemaVersion(txRows(ctx, tx, extractionSchemaVersionQuery,
			map[string]any{"id": extractionSchemaMetaID}))
		if err != nil {
			return err
		}
		readFolds := sync.OnceValues(func() (*FoldRecord, error) {
			return txReadFoldRecord(ctx, tx)
		})
		type rankedCandidate struct {
			EntityCandidate
			mentions int
		}
		var ranked []rankedCandidate
		for _, slug := range members {
			exact, err := exactNameCandidatesTx(ctx, tx, name, key, slug, version, rankUnion)
			if err != nil {
				return err
			}
			if len(exact) > 0 {
				for _, row := range exact {
					ranked = append(ranked, rankedCandidate{
						EntityCandidate: EntityCandidate{EntityRef: entityRefFromRecord(row), Match: EntityMatchExact},
						mentions:        getInt(row, "mention_count"),
					})
				}
				continue
			}
			record, err := readFolds()
			if err != nil {
				return err
			}
			if record == nil || record.Version != FoldKeyVersion {
				continue
			}
			hits, err := foldCandidatesTx(ctx, tx, nameQueryFolds(record, key, displayName, slug), record)
			if err != nil {
				return err
			}
			for _, hit := range canonicalNameCandidates(hits) {
				ranked = append(ranked, rankedCandidate{
					EntityCandidate: EntityCandidate{EntityRef: hit.EntityRef, Match: EntityMatchFold},
					mentions:        hit.MentionCount,
				})
			}
		}
		if rankUnion {
			slices.SortFunc(ranked, func(a, b rankedCandidate) int {
				if order := cmp.Compare(b.mentions, a.mentions); order != 0 {
					return order
				}
				return cmp.Compare(a.ID, b.ID)
			})
		}
		candidates = make([]EntityCandidate, len(ranked))
		for i, hit := range ranked {
			candidates[i] = hit.EntityCandidate
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("graph: entity candidates by name: %w", err)
	}
	return candidates, nil
}

func exactNameCandidatesTx(ctx context.Context, tx neo4j.ManagedTransaction, name, key, slug string, version int, includeMentionCount bool) ([]*neo4j.Record, error) {
	where := "toLower(trim(e.name)) = toLower(trim($name))"
	if version >= SchemaVersionV4 {
		where = "e.name_key = $k"
	}
	if slug != "" {
		where += " AND e.domain = $domain"
	}
	projection := entityRefProjection
	if includeMentionCount {
		projection += ", coalesce(e.mention_count,0) AS mention_count"
	}
	return txRows(ctx, tx, `MATCH (e:Entity) WHERE `+where+`
 WITH e ORDER BY coalesce(e.mention_count,0) DESC, e.id ASC
 WITH coalesce(e.domain,'') AS dom, collect(e)[0] AS e
 RETURN `+projection+`
 ORDER BY coalesce(e.mention_count,0) DESC,e.id ASC
 LIMIT $limit`, map[string]any{"name": name, "k": key, "domain": slug, "limit": nameCandidateLimit})
}

func nameQueryFolds(record *FoldRecord, key, displayName, slug string) []string {
	var folds []string
	for _, scope := range record.Scopes {
		if slug != "" && scope != "@"+slug {
			continue
		}
		qualified := key
		if scope != "" {
			qualified = scope + ":" + key
		}
		if fold := FoldKeyFor(qualified, displayName, record.Exceptions); fold != nil {
			folds = append(folds, *fold)
		}
	}
	return folds
}

func canonicalNameCandidates(hits []foldCandidate) []foldCandidate {
	byDomain := make(map[string][]foldCandidate)
	for _, hit := range hits {
		byDomain[hit.Domain] = append(byDomain[hit.Domain], hit)
	}
	winners := make([]foldCandidate, 0, len(byDomain))
	for _, group := range byDomain {
		winner, _ := chooseCanonical(group)
		winners = append(winners, winner)
	}
	slices.SortFunc(winners, compareCanonical)
	return winners[:min(len(winners), nameCandidateLimit)]
}
