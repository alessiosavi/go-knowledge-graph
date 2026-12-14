package evalgate

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRound3ExactManifestDecimals(t *testing.T) {
	for _, tc := range []struct {
		name, thresholds string
		prepare          func(*gateFixture)
		want             Status
		rule             string
	}{
		{"rounded floor", `{"t1":1,"t2":0.25,"floor":3.0000000000000001}`, nil, Incomplete, "validation"},
		{"rounded right card loss", `{"t1":0.99999999999999999,"t2":0.25,"floor":2}`, loseRightCard, Incomplete, "validation"},
		{"rounded wrong card gain", `{"t1":1,"t2":0.499999999999999999,"floor":3}`, gainWrongCard, Incomplete, "validation"},
		{"floor above mean", `{"t1":1,"t2":0.25,"floor":3.000001}`, nil, Incomplete, "control"},
		{"right card loss above threshold", `{"t1":0.999999,"t2":0.25,"floor":2}`, loseRightCard, Fail, "a"},
		{"wrong card gain above threshold", `{"t1":1,"t2":0.499999,"floor":3}`, gainWrongCard, Fail, "b"},
		{"thresholds at the boundary", `{"t1":1.000000,"t2":5e-1,"floor":3.000000}`, gainWrongCard, Pass, ""},
		{"too many fractional places after exponent", `{"t1":1e-7,"t2":0.25,"floor":2}`, nil, Incomplete, "validation"},
		{"trailing zero beyond precision", `{"t1":1.0000000,"t2":0.25,"floor":2}`, nil, Incomplete, "validation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateFixture()
			if err := json.Unmarshal([]byte(`{"thresholds":`+tc.thresholds+`}`), &f.manifest); err != nil {
				t.Fatal(err)
			}
			if tc.prepare != nil {
				tc.prepare(&f)
			}
			assertVerdict(t, f.decide(), tc.want, tc.rule)
		})
	}
}

func loseRightCard(f *gateFixture) {
	for _, inv := range f.candidate {
		for i := range inv.Rows {
			inv.Rows[i].Response.Products = inv.Rows[i].Response.Products[:2]
		}
	}
}

func gainWrongCard(f *gateFixture) {
	for _, inv := range f.candidate {
		inv.Rows[0].Response.Products = append(inv.Rows[0].Response.Products, Card{ProductID: "wrong", Title: "Wrong card"})
	}
}

func TestRound3ManifestDigestPreservesDecimalText(t *testing.T) {
	const wire = `{"version":0,"domain":"","kind":"","sets":null,"gold":"","rubrics":"","thresholds":{"t1":1.000000,"t2":25E-2,"floor":2.00},"files":null}`
	var m Manifest
	if err := json.Unmarshal([]byte(wire), &m); err != nil {
		t.Fatal(err)
	}
	if got, err := m.Digest(); err != nil || got != sha256Hex([]byte(wire)) {
		t.Fatalf("digest = %q, %v, want hash of the manifest with the original threshold text", got, err)
	}
}

func TestRound3RequiredResponseIdentities(t *testing.T) {
	const id = `"id":"ask_000000000000000000000000",`
	const passage = `"passages":[{"chunk_id":"0123456789abcdef0123456789abcdef"}]`
	wire := strings.Replace(reviewRow, `"passages":[]`, passage, 1)
	base := reviewDecode(t, wire)
	if base.Error {
		t.Fatal("control row failed to decode")
	}
	candidate := strings.Replace(wire, `"arm":"base"`, `"arm":"candidate"`, 1)
	for _, tc := range []struct{ name, field, replacement string }{
		{"missing response ID", id, ""},
		{"null response ID", id, `"id":null,`},
		{"missing chunk ID", passage, `"passages":[{}]`},
		{"null chunk ID", passage, `"passages":[{"chunk_id":null}]`},
		{"null passage", passage, `"passages":[null]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := reviewDecode(t, strings.Replace(candidate, tc.field, tc.replacement, 1))
			if !row.Error {
				t.Error("malformed response was accepted as an answer")
			}
			assertVerdict(t, reviewCompare(base, row, reviewCardLabels(), nil), Fail, "d")
		})
	}
}

func TestRound3MalformedCardHidesUnlabelledSibling(t *testing.T) {
	const collections = `"products":[{"product_id":"fixture:p1","title":"Fixture"}],"alternatives":[]`
	const valid = `{"product_id":"fixture:new","title":"New card"}`
	const malformed = `{"product_id":"fixture:bad"}`
	for _, tc := range []struct{ name, cards string }{
		{"product before malformed", `"products":[` + valid + `,` + malformed + `],"alternatives":[]`},
		{"product after malformed", `"products":[` + malformed + `,` + valid + `],"alternatives":[]`},
		{"alternative after malformed product", `"products":[` + malformed + `],"alternatives":[` + valid + `]`},
		{"product before malformed alternative", `"products":[` + valid + `],"alternatives":[` + malformed + `]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateFixture()
			f.manifest.Sets = append(f.manifest.Sets, SetSpec{Name: "other", Kind: "fixed", Repeats: 1})
			control := strings.Replace(reviewRow, `"status":"completed"`, `"status":"failed"`, 1)
			control = strings.Replace(control, collections, `"products":[],"alternatives":[]`, 1)
			base := reviewDecode(t, control)
			candidate := strings.Replace(reviewRow, `"arm":"base"`, `"arm":"candidate"`, 1)
			cand := reviewDecode(t, strings.Replace(candidate, collections, tc.cards, 1))
			if !base.Error || !cand.Error {
				t.Fatal("expected one non-normal error in each arm")
			}
			f.base = append(f.base, Invocation{Set: "other", Repeat: 1, Rows: []Row{base}})
			f.candidate = append(f.candidate, Invocation{Set: "other", Repeat: 1, Rows: []Row{cand}})
			v := f.decide()
			assertVerdict(t, v, NeedsLabels, "labels")
			if len(v.Reasons) != 1 || v.Reasons[0].ProductID != "fixture:new" {
				t.Fatalf("label requests = %+v, want only fixture:new", v.Reasons)
			}

			key := CardKey{Set: "other", RowID: cand.ID, ProductID: "fixture:new"}
			f.labels.Cards[key] = CardLabel{CardKey: key, Verdict: "wrong"}
			assertVerdict(t, f.decide(), Pass, "")
		})
	}
}
