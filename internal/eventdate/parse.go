package eventdate

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	space     = `[\s\p{Z}]`
	year      = `((?:19|20|21)[0-9]{2})`
	day       = `([0-9]{1,2})(?:st|nd|rd|th|°)?`
	dayRange  = day + `(?:(?:` + space + `*[-–]` + space + `*|` + space + `+(?:to|and|e|al)` + space + `+)` + day + `)?`
	yearSpace = `(?:` + space + `*,` + space + `*|` + space + `+)`
)

var monthNames = [...]string{
	"january jan gennaio gen",
	"february feb febbraio",
	"march mar marzo",
	"april apr aprile",
	"may maggio mag",
	"june jun giugno giu",
	"july jul luglio lug",
	"august aug agosto ago",
	"september sep sept settembre set sett",
	"october oct ottobre ott",
	"november nov novembre",
	"december dec dicembre dic",
}

var monthNumbers, monthPattern = months()

func months() (map[string]int, string) {
	numbers := make(map[string]int)
	var names []string
	for i, month := range monthNames {
		for _, name := range strings.Fields(month) {
			numbers[name] = i + 1
			names = append(names, name)
		}
	}
	return numbers, "(" + strings.Join(names, "|") + `)\.?`
}

var (
	isoDate    = regexp.MustCompile(`\b` + year + `-([0-9]{2})-([0-9]{2})(?:\b|[Tt][0-9])`)
	dayFirst   = regexp.MustCompile(`\b` + dayRange + space + `+(?:(?:of|di)` + space + `+)?` + monthPattern + yearSpace + year + `\b`)
	monthFirst = regexp.MustCompile(`\b` + monthPattern + space + `+` + dayRange + yearSpace + year + `\b`)
	numeric    = regexp.MustCompile(`\b([0-9]{1,2})([./])([0-9]{1,2})([./])` + year + `\b`)
	clock      = regexp.MustCompile(`[0-9]{1,2}:[0-9]{2}(?::[0-9]{2})?\b`)
)

// foundDate is one calendar day. A numeric date such as 11/05/2024 keeps its
// text and both possible days.
type foundDate struct {
	first, last time.Time
	text        string
}

func calendarDay(year string, month int, day string) (time.Time, bool) {
	y, _ := strconv.Atoi(year)
	d, _ := strconv.Atoi(day)
	date := time.Date(y, time.Month(month), d, 0, 0, 0, 0, time.UTC)
	return date, date.Year() == y && date.Month() == time.Month(month) && date.Day() == d
}

func findDates(text string) []foundDate {
	var dates []foundDate
	add := func(year string, month int, day string) {
		if date, ok := calendarDay(year, month, day); ok {
			dates = append(dates, foundDate{date, date, date.Format(time.DateOnly)})
		}
	}
	for _, match := range isoDate.FindAllStringSubmatch(text, -1) {
		month, _ := strconv.Atoi(match[2])
		add(match[1], month, match[3])
	}

	// Prevent the minutes of a clock from becoming the day of a named month.
	text = clock.ReplaceAllString(strings.ToLower(text), "|")
	for _, match := range dayFirst.FindAllStringSubmatch(text, -1) {
		month := monthNumbers[match[3]]
		add(match[4], month, match[1])
		add(match[4], month, match[2])
	}
	for _, match := range monthFirst.FindAllStringSubmatch(text, -1) {
		month := monthNumbers[match[1]]
		add(match[4], month, match[2])
		add(match[4], month, match[3])
	}
	for _, match := range numeric.FindAllStringSubmatch(text, -1) {
		if match[2] != match[4] {
			continue
		}
		a, _ := strconv.Atoi(match[1])
		b, _ := strconv.Atoi(match[3])
		dayFirst, first := calendarDay(match[5], b, match[1])
		monthFirst, second := calendarDay(match[5], a, match[3])
		switch {
		case first && second && a != b:
			if monthFirst.Before(dayFirst) {
				dayFirst, monthFirst = monthFirst, dayFirst
			}
			dates = append(dates, foundDate{dayFirst, monthFirst, match[0]})
		case first:
			add(match[5], b, match[1])
		case second:
			add(match[5], a, match[3])
		}
	}
	return dates
}
