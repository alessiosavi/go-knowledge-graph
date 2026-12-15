package vocabulary

import (
	"slices"
	"strings"
)

// ProductRecord contains searchable text from a single product record.
// FeatureValues contains all feature values before display limits are applied.
type ProductRecord struct {
	Category, Subcategory, ProductType, Title string
	FeatureValues                             []string
}

// Eligible requires both a matching product type and a required token on the record.
func (r Reading) Eligible(p ProductRecord) bool {
	title := Fold(p.Title)
	fields := []string{Fold(p.Category), Fold(p.Subcategory), Fold(p.ProductType), title}
	if !slices.ContainsFunc(r.ProductTypeAny, func(wanted string) bool {
		folded := Fold(wanted)
		return folded != "" && slices.ContainsFunc(fields, func(field string) bool {
			return strings.Contains(field, folded)
		})
	}) {
		return false
	}

	required := make(map[string]bool, len(r.RequireAny))
	for _, value := range r.RequireAny {
		required[Fold(value)] = true
	}
	if hasRequiredToken(title, required) {
		return true
	}
	return slices.ContainsFunc(p.FeatureValues, func(value string) bool {
		return hasRequiredToken(Fold(value), required)
	})
}

func hasRequiredToken(text string, required map[string]bool) bool {
	for token := range strings.FieldsFuncSeq(text, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == ':' || r == '.')
	}) {
		if token = strings.Trim(token, ".:"); token != "" && required[token] {
			return true
		}
	}
	return false
}
