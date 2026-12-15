package vocabulary

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/domain"
	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
)

var (
	passageID      = regexp.MustCompile(`^[0-9a-f]{32}-c[0-9]+$`)
	sha256Hex      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	graphProductID = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// Validate checks the version, evidence references, and bounds on curated text.
func Validate(v Vocabulary) error {
	if v.Version != 2 {
		return fmt.Errorf("vocabulary version must be 2")
	}
	if !domain.ValidDomain(v.Domain) {
		return fmt.Errorf("invalid vocabulary domain")
	}
	if v.Locale != "" {
		if err := validateText("locale", v.Locale, 0); err != nil {
			return err
		}
	}
	if len(v.Terms) < 1 || len(v.Terms) > 8 {
		return fmt.Errorf("vocabulary must contain 1 to 8 terms")
	}
	terms, readings := make(map[string]bool), make(map[string]bool)
	for i, term := range v.Terms {
		if err := validateTerm(term, terms, readings); err != nil {
			return fmt.Errorf("terms[%d]: %w", i, err)
		}
	}
	return nil
}

func validateTerm(term Term, terms, readings map[string]bool) error {
	if err := validateID(term.ID, terms); err != nil {
		return err
	}
	if len(term.Phrases) == 0 {
		return fmt.Errorf("phrases must contain at least one entry")
	}
	if err := validateFoldedTexts("phrases", term.Phrases, 40); err != nil {
		return err
	}
	if len(term.Readings) < 1 || len(term.Readings) > 4 {
		return fmt.Errorf("term must contain 1 to 4 readings")
	}
	for i, reading := range term.Readings {
		if err := validateReading(reading, readings); err != nil {
			return fmt.Errorf("readings[%d]: %w", i, err)
		}
	}
	if len(term.Readings) > 1 {
		return validateSelectors(&term)
	}
	return nil
}

func validateSelectors(term *Term) error {
	// A bare term mention establishes the context for a selector-only reply.
	priorMention := []string{Fold(term.Phrases[0])}
	for i := range term.Readings {
		reading := &term.Readings[i]
		resolvesReading := func(phrase string) bool {
			return term.match(Fold(phrase), priorMention).Reading == reading
		}
		if !slices.ContainsFunc(reading.PickPhrases, resolvesReading) &&
			!slices.ContainsFunc(reading.OtherTypePhrases, resolvesReading) {
			return fmt.Errorf("readings[%d] must have a pick phrase or other-type phrase that resolves it on its own", i)
		}
	}
	return nil
}

func validateReading(r Reading, ids map[string]bool) error {
	if err := validateID(r.ID, ids); err != nil {
		return err
	}
	if len(r.Passages) < 1 || len(r.Passages) > 2 {
		return fmt.Errorf("reading must contain 1 or 2 passages")
	}
	passages := make(map[string]bool, len(r.Passages))
	for i, ref := range r.Passages {
		if !passageID.MatchString(ref.ID) || !sha256Hex.MatchString(ref.SHA256) {
			return fmt.Errorf("passages[%d] must have a chunk id and a lowercase SHA-256", i)
		}
		if passages[ref.ID] {
			return fmt.Errorf("passages[%d] repeats a chunk id", i)
		}
		passages[ref.ID] = true
	}
	if (len(r.OtherTypePhrases) > 0) != (r.OtherTypeNote != "") {
		return fmt.Errorf("other_type_note is required exactly when other_type_phrases are present")
	}
	if r.OtherTypeNote != "" {
		if err := validateText("other_type_note", r.OtherTypeNote, 300); err != nil {
			return err
		}
	}
	for _, field := range []struct {
		name, value string
		max         int
	}{
		{"label", r.Label, 160},
		{"product_query", r.ProductQuery, 120},
	} {
		if err := validateText(field.name, field.value, field.max); err != nil {
			return err
		}
	}
	if len(r.ProductTypeAny) == 0 || len(r.RequireAny) == 0 {
		return fmt.Errorf("product_type_any and require_any must each contain an entry")
	}
	for _, field := range []struct {
		name   string
		values []string
		max    int
	}{
		{"pick_phrases", r.PickPhrases, 40},
		{"other_type_phrases", r.OtherTypePhrases, 40},
		{"product_type_any", r.ProductTypeAny, 0},
		{"require_any", r.RequireAny, 0},
	} {
		if err := validateFoldedTexts(field.name, field.values, field.max); err != nil {
			return err
		}
	}
	for i, value := range r.RequireAny {
		folded := Fold(value)
		if folded != strings.Trim(folded, ".:") || strings.ContainsFunc(folded, outsideToken) {
			return fmt.Errorf("require_any entry %d must fold to exactly one eligibility token", i)
		}
	}
	for i, record := range r.Records {
		if err := validateRecord(record); err != nil {
			return fmt.Errorf("records[%d]: %w", i, err)
		}
	}
	return nil
}

func validateRecord(record RecordCheck) error {
	for _, field := range []struct{ name, value string }{
		{"product_id", record.ProductID},
		{"text_key", record.TextKey},
		{"text_value", record.TextValue},
	} {
		if err := validateText(field.name, field.value, 0); err != nil {
			return err
		}
	}
	if !graphProductID.MatchString(record.ProductID) {
		if _, err := productobs.ImportIdentityPrefix(record.ProductID); err != nil {
			return fmt.Errorf("product_id must be a lowercase 32-hex graph id or a store-prefixed source identity")
		}
	}
	return nil
}

func validateID(id string, seen map[string]bool) error {
	if err := validateText("id", id, 0); err != nil {
		return err
	}
	if seen[id] {
		return fmt.Errorf("duplicate id")
	}
	seen[id] = true
	return nil
}

func validateFoldedTexts(field string, values []string, maxChars int) error {
	for i, value := range values {
		if err := validateText(field, value, maxChars); err != nil {
			return fmt.Errorf("entry %d: %w", i, err)
		}
		if Fold(value) == "" {
			return fmt.Errorf("%s entry %d must be nonempty after folding", field, i)
		}
	}
	return nil
}

func validateText(field, value string, maxChars int) error {
	if !utf8.ValidString(value) || strings.TrimSpace(value) == "" {
		return fmt.Errorf("%s must be nonempty UTF-8 text", field)
	}
	if maxChars > 0 && utf8.RuneCountInString(value) > maxChars {
		return fmt.Errorf("%s exceeds %d characters", field, maxChars)
	}
	if strings.ContainsAny(value, "«»`\u2028\u2029") || strings.Contains(value, "[[") ||
		strings.Contains(value, "]]") || strings.Contains(value, "New question:") || strings.ContainsFunc(value, unicode.IsControl) {
		return fmt.Errorf("%s contains a forbidden marker or control character", field)
	}
	return nil
}
