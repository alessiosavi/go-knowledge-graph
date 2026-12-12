package graph

import (
	"context"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

// Read additional observed labels in the same catalogue transaction. SKUs and
// released references remain exclusively in the exact identifier index.
func (idx *ProductLinkIndex) loadNameFields(ctx context.Context, tx neo4j.ManagedTransaction, token productLinkToken) error {
	if len(idx.searchRows) == 0 {
		return nil
	}
	owners := make(map[string]int, len(idx.searchRows))
	for i, r := range idx.searchRows {
		owners[r.product.ID] = i
	}
	stores := make([]string, len(token.stores))
	for i, s := range token.stores {
		stores[i] = s.Store
	}
	rows, err := tx.Run(ctx, `
 UNWIND $stores AS store
 MATCH (p:Product {store:store})-[:HAS_VARIANT]->(v:ProductVariant)
 WHERE v.store=store AND v.title<>'' AND size(v.title)<=256
 RETURN p.id AS owner,v.title AS label
 UNION ALL
 UNWIND $stores AS store
 MATCH (p:Product {store:store})-[e:HAS_FEATURE]->(f:FeatureRev)
 WHERE e.release_id=$release AND coalesce(e.conflict,false)=false
 AND f.id IN ['model','model_name','product_line','product_name','variant_title']
 AND e.raw<>'' AND size(e.raw)<=256
 RETURN p.id AS owner,e.raw AS label`, map[string]any{"stores": stores, "release": token.release})
	if err != nil {
		return err
	}
	remaining := 8 << 20
	for rows.Next(ctx) {
		row := rows.Record()
		i, ok := owners[getString(row, "owner")]
		if !ok {
			continue
		}
		label := ProductSearchTokens(FoldProductSearchText(getString(row, "label")))
		remaining -= 64 + 16*len(label) + len(getString(row, "label"))
		if remaining < 0 {
			idx.fieldsPartial = true
			break
		}
		idx.searchRows[i].aliases = append(idx.searchRows[i].aliases, label)
	}
	_, err = rows.Consume(ctx)
	return err
}
