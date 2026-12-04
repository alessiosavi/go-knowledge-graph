package graph

// resolveProductID takes lookup_id and yields p and matched_variant. Keep an
// exact Product match even when its own ID is also present as a variant.
const resolveProductID = `
OPTIONAL MATCH (exact_product:Product {id:lookup_id})
OPTIONAL MATCH (matched_variant:ProductVariant {id:lookup_id})<-[:HAS_VARIANT]-(variant_owner:Product)
WHERE exact_product IS NULL
WITH *, coalesce(exact_product, variant_owner) AS p
`

const productLookupSourceMatches = `
(lookup_store = '' OR (p.store = lookup_store AND coalesce(matched_variant.variant_id, p.product_id) = lookup_product_id))`

// productOwnerRefs is the inverse traversal for an already resolved owner_id.
// Start with indexed ref IDs to avoid scanning every document in the store.
const productOwnerRefs = `
MATCH (owner:Product {id:owner_id})
OPTIONAL MATCH (owner)-[:HAS_VARIANT]->(member:ProductVariant)
WITH owner, collect(DISTINCT member.id) + [owner.id] AS ref_ids
UNWIND ref_ids AS lookup_id
WITH DISTINCT owner, lookup_id
MATCH (a:ProductRef {id:lookup_id})` + resolveProductID + `
WHERE p = owner
`
