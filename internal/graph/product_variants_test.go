package graph

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
)

const variantMember = "push.test:member"

func recordWithVariants(record string, variants ...string) string {
	return strings.TrimSuffix(record, "}") + `,"variants":[` + strings.Join(variants, ",") + `]}`
}

func variantRecord(id string) string {
	return `{"id":"` + id + `","title":"Member","option":"Small","sku":"KIT-S","link":""}`
}

func TestProductVariantManualRefsR4aR4b(t *testing.T) {
	for _, tc := range []struct {
		name       string
		refs, want []string
	}{
		{"R4a_variant_only", []string{variantMember}, []string{pushOne}},
		{"R4b_mixed", []string{variantMember, pushOne, pushTwo}, []string{pushOne, pushTwo}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPushFixture(t)
			f.snapshot(pushA, 1, "imported",
				recordWithVariants(pageLinkRecord(pushOne, ""), variantRecord(variantMember)), pageLinkRecord(pushTwo, ""))
			manual := addProductLinkDocument(t, f.store, DocumentInput{
				Kind: "text", Source: "variant-ref-manual", Domain: pushDomain, ProductRefs: tc.refs,
			}, StatusDone)
			links, err := f.store.DocumentProductLinks(t.Context(), []string{manual})
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, p := range links[manual].Refs {
				ids = append(ids, p.ProductID)
			}
			slices.Sort(ids)
			if !slices.Equal(ids, tc.want) {
				t.Errorf("manual refs = %v, want %v", ids, tc.want)
			}
			for _, id := range tc.want {
				got := getLinkedProduct(t, f.store, id, pushDomain)
				if len(got.Pages) != 1 || got.Pages[0].ID != manual || !slices.Equal(got.Pages[0].Via, []string{"ref"}) {
					t.Errorf("pages for %s = %+v", id, got.Pages)
				}
			}
			reports, err := f.store.ReportProductPages(t.Context(), pushStore)
			want := len(tc.want)
			if err != nil || len(reports) != 1 || reports[0].Refs != want || reports[0].Total != want || reports[0].One != want {
				t.Errorf("pages report = %+v, %v, want %d owner associations", reports, err, want)
			}
		})
	}
}

func TestProductVariantSnapshotR2(t *testing.T) {
	f := newPushFixture(t)
	root, single := pageLinkRecord(pushOne, ""), pageLinkRecord(pushTwo, "")
	rows := []string{
		recordWithVariants(root, variantRecord(variantMember), variantRecord("push.test:medium"), variantRecord("push.test:large")),
		recordWithVariants(single, variantRecord(pushTwo)),
	}
	plain := f.snapshot(pushA, 1, "imported", root, single)
	report := f.snapshot(pushA, 2, "imported", rows...)
	params := map[string]any{"store": pushStore, "member": productobs.ProductID(pushStore, variantMember), "other": productobs.ProductID(pushStore, pushTwo)}
	state := func() [][]any {
		return f.query(`MATCH (v:ProductVariant {store:$store})
		OPTIONAL MATCH (p:Product)-[e:HAS_VARIANT]->(v)
		WITH v, collect(p.id) AS owners, count(e) AS edges
		RETURN properties(v), labels(v), owners, edges, v.id AS id ORDER BY id`, params)
	}
	want := state()
	if len(want) != 4 || report.VariantCount != 4 {
		t.Fatalf("variants = %v, report = %+v", want, report)
	}
	bytes := plain.PropertyBytes
	for _, row := range want {
		props := row[0].(map[string]any)
		bytes += productPropertyBytes(props)
		raw, owner := props["variant_id"].(string), pushOne
		if raw == pushTwo {
			owner = pushTwo
		}
		if props["id"] != productobs.ProductID(pushStore, raw) || !reflect.DeepEqual(row[1], []any{"ProductVariant"}) ||
			props["owner"] != productobs.ProductID(pushStore, owner) || !reflect.DeepEqual(row[2], []any{props["owner"]}) || row[3] != int64(1) {
			t.Fatalf("stored variant = %v", row)
		}
	}
	tally := f.query(`MATCH (s:ProductStore {store:$store}) MATCH (p:Product {store:$store})
	RETURN s.variant_count, s.prop_bytes, sum(p.prop_bytes)`, params)
	if report.PropertyBytes != bytes || !reflect.DeepEqual(tally, [][]any{{int64(4), int64(bytes), int64(bytes)}}) {
		t.Fatalf("snapshot bytes = %d, store tally = %v, want %d", report.PropertyBytes, tally, bytes)
	}
	rootDetail := getLinkedProduct(t, f.store, pushOne, "")
	var variants []string
	for _, variant := range rootDetail.Variants {
		variants = append(variants, variant.ProductID)
	}
	if !slices.Equal(variants, []string{variantMember, "push.test:medium", "push.test:large"}) {
		t.Errorf("position order = %v", variants)
	}
	singleDetail := getLinkedProduct(t, f.store, pushTwo, "")
	if singleDetail.SelectedVariant != "" || len(singleDetail.Variants) != 1 || singleDetail.Variants[0].ProductID != pushTwo {
		t.Errorf("self variant must be listed while exact lookup wins: %+v", singleDetail)
	}
	stores, err := f.store.ListProductStores(t.Context())
	wire, marshalErr := json.Marshal(stores)
	if err != nil || marshalErr != nil || !strings.Contains(string(wire), `"variant_count":4`) {
		t.Fatalf("store listing = %s, %v, %v", wire, err, marshalErr)
	}
	f.snapshot(pushA, 3, "unchanged", rows...)
	data := strings.ReplaceAll(rows[0], "\n", "") + "\n" + strings.ReplaceAll(rows[1], "\n", "") + "\n"
	seq := int64(3)
	for _, mutation := range []struct{ name, query string }{
		{"deleted", `MATCH (v:ProductVariant {id:$member}) DETACH DELETE v`},
		{"reparented", `MATCH (:Product)-[e:HAS_VARIANT]->(v:ProductVariant {id:$member}), (q:Product {id:$other})
		DELETE e CREATE (q)-[:HAS_VARIANT]->(v)`},
		{"orphan", `CREATE (:ProductVariant {id:'orphan', store:$store})`},
		{"two_edges", `MATCH (p:Product)-[:HAS_VARIANT]->(v:ProductVariant {id:$member}) CREATE (p)-[:HAS_VARIANT]->(v)`},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			f.query(mutation.query, params)
			seq++
			input := ProductSnapshotInput{Store: pushStore, Release: pushA, Seq: seq, TextsOnly: true}
			attempt := ProductImportReport{SnapshotDigest: productDigest([]byte(data))}
			err := f.store.ImportProductSnapshot(t.Context(), input, strings.NewReader(data), &attempt, nil)
			if !errors.Is(err, ErrProductData) || !strings.Contains(err.Error(), "-texts-only") {
				t.Errorf("texts-only with drift: %+v, %v", attempt, err)
			}
			f.snapshot(pushA, seq, "imported", rows...)
			if after := state(); !reflect.DeepEqual(after, want) {
				t.Errorf("same digest repair = %v, want %v", after, want)
			}
		})
	}
	for _, conflict := range [][]string{
		{rows[0], recordWithVariants(single, variantRecord(variantMember))},
		{recordWithVariants(root, variantRecord(pushTwo)), single},
		{single, recordWithVariants(root, variantRecord(pushTwo))},
	} {
		_, err := f.importRows(f.store, pushA, seq+1, nil, conflict...)
		if !errors.Is(err, ErrProductData) || !strings.Contains(err.Error(), "conflict") || !reflect.DeepEqual(state(), want) {
			t.Errorf("conflicting ownership changed the snapshot or was not rejected: %v", err)
		}
	}
	f.snapshot(pushA, seq+1, "imported", recordWithVariants(single, variantRecord(variantMember)), root)
	if owner := f.query(`MATCH (p:Product)-[:HAS_VARIANT]->(:ProductVariant {id:$member}) RETURN p.product_id`, params); !reflect.DeepEqual(owner, [][]any{{pushTwo}}) {
		t.Errorf("regrouped variant owner = %v, want %s", owner, pushTwo)
	}
	f.snapshot(pushA, seq+2, "imported", root, single)
	if got := state(); len(got) != 0 {
		t.Errorf("variant-free replacement left %v", got)
	}
}

func TestProductVariantDeletesAndRefusalsR3(t *testing.T) {
	f := newPushFixture(t)
	plain := pageLinkRecord(pushOne, "")
	root := recordWithVariants(plain, variantRecord(variantMember))
	f.snapshot(pushA, 1, "imported", root)
	ctx := t.Context()
	manual := addProductLinkDocument(t, f.store, DocumentInput{
		Kind: "text", Source: "variant-push-manual", Domain: pushDomain, ProductRefs: []string{variantMember},
	}, StatusDone)
	params := map[string]any{"store": pushStore, "owner": productobs.ProductID(pushStore, pushOne)}
	state := func() [][]any {
		return f.query(`MATCH (s:ProductStore {store:$store})
		RETURN s.seen_seq, s.product_count, s.variant_count,
		EXISTS { MATCH (:Product {id:$owner})-[:HAS_VARIANT]->(:ProductVariant) }`, params)
	}
	f.put(2, root, "updated")
	before := state()
	for _, record := range []string{plain, pageLinkRecord(variantMember, "")} {
		_, err := f.store.PushProduct(ctx, 3, []byte(record))
		var mutation *ProductMutationError
		if !errors.As(err, &mutation) || mutation.Status != "variant_conflict" {
			t.Errorf("variant-free push: %v, want variant_conflict", err)
		}
	}
	linked, err := f.store.DocumentProductLinks(ctx, []string{manual})
	if after := state(); !reflect.DeepEqual(after, before) || err != nil || len(linked[manual].Refs) != 1 || linked[manual].Refs[0].ProductID != pushOne {
		t.Errorf("refusals changed state or manual resolution: before %v, after %v, refs %+v, err %v", before, after, linked, err)
	}
	orphan := func(owner string) {
		f.query(`CREATE (:ProductVariant {id:'orphan', store:$store, owner:$owner})`, map[string]any{"store": pushStore, "owner": owner})
	}
	assertEmpty := func() {
		t.Helper()
		if rows := f.query(`MATCH (v:ProductVariant {store:$store}) RETURN count(v)`, params); rows[0][0] != int64(0) {
			t.Errorf("variants remain: %v", rows)
		}
	}
	f.put(3, recordWithVariants(plain), "updated")
	assertEmpty()
	f.put(4, root, "updated")
	orphan(params["owner"].(string))
	f.remove(5, pushOne, "deleted")
	assertEmpty()
	if got := state(); !reflect.DeepEqual(got, [][]any{{int64(5), int64(0), int64(0), false}}) {
		t.Errorf("remove tally = %v", got)
	}
	f.snapshot(pushA, 6, "imported", root)
	orphan("removed-owner")
	if err := f.store.DeleteProductStore(ctx, pushStore); err != nil {
		t.Fatal(err)
	}
	assertEmpty()
	orphan("removed-owner")
	if err := f.store.UnbindProductStore(ctx, pushStore); err != nil {
		t.Fatal(err)
	}
	assertEmpty()
}

func TestProductPushReclaimsOrphanVariantID(t *testing.T) {
	f := newPushFixture(t)
	root := recordWithVariants(pageLinkRecord(pushOne, ""), variantRecord(variantMember))
	f.snapshot(pushA, 1, "imported", root)
	params := map[string]any{
		"store": pushStore, "owner": productobs.ProductID(pushStore, pushOne), "member": productobs.ProductID(pushStore, variantMember),
	}
	// Simulate an older binary removing a product without deleting its variants.
	f.query(`MATCH (p:Product {id:$owner}) DETACH DELETE p`, params)
	variantCount := func() any {
		return f.query(`MATCH (v:ProductVariant {id:$member}) RETURN count(v)`, params)[0][0]
	}
	if got := variantCount(); got != int64(1) {
		t.Fatalf("legacy delete left %v variants, want one orphan", got)
	}
	f.put(2, pageLinkRecord(variantMember, ""), "created")
	if got := variantCount(); got != int64(0) {
		t.Errorf("PUT left %v variants with the target ID, want zero", got)
	}
	tally := f.query(`MATCH (s:ProductStore {store:$store}), (p:Product {id:$member})
		RETURN s.seen_seq, s.product_count, s.variant_count, s.edge_count, s.prop_bytes = p.prop_bytes`, params)
	if want := [][]any{{int64(2), int64(1), int64(0), int64(0), true}}; !reflect.DeepEqual(tally, want) {
		t.Errorf("PUT tally = %v, want %v", tally, want)
	}
}

func TestProductVariantStoreCapsR6(t *testing.T) {
	f := newPushFixture(t)
	for _, tc := range []struct {
		name, reason, field string
		variants, perRow    int
		storeCap            bool
	}{
		{"count", "50,000 variants", "", 50001, 256, true},
		// The property budget is rejected the same way with or without variants.
		{"bytes", "64 MiB", strings.Repeat("x", 1024), 17000, 15, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rows []string
			for i := 0; i < tc.variants; {
				owner := fmt.Sprintf("%s:root-%d", pushStore, i)
				var variants []string
				for end := min(i+tc.perRow, tc.variants); i < end; i++ {
					variants = append(variants, fmt.Sprintf(`{"id":"%s:v%d","title":%q,"option":%q,"sku":%q,"link":%q}`, pushStore, i, tc.field, tc.field, tc.field, tc.field))
				}
				rows = append(rows, recordWithVariants(pushRecord(owner, "", "null", `{}`), variants...))
			}
			_, err := f.importRows(f.store, pushA, 1, nil, rows...)
			var mutation *ProductMutationError
			storeCap := errors.As(err, &mutation) && mutation.Status == "store_cap"
			if err == nil || !strings.Contains(err.Error(), tc.reason) || storeCap != tc.storeCap || !errors.Is(err, ErrProductData) {
				t.Errorf("cap error = %v, want %s (store_cap %v, product data rejection)", err, tc.reason, tc.storeCap)
			}
		})
	}
	if got := f.query(`MATCH (s:ProductStore {store:$store}) RETURN s.seen_seq,
		EXISTS { MATCH (:ProductVariant {store:$store}) }, EXISTS { MATCH (:Product {store:$store}) }`,
		map[string]any{"store": pushStore}); !reflect.DeepEqual(got, [][]any{{int64(0), false, false}}) {
		t.Errorf("cap refusal changed the graph: %v", got)
	}
}

func TestProductVariantCardsResolveOwner(t *testing.T) {
	f := newPushFixture(t)
	f.snapshot(pushA, 1, "imported", recordWithVariants(pageLinkRecord(pushOne, ""), variantRecord(variantMember)))
	memberID := productobs.ProductID(pushStore, variantMember)
	for _, ids := range [][]string{{variantMember}, {pushOne, variantMember}, {memberID}} {
		cards, err := f.store.ProductCards(t.Context(), pushDomain, ids, 1)
		if err != nil || len(cards.Cards) != 1 || cards.Cards[pushOne].ProductID != pushOne {
			t.Errorf("cards for %v = %+v, %v, want one card keyed by owner", ids, cards, err)
		}
		for _, id := range ids {
			if cards.Resolved[id] != pushOne {
				t.Errorf("lookup %q resolved to %q, want %q", id, cards.Resolved[id], pushOne)
			}
		}
	}
	displays, err := f.store.ProductLinkDisplays(t.Context(), []string{memberID})
	if err != nil || len(displays) != 1 || displays[memberID].ProductID != pushOne || displays[memberID].StoreDomain != pushDomain {
		t.Errorf("display for variant = %+v, %v, want the owner keyed by requested graph ID", displays, err)
	}
}
