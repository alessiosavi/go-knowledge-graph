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
	attrs := make(map[string]string)
	for i := range 64 {
		attrs[fmt.Sprintf("attribute_%02d", i)] = "ceramic"
	}
	encoded, err := json.Marshal(attrs)
	if err != nil {
		t.Fatal(err)
	}
	plain := pushRecord(pushOne, "owner", "null", string(encoded))
	before := f.snapshot(pushA, 1, "imported", plain)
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
	withVariant := recordWithVariants(plain, variantRecord(variantMember))
	after := f.snapshot(pushA, 2, "imported", withVariant)
	if got := get(lookup); !reflect.DeepEqual(got, want) {
		t.Errorf("variant changed detail text fields: len=%d, omitted=%d", len(got.Texts), got.TextsOmitted)
	}
	params := map[string]any{"store": pushStore, "text": "variant: KIT-S | Small | Member", "bytes": before.TextBytes}
	stored := func() [][]any {
		return f.query(`MATCH (:Product {store:$store})-[e:HAS_TEXT]->(n:ProductText {text:$text}) RETURN e.key`, params)
	}
	keys := stored()
	if len(keys) != 1 || after.TextEdgeCount != 65 || after.TextCount != 65 ||
		after.TextBytes != before.TextBytes+len(params["text"].(string))+len(keys[0][0].(string)) {
		t.Fatalf("variant text key rows = %v, before/after text counts = %d/%d, edges = %d, bytes = %d/%d",
			keys, before.TextCount, after.TextCount, after.TextEdgeCount, before.TextBytes, after.TextBytes)
	}
	lookup.TextKeys = []string{keys[0][0].(string)}
	if got := get(lookup); len(got.Texts) != 0 || got.TextsOmitted != 0 {
		t.Errorf("synthetic key returned explicitly requested detail text: %+v", got)
	}
	// Model the T1a state: the raw digest and variants are already present,
	// but only the attribute projection is materialized at version 1.
	f.query(`MATCH (n:ProductText {store:$store, text:$text}) DETACH DELETE n`, params)
	f.query(`MATCH (s:ProductStore {store:$store}) SET s.text_count=64, s.text_edge_count=64, s.text_bytes=$bytes`, params)
	input := ProductSnapshotInput{Store: pushStore, Release: pushA, Seq: 3, TextsOnly: true}
	report := ProductImportReport{SnapshotDigest: after.SnapshotDigest}
	data := strings.ReplaceAll(withVariant, "\n", "") + "\n"
	if err := f.store.ImportProductSnapshot(t.Context(), input, strings.NewReader(data), &report, nil); err != nil ||
		report.TextAction != "materialized" || !reflect.DeepEqual(stored(), keys) {
		t.Fatalf("texts-only repair = %+v, %v", report, err)
	}
	f.checkTextLedger(int64(1), after.TextCount, after.TextEdgeCount, after.TextBytes)
}

func TestProductVariantTextSearchX2X7(t *testing.T) {
	const legacyStore = "t2-legacy.test"
	const legacyText = "material: legacy porcelain"
	const variantText = "variant: VRX271 | Small | Member"
	f := newPushFixture(t)
	setTextReadRelease(f, "t2-variant-search", pushDomain, "scalar", legacyStore)
	if err := f.store.EnsureTextVecIndex(t.Context()); err != nil {
		t.Fatal(err)
	}
	vecIDs := []string{productobs.ProductTextVecID(legacyText), productobs.ProductTextVecID(variantText)}
	defer f.query(`MATCH (v:TextVec) WHERE v.vec_id IN $ids SET v.embedding=null DELETE v`, map[string]any{"ids": vecIDs})
	defer f.query("DROP VECTOR INDEX text_vec", nil)
	defer f.query(`MATCH (n:ProductText {store:$store}) DETACH DELETE n`, map[string]any{"store": legacyStore})
	f.query(`CREATE (:ProductStore {store:$store,domain:$domain,product_count:1,text_version:1,text_count:1,text_edge_count:1}),
		(:Product {id:'t2-legacy-product',store:$store,domain:$domain})-[:HAS_TEXT {key:'material'}]->
		(:ProductText {id:$vec,vec_id:$vec,store:$store,text:$text})`, map[string]any{
		"store": legacyStore, "domain": pushDomain, "vec": vecIDs[0], "text": legacyText,
	})
	variant := strings.Replace(variantRecord(variantMember), "KIT-S", "VRX271", 1)
	f.snapshot("t2-variant-search", 1, "imported", recordWithVariants(pageLinkRecord(pushOne, ""), variant))
	// Simulate different embeddings for the two texts. An unrelated text
	// cannot pass the similarity floor for the variant query.
	embed := func(text string) []float64 {
		switch {
		case strings.Contains(text, "VRX271"):
			return t3Vector(1, 0)
		case strings.Contains(text, "porcelain"):
			return t3Vector(0, 1)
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
		t.Fatalf("expected both fixture texts pending for embedding, got %d", len(batch))
	}
	if err := f.store.WriteTextVecBatch(ctx, ProductTextSpace, now, batch); err != nil {
		t.Fatal(err)
	}
	f.store.productTextFloor = .72
	for _, tc := range []struct{ name, query, id, matched string }{
		{"X2_legacy_v1_in_mixed_scope", "porcelain", "t2-legacy-product", legacyText},
		{"X7_variant_only_query", "VRX271", productobs.ProductID(pushStore, pushOne), variantText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := f.store.SearchProductTexts(t.Context(), embed(tc.query), pushDomain, 10, nil)
			if err != nil || got.Partial || len(got.Hits) != 1 || got.Hits[0].ID != tc.id ||
				len(got.Hits[0].Matched) != 1 || got.Hits[0].Matched[0].Text != tc.matched {
				t.Fatalf("search = %+v, %v, want only %s with full coverage", got, err, tc.id)
			}
		})
	}
}
