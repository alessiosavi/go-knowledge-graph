package graph

import "testing"

func TestParseDocumentPart(t *testing.T) {
	tests := []struct {
		name, kind, source string
		want               DocumentPart
	}{
		{"prefix", "file", "fixtures/acme-catalogue-p001-008", DocumentPart{"fixtures/acme-catalogue", "", 1, 8}},
		{"extension", "file", "fixtures/acme-catalogue-p009-016.pdf", DocumentPart{"fixtures/acme-catalogue", ".pdf", 9, 16}},
		{"no prefix", "file", "acme-catalogue-p001-008", DocumentPart{"acme-catalogue", "", 1, 8}},
		{"six digits", "file", "acme-catalogue-p099999-100000", DocumentPart{"acme-catalogue", "", 99999, 100000}},
		{"single page", "file", "acme-catalogue-p005-005", DocumentPart{"acme-catalogue", "", 5, 5}},
		{"mixed case alphanumeric extension", "file", "acme-catalogue-p00001-008.PdF2", DocumentPart{"acme-catalogue", ".PdF2", 1, 8}},
		{"dot in base", "file", "acme-catalogue.pdf-p001-008", DocumentPart{"acme-catalogue.pdf", "", 1, 8}},
		{"zero start", "file", "acme-catalogue-p000-008", DocumentPart{}},
		{"reversed", "file", "acme-catalogue-p009-008", DocumentPart{}},
		{"end above maximum", "file", "acme-catalogue-p001-100001", DocumentPart{}},
		{"two digits", "file", "acme-catalogue-p01-08", DocumentPart{}},
		{"seven digits", "file", "acme-catalogue-p0000001-008", DocumentPart{}},
		{"uppercase p", "file", "acme-catalogue-P001-008", DocumentPart{}},
		{"non-ASCII digits", "file", "acme-catalogue-p００１-008", DocumentPart{}},
		{"query in prefix", "file", "fixtures?archive/acme-catalogue-p001-008", DocumentPart{}},
		{"query in segment", "file", "acme-catalogue-p001-008?download=1", DocumentPart{}},
		{"fragment in prefix", "file", "fixtures#archive/acme-catalogue-p001-008", DocumentPart{}},
		{"fragment in segment", "file", "acme-catalogue-p001-008#page", DocumentPart{}},
		{"non-file", "url", "acme-catalogue-p001-008", DocumentPart{}},
		{"empty segment", "file", "fixtures/", DocumentPart{}},
		{"empty base", "file", "fixtures/-p001-008", DocumentPart{}},
		{"extra suffix", "file", "acme-catalogue-p013-017-index", DocumentPart{}},
		{"long extension", "file", "acme-catalogue-p001-008.pdf123", DocumentPart{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ParseDocumentPart(tt.kind, tt.source)
			if ok != (tt.want != (DocumentPart{})) || got != tt.want {
				t.Errorf("ParseDocumentPart(%q, %q) = %+v, %t, want %+v", tt.kind, tt.source, got, ok, tt.want)
			}
		})
	}
}
