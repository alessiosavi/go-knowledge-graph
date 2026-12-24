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
	return r.EligibilityFailure(p) == ""
}

// EligibilityFailure returns the first unmet rule, or an empty string.
func (r Reading) EligibilityFailure(p ProductRecord) string {
	title := Fold(p.Title)
	fields := []string{Fold(p.Category), Fold(p.Subcategory), Fold(p.ProductType), title}
	if !slices.ContainsFunc(r.ProductTypeAny, func(wanted string) bool {
		folded := Fold(wanted)
		return folded != "" && slices.ContainsFunc(fields, func(field string) bool {
			return strings.Contains(field, folded)
		})
	}) {
		return "product_type_any"
	}

	required := make(map[string]bool, len(r.RequireAny))
	for _, value := range r.RequireAny {
		required[Fold(value)] = true
	}
	if hasRequiredToken(title, required) || slices.ContainsFunc(p.FeatureValues, func(value string) bool {
		return hasRequiredToken(Fold(value), required)
	}) {
		return ""
	}
	return "require_any"
}

func hasRequiredToken(text string, required map[string]bool) bool {
	for token := range strings.FieldsFuncSeq(text, outsideToken) {
		if token = strings.Trim(token, ".:"); token != "" && required[token] {
			return true
		}
	}
	return false
}

func outsideToken(r rune) bool {
	return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == ':' || r == '.')
}
