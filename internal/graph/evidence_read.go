package graph

import (
	"context"
	"slices"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

func (s *Store) EvidenceMode() string { return s.evidenceMode }

// Both endpoints, the passage and its owning done document must be in the
// same eligible domain. No inferred URL links or candidate facts are read.
func (s *Store) SearchEvidence(ctx context.Context, r EvidenceRequest) ([]EvidenceEdge, error) {
	if len(r.Entities)+len(r.Passages) == 0 || r.Limit < 1 || r.Hops < 1 {
		return nil, nil
	}
	r.Limit = min(200, r.Limit)
	r.Hops = min(2, r.Hops)
	frontier := slices.Clone(r.Entities[:min(3, len(r.Entities))])
	params := map[string]any{"all": r.Scope.All(), "domains": r.Scope.Domains, "passages": r.Passages[:min(5, len(r.Passages))],
		"confirmed_only": s.confirmFacts, "include": false}
	eligible := " AND d.status='done' AND c.doc_id=d.id AND c.domain=d.domain AND ($all OR d.domain IN $domains)"
	for _, filter := range r.Window.dateFilters("d", params) {
		eligible += " AND " + filter
	}
	sourceDates := ""
	for _, filter := range r.Window.dateFilters("sourceDoc", params) {
		sourceDates += " AND " + filter
	}
	var edges []EvidenceEdge
	evidenceSeen := map[[4]string]bool{}
	var codes *ProductMentionIndex
	if len(r.Entities) == 0 && len(r.Passages) > 0 {
		codes, _ = s.LoadProductMentionIndex(ctx)
	}
	err := s.runReadTx(ctx, func(tx neo4j.ManagedTransaction) error {
		// Source IDs can cross a snapshot boundary. Recheck publication,
		// ownership, date and domain before deriving any additional anchors.
		var productSeeds []map[string]any
		if len(frontier) == 0 && len(r.Passages) > 0 {
			rows, err := txRows(ctx, tx, `UNWIND $passages AS seed
 MATCH (d:Document)-[:HAS_CHUNK]->(c:Chunk {id:seed})
 WHERE true`+eligible+`
 OPTIONAL MATCH (c)-[:MENTIONS]->(e:Entity)
 WHERE e.domain=c.domain
 RETURN c.id AS id,c.domain AS domain,c.text AS text,e.id AS entity
 ORDER BY id,entity LIMIT 15`, params)
			if err != nil {
				return err
			}
			visited := map[string]bool{}
			for _, row := range rows {
				if id := getString(row, "entity"); id != "" && len(frontier) < 3 && !slices.Contains(frontier, id) {
					frontier = append(frontier, id)
				}
				passage := getString(row, "id")
				if codes == nil || visited[passage] {
					continue
				}
				visited[passage] = true
				for _, m := range codes.Match(getString(row, "text")) {
					if len(productSeeds) >= 3 {
						break
					}
					if m.Product.Domain == getString(row, "domain") {
						productSeeds = append(productSeeds, map[string]any{"product": m.Product.ID, "domain": m.Product.Domain, "passage": passage})
					}
				}
			}
		}
		seen := map[string]bool{}
		for _, id := range frontier {
			seen[id] = true
		}
		for hop := 1; hop <= r.Hops && (len(frontier) > 0 || hop == 1 && len(productSeeds) > 0); hop++ {
			params["ids"] = frontier
			var next []string
			read := func(pattern, projection string, budget int, expand bool) error {
				budget = min(budget, r.Limit-len(edges))
				if budget <= 0 {
					return nil
				}
				params["budget"] = budget
				records, err := txRows(ctx, tx, pattern+eligible+`
 RETURN `+projection+`,c.id AS id,c.doc_id AS doc_id,c.domain AS domain,
 c.text AS text,d.title AS title,`+documentDateColumns("d")+`
 ORDER BY confirmed DESC,source,target,id,relation LIMIT $budget`, params)
				if err != nil {
					return err
				}
				for _, row := range records {
					edge := EvidenceEdge{From: getString(row, "source"), To: getString(row, "target"), Type: getString(row, "relation"), Passage: chunkSearchRow(row), Hop: hop, Confirmed: getBool(row, "confirmed")}
					if edge.From == "" || edge.To == "" || edge.Passage.Text == "" {
						continue
					}
					key := [4]string{edge.From, edge.To, edge.Type, edge.Passage.ID}
					if evidenceSeen[key] {
						continue
					}
					evidenceSeen[key] = true
					edges = append(edges, edge)
					if expand {
						for _, endpoint := range []string{edge.From, edge.To} {
							if !seen[endpoint] && len(next) < 16 {
								next = append(next, endpoint)
								seen[endpoint] = true
							}
						}
					}
				}
				return nil
			}
			share := r.Limit / r.Hops
			if hop == 1 && len(productSeeds) > 0 {
				params["products"] = productSeeds
				if err := read(`UNWIND $products AS seed
 CALL {
 WITH seed
 WITH seed.product AS owner_id`+productOwnerRefs+`
 RETURN a AS relatedRef
 }
 MATCH (relatedRef)<-[:REFS]-(d:Document)-[:HAS_CHUNK]->(c:Chunk)
 WHERE d.domain=seed.domain`, `'passage:'+seed.passage AS source,'product:'+seed.product AS target,'CODE' AS relation,false AS confirmed`, share/8, false); err != nil {
					return err
				}
				if len(frontier) == 0 {
					break
				}
			}
			if err := read(`UNWIND $ids AS seed
 MATCH (e:Entity {id:seed})-[r]-(o:Entity)
 WHERE `+typedFactVisibility+` AND o.domain=e.domain AND o.id<>e.id
 WITH e,o,r
 MATCH (d:Document {id:r.doc_id})-[:HAS_CHUNK]->(c:Chunk {id:r.chunk_id})
 WHERE e.domain=d.domain`, `startNode(r).id AS source,endNode(r).id AS target,type(r) AS relation,coalesce(r.judge,'')='confirmed' AS confirmed`, max(1, share/2), true); err != nil {
				return err
			}
			if err := read(`UNWIND $ids AS seed
 MATCH (e:Entity {id:seed})<-[:MENTIONS]-(c:Chunk)<-[:HAS_CHUNK]-(d:Document)
 WHERE e.domain=d.domain`, `'passage:'+c.id AS source,e.id AS target,'MENTIONS' AS relation,false AS confirmed`, share/4, false); err != nil {
				return err
			}
			if hop == 1 && len(r.Passages) > 0 {
				// Bridge through a directly retrieved passage that mentions an anchor.
				if err := read(`UNWIND $passages AS seed
 MATCH (d:Document)-[:HAS_CHUNK]->(c:Chunk {id:seed})-[:MENTIONS]->(e:Entity)
 MATCH (c)-[:MENTIONS]->(o:Entity)
 WHERE e.id IN $ids AND e.id<>o.id AND e.domain=d.domain AND o.domain=d.domain`, `e.id AS source,o.id AS target,'CO_MENTION' AS relation,false AS confirmed`, share/8, true); err != nil {
					return err
				}
				if r.Hops == 2 && share >= 8 {
					// Resolve only actual references before planning the inverse
					// variant traversal. Keep both reads in the same snapshot.
					params["ownerLimit"] = r.Limit
					rows, err := txRows(ctx, tx, `UNWIND $passages AS seed
 MATCH (e:Entity)<-[:MENTIONS]-(start:Chunk {id:seed})<-[:HAS_CHUNK]-(sourceDoc:Document)-[:REFS]->(ref:ProductRef)
 WHERE e.id IN $ids AND start.domain=e.domain AND start.doc_id=sourceDoc.id AND sourceDoc.domain=e.domain AND sourceDoc.status='done'
 AND ($all OR e.domain IN $domains)`+sourceDates+`
 WITH e,sourceDoc,ref.id AS lookup_id`+resolveProductID+`
 WHERE p.domain=e.domain
 RETURN DISTINCT e.id AS anchor, sourceDoc.id AS doc, p.id AS product, e.domain AS domain
 ORDER BY anchor,doc,product LIMIT $ownerLimit`, params)
					if err != nil {
						return err
					}
					if len(rows) > 0 {
						owners := make([]map[string]any, 0, len(rows))
						for _, row := range rows {
							owners = append(owners, row.AsMap())
						}
						params["owners"] = owners
						if err := read(`UNWIND $owners AS seed
 CALL {
  WITH seed
  WITH seed.product AS owner_id`+productOwnerRefs+`
  RETURN a AS relatedRef
 }
 MATCH (relatedRef)<-[:REFS]-(d:Document)-[:HAS_CHUNK]->(c:Chunk)
 WHERE d.id<>seed.doc AND d.domain=seed.domain`, `seed.anchor AS source,'product:'+seed.product AS target,'REFS' AS relation,false AS confirmed`, share/8, false); err != nil {
							return err
						}
					}
				}
			}
			frontier = next
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return edges, nil
}
