package vocabulary

import "testing"

func TestReadingEligibleProductTypeFields(t *testing.T) {
	r := Reading{ProductTypeAny: []string{"contra-angle", "spindle"}, RequireAny: []string{"1:5"}}
	for _, tc := range []struct {
		name string
		p    ProductRecord
		want bool
	}{
		{"folded_category_substring", ProductRecord{Category: "Precision CONTRA ÁNGLES", Title: "Model 1:5"}, true},
		{"subcategory", ProductRecord{Subcategory: "Contra angle heads", Title: "Model 1:5"}, true},
		{"product_type", ProductRecord{ProductType: "Contra-angle", Title: "Model 1:5"}, true},
		{"title", ProductRecord{Title: "Contra angle head 1:5"}, true},
		{"alternative_type", ProductRecord{Title: "Spindle 1:5"}, true},
		{"feature_not_used_for_type", ProductRecord{Title: "Model 1:5", FeatureValues: []string{"Contra angle"}}, false},
		{"metadata_not_used_for_token", ProductRecord{Category: "Contra angle 1:5", Subcategory: "1:5", ProductType: "1:5"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := r.Eligible(tc.p); got != tc.want {
				t.Fatalf("Eligible(%+v) = %t, want %t", tc.p, got, tc.want)
			}
		})
	}
}

func TestReadingEligibleWholeTokens(t *testing.T) {
	r := Reading{ProductTypeAny: []string{"fixture adapter"}, RequireAny: []string{"1:5", "25", "N.25", "café"}}
	for _, tc := range []struct {
		name, value string
		want        bool
	}{
		{"ratio", "Ratio 1:5", true},
		{"spaced_number", "no. 25", true},
		{"dotted_number", "n.25", true},
		{"edge_colons_and_periods", ":.n.25.:", true},
		{"folded_token", "CAFÉ", true},
		{"outside_token_chars_are_separators", "rate=[1:5]/fast", true},
		{"longer_ratio", "1:50", false},
		{"longer_number", "no. 250", false},
		{"longer_dotted_number", "n.250", false},
		{"colon_inside_token", "x:1:5", false},
		{"period_inside_token", "rev.n.25", false},
		{"digit_suffix_in_mixed_token", "x25", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := ProductRecord{Category: "Fixture adapter", FeatureValues: []string{tc.value}}
			if got := r.Eligible(p); got != tc.want {
				t.Fatalf("Eligible(%q) = %t, want %t", tc.value, got, tc.want)
			}
		})
	}
}

func TestReadingEligibleUsesOwnFullRecord(t *testing.T) {
	r := Reading{ProductTypeAny: []string{"fixture adapter"}, RequireAny: []string{"1:5"}}
	features := make([]string, 46)
	features[45] = "Gear ratio 1:5"
	t.Run("feature_index_45_review_focus_4", func(t *testing.T) {
		p := ProductRecord{Title: "Fixture adapter series A", FeatureValues: features}
		if !r.Eligible(p) {
			t.Fatal("index 45 on this product should count")
		}
	})
	t.Run("mixed_ratio_sibling_does_not_qualify", func(t *testing.T) {
		p := ProductRecord{Title: "Fixture adapter series A", FeatureValues: []string{"Gear ratio 1:1"}}
		if r.Eligible(p) {
			t.Fatal("the 1:1 product lacks the required token on its own record")
		}
	})
}
