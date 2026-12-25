package eventdate

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestEventClass(t *testing.T) {
	for _, word := range classWords {
		if !IsEvent("General", "Fixture "+strings.ToUpper(word)+"  ") {
			t.Errorf("subcategory ending with %q is an event class", word)
		}
	}
	for _, category := range []string{"dental webinar", "event tickets", "Training\tCourses"} {
		if !IsEvent(category, "") {
			t.Errorf("%q is an event class", category)
		}
	}
	for _, category := range []string{"golf course accessories", "training shoes", "medical thermometers", "preconference", ""} {
		if IsEvent(category, "") {
			t.Errorf("%q is an ordinary class", category)
		}
	}
	if IsEvent("Events", "Display accessories") {
		t.Error("the specific merchandise class takes precedence")
	}
}

func TestFindDates(t *testing.T) {
	for _, tc := range []struct{ text, dates string }{
		{"1st of October, 2026; 2nd November 2026; 3rd DEC. 2026; 4th January 2027", "2026-10-01 2026-11-02 2026-12-03 2027-01-04"},
		{"1° di OTT. 2026; 14 settembre 2026; 6 feb. 2026", "2026-02-06 2026-09-14 2026-10-01"},
		{"17–18 April 2026; 17-18 Apr. 2026", "2026-04-17 2026-04-18"},
		{"3 to 5 March 2026; 4 and 5 June 2026", "2026-03-03 2026-03-05 2026-06-04 2026-06-05"},
		{"10 e 11 maggio 2026; dal 3 al 5 ottobre 2025", "2025-10-03 2025-10-05 2026-05-10 2026-05-11"},
		{"April 2, 2026; Ago. 6–7, 2026", "2026-04-02 2026-08-06 2026-08-07"},
		{"2026-09-11T19:30:45Z; 2026-10-12 08:00", "2026-09-11 2026-10-12"},
		{"13/4/2026; 4/14/2026; 5.5.2026; 21.6.2026; 7.22.2026", "2026-04-13 2026-04-14 2026-05-05 2026-06-21 2026-07-22"},
		{"12/4/2026; 4.12.2026", "12/4/2026 4.12.2026"},
		{"13/4.2026; 0/4/2026; 2026; May 5; 13 April", ""},
		{"31 April 2026; 2026-02-29; 29.2.2100; 31/31/2026; 2024-02-29", "2024-02-29"},
		{"1899-08-01; 1900-08-01; 2199-11-01; 2200-11-01", "1900-08-01 2199-11-01"},
		{"19:30, 14 october 2026", "2026-10-14"},
		{"from 09:00 to 16:30 on 14 october 2026", "2026-10-14"},
		{"16:30 October 2026; October 14:30, 2026", ""},
		{"2024, 10 november 2025", "2025-11-10"},
		{"9 April 2026, 10 November 2026", "2026-04-09 2026-11-10"},
	} {
		t.Run(tc.text, func(t *testing.T) {
			var got []string
			for _, date := range findDates(tc.text) {
				got = append(got, date.text)
			}
			slices.Sort(got)
			if got := strings.Join(slices.Compact(got), " "); got != tc.dates {
				t.Errorf("dates = %q, want %q", got, tc.dates)
			}
		})
	}
}

func TestEventStatus(t *testing.T) {
	type dateEvidence struct {
		date, key string
		past      bool
	}
	matchesDate := func(d Date, want dateEvidence) bool {
		return d.Date == want.date && d.Key == want.key && d.Past != nil && *d.Past == want.past
	}
	today := time.Date(2026, time.April, 17, 0, 30, 0, 0, time.FixedZone("fixture", 3600))
	sentences := map[State]string{
		NoDate:         "This record gives no readable date.",
		AllDatesPast:   "As of 2026-04-16 this event is over: it has taken place.",
		SomeDatesAhead: "As of 2026-04-16 some dates of this event are over and others are still to come.",
		AllDatesAhead:  "As of 2026-04-16 this event is still to come: it has not taken place yet.",
	}
	for _, tc := range []struct {
		name, title, text string
		state             State
		dates             []dateEvidence
	}{
		{name: "no date", text: "Born 12 June 1964", state: NoDate},
		{name: "all dates past", title: "Course 15 April 2026", state: AllDatesPast, dates: []dateEvidence{{"2026-04-15", "title", true}}},
		{name: "today in UTC", title: "Course 16 April 2026", state: AllDatesAhead, dates: []dateEvidence{{"2026-04-16", "title", false}}},
		{name: "future with biography", text: "Born 12 June 1964. Starts 17 April 2026.", state: AllDatesAhead, dates: []dateEvidence{{"2026-04-17", "event_date", false}}},
		{name: "cutoff inclusive", text: "15 April 2016, 16 April 2016", state: AllDatesPast, dates: []dateEvidence{{"2016-04-16", "event_date", true}}},
		{name: "both readings past", text: "03/04/2026", state: AllDatesPast, dates: []dateEvidence{{"03/04/2026", "event_date", true}}},
		{name: "both readings upcoming", text: "05/06/2026", state: AllDatesAhead, dates: []dateEvidence{{"05/06/2026", "event_date", false}}},
		{name: "mixed", title: "Course 27 March 2026", text: "27 March 2026; 17 April 2026", state: SomeDatesAhead,
			dates: []dateEvidence{{"2026-03-27", "title", true}, {"2026-04-17", "event_date", false}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Evaluate(today, tc.title, []Text{{Key: "event_date", Text: tc.text}})
			if got.State != tc.state || got.Status != sentences[tc.state] || !slices.EqualFunc(got.Dates, tc.dates, matchesDate) {
				t.Errorf("event = %+v, want %q %+v", got, sentences[tc.state], tc.dates)
			}
		})
	}
	for _, count := range []int{7, 10} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			start := 13
			if count == 10 {
				start = 14
			}
			var texts []Text
			for day := start + count - 1; day >= start; day-- {
				texts = append(texts, Text{Key: "session_dates", Text: fmt.Sprintf("%d April 2026", day)})
			}
			got := Evaluate(today, "", texts)
			if got.State != SomeDatesAhead || len(got.Dates) != min(8, count) {
				t.Fatalf("event = %+v", got)
			}
			for i, date := range got.Dates {
				day := start + max(0, count-8) + i
				if !matchesDate(date, dateEvidence{fmt.Sprintf("2026-04-%02d", day), "session_dates", day < 16}) {
					t.Errorf("date %d = %+v", i, date)
				}
			}
		})
	}
}

func TestEventScheduleKeys(t *testing.T) {
	today := time.Date(2026, time.April, 16, 0, 0, 0, 0, time.UTC)
	for _, word := range strings.Fields("date dates datetime day days start end starts ends schedule scheduled rescheduled postponed session sessions meeting time when") {
		key := "course_" + word + "_local"
		got := Evaluate(today, "", []Text{{Key: key, Text: "15 April 2026"}})
		if got.State != AllDatesPast || len(got.Dates) != 1 || got.Dates[0].Key != key {
			t.Errorf("%s = %+v, want past schedule evidence", key, got)
		}
	}
	excluded := []string{"description", "updatedate", "sometimes", "event-date"}
	for _, word := range strings.Fields("birth born revision revised update updated publication published issue issued created modified document registration deadline launch launched release released expiry expiration expires production delivery shipping availability") {
		excluded = append(excluded, "schedule_"+word+"_date")
	}
	for _, key := range excluded {
		got := Evaluate(today, "", []Text{{Key: key, Text: "15 April 2026"}})
		if got.State != NoDate || len(got.Dates) != 0 {
			t.Errorf("%s = %+v, want no schedule evidence", key, got)
		}
	}
}

func TestRescheduledEventIsNotOver(t *testing.T) {
	today := time.Date(2026, time.April, 16, 0, 0, 0, 0, time.UTC)
	got := Evaluate(today, "", []Text{{Key: "event_date", Text: "15 April 2026"}, {Key: "rescheduled_to", Text: "17 April 2026"}})
	if got.State != SomeDatesAhead || got.FirstUpcoming == nil || got.FirstUpcoming.Date != "2026-04-17" {
		t.Fatalf("event = %+v, want the new date ahead", got)
	}
}

func TestSupersededDateIsNoScheduleEvidence(t *testing.T) {
	today := time.Date(2026, time.April, 16, 0, 0, 0, 0, time.UTC)
	for _, key := range []string{"rescheduled_from", "postponed_from_date"} {
		got := Evaluate(today, "", []Text{{Key: key, Text: "15 April 2026"}, {Key: "rescheduled_to", Text: "To be announced"}})
		if got.State != NoDate {
			t.Errorf("%s: event = %+v, want no date: the event moved away from that day", key, got)
		}
	}
	if got := Evaluate(today, "", []Text{{Key: "date_from", Text: "15 April 2026"}}); got.State != AllDatesPast {
		t.Errorf("date_from: event = %+v, want a past event", got)
	}
}

func TestEventUnclearDates(t *testing.T) {
	today := time.Date(2026, time.April, 16, 0, 0, 0, 0, time.UTC)
	const unclear = "As of 2026-04-16 it is unclear whether this event is over: one of its dates can be read in two ways."
	const unclearDate = `{"date":"04/05/2026","key":"schedule"}`
	const otherUnclearDate = `{"date":"11/03/2026","key":"schedule"}`
	const pastDate = `{"date":"2026-04-14","key":"schedule","past":true}`
	const futureDate = `{"date":"2026-04-17","key":"schedule","past":false}`
	for _, tc := range []struct {
		name, schedule, status, dates string
	}{
		{"only unclear", "04/05/2026; 11/03/2026", unclear, otherUnclearDate + "," + unclearDate},
		{"past and unclear", "14 April 2026; 04/05/2026", unclear, unclearDate + "," + pastDate},
		{"forward schedule", "04/05/2026; 17 April 2026", AllDatesAhead.sentence(today), unclearDate + "," + futureDate},
		{"mixed schedule", "14 April 2026; 04/05/2026; 17 April 2026", SomeDatesAhead.sentence(today), unclearDate + "," + pastDate + "," + futureDate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Evaluate(today, "", []Text{{Key: "schedule", Text: tc.schedule}})
			wire, err := json.Marshal(got.Dates)
			if err != nil || got.Status != tc.status || string(wire) != "["+tc.dates+"]" {
				t.Fatalf("status = %q, dates = %s (%v); want %q and [%s]", got.Status, wire, err, tc.status, tc.dates)
			}
		})
	}
}
