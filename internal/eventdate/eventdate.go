package eventdate

import (
	"slices"
	"strings"
	"time"
)

var classWords = strings.Fields("event events course courses webinar webinars workshop workshops seminar seminars conference conferences congress lecture lectures masterclass ticket tickets exhibition exhibitions concert concerts festival festivals")

// IsEvent checks the last word of the subcategory, or the category when the
// subcategory is empty.
func IsEvent(category, subcategory string) bool {
	if subcategory == "" {
		subcategory = category
	}
	words := strings.Fields(subcategory)
	return len(words) != 0 && slices.Contains(classWords, strings.ToLower(words[len(words)-1]))
}

type State uint8

const (
	NoDate State = iota
	AllDatesPast
	SomeDatesAhead
	AllDatesAhead
	UnclearDates
)

// The model reads these sentences next to the dates. It translates a sentence
// but copies or misreads a code word.
func (s State) sentence(today time.Time) string {
	day := today.Format(time.DateOnly)
	switch s {
	case AllDatesPast:
		return "As of " + day + " this event is over: it has taken place."
	case SomeDatesAhead:
		return "As of " + day + " some dates of this event are over and others are still to come."
	case AllDatesAhead:
		return "As of " + day + " this event is still to come: it has not taken place yet."
	case UnclearDates:
		return "As of " + day + " it is unclear whether this event is over: one of its dates can be read in two ways."
	default:
		return "This record gives no readable date."
	}
}

type Text struct {
	Key, Text string
}

var scheduleWords = strings.Fields("date dates datetime day days start end starts ends schedule scheduled rescheduled postponed session sessions meeting time when")
var nonScheduleWords = strings.Fields("birth born revision revised update updated publication published issue issued created modified document registration deadline launch launched release released expiry expiration expires production delivery shipping availability")

func isScheduleKey(key string) bool {
	matched, moved, from := false, false, false
	for word := range strings.SplitSeq(key, "_") {
		if slices.Contains(nonScheduleWords, word) {
			return false
		}
		matched = matched || slices.Contains(scheduleWords, word)
		moved = moved || word == "rescheduled" || word == "postponed"
		from = from || word == "from"
	}
	// An event that was moved away from a day did not take place on it.
	return matched && !(moved && from)
}

type Date struct {
	Date string `json:"date"`
	Key  string `json:"key"`
	Past *bool  `json:"past,omitempty"`

	first time.Time
}

// Compare orders dates by their earliest reading, as Evaluate does.
func (d Date) Compare(other Date) int {
	return d.first.Compare(other.first)
}

type Result struct {
	State         State  `json:"-"`
	Status        string `json:"status"`
	Dates         []Date `json:"dates,omitempty"`
	FirstUpcoming *Date  `json:"-"` // Includes dates outside the display limit.
}

// Evaluate compares full dates from the title and schedule texts with the UTC
// day of today. Dates on that day count as ahead. It lists at most the eight latest dates.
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
			if !seen[date.text] && !date.last.Before(cutoff) {
				seen[date.text] = true
				found = append(found, keyedDate{date, key})
			}
		}
	}
	add("title", title)
	for _, text := range texts {
		if isScheduleKey(text.Key) {
			add(text.Key, text.Text)
		}
	}
	slices.SortStableFunc(found, func(a, b keyedDate) int { return a.first.Compare(b.first) })
	var out Result
	var past, unclear bool
	displayStart := max(0, len(found)-8)
	for i, date := range found {
		entry := Date{Date: date.text, Key: date.key, first: date.first}
		switch {
		case date.last.Before(today):
			entry.Past = new(true)
			past = true
		case date.first.Before(today):
			unclear = true
		default:
			entry.Past = new(false)
			if out.FirstUpcoming == nil {
				out.FirstUpcoming = &entry
			}
		}
		if i >= displayStart {
			out.Dates = append(out.Dates, entry)
		}
	}
	switch {
	case out.FirstUpcoming != nil && past:
		out.State = SomeDatesAhead
	case out.FirstUpcoming != nil:
		out.State = AllDatesAhead
	case unclear:
		out.State = UnclearDates
	case past:
		out.State = AllDatesPast
	}
	out.Status = out.State.sentence(today)
	return out
}
