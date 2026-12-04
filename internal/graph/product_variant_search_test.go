package graph

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
)

func TestProductVariantMentionIndexX3(t *testing.T) {
	f := newPushFixtureWithFeature(t, "catalogue_code")
	if _, err := f.store.LoadProductMentionIndex(t.Context()); err != nil {
		t.Fatal(err)
	}
	variant := func(id, sku string) string {
		return fmt.Sprintf(`{"id":%q,"sku":%q,"option":"","title":"","link":""}`, id, sku)
	}
	f.snapshot(pushA, 1, "imported",
		recordWithVariants(pushRecord(pushOne, "one", "null", `{"scalar":"KIT-1001"}`),
			variant(variantMember, "kit-1001"), variant(pushStore+":only", "KIT1002"), variant(pushStore+":shared-one", "KIT1003")),
		recordWithVariants(pageLinkRecord(pushTwo, ""), variant(pushStore+":shared-two", "kit1003")))
	doc := addProductLinkDocument(t, f.store, DocumentInput{Kind: "text", Source: "variant-sku-catalogue", Domain: pushDomain}, StatusDone)
	if err := f.store.PutChunks(t.Context(), doc, []Chunk{{Seq: 0, Text: "KIT-1001"}, {Seq: 1, Text: "KIT1002"}, {Seq: 2, Text: "KIT1003"}}); err != nil {
		t.Fatal(err)
	}
	index, err := f.store.LoadProductMentionIndex(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.loadProductMentionIndex(t.Context(), 4); !errors.Is(err, ErrProductMentionIndexTooLarge) {
		t.Errorf("one released value plus four variant SKUs should exceed the online cap of four: %v", err)
	}
	matches := index.Match("KIT-1001, KIT1002, KIT1003")
	if len(matches) != 2 || matches[0].Product.ProductID != pushOne || matches[1].Product.ProductID != pushOne ||
		!slices.Equal(matches[0].Evidence, []ProductMentionEvidence{{"catalogue_code", "KIT-1001"}, {"variant_sku", "KIT-1001"}}) ||
		!slices.Equal(matches[1].Evidence, []ProductMentionEvidence{{"variant_sku", "KIT1002"}}) {
		t.Errorf("index matches = %+v", matches)
	}
	out, _, err := f.store.GetProductWithMentions(t.Context(), ProductLookup{ProductID: pushOne, Domain: pushDomain})
	if err != nil || out.ProductMentionFields == nil || out.MentionsTotal != 2 ||
		!slices.Equal(mentionChunkIDs(out.Mentions), []string{ChunkID(doc, 0), ChunkID(doc, 1)}) ||
		!slices.Equal(out.Mentions[1].Matched, []ProductMentionFieldMatch{{"variant_sku", "KIT1002"}}) {
		t.Fatalf("detail mentions = %+v, %v", out.ProductMentionFields, err)
	}
}

func TestProductVariantDetailTextsX5(t *testing.T) {
	f := newPushFixture(t)
	const value = "KIT-S | Small | Member"
	const variantText = "variant: " + value
	attrs := map[string]string{"variant": value}
	for i := range 63 {
		attrs[fmt.Sprintf("attribute_%02d", i)] = "ceramic"
	}
	encoded, err := json.Marshal(attrs)
	if err != nil {
		t.Fatal(err)
	}
	plain := pushRecord(pushOne, "owner", "null", string(encoded))
	shared := pushRecord(pushTwo, "other owner", "null", `{"variant":"`+value+`"}`)
	before := f.snapshot(pushA, 1, "imported", plain, shared)
	lookup := ProductLookup{ProductID: pushOne, WithTexts: true}
	get := func(lookup ProductLookup) *ProductTextFields {
		t.Helper()
		out, err := f.store.GetProduct(t.Context(), lookup)
		if err != nil || out.ProductTextFields == nil {
			t.Fatalf("detail = %+v, %v", out, err)
		}
		return out.ProductTextFields
	}
	want := get(lookup)
	if len(want.Texts) != 64 || want.TextsOmitted != 0 {
		t.Fatalf("detail must fill its 64-text limit: %+v", want)
	}
	withVariant := recordWithVariants(plain, variantRecord(variantMember), variantRecord(pushStore+":other-member"))
	after := f.snapshot(pushA, 2, "imported", withVariant, shared)
	if got := get(lookup); !reflect.DeepEqual(got, want) {
		t.Errorf("variant changed detail text fields: len=%d, omitted=%d", len(got.Texts), got.TextsOmitted)
	}
	params := map[string]any{"store": pushStore, "owner": productobs.ProductID(pushStore, pushOne), "text": variantText, "bytes": before.TextBytes}
	stored := func() [][]any {
		return f.query(`MATCH (:Product {id:$owner})-[e:HAS_TEXT]->(:ProductText {text:$text})
			RETURN e.key, e.variant_position ORDER BY coalesce(e.variant_position,-1)`, params)
	}
	keys := [][]any{{"variant", nil}, {"variant", int64(0)}, {"variant", int64(1)}}
	if got := stored(); !reflect.DeepEqual(got, keys) || after.TextEdgeCount != before.TextEdgeCount+2 ||
		after.TextCount != before.TextCount || after.TextBytes != before.TextBytes+2*len("variant") {
		t.Fatalf("text edges = %v, before/after text counts = %d/%d, edges = %d/%d, bytes = %d/%d",
			got, before.TextCount, after.TextCount, before.TextEdgeCount, after.TextEdgeCount, before.TextBytes, after.TextBytes)
	}
	lookup.TextKeys = []string{"variant"}
	if got := get(lookup); !slices.Equal(got.Texts, []ProductText{{Key: "variant", Text: variantText}}) || got.TextsOmitted != 0 {
		t.Errorf("explicit variant key must return just the attribute: %+v", got)
	}
	// Model the T1a state: the raw digest and variants are already present,
	// but only the attribute projection is materialized at version 1.
	f.query(`MATCH (:Product {id:$owner})-[e:HAS_TEXT]->() WHERE e.variant_position IS NOT NULL DELETE e`, params)
	params["edges"] = before.TextEdgeCount
	f.query(`MATCH (s:ProductStore {store:$store}) SET s.text_edge_count=$edges, s.text_bytes=$bytes`, params)
	input := ProductSnapshotInput{Store: pushStore, Release: pushA, Seq: 3, TextsOnly: true}
	report := ProductImportReport{SnapshotDigest: after.SnapshotDigest}
	data := strings.ReplaceAll(withVariant, "\n", "") + "\n" + strings.ReplaceAll(shared, "\n", "") + "\n"
	if err := f.store.ImportProductSnapshot(t.Context(), input, strings.NewReader(data), &report, nil); err != nil ||
		report.TextAction != "materialized" || !reflect.DeepEqual(stored(), keys) {
		t.Fatalf("texts-only repair = %+v, %v", report, err)
	}
	f.checkTextLedger(int64(1), after.TextCount, after.TextEdgeCount, after.TextBytes)
	f.remove(4, pushOne, "deleted")
	f.checkTextLedger(int64(1), 1, 1, len(variantText)+len("variant"))
	if got := get(ProductLookup{ProductID: pushTwo, WithTexts: true}); !slices.Equal(got.Texts, []ProductText{{Key: "variant", Text: variantText}}) {
		t.Fatalf("removing the variant owner changed the other owner's attribute: %+v", got)
	}
	f.put(5, pushRecord(pushTwo, "other owner", "null", `{"variant":"linen"}`), "updated")
	f.checkTextLedger(int64(1), 1, 1, len("variant: linen")+len("variant"))
	assertTextRows(t, f.query(`MATCH (n:ProductText {store:$store,text:$text}) RETURN count(n)`, params), [][]any{{int64(0)}})
}

func TestProductVariantTextSearchX2X7(t *testing.T) {
	const release = "t2-variant-search"
	const legacyStore = "t2-legacy.test"
	const legacyText = "material: legacy porcelain"
	const variantValue = "VRX271 | Small | Member"
	const variantText = "variant: " + variantValue
	const materialValue = "brushed ceramic"
	const materialText = "material: " + materialValue
	f := newPushFixture(t)
	f.registry = strings.Replace(f.registry, `"scalar"`, `"variant"`, 1)
	reg, err := f.store.ImportFeatureRegistry(t.Context(), []byte(f.registry))
	if err != nil {
		t.Fatal(err)
	}
	f.rev = reg.Rev
	setTextReadRelease(f, release, pushDomain, "variant", legacyStore)
	if err := f.store.EnsureTextVecIndex(t.Context()); err != nil {
		t.Fatal(err)
	}
	vecIDs := []string{productobs.ProductTextVecID(legacyText), productobs.ProductTextVecID(variantText), productobs.ProductTextVecID(materialText)}
	defer f.query(`MATCH (v:TextVec) WHERE v.vec_id IN $ids SET v.embedding=null DELETE v`, map[string]any{"ids": vecIDs})
	defer f.query("DROP VECTOR INDEX text_vec", nil)
	defer f.query(`MATCH (n:ProductText {store:$store}) DETACH DELETE n`, map[string]any{"store": legacyStore})
	f.query(`CREATE (:ProductStore {store:$store,domain:$domain,product_count:1,text_version:1,text_count:1,text_edge_count:1}),
		(:Product {id:'t2-legacy-product',store:$store,domain:$domain})-[:HAS_TEXT {key:'material'}]->
		(:ProductText {id:$vec,vec_id:$vec,store:$store,text:$text})`, map[string]any{
		"store": legacyStore, "domain": pushDomain, "vec": vecIDs[0], "text": legacyText,
	})
	variant := strings.Replace(variantRecord(variantMember), "KIT-S", "VRX271", 1)
	record := pushRecord(pushOne, "owner", "null", fmt.Sprintf(`{"material":%q}`, materialValue))
	f.snapshot(release, 1, "imported", recordWithVariants(record, variant))
	embed := func(text string) []float64 {
		switch {
		case strings.Contains(text, "VRX271"):
			return t3Vector(1, 0)
		case strings.Contains(text, "porcelain"):
			return t3Vector(0, 1)
		case text == materialText:
			return t3Vector(4, 3)
		default:
			return t3Vector(-1, 0)
		}
	}
	ctx, now := t.Context(), time.Now()
	pending, err := f.store.PendingTextVecs(ctx, ProductTextSpace, now, MaxPendingTextVecs)
	if err != nil {
		t.Fatal(err)
	}
	var batch []TextVecResult
	for _, row := range pending {
		if slices.Contains(vecIDs, row.VecID) {
			batch = append(batch, TextVecResult{PendingTextVec: row, Embedding: embed(row.Text)})
		}
	}
	if len(batch) != len(vecIDs) {
		t.Fatalf("expected %d fixture texts pending for embedding, got %d", len(vecIDs), len(batch))
	}
	if err := f.store.WriteTextVecBatch(ctx, ProductTextSpace, now, batch); err != nil {
		t.Fatal(err)
	}
	f.store.productTextFloor = .9
	for _, tc := range []struct{ name, query, id, matched string }{
		{"X2_legacy_v1_in_mixed_scope", "porcelain", "t2-legacy-product", legacyText},
		{"X7_variant_only_query", "VRX271", productobs.ProductID(pushStore, pushOne), variantText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := f.store.SearchProductTexts(t.Context(), embed(tc.query), pushDomain, 10, nil)
			if err != nil || got.Partial || len(got.Hits) != 1 || got.Hits[0].ID != tc.id ||
				len(got.Hits[0].Matched) != 1 || got.Hits[0].Matched[0].Text != tc.matched || got.Hits[0].Matched[0].Checked {
				t.Fatalf("search = %+v, %v, want only %s with full coverage", got, err, tc.id)
			}
			if tc.matched == variantText && got.Hits[0].Matched[0].Key != "variant" {
				t.Fatalf("variant search evidence key = %q, want variant", got.Hits[0].Matched[0].Key)
			}
		})
	}
	record = pushRecord(pushOne, "owner", "null", fmt.Sprintf(`{"material":%q,"variant":%q}`, materialValue, variantValue))
	secondVariant := strings.Replace(variant, variantMember, pushStore+":other-member", 1)
	f.snapshot(release, 2, "imported", recordWithVariants(record, variant, secondVariant))
	f.store.productTextFloor = .72
	t.Run("shared_text_uses_one_match_slot", func(t *testing.T) {
		got, err := f.store.SearchProductTexts(t.Context(), embed(variantText), pushDomain, 10, nil)
		if err != nil || got.Partial || len(got.Hits) != 1 || got.Hits[0].ID != productobs.ProductID(pushStore, pushOne) {
			t.Fatalf("search = %+v, %v, want the product with full coverage", got, err)
		}
		matched := got.Hits[0].Matched
		if len(matched) != 2 ||
			matched[0].ProductText != (ProductText{Key: "variant", Text: variantText, Checked: true}) ||
			matched[1].ProductText != (ProductText{Key: "material", Text: materialText}) ||
			matched[0].Similarity <= matched[1].Similarity {
			t.Fatalf("matched = %+v, want the checked variant attribute followed by the lower-scoring material", matched)
		}
	})
}
