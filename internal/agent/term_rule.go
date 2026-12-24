package agent

import (
	"fmt"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

// termRule receives a decision whose passage references are restricted to
// evidence carried by the current request.
func termRule(d vocabulary.Decision, o Outcome) string {
	switch o {
	case vocabulary.None:
		return ""
	case TermRetrievalFailed:
		return fmt.Sprintf("For the term «%s», say the catalogue and the store documents could not be checked now. Show no products.", d.Phrase)
	case vocabulary.Ask:
		readings := make([]string, 0, len(d.Term.Readings))
		for i, reading := range d.Term.Readings {
			readings = append(readings, fmt.Sprintf("(%d) %s — sources: %s", i+1, reading.Label, termSourceIDs(reading)))
		}
		return fmt.Sprintf("The shopper's words «%s» can mean: %s. Reply briefly: list each meaning with its source passage in this order, show no products, and end with one short question asking which meaning the shopper wants.",
			d.Phrase, strings.Join(readings, ", "))
	}
	rule := fmt.Sprintf("The shopper means «%s» as: %s (sources: %s). ", d.Phrase, d.Reading.Label, termSourceIDs(*d.Reading))
	if o == TermNoProduct {
		return rule + "No catalogue product was verified for this meaning: explain the meaning from the sources and say that no product was verified. Show no products."
	}
	rule += "Use this meaning. The products opened for this meaning are verified for it; show the ones that fit the request."
	if d.OtherType {
		if d.Reading.OtherTypeNote != "" {
			rule += " The shopper asked for another product type: say in one line: " + d.Reading.OtherTypeNote +
				" Then show this meaning's products and offer the asked type as a follow-up."
		} else {
			rule += " The shopper asked for another product type. Show this meaning's products and offer the asked type as a follow-up."
		}
	}
	return rule + " Follow the past-event rule when showing products."
}

func termSourceIDs(reading vocabulary.Reading) string {
	ids := make([]string, 0, len(reading.Passages))
	for _, passage := range reading.Passages {
		ids = append(ids, passage.ID)
	}
	return strings.Join(ids, ", ")
}
