package graph

import (
	"context"
	"errors"

	"github.com/alessiosavi/go-knowledge-graph/internal/eventdate"
	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

type EventProduct struct {
	Title string
	Texts []eventdate.Text
}

const eventProductsQuery = `
UNWIND $ids AS id
WITH DISTINCT id
MATCH (p:Product {id:id})
RETURN p.id AS id, p.title AS title, p.category AS category, p.subcategory AS subcategory`

const eventProductTextsQuery = `
UNWIND $ids AS id
MATCH (p:Product {id:id})-[e:HAS_TEXT]->(n:ProductText)
WHERE n.store = p.store AND e.variant_position IS NULL AND n.text =~ $has_year
RETURN p.id AS id, e.key AS key, n.text AS text
ORDER BY id, key, n.vec_id
LIMIT $limit`

// EventProducts returns date candidate texts from the owning records of the
// requested graph IDs. Records outside the event class are left out.
func (s *Store) EventProducts(ctx context.Context, ids []string) (map[string]EventProduct, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var out map[string]EventProduct
	err := s.runReadTx(ctx, func(tx neo4j.ManagedTransaction) error {
		rows, err := txRows(ctx, tx, eventProductsQuery, map[string]any{"ids": ids})
		if err != nil {
			return err
		}
		out = make(map[string]EventProduct)
		var events []string
		for _, row := range rows {
			if eventdate.IsEvent(getString(row, "category"), getString(row, "subcategory")) {
				id := getString(row, "id")
				out[id] = EventProduct{Title: getString(row, "title")}
				events = append(events, id)
			}
		}
		if len(events) == 0 {
			return nil
		}
		// A projected product has at most MaxImportAttributes record texts. Fail
		// the read if it overflows so a partial record never determines status.
		limit := len(events)*productobs.MaxImportAttributes + 1
		rows, err = txRows(ctx, tx, eventProductTextsQuery, map[string]any{
			"ids": events, "limit": limit, "has_year": `[\s\S]*(?:19|20|21)[0-9]{2}[\s\S]*`,
		})
		if err != nil {
			return err
		}
		if len(rows) == limit {
			return errors.New("event product text read exceeded the projected attribute limit")
		}
		for _, row := range rows {
			id := getString(row, "id")
			product := out[id]
			product.Texts = append(product.Texts, eventdate.Text{Key: getString(row, "key"), Text: getString(row, "text")})
			out[id] = product
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
