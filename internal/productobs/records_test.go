package productobs

import (
	"fmt"
	"strings"
	"testing"
)

func TestImportIdentityPrefixMatchesImporter(t *testing.T) {
	for _, tc := range []struct {
		id, store string
		valid     bool
	}{
		{"shop.example:123", "shop.example", true},
		{"shop.example:", "shop.example", true},
		{"shop.example:prefix:tail", "shop.example", true},
		{"shop.example", "shop.example", false},
		{":123", "", false},
		{"SHOP.example:123", "SHOP.example", false},
		{"shop.example:" + strings.Repeat("a", 1024), "shop.example", true},
	} {
		prefix, err := ImportIdentityPrefix(tc.id)
		if (err == nil) != tc.valid || (tc.valid && prefix != tc.store) {
			t.Errorf("prefix for %q = %q, %v", tc.id, prefix, err)
		}
		raw := fmt.Sprintf(`{"store":%q,"product_id":%q,"title":"a","brand":"b","category":"c","subcategory":"d","link":"l","product_type":null,"attributes":{},"page_specs":null}`, tc.store, tc.id)
		records, err := ReadRecords(strings.NewReader(raw))
		if (err == nil) != tc.valid || (tc.valid && (len(records) != 1 || records[0].ProductID != tc.id)) {
			t.Errorf("ReadRecords for %q: records = %+v, err = %v", tc.id, records, err)
		}
		_, err = ParseImportRecord([]byte(raw))
		cappedValid := tc.valid && len(tc.id) <= MaxImportIdentityBytes
		if (err == nil) != cappedValid {
			t.Errorf("ParseImportRecord for %q: err = %v, want valid %v", tc.id, err, cappedValid)
		}
	}
}

func TestParseProductVariantsR1(t *testing.T) {
	const base = `{"store":"shop.example","product_id":"shop.example:root","title":"Kit","brand":"","category":"","subcategory":"","link":"","product_type":null,"attributes":{},"page_specs":null}`
	const member = `{"id":"shop.example:member","title":"Small kit","option":"Small","sku":"KIT-S","link":""}`
	parse := func(variants string) (Record, error) {
		return ParseImportRecord([]byte(strings.TrimSuffix(base, "}") + variants + "}"))
	}
	for _, suffix := range []string{"", `,"variants":[]`} {
		got, err := parse(suffix)
		if err != nil || got.Store != "shop.example" || got.ProductID != "shop.example:root" || got.Title != "Kit" || got.Attributes == nil || got.Variants != nil {
			t.Errorf("legacy record with optional suffix %q: %+v, %v", suffix, got, err)
		}
	}
	got, err := parse(`,"variants":[` + member + `]`)
	want := Variant{ID: "shop.example:member", Title: "Small kit", Option: "Small", SKU: "KIT-S"}
	if err != nil || len(got.Variants) != 1 || got.Variants[0] != want {
		t.Fatalf("valid variant: %+v, %v", got.Variants, err)
	}
	var many []string
	for i := range 257 {
		many = append(many, strings.Replace(member, "member", fmt.Sprint(i), 1))
	}
	for _, tc := range []struct{ name, items, field string }{
		{"extra", strings.TrimSuffix(member, "}") + `,"other":""}`, "variants[0]"},
		{"missing", strings.Replace(member, `,"link":""`, "", 1), "variants[0]"},
		{"non-string", strings.Replace(member, `"KIT-S"`, "null", 1), "variants[0].sku"},
		{"foreign", strings.Replace(member, "shop.example", "other.example", 1), "variants[0].id"},
		{"empty_suffix", strings.Replace(member, ":member", ":", 1), "variants[0].id"},
		{"duplicate", member + "," + member, "variants[1].id"},
		{"count", strings.Join(many, ","), "variants"},
		{"long_title", strings.Replace(member, "Small kit", strings.Repeat("é", 513), 1), "variants[0].title"},
		{"long_id", strings.Replace(member, "member", strings.Repeat("a", 1024), 1), "variants[0].id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parse(`,"variants":[` + tc.items + `]`); err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Errorf("error = %v, want %s", err, tc.field)
			}
		})
	}
	if _, err := parse(`,"variants":null`); err == nil || !strings.Contains(err.Error(), "variants") {
		t.Errorf("null variants: %v", err)
	}
}
