package graph

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

func pushVariant(id, sku string) string {
	return fmt.Sprintf(`{"id":%q,"title":"Member","option":"Small","sku":%q,"link":""}`, id, sku)
}

func (f pushFixture) assertVariantManual(manual, owner string) {
	f.t.Helper()
	links, err := f.store.DocumentProductLinks(f.t.Context(), []string{manual})
	var owners []string
	for _, ref := range links[manual].Refs {
		owners = append(owners, ref.ProductID)
	}
	var want []string
	if owner != "" {
		want = []string{owner}
	}
	if err != nil || !slices.Equal(owners, want) {
		f.t.Fatalf("manual owners = %v, %v, want %v", owners, err, want)
	}
}

func (f pushFixture) variantPushState() [][][]any {
	f.t.Helper()
	return append(f.textWriteState(), f.query(`MATCH (v:ProductVariant {store:$store})
OPTIONAL MATCH (p:Product)-[e:HAS_VARIANT]->(v)
RETURN id(v), properties(v), p.id, id(e) ORDER BY v.id,p.id,id(e)`, map[string]any{"store": f.storeID}))
}

func TestProductPushVariantReplacement(t *testing.T) {
	f := newPushFixture(t)
	const medium, large, extra = pushStore + ":medium", pushStore + ":large", pushStore + ":extra"
	const shared = "variant: KIT-S | Small | Member"
	plain := pushRecord(pushOne, "owner", "null", `{}`)
	other := pushRecord(pushTwo, "other", "null", `{"variant":"KIT-S | Small | Member"}`)
	f.snapshot(pushA, 1, "imported", other)
	manual := addProductLinkDocument(t, f.store, DocumentInput{
		Kind: "text", Source: "variant-replacement-manual", Domain: pushDomain, ProductRefs: []string{variantMember},
	}, StatusDone)
	f.assertVariantManual(manual, "")

	params := map[string]any{"store": pushStore, "owner": productobs.ProductID(pushStore, pushOne), "shared": shared}
	positions := func(raw ...string) {
		t.Helper()
		var want [][]any
		for i, id := range raw {
			want = append(want, []any{id, int64(i), "ProductVariant", params["owner"]})
		}
		got := f.query(`MATCH (p:Product {id:$owner})-[:HAS_VARIANT]->(v:ProductVariant)
RETURN v.variant_id, v.position, head(labels(v)), v.owner ORDER BY v.position`, params)
		if !slices.EqualFunc(got, want, slices.Equal[[]any]) {
			t.Fatalf("variants = %v, want %v", got, want)
		}
		assertTextRows(t, f.query(`MATCH (s:ProductStore {store:$store}), (p:Product {id:$owner})
OPTIONAL MATCH (v:ProductVariant {store:$store})
RETURN s.variant_count, count(v), p.prop_bytes, s.prop_bytes`, params), [][]any{{
			int64(len(raw)), int64(len(raw)), variantOwnerBytes(t, plain, raw), variantOwnerBytes(t, plain, raw) + variantOwnerBytes(t, other, nil),
		}})
		got = f.query(`MATCH (p:Product {id:$owner})-[e:HAS_TEXT]->(n:ProductText)
RETURN n.text, e.key, e.variant_position ORDER BY e.variant_position`, params)
		if len(got) != len(raw) {
			t.Fatalf("variant text edges = %v, want %d", got, len(raw))
		}
		for i, id := range raw {
			sku := map[string]string{variantMember: "KIT-S", medium: "KIT-M", large: "KIT-L", extra: "KIT-XL"}[id]
			want := []any{"variant: " + sku + " | Small | Member", "variant", int64(i)}
			if !slices.Equal(got[i], want) {
				t.Fatalf("variant text edge %d = %v, want %v", i, got[i], want)
			}
		}
	}
	sharedNode := func() any {
		t.Helper()
		rows := f.query(`MATCH (:Product {store:$store,product_id:'push.test:2'})-[:HAS_TEXT]->(n:ProductText {text:$shared})
RETURN id(n)`, params)
		if len(rows) != 1 {
			t.Fatalf("shared text nodes still used by the other owner = %v", rows)
		}
		return rows[0][0]
	}
	originalNode := sharedNode()
	f.put(2, recordWithVariants(plain, variantRecord(variantMember), pushVariant(medium, "KIT-M"), pushVariant(large, "KIT-L")), "created")
	positions(variantMember, medium, large)
	f.checkTextLedger(int64(1), 3, 4, 3*len(shared)+4*len("variant"))
	f.assertVariantManual(manual, pushOne)

	before := f.variantPushState()
	_, err := f.store.PushProduct(t.Context(), 3, []byte(plain))
	assertProductMutationError(t, err, "variant_conflict", nil)
	if after := f.variantPushState(); !reflect.DeepEqual(after, before) {
		t.Fatal("omitted variants changed the graph or sequence")
	}
	f.put(3, recordWithVariants(plain, pushVariant(large, "KIT-L"), pushVariant(extra, "KIT-XL")), "updated")
	positions(large, extra)
	f.checkTextLedger(int64(1), 3, 3, 3*len(shared)+1+3*len("variant"))
	f.assertVariantManual(manual, "")
	if got := sharedNode(); got != originalNode {
		t.Fatalf("dropping a variant replaced its shared text node: %v → %v", originalNode, got)
	}
	f.put(4, recordWithVariants(plain, pushVariant(large, "KIT-L"), pushVariant(extra, "KIT-XL"), pushVariant(medium, "KIT-M")), "updated")
	positions(large, extra, medium)
	f.checkTextLedger(int64(1), 4, 4, 4*len(shared)+1+4*len("variant"))
	f.put(5, recordWithVariants(plain), "updated")
	positions()
	f.checkTextLedger(int64(1), 1, 1, len(shared)+len("variant"))
	assertTextRows(t, f.query(`MATCH (n:ProductText {store:$store}) RETURN id(n), n.text`, params), [][]any{{originalNode, shared}})

	f.put(6, recordWithVariants(other, variantRecord(pushTwo)), "updated")
	lookup := ProductLookup{ID: productobs.ProductID(pushStore, pushTwo)}
	single, err := f.store.GetProduct(t.Context(), lookup)
	if err != nil || single.ProductID != pushTwo || single.SelectedVariant != "" ||
		len(single.Variants) != 1 || single.Variants[0].ProductID != pushTwo {
		t.Fatalf("self-variant owner = %+v, %v", single, err)
	}
	f.put(7, recordWithVariants(other), "updated")
	cleared, err := f.store.GetProduct(t.Context(), lookup)
	if err != nil || cleared.ID != single.ID || cleared.ProductID != pushTwo || cleared.SelectedVariant != "" || len(cleared.Variants) != 0 {
		t.Fatalf("cleared self-variant owner = %+v, %v", cleared, err)
	}
	f.checkTextLedger(int64(1), 1, 1, len(shared)+len("variant"))
}

func variantOwnerBytes(t *testing.T, plain string, variants []string) int64 {
	t.Helper()
	record, err := productobs.ParseImportRecord([]byte(plain))
	if err != nil {
		t.Fatal(err)
	}
	props := productRecordProperties(record, pushDomain)
	bytes := productPropertyBytes(props)
	for _, id := range variants {
		// All variant fields in this fixture are ASCII and every SKU is five bytes except KIT-XL.
		const keys = "idstorevariant_idownerpositiontitleoptionskulink"
		bytes += len(keys) + 8 + len(productobs.ProductID(pushStore, id)) + len(pushStore) +
			len(id) + len(props["id"].(string)) + len("MemberSmallKIT-S")
		if id == pushStore+":extra" {
			bytes++
		}
	}
	return int64(bytes)
}

func TestProductVariantPushSnapshotEquivalence(t *testing.T) {
	f := newPushFixture(t)
	records := []string{
		recordWithVariants(pushRecord(pushOne, "kit", `"line"`, `{"scalar":"A1","material":"ceramic"}`),
			pushVariant(variantMember, "KIT123"), pushVariant(pushStore+":large", "KIT124")),
		recordWithVariants(pushRecord(pushTwo, "single", "null", `{"list":"A1 / B2"}`), pushVariant(pushTwo, "KIT123")),
	}
	read := func() [][][]any {
		params := map[string]any{"store": pushStore}
		return [][][]any{
			f.query(`MATCH (p:Product {store:$store}) RETURN properties(p) ORDER BY p.id`, params),
			f.query(`MATCH (v:ProductVariant {store:$store}) OPTIONAL MATCH (p:Product)-[:HAS_VARIANT]->(v)
RETURN properties(v), p.id ORDER BY v.id,p.id`, params),
			f.query(`MATCH (p:Product {store:$store})-[e:HAS_FEATURE]->(n:FeatureRev)
RETURN p.id, n.key, properties(e) ORDER BY p.id,n.key,e.source_key`, params),
			f.query(`MATCH (p:Product {store:$store})-[e:HAS_TEXT]->(n:ProductText)
RETURN p.id, properties(n), properties(e) ORDER BY p.id,e.key,e.variant_position`, params),
			f.query(`MATCH (s:ProductStore {store:$store})
RETURN s.product_count,s.edge_count,s.variant_count,s.prop_bytes,s.text_count,s.text_edge_count,s.text_bytes`, params),
		}
	}
	f.snapshot(pushA, 1, "imported", records...)
	want := read()
	f.snapshot(pushA, 2, "imported")
	for i, record := range records {
		f.put(int64(i)+3, record, "created")
	}
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("pushed state = %v, snapshot state = %v", got, want)
	}
}

func TestProductPushVariantConflictsAndRegroup(t *testing.T) {
	f := newPushFixture(t)
	one, two := pageLinkRecord(pushOne, ""), pageLinkRecord(pushTwo, "")
	f.snapshot(pushA, 1, "imported", one, recordWithVariants(two, variantRecord(variantMember)))
	manual := addProductLinkDocument(t, f.store, DocumentInput{Kind: "text", Source: "regroup-manual",
		Domain: pushDomain, ProductRefs: []string{variantMember}}, StatusDone)
	before := f.variantPushState()
	for _, tc := range []struct{ name, record, detail string }{
		{"alias_as_product", pageLinkRecord(variantMember, ""), "live variant of another product"},
		{"product_as_alias", recordWithVariants(one, variantRecord(pushTwo)), "variants[0].id equals another product"},
		{"alias_taken", recordWithVariants(one, variantRecord(pushOne), variantRecord(variantMember)), "variants[1].id belongs to another product"},
		{"omitted_array", two, "omits variants; the product owns 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.store.PushProduct(t.Context(), 2, []byte(tc.record))
			assertProductMutationError(t, err, "variant_conflict", nil)
			if !strings.Contains(err.Error(), tc.detail) {
				t.Errorf("conflict = %v, want %q", err, tc.detail)
			}
			if got := f.variantPushState(); !reflect.DeepEqual(got, before) {
				t.Fatal("conflict changed stored data or sequence")
			}
			f.assertVariantManual(manual, pushTwo)
		})
	}
	f.put(2, recordWithVariants(two), "updated")
	f.assertVariantManual(manual, "")
	f.put(3, recordWithVariants(one, variantRecord(variantMember)), "updated")
	f.assertVariantManual(manual, pushOne)

	f.put(4, recordWithVariants(two, variantRecord(pushTwo)), "updated")
	selfManual := addProductLinkDocument(t, f.store, DocumentInput{Kind: "text", Source: "self-variant-regroup-manual",
		Domain: pushDomain, ProductRefs: []string{pushTwo}}, StatusDone)
	f.assertVariantManual(selfManual, pushTwo)
	f.put(5, recordWithVariants(two), "updated")
	moveSelf := recordWithVariants(one, variantRecord(variantMember), variantRecord(pushTwo))
	before = f.variantPushState()
	_, err := f.store.PushProduct(t.Context(), 6, []byte(moveSelf))
	assertProductMutationError(t, err, "variant_conflict", nil)
	if !strings.Contains(err.Error(), "variants[1].id equals another product's ID") {
		t.Fatalf("self-variant conflict after clearing the owner: %v", err)
	}
	if after := f.variantPushState(); !reflect.DeepEqual(after, before) {
		t.Fatal("self-variant conflict changed stored data or sequence")
	}
	f.assertVariantManual(selfManual, pushTwo)
	f.remove(6, pushTwo, "deleted")
	f.assertVariantManual(selfManual, "")
	f.put(7, moveSelf, "updated")
	f.assertVariantManual(selfManual, pushOne)
}

func TestProductPushSendsFullVariantRowsOnlyToWriter(t *testing.T) {
	f := newPushFixture(t)
	plain := pageLinkRecord(pushOne, "")
	f.snapshot(pushA, 1, "imported", plain)
	queries := CaptureReadQueries(f.store, func() {
		f.put(2, recordWithVariants(plain, variantRecord(variantMember)), "updated")
	})
	var statements int
	for _, query := range queries {
		for _, value := range query.Params {
			rows, ok := value.([]map[string]any)
			if !ok || len(rows) == 0 || rows[0]["variant_id"] != variantMember {
				continue
			}
			statements++
			if !strings.Contains(query.Query, "CREATE (p)-[:HAS_VARIANT]->(v:ProductVariant)") {
				t.Errorf("full variant rows sent to a different statement: %s", query.Query)
			}
		}
	}
	if statements != 1 {
		t.Errorf("full variant rows sent to %d statements, want 1", statements)
	}
}

func TestProductPushVariantOrphanReclaimAndConstraint(t *testing.T) {
	f := newPushFixture(t)
	plain := pageLinkRecord(pushOne, "")
	f.snapshot(pushA, 1, "imported", plain)
	params := map[string]any{"store": pushStore, "id": productobs.ProductID(pushStore, variantMember), "foreign": "foreign.test"}
	f.query(`MERGE (:ProductVariant {id:$id, store:$foreign})`, params)
	t.Cleanup(func() {
		if err := f.store.runWrite(context.Background(),
			`MATCH (v:ProductVariant {store:$foreign,id:$id}) DETACH DELETE v`, params); err != nil {
			t.Error(err)
		}
	})
	record := recordWithVariants(plain, variantRecord(variantMember))
	orphans := func() [][]any {
		t.Helper()
		return f.query(`MATCH (v:ProductVariant {id:$id}) OPTIONAL MATCH (p:Product)-[:HAS_VARIANT]->(v)
RETURN v.store,p.product_id`, params)
	}
	before := f.variantPushState()
	_, err := f.store.PushProduct(t.Context(), 2, []byte(record))
	assertProductMutationError(t, err, "variant_conflict", nil)
	var dbErr *neo4j.Neo4jError
	if !errors.As(err, &dbErr) || !strings.Contains(dbErr.Msg, "Unable to commit due to unique constraint violation on :ProductVariant(id)") {
		t.Fatalf("error = %v, want a wrapped ProductVariant.id uniqueness violation at commit", err)
	}
	if got := f.variantPushState(); !reflect.DeepEqual(got, before) {
		t.Fatal("uniqueness refusal changed the graph or watermark")
	}
	assertTextRows(t, orphans(), [][]any{{params["foreign"], nil}})

	f.query(`MATCH (v:ProductVariant {store:$foreign,id:$id}) SET v.store=$store
CREATE (:ProductVariant {id:'unrelated-orphan',store:$store})`, params)
	f.put(2, record, "updated")
	assertTextRows(t, orphans(), [][]any{{pushStore, pushOne}})
	assertTextRows(t, f.query(`MATCH (s:ProductStore {store:$store}), (v:ProductVariant {id:'unrelated-orphan',store:$store})
RETURN s.variant_count, EXISTS { MATCH (:Product)-[:HAS_VARIANT]->(v) }`, params), [][]any{{int64(1), false}})
}

func TestProductVariantPushWarmMentionCache(t *testing.T) {
	f := newPushFixture(t)
	const oldSKU, newSKU = "KIT12341", "KIT12342"
	plain := pageLinkRecord(pushOne, "")
	f.snapshot(pushA, 1, "imported", recordWithVariants(plain, pushVariant(variantMember, oldSKU)))
	doc := addProductLinkDocument(t, f.store, DocumentInput{Kind: "text", Source: "variant-push-sku-catalogue", Domain: pushDomain}, StatusDone)
	if err := f.store.PutChunks(t.Context(), doc, []Chunk{{Seq: 0, Text: oldSKU}, {Seq: 1, Text: newSKU}}); err != nil {
		t.Fatal(err)
	}
	check := func(match, miss string, seq int) {
		t.Helper()
		index, err := f.store.LoadProductMentionIndex(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		links := index.Match(match)
		if len(links) != 1 || links[0].Product.ProductID != pushOne || len(index.Match(miss)) != 0 {
			t.Fatalf("cached links for %s / %s = %+v / %+v", match, miss, links, index.Match(miss))
		}
		detail, _, err := f.store.GetProductWithMentions(t.Context(), ProductLookup{ProductID: pushOne, Domain: pushDomain})
		if err != nil || detail.ProductMentionFields == nil || detail.MentionsTotal != 1 ||
			!slices.Equal(mentionChunkIDs(detail.Mentions), []string{ChunkID(doc, seq)}) ||
			!slices.Equal(detail.Mentions[0].Matched, []ProductMentionFieldMatch{{ProductMentionVariantSKU, match}}) {
			t.Fatalf("detail mentions for %s = %+v, %v", match, detail, err)
		}
	}
	check(oldSKU, newSKU, 0)
	f.put(2, recordWithVariants(plain, pushVariant(variantMember, newSKU)), "updated")
	check(newSKU, oldSKU, 1)
}

func TestProductVariantPushInvalidatesSnapshotDigest(t *testing.T) {
	f := newPushFixture(t)
	plain := pageLinkRecord(pushOne, "")
	original := recordWithVariants(plain, pushVariant(variantMember, "KIT123"))
	snapshot := f.snapshot(pushA, 1, "imported", original)
	f.put(2, recordWithVariants(plain, pushVariant(variantMember, "KIT124")), "updated")
	before := f.variantPushState()
	assertSKU := func(sku string) {
		t.Helper()
		detail, err := f.store.GetProduct(t.Context(), ProductLookup{ProductID: variantMember})
		if err != nil || len(detail.Variants) != 1 || detail.Variants[0].SKU != sku {
			t.Fatalf("variant lookup = %+v, %v, want SKU %s", detail, err, sku)
		}
	}
	input := ProductSnapshotInput{Store: pushStore, Release: pushA, Seq: 3, TextsOnly: true}
	report := ProductImportReport{SnapshotDigest: snapshot.SnapshotDigest}
	data := strings.ReplaceAll(original, "\n", "") + "\n"
	err := f.store.ImportProductSnapshot(t.Context(), input, strings.NewReader(data), &report, nil)
	if !errors.Is(err, ErrProductData) || !strings.Contains(err.Error(), "-texts-only") {
		t.Fatalf("texts-only stale snapshot = %+v, %v", report, err)
	}
	if after := f.variantPushState(); !reflect.DeepEqual(after, before) {
		t.Fatal("refused texts-only import changed graph or watermark")
	}
	assertSKU("KIT124")
	f.snapshot(pushA, 3, "imported", original)
	assertSKU("KIT123")
}

func TestProductPushVariantCapRollback(t *testing.T) {
	for _, capName := range []string{"owned_variants", "prop_bytes", "text_edge_count"} {
		t.Run(capName, func(t *testing.T) {
			f := newPushFixture(t)
			plain := pageLinkRecord(pushOne, "")
			original := recordWithVariants(plain, variantRecord(variantMember))
			f.snapshot(pushA, 1, "imported", original)
			params := map[string]any{"store": pushStore, "owner": productobs.ProductID(pushStore, pushOne)}
			switch capName {
			case "owned_variants":
				// Add 49,999 owned variants to the original, in groups of at most 256.
				f.query(`UNWIND range(0,195) AS i
CREATE (p:Product {store:$store,id:'filler-'+toString(i),prop_bytes:1})
WITH p,i UNWIND range(0,CASE WHEN i=195 THEN 78 ELSE 255 END) AS position
CREATE (p)-[:HAS_VARIANT]->(:ProductVariant {store:$store,id:p.id+'-'+toString(position),owner:p.id,position:position})`, params)
				f.query(`MATCH (s:ProductStore {store:$store})
SET s.variant_count=$variants, s.product_count=s.product_count+196, s.prop_bytes=s.prop_bytes+196`,
					map[string]any{"store": pushStore, "variants": maxProductStoreVariants})
			case "prop_bytes":
				// As in TestProductPushCapRollback, seed the byte ledger at its limit.
				f.query(`MATCH (s:ProductStore {store:$store})
CREATE (:Product {store:$store,id:'filler',prop_bytes:$limit-s.prop_bytes})
SET s.prop_bytes=$limit,s.product_count=s.product_count+1`,
					map[string]any{"store": pushStore, "limit": maxProductImportPropBytes})
			case "text_edge_count":
				// Use the ledger seam in TestProductTextPushCapRollback.
				f.query(`MATCH (s:ProductStore {store:$store}) SET s.text_edge_count=200000`, params)
			}
			before := f.variantPushState()
			grown := recordWithVariants(plain, variantRecord(variantMember), pushVariant(pushStore+":extra", "KIT-XL"))
			_, err := f.store.PushProduct(t.Context(), 2, []byte(grown))
			assertProductMutationError(t, err, "store_cap", nil)
			if got := f.variantPushState(); !reflect.DeepEqual(got, before) {
				t.Fatal("cap refusal changed product, variant, or text data, or the snapshot digest or watermark")
			}
			f.put(2, original, "updated")
			f.watermark(int64(2), int64(1), nil, "put", pushOne, int64(2))
		})
	}
}
