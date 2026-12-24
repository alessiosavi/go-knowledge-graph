package eventdate

import (
	"slices"
	"strings"
	"time"
)

var classWords = strings.Fields("event events course courses webinar webinars workshop workshops seminar seminars conference conferences congress lecture lectures masterclass ticket tickets exhibition exhibitions concert concerts festival festivals")

// IsEvent reports whether the last word of the category or subcategory names
// an event, so "golf course accessories" is an ordinary product.
func IsEvent(category, subcategory string) bool {
	for _, class := range [...]string{category, subcategory} {
		words := strings.Fields(class)
		if len(words) != 0 && slices.Contains(classWords, strings.ToLower(words[len(words)-1])) {
			return true
		}
	}
	return false
}

const (
	Unknown    = "unknown"
	Past       = "past"
	Upcoming   = "upcoming"
	PartlyPast = "partly_past"
)

type Text struct {
	Key, Text string
}

type Date struct {
	Date   string `json:"date"`
	Key    string `json:"key"`
	Status string `json:"status"`
}

type Result struct {
	Status string `json:"status"`
	Dates  []Date `json:"dates,omitempty"`
}

// Evaluate compares the full dates in an event record with the UTC day of
// today. An event today is upcoming. It lists at most the eight latest dates.
func Evaluate(today time.Time, title string, texts []Text) Result {
	year, month, day := today.UTC().Date()
	today = time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	// Older dates are biography, such as a speaker's date of birth.
	cutoff := today.AddDate(-10, 0, 0)
	type keyedDate struct {
		foundDate
		key string
	}
	var found []keyedDate
	seen := make(map[string]bool)
	add := func(key, text string) {
		for _, date := range findDates(text) {
			// The two readings of a numeric date can lie on either side of today.
			unclear := date.first.Before(today) && !date.last.Before(today)
			if !seen[date.text] && !unclear && !date.last.Before(cutoff) {
				seen[date.text] = true
				found = append(found, keyedDate{date, key})
			}
		}
	}
	add("title", title)
	for _, text := range texts {
		add(text.Key, text.Text)
	}
	if len(found) == 0 {
		return Result{Status: Unknown}
	}
	slices.SortStableFunc(found, func(a, b keyedDate) int { return a.first.Compare(b.first) })
	out := Result{Status: PartlyPast}
	switch {
	case found[len(found)-1].first.Before(today):
		out.Status = Past
	case !found[0].first.Before(today):
		out.Status = Upcoming
	}
	for _, date := range found[max(0, len(found)-8):] {
		status := Upcoming
		if date.first.Before(today) {
			status = Past
		}
		out.Dates = append(out.Dates, Date{Date: date.text, Key: date.key, Status: status})
	}
	return out
}
