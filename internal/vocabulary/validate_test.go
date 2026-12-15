package vocabulary

import (
	"fmt"
	"strings"
	"testing"
)

func validVocabulary() Vocabulary {
	return Vocabulary{Domain: "fixture-domain", Version: 2, Locale: "en", Terms: []Term{{
		ID: "term-a", Phrases: []string{"sample term"}, Readings: []Reading{{
			ID: "reading-a", Label: "Sample reading", PickPhrases: []string{"pick sample"},
			OtherTypePhrases: []string{"other sample"}, OtherTypeNote: "Sample note",
			Passages:     []PassageRef{{ID: strings.Repeat("a", 32) + "-c0", SHA256: testDigest("source text")}},
			Records:      []RecordCheck{{ProductID: "catalogue.invalid:sample", TextKey: "sample_property", TextValue: "sample value"}},
			ProductQuery: "sample query", ProductTypeAny: []string{"sample type"}, RequireAny: []string{"sample"},
		}},
	}}}
}

func invalidVocabularyCases() map[string]func(*Vocabulary) {
	term := func(v *Vocabulary) *Term { return &v.Terms[0] }
	reading := func(v *Vocabulary) *Reading { return &term(v).Readings[0] }
	record := func(v *Vocabulary) *RecordCheck { return &reading(v).Records[0] }
	cases := map[string]func(*Vocabulary){
		"unknown_version": func(v *Vocabulary) { v.Version = 3 },
		"no_terms":        func(v *Vocabulary) { v.Terms = nil },
		"too_many_terms": func(v *Vocabulary) {
			for i := 1; i < 9; i++ {
				other := validVocabulary().Terms[0]
				other.ID, other.Readings[0].ID = fmt.Sprintf("term-%d", i), fmt.Sprintf("reading-%d", i)
				v.Terms = append(v.Terms, other)
			}
		},
		"duplicate_term": func(v *Vocabulary) {
			other := validVocabulary().Terms[0]
			other.Readings[0].ID = "other-reading"
			v.Terms = append(v.Terms, other)
		},
		"no_phrases":          func(v *Vocabulary) { term(v).Phrases = nil },
		"blank_phrase":        func(v *Vocabulary) { term(v).Phrases[0] = " " },
		"folded_empty_phrase": func(v *Vocabulary) { term(v).Phrases = append(term(v).Phrases, "---") },
		"long_phrase":         func(v *Vocabulary) { term(v).Phrases[0] = strings.Repeat("é", 41) },
		"no_readings":         func(v *Vocabulary) { term(v).Readings = nil },
		"too_many_readings": func(v *Vocabulary) {
			for i := 1; i < 5; i++ {
				other := *reading(v)
				other.ID = fmt.Sprintf("reading-%d", i)
				term(v).Readings = append(term(v).Readings, other)
			}
		},
		"duplicate_reading": func(v *Vocabulary) { term(v).Readings = append(term(v).Readings, *reading(v)) },
		"unselectable_reading": func(v *Vocabulary) {
			other := *reading(v)
			other.ID = "reading-b"
			other.PickPhrases, other.OtherTypePhrases, other.OtherTypeNote = nil, nil, ""
			term(v).Readings = append(term(v).Readings, other)
		},
		"long_pick":                 func(v *Vocabulary) { reading(v).PickPhrases[0] = strings.Repeat("a", 41) },
		"folded_empty_pick":         func(v *Vocabulary) { reading(v).PickPhrases[0] = "---" },
		"long_other_type":           func(v *Vocabulary) { reading(v).OtherTypePhrases[0] = strings.Repeat("a", 41) },
		"folded_empty_other_type":   func(v *Vocabulary) { reading(v).OtherTypePhrases[0] = "---" },
		"long_label":                func(v *Vocabulary) { reading(v).Label = strings.Repeat("a", 161) },
		"missing_note":              func(v *Vocabulary) { reading(v).OtherTypeNote = " " },
		"unpaired_note":             func(v *Vocabulary) { reading(v).OtherTypePhrases = nil },
		"long_note":                 func(v *Vocabulary) { reading(v).OtherTypeNote = strings.Repeat("a", 301) },
		"blank_query":               func(v *Vocabulary) { reading(v).ProductQuery = " " },
		"long_query":                func(v *Vocabulary) { reading(v).ProductQuery = strings.Repeat("a", 121) },
		"no_product_types":          func(v *Vocabulary) { reading(v).ProductTypeAny = nil },
		"blank_product_type":        func(v *Vocabulary) { reading(v).ProductTypeAny[0] = " " },
		"folded_empty_product_type": func(v *Vocabulary) { reading(v).ProductTypeAny[0] = "---" },
		"no_required_tokens":        func(v *Vocabulary) { reading(v).RequireAny = nil },
		"blank_token":               func(v *Vocabulary) { reading(v).RequireAny[0] = " " },
		"folded_empty_token":        func(v *Vocabulary) { reading(v).RequireAny[0] = "---" },
		"hyphenated_token":          func(v *Vocabulary) { reading(v).RequireAny[0] = "1-5" },
		"leading_dotted_token":      func(v *Vocabulary) { reading(v).RequireAny[0] = ".25" },
		"trailing_colon_token":      func(v *Vocabulary) { reading(v).RequireAny[0] = "a:" },
		"other_token_punctuation":   func(v *Vocabulary) { reading(v).RequireAny[0] = "a/b" },
		"no_passages":               func(v *Vocabulary) { reading(v).Passages = nil },
		"too_many_passages": func(v *Vocabulary) {
			for i := 1; i < 3; i++ {
				other := reading(v).Passages[0]
				other.ID = strings.Repeat("a", 32) + fmt.Sprintf("-c%d", i)
				reading(v).Passages = append(reading(v).Passages, other)
			}
		},
		"bad_passage_id":            func(v *Vocabulary) { reading(v).Passages[0].ID = strings.Repeat("a", 32) + "-cx" },
		"short_sha256":              func(v *Vocabulary) { reading(v).Passages[0].SHA256 = strings.Repeat("0", 63) },
		"nonhex_sha256":             func(v *Vocabulary) { reading(v).Passages[0].SHA256 = strings.Repeat("g", 64) },
		"uppercase_sha256":          func(v *Vocabulary) { reading(v).Passages[0].SHA256 = strings.Repeat("A", 64) },
		"unsafe_label":              func(v *Vocabulary) { reading(v).Label = "sample\nreading" },
		"unsafe_note":               func(v *Vocabulary) { reading(v).OtherTypeNote = "sample [[note" },
		"unsafe_query":              func(v *Vocabulary) { reading(v).ProductQuery = "sample `query" },
		"blank_record_product_id":   func(v *Vocabulary) { record(v).ProductID = " " },
		"bare_record_product_id":    func(v *Vocabulary) { record(v).ProductID = "sample" },
		"short_record_graph_id":     func(v *Vocabulary) { record(v).ProductID = strings.Repeat("a", 31) },
		"nonhex_record_graph_id":    func(v *Vocabulary) { record(v).ProductID = strings.Repeat("g", 32) },
		"uppercase_record_graph_id": func(v *Vocabulary) { record(v).ProductID = strings.Repeat("A1", 16) },
		"bad_record_store_prefix":   func(v *Vocabulary) { record(v).ProductID = "bad/store:sample" },
		"unsafe_record_product_id":  func(v *Vocabulary) { record(v).ProductID = "catalogue.invalid:sample\nother" },
		"blank_record_text_key":     func(v *Vocabulary) { record(v).TextKey = " " },
		"unsafe_record_text_key":    func(v *Vocabulary) { record(v).TextKey = "sample\nproperty" },
		"blank_record_text_value":   func(v *Vocabulary) { record(v).TextValue = " " },
		"unsafe_record_text_value":  func(v *Vocabulary) { record(v).TextValue = "sample ]] value" },
	}
	for name, token := range map[string]string{
		"left_guillemet": "«", "right_guillemet": "»", "opening_marker": "[[", "closing_marker": "]]",
		"backtick": "`", "line_separator": "\u2028", "paragraph_separator": "\u2029",
		"newline": "\n", "carriage_return": "\r", "tab": "\t", "other_control": "\u0085",
		"new_question_marker": "New question:",
	} {
		cases[fmt.Sprintf("phrase_%s", name)] = func(v *Vocabulary) { term(v).Phrases[0] = "sample " + token + " text" }
	}
	return cases
}

func TestValidateVocabulary(t *testing.T) {
	for name, mutate := range invalidVocabularyCases() {
		t.Run(name, func(t *testing.T) {
			v := validVocabulary()
			mutate(&v)
			if err := Validate(v); err == nil {
				t.Fatal("Validate accepted invalid vocabulary")
			}
		})
	}
	t.Run("record_graph_id", func(t *testing.T) {
		v := validVocabulary()
		v.Terms[0].Readings[0].Records[0].ProductID = strings.Repeat("a1", 16)
		if err := Validate(v); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("record_source_identity", func(t *testing.T) {
		v := validVocabulary()
		v.Terms[0].Readings[0].Records[0].ProductID = "catalogue.invalid:" + strings.Repeat("A1", 16)
		if err := Validate(v); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("limits_and_optional_fields", func(t *testing.T) {
		v := validVocabulary()
		term := &v.Terms[0]
		term.Phrases[0] = strings.Repeat("é", 40)
		r := &term.Readings[0]
		r.Label = strings.Repeat("é", 160)
		r.ProductQuery = strings.Repeat("é", 120)
		r.OtherTypeNote = strings.Repeat("é", 300)
		if err := Validate(v); err != nil {
			t.Fatal(err)
		}
		r.OtherTypePhrases, r.OtherTypeNote, r.Records, r.PickPhrases = nil, "", nil, nil
		if err := Validate(v); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("multiple_selectable_readings", func(t *testing.T) {
		v := validVocabulary()
		term := &v.Terms[0]
		pickOnly, otherTypeOnly := term.Readings[0], term.Readings[0]
		pickOnly.OtherTypePhrases, pickOnly.OtherTypeNote = nil, ""
		otherTypeOnly.ID, otherTypeOnly.PickPhrases = "reading-b", nil
		term.Readings = []Reading{pickOnly, otherTypeOnly}
		if err := Validate(v); err != nil {
			t.Fatal(err)
		}
	})
}

func TestValidateRejectsReadingsWithIdenticalSelectionPhrases(t *testing.T) {
	v := validVocabulary()
	term := &v.Terms[0]
	second := term.Readings[0]
	second.ID = "reading-b"
	second.Label = "Another advertised choice"
	term.Readings = append(term.Readings, second)
	if err := Validate(v); err == nil {
		t.Fatal("Validate accepted identical selectors across readings")
	}
}

func TestValidateReadingSelectorResolution(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		firstPicks, secondPicks, secondOther []string
		replies                              []string
		wantError                            string
	}{
		{
			name:        "word_prefix_inside_other_pick",
			firstPicks:  []string{"shaft"},
			secondPicks: []string{"rotary shaft"},
			wantError:   "readings[1]",
		},
		{
			name:        "folded_other_type_shadowed_by_pick",
			firstPicks:  []string{"SÁMPLE-CHOI"},
			secondOther: []string{"sample choice"},
			wantError:   "readings[1]",
		},
		{
			name:        "alternate_other_type_resolves",
			firstPicks:  []string{"SÁMPLE-CHOI"},
			secondOther: []string{"sample choice", "second option"},
			replies:     []string{"SÁMPLE-CHOI", "second option"},
		},
		{
			name:        "pick_wins_over_shorter_other_type",
			firstPicks:  []string{"sample choice"},
			secondOther: []string{"SA\u0301MPLE-CHOI"},
			replies:     []string{"sample choice", "SA\u0301MPLE-CHOI"},
		},
		{
			name:        "shared_pick_has_distinct_alternatives",
			firstPicks:  []string{"shared", "first option"},
			secondPicks: []string{"SHARED", "second option"},
			replies:     []string{"first option", "second option"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := validVocabulary()
			first, second := v.Terms[0].Readings[0], v.Terms[0].Readings[0]
			first.PickPhrases = tc.firstPicks
			first.OtherTypePhrases, first.OtherTypeNote = nil, ""
			second.ID, second.PickPhrases = "reading-b", tc.secondPicks
			second.OtherTypePhrases = tc.secondOther
			if len(second.OtherTypePhrases) == 0 {
				second.OtherTypeNote = ""
			}
			term := &v.Terms[0]
			term.Readings = []Reading{first, second}
			err := Validate(v)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("Validate = %v, want error for %s", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate = %v, want success", err)
			}
			active := Active{Vocabulary: v}
			if got := active.Match(term.Phrases[0], nil); got.Outcome != Ask {
				t.Fatalf("initial Match = %s, want Ask", describeDecision(got))
			}
			history := []Turn{{Role: "user", Text: term.Phrases[0]}, {Role: "assistant", Text: "Which meaning?"}}
			for i, reply := range tc.replies {
				if got := active.Match(reply, history); got.Outcome != Resolved || got.Reading != &term.Readings[i] {
					t.Fatalf("Match(%q) = %s, want reading %q", reply, describeDecision(got), term.Readings[i].ID)
				}
			}
		})
	}
}
