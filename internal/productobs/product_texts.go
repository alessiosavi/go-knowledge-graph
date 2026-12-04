package productobs

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	MaxProductTextKeyBytes = 256
	maxProductTextBytes    = 2048
)

// Attribute keys may contain any JSON string. Reserve keys longer than the
// attribute projection allows, so even a caller-supplied key cannot collide.
var variantTextKeyPrefix = "variant" + strings.Repeat(":", MaxProductTextKeyBytes-len("variant")+1)

//go:embed measure_units.txt
var productMeasureUnits string

var bareProductMeasure = productMeasurePattern()

func productMeasurePattern() *regexp.Regexp {
	units := strings.Fields(productMeasureUnits)
	for i, unit := range units {
		// The Python reference's case-insensitive matching includes dotted and dotless I.
		units[i] = strings.ReplaceAll(regexp.QuoteMeta(unit), "i", "[iİı]")
	}
	return regexp.MustCompile(`(?i)^[<>≤≥~]? *` + number +
		`(?: *[-–x×/] *` + number + `)? *(?:` + strings.Join(units, "|") + `)?\.?$`)
}

// ProductText is one projected text and its source key.
type ProductText struct {
	Key       string
	Text      string
	Truncated bool
}

// ProductTextStats counts attributes skipped for their value or key length,
// and how many emitted texts were truncated. A skipped key counts once.
type ProductTextStats struct {
	SkippedValues int
	SkippedKeys   int
	Truncated     int
}

// ProductTexts projects eligible attributes in raw-key order, then variant
// texts in record order. Each source retains its own entry.
func ProductTexts(record Record) ([]ProductText, ProductTextStats) {
	texts := make([]ProductText, 0, min(len(record.Attributes), MaxImportAttributes)+len(record.Variants))
	var stats ProductTextStats
	for _, key := range slices.Sorted(maps.Keys(record.Attributes)) {
		if len(key) > MaxProductTextKeyBytes {
			stats.SkippedKeys++
			continue
		}
		value := record.Attributes[key]
		// Collapse whitespace only for classification. Search text keeps the
		// original value, including its original whitespace.
		measure := strings.Join(strings.FieldsFunc(value, isSpace), " ")
		if measure == "" || bareProductMeasure.MatchString(measure) {
			stats.SkippedValues++
			continue
		}

		prefix := strings.ReplaceAll(key, "_", " ") + ": "
		texts = append(texts, stats.projectText(key, prefix, value))
		if len(texts) == MaxImportAttributes {
			break
		}
	}
	for position, variant := range record.Variants {
		parts := make([]string, 0, 3)
		for _, part := range []string{variant.SKU, variant.Option, variant.Title} {
			if nonempty(part) {
				parts = append(parts, part)
			}
		}
		if len(parts) != 0 {
			key := variantTextKeyPrefix + strconv.Itoa(position)
			texts = append(texts, stats.projectText(key, "variant: ", strings.Join(parts, " | ")))
		}
	}
	return texts, stats
}

func (s *ProductTextStats) projectText(key, prefix, value string) ProductText {
	limit := maxProductTextBytes - len(prefix)
	truncated := len(value) > limit
	if truncated {
		s.Truncated++
		for limit > 0 && !utf8.RuneStart(value[limit]) {
			limit--
		}
		value = value[:limit]
	}
	return ProductText{Key: key, Text: prefix + value, Truncated: truncated}
}

// ProductTextID returns the first 32 hex digits of the SHA-256 of the
// store and text separated by a zero byte.
func ProductTextID(store, text string) string {
	digest := sha256.Sum256([]byte(store + "\x00" + text))
	return hex.EncodeToString(digest[:16])
}

// ProductTextVecID returns the store-independent vec_id, the first 32 hex
// digits of the SHA-256 of the text.
func ProductTextVecID(text string) string {
	digest := sha256.Sum256([]byte(text))
	return hex.EncodeToString(digest[:16])
}
