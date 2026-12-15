package vocabulary

import (
	"fmt"
	"testing"
)

func matchVocabulary() Active {
	return Active{Vocabulary: Vocabulary{Terms: []Term{
		{
			ID: "collar", Phrases: []string{"Cobalt collar", "Azure band"},
			Readings: []Reading{
				{ID: "spindle", PickPhrases: []string{"spindle", "rotary shaft"}, OtherTypePhrases: []string{"drive pack", "workshop accessory"}},
				{ID: "pin", PickPhrases: []string{"guide pin"}, OtherTypePhrases: []string{"bench mount", "workshop accessory"}},
			},
		},
		{ID: "sleeve", Phrases: []string{"Copper sleeve"}, Readings: []Reading{{ID: "liner"}}},
	}}}
}

func TestMatchRules(t *testing.T) {
	active := matchVocabulary()
	collar, sleeve := &active.Terms[0], &active.Terms[1]
	spindle, pin := &collar.Readings[0], &collar.Readings[1]
	user := func(text string) Turn { return Turn{Role: "user", Text: text} }
	assistant := func(text string) Turn { return Turn{Role: "assistant", Text: text} }
	mention := user("Cobalt collar")
	ask := Decision{Outcome: Ask, Term: collar, PickSource: "none", Phrase: "Cobalt collar"}
	current := Decision{Outcome: Resolved, Term: collar, Reading: spindle, PickSource: "current", Phrase: "Cobalt collar"}
	historical := Decision{Outcome: Resolved, Term: collar, Reading: spindle, PickSource: "history", Phrase: "Cobalt collar"}
	unapplied := Decision{Outcome: None, PickSource: "none", Reason: "unapplied"}
	for _, tc := range []struct {
		name, current string
		history       []Turn
		want          Decision
	}{
		{"current_mention_folds_case_accents_hyphens", "Find (CO\u0301BALT‑coLLar).", nil, ask},
		{"term_requires_left_boundary", "precobalt collar", nil, unapplied},
		{"term_requires_right_boundary", "cobalt collars", nil, unapplied},
		{"term_skips_embedded_occurrence", "precobalt collar, then cobalt collar", nil, ask},
		{"current_pick_with_first_mention", "Cobalt collar for spindles", nil, current},
		{"folded_multiword_pick_prefix", "RÓTARY-shafts", []Turn{mention}, current},
		{"pick_requires_word_start", "microspindles", []Turn{mention}, unapplied},
		{"multiple_pick_phrases_of_same_reading", "Spindle or rotary shafts", []Turn{mention}, current},
		{"pick_without_term_state", "spindles", nil, unapplied},
		{"other_type_without_term_state", "drive packs", nil, unapplied},
		{"assistant_mention_does_not_establish_state", "spindle", []Turn{assistant("Cobalt collar")}, unapplied},
		{"assistant_pick_ignored_after_mention", "Cobalt collar", []Turn{mention, assistant("spindle")}, ask},
		{"pick_before_first_user_mention_ignored", "Cobalt collar", []Turn{user("spindle"), mention}, ask},
		{"pick_on_first_received_mention_ignored", "Cobalt collar", []Turn{user("Cobalt collar for spindles")}, ask},
		{"pick_after_first_received_mention", "Cobalt collar", []Turn{mention, user("Cobalt collar for spindles")}, historical},
		{"paraphrased_ask_back_review_focus_5", "spindles", []Turn{mention, assistant("Which of the two meanings did you mean?")}, current},
		{"latest_history_pick_wins", "Cobalt collar", []Turn{mention, user("spindle"), user("guide pins")},
			Decision{Outcome: Resolved, Term: collar, Reading: pin, PickSource: "history", Phrase: "Cobalt collar"}},
		{"latest_ambiguous_history_turn_is_not_a_pick", "Cobalt collar", []Turn{mention, user("spindle"), user("spindle and guide pins")}, historical},
		{"current_pick_wins_over_history", "spindle", []Turn{mention, user("guide pin")}, current},
		{"current_tie_with_no_prior_pick", "Cobalt collar, spindle or guide pin", nil, ask},
		{"current_tie_overrides_history_pick", "spindle or guide pin", []Turn{mention, user("guide pin")}, ask},
		{"unique_other_type_falls_back_with_word_prefix", "DRÍVE-packs", []Turn{mention},
			Decision{Outcome: Resolved, Term: collar, Reading: spindle, PickSource: "other_type", OtherType: true, Phrase: "Cobalt collar"}},
		{"other_type_requires_word_start", "overdrive packs", []Turn{mention}, unapplied},
		{"shared_other_type_asks", "workshop accessory", []Turn{mention},
			Decision{Outcome: Ask, Term: collar, PickSource: "none", OtherType: true, Phrase: "Cobalt collar"}},
		{"current_pick_wins_over_other_type", "spindles and bench mounts", []Turn{mention},
			Decision{Outcome: Resolved, Term: collar, Reading: spindle, PickSource: "current", OtherType: true, Phrase: "Cobalt collar"}},
		{"history_pick_wins_over_other_type", "bench mounts", []Turn{mention, user("spindles")},
			Decision{Outcome: Resolved, Term: collar, Reading: spindle, PickSource: "history", OtherType: true, Phrase: "Cobalt collar"}},
		{"history_other_type_is_not_a_pick", "Cobalt collar", []Turn{mention, user("drive packs")}, ask},
		{"single_reading_resolves_on_sight", "Copper sleeve", nil,
			Decision{Outcome: Resolved, Term: sleeve, Reading: &sleeve.Readings[0], PickSource: "single", Phrase: "Copper sleeve"}},
		{"no_listed_word_leaves_term_unapplied", "Any goggles available?", []Turn{mention, user("spindle")}, unapplied},
		{"ordinal_does_not_apply_term", "2", []Turn{mention, assistant("Which meaning?")}, unapplied},
		{"two_applied_terms", "spindles with a copper sleeve", []Turn{mention},
			Decision{Outcome: None, PickSource: "none", Reason: "multi_term"}},
		{"two_terms_in_state_only_one_applied", "spindles", []Turn{mention, user("Copper sleeve")}, current},
		{"current_alias_preferred_to_history_phrase", "Azure band", []Turn{mention},
			Decision{Outcome: Ask, Term: collar, PickSource: "none", Phrase: "Azure band"}},
		// L1 allows the pick even when the request adds a conflicting ratio.
		{"conflicting_criteria_after_resolution_l1", "spindle with 1:1 ratio", []Turn{mention, user("spindle")}, current},
		// L2 counts the named pick in a negative question.
		{"negated_pick_l2", "Why did you show the guide pins?", []Turn{mention, user("spindle")},
			Decision{Outcome: Resolved, Term: collar, Reading: pin, PickSource: "current", Phrase: "Cobalt collar"}},
		{"negated_second_pick_ties_l2", "I meant spindle. Why show guide pins?", []Turn{mention},
			ask},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := active.Match(tc.current, tc.history)
			if got != tc.want {
				t.Fatalf("Match = %s, want %s", describeDecision(got), describeDecision(tc.want))
			}
		})
	}
}

func TestMatchEmptyVocabulary(t *testing.T) {
	want := Decision{Outcome: None, PickSource: "none", Reason: "unapplied"}
	if got := (Active{}).Match("Cobalt collar", nil); got != want {
		t.Fatalf("Match = %s, want %s", describeDecision(got), describeDecision(want))
	}
}

func TestMatchG5Conversation(t *testing.T) {
	active := matchVocabulary()
	collar := &active.Terms[0]
	spindle := &collar.Readings[0]
	ask := Decision{Outcome: Ask, Term: collar, PickSource: "none", Phrase: "Cobalt collar"}
	currentOther := Decision{Outcome: Resolved, Term: collar, Reading: spindle, PickSource: "current", OtherType: true, Phrase: "Cobalt collar"}
	var history []Turn
	for _, turn := range []struct {
		name, current, reply string
		want                 Decision
	}{
		{"term", "Find cobalt collar products", "Which of the two meanings do you want?", ask},
		{"pick_and_other_type", "I mean spindles and drive packs", "Here are the spindles.", currentOther},
		{"term_again", "Show me products with a cobalt collar", "Here are more matching products.",
			Decision{Outcome: Resolved, Term: collar, Reading: spindle, PickSource: "history", Phrase: "Cobalt collar"}},
		{"pick_and_other_type_again", "I said spindles and drive packs. Why the bench model?", "", currentOther},
	} {
		t.Run(turn.name, func(t *testing.T) {
			if got := active.Match(turn.current, history); got != turn.want {
				t.Fatalf("Match = %s, want %s", describeDecision(got), describeDecision(turn.want))
			}
			if turn.name == "term_again" {
				t.Run("dropped_first_two_turns_l3", func(t *testing.T) {
					for _, dropped := range []int{2, 4} {
						if got := active.Match(turn.current, history[dropped:]); got != ask {
							t.Fatalf("Match after dropping %d history entries = %s, want %s", dropped, describeDecision(got), describeDecision(ask))
						}
					}
				})
			}
		})
		history = append(history, Turn{Role: "user", Text: turn.current}, Turn{Role: "assistant", Text: turn.reply})
	}
}

func describeDecision(d Decision) string {
	var term, reading string
	if d.Term != nil {
		term = d.Term.ID
	}
	if d.Reading != nil {
		reading = d.Reading.ID
	}
	return fmt.Sprintf("%v term=%q reading=%q pick=%q other=%t phrase=%q reason=%q", d.Outcome, term, reading, d.PickSource, d.OtherType, d.Phrase, d.Reason)
}
