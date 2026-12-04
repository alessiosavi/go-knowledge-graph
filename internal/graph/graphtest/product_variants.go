package graphtest

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

const (
	VariantDomain = "variant-fixture"
	VariantStore  = "variant-fixture.test"
	VariantOwner  = VariantStore + ":root"
	VariantMember = VariantStore + ":member"
	VariantRecord = `{"store":"variant-fixture.test","product_id":"variant-fixture.test:root","title":"Implant kit","brand":"","category":"","subcategory":"","link":"","product_type":null,"attributes":{},"page_specs":null,"variants":[{"id":"variant-fixture.test:member","title":"Size small","option":"Small","sku":"KIT-S","link":""}]}`
)

// ProductVariantSnapshot imports a one-owner snapshot with a single member ID.
func ProductVariantSnapshot(t testing.TB) *graph.Store {
	t.Helper()
	st := Store(t)
	run := lookupFixtureQuery(t)
	const pointers = `MATCH (m:GkgMeta) WHERE m.id IN ['product_release','feature_registry_import']`
	prior := run(pointers+` RETURN properties(m)`, nil)
	const registry = `{"schema":"gkg-features/v1","features":[{"id":"variant_fixture_code","name":"Code","definition":"Fixture code","kind":"code","cardinality":"single","checkability":"page_checkable","measure":null}],"stores":{"variant-fixture.test":{"keys":{"sku":{"feature":"variant_fixture_code","separator":null,"source_labels":["SKU"],"dev_evidence":5,"numeric_search":false}},"ignore":{},"deferred":[]}}}`
	reg, err := st.ImportFeatureRegistry(t.Context(), []byte(registry))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal(map[string]any{
		"registry_rev": reg.Rev, "registry_sha256": reg.Digest,
		"store_domains": map[string]string{VariantStore: VariantDomain},
	})
	if err != nil {
		t.Fatal(err)
	}
	params := map[string]any{"store": VariantStore, "domain": VariantDomain, "rev": reg.Rev,
		"manifest": string(manifest), "digest": fmt.Sprintf("%x", sha256.Sum256(manifest))}
	t.Cleanup(func() {
		run(`MATCH (n) WHERE n.store=$store OR (n:Domain OR n:ProductRelease) AND n.id=$domain
		OR (n:FeatureRegistry OR n:FeatureRev) AND n.rev=$rev DETACH DELETE n`, params)
		run(pointers+` DELETE m`, nil)
		for _, row := range prior {
			run(`CREATE (m:GkgMeta) SET m=$props`, map[string]any{"props": row.Values[0]})
		}
	})
	run(`CREATE (:Domain {id:$domain}), (:ProductStore {store:$store,domain:$domain}),
       (:ProductRelease {id:$domain,state:'active',registry_rev:$rev,manifest_json:$manifest,manifest_digest:$digest})
WITH 1 AS seeded
MERGE (m:GkgMeta {id:'product_release'})
SET m.value=$domain, m.activation_seq=coalesce(m.activation_seq,0)+1`, params)
	snapshot := VariantRecord + "\n"
	report := graph.ProductImportReport{SnapshotDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(snapshot)))}
	input := graph.ProductSnapshotInput{Store: VariantStore, Release: VariantDomain, Seq: 1}
	if err := st.ImportProductSnapshot(t.Context(), input, strings.NewReader(snapshot), &report, nil); err != nil || report.Status != "imported" {
		t.Fatalf("import variant snapshot: %s, %v", report.Status, err)
	}
	return st
}
