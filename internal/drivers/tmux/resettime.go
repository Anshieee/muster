package tmux

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	// A minimal host may have no zone files, and a refusal names its zone.
	_ "time/tzdata"
)

// The reset time in a refusal (muster #623). The runtime says when a limit lifts
// in its own words — "resets Nov 27, 3pm (Asia/Tokyo)" — and this is the one
// place that turns those words into an instant. resetHintIn (classify.go) stays
// display-only: it lowercases and cuts at 40 characters, which loses zone names.
//
// The result never clears a block. It only says when asking again is reasonable.
// That is why every doubt here answers "no time": a wrong time would make a
// resume send into a refusing account.

const (
	// resetTimeSlack is how far before the refusal a time may read and still be
	// that day's: the runtime prints whole minutes, and a refusal written a few
	// seconds after the printed minute must not read as tomorrow.
	resetTimeSlack = 5 * time.Minute
	// resetTimeHorizon is how far after the refusal a parsed time may be. No
	// limit the runtime reports runs longer; beyond it the text was misread.
	resetTimeHorizon = 32 * 24 * time.Hour
	// maxZoneName bounds a zone name taken from outside text. The longest IANA
	// names are about thirty characters.
	maxZoneName = 64
)

// resetTimeMarker is where the runtime's reset words begin.
var resetTimeMarker = regexp.MustCompile(`(?i)\b(?:resets|available again|try again)\s+(?:at\s+)?`)

// resetTimeShape is what may follow a marker, anchored at the start of the rest:
//
//	[day [","] ["at"]] clock ["(" zone ")"]
//
// day is "Mon D" or a weekday name; clock is H[:MM]am|pm or HH:MM. The zone is
// matched as an opening parenthesis and whatever follows it, so an unclosed or
// unreadable one can be refused rather than skipped over.
var resetTimeShape = regexp.MustCompile(`(?i)^` +
	`(?:(?:(jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\.?\s+(\d{1,2})` +
	`|(mon|tue|wed|thu|fri|sat|sun)(?:day|sday|nesday|rsday|urday)?)` +
	`\s*,?\s*(?:at\s+)?)?` +
	`(?:(\d{1,2})(?::(\d{2}))?\s*([ap])\.?m\b\.?|(\d{1,2}):(\d{2}))` +
	`(\s*\([^)\n]*\)?)?`)

var resetMonths = map[string]time.Month{
	"jan": time.January, "feb": time.February, "mar": time.March, "apr": time.April,
	"may": time.May, "jun": time.June, "jul": time.July, "aug": time.August,
	"sep": time.September, "oct": time.October, "nov": time.November, "dec": time.December,
}

var resetWeekdays = map[string]time.Weekday{
	"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday,
}

// resetTimeIn reads the reset time out of a refusal's original text. ref is when
// the refusal was written; it dates a time that names no day or no year. local is
// the zone used when the text names none.
//
// ok is false whenever the text does not say a clock time this can place without
// guessing: no marker, a date with no time, "in a moment", a zone that is unknown
// or cut off, or a result further out than resetTimeHorizon.
func resetTimeIn(text string, ref time.Time, local *time.Location) (time.Time, bool) {
	if ref.IsZero() {
		return time.Time{}, false
	}
	for _, m := range resetTimeMarker.FindAllStringIndex(text, -1) {
		if t, found, ok := resetTimeAt(text[m[1]:], ref, local); found {
			return t, ok
		}
	}
	return time.Time{}, false
}

// resetTimeAt reads one marker's words. found is false when rest does not begin
// with the shape of a time at all, so a later marker may still be tried.
func resetTimeAt(rest string, ref time.Time, local *time.Location) (t time.Time, found, ok bool) {
	g := resetTimeShape.FindStringSubmatch(rest)
	if g == nil {
		return time.Time{}, false, false
	}
	month, monthDay, weekday := g[1], g[2], g[3]
	zone := strings.TrimSpace(g[9])

	loc := local
	if loc == nil {
		loc = time.Local
	}
	if zone != "" {
		name, closed := strings.CutSuffix(strings.TrimPrefix(zone, "("), ")")
		if !closed || len(name) > maxZoneName || !(name == "UTC" || strings.Contains(name, "/")) {
			return time.Time{}, true, false
		}
		l, err := time.LoadLocation(name)
		if err != nil {
			return time.Time{}, true, false
		}
		loc = l
	}

	var hour, minute int
	if g[6] != "" { // twelve-hour clock
		hour, _ = strconv.Atoi(g[4])
		if g[5] != "" {
			minute, _ = strconv.Atoi(g[5])
		}
		if hour < 1 || hour > 12 {
			return time.Time{}, true, false
		}
		hour %= 12
		if strings.EqualFold(g[6], "p") {
			hour += 12
		}
	} else {
		hour, _ = strconv.Atoi(g[7])
		minute, _ = strconv.Atoi(g[8])
	}
	if hour > 23 || minute > 59 {
		return time.Time{}, true, false
	}

	in := ref.In(loc)
	earliest := ref.Add(-resetTimeSlack)
	switch {
	case month != "":
		m := resetMonths[strings.ToLower(month)]
		d, _ := strconv.Atoi(monthDay)
		year := in.Year()
		at := wallTime(year, m, d, hour, minute, loc)
		if at.Before(earliest) {
			at = wallTime(year+1, m, d, hour, minute, loc)
		}
		// A day the month does not have was normalised into the next one.
		if got := at.In(loc); got.Month() != m || got.Day() != d {
			return time.Time{}, true, false
		}
		t = at
	default:
		// The first day at or after ref that fits: today, or one of the next
		// seven. Days are added on the calendar, never as 24 hours, so a
		// clock change between them does not move the wall time.
		for add := 0; add <= 7; add++ {
			at := wallTime(in.Year(), in.Month(), in.Day()+add, hour, minute, loc)
			if weekday != "" && at.In(loc).Weekday() != resetWeekdays[strings.ToLower(weekday)] {
				continue
			}
			if at.Before(earliest) {
				continue
			}
			t = at
			break
		}
	}
	if t.IsZero() || t.Sub(ref) > resetTimeHorizon {
		return time.Time{}, true, false
	}
	return t.UTC(), true, true
}

// wallTime is the instant a wall clock in loc reads the given time. When the
// clocks are set back and the time occurs twice, it is the later of the two:
// asking again an hour late costs less than asking a still-refusing account.
func wallTime(year int, month time.Month, day, hour, minute int, loc *time.Location) time.Time {
	t := time.Date(year, month, day, hour, minute, 0, 0, loc)
	for _, shift := range []time.Duration{2 * time.Hour, time.Hour, 30 * time.Minute} {
		later := t.Add(shift)
		a, b := later.In(loc), t.In(loc)
		if a.Year() == b.Year() && a.YearDay() == b.YearDay() && a.Hour() == b.Hour() && a.Minute() == b.Minute() {
			return later
		}
	}
	return t
}
