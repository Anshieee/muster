package tmux

import (
	"testing"
	"time"
)

// The reset time in a refusal (muster #623). The first four texts are the shapes
// the runtime really records; the rest are shapes other fixtures here use.
func TestResetTimeIn(t *testing.T) {
	at := func(s string) time.Time {
		t.Helper()
		v, err := time.Parse("2006-01-02 15:04:05", s)
		if err != nil {
			v, err = time.Parse("2006-01-02 15:04", s)
		}
		if err != nil {
			t.Fatal(err)
		}
		return v.UTC()
	}
	saigon, err := time.LoadLocation("Asia/Saigon")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		text  string
		ref   string
		local *time.Location
		want  string // empty: no time
	}{
		{"five-hour limit, no day", "You've hit your 5-hour limit · resets 10:30pm (Asia/Tokyo)", "2026-12-20 09:41", nil, "2026-12-20 13:30"},
		{"weekly limit, dated with a comma", "You've hit your weekly limit · resets Nov 27, 3pm (Asia/Tokyo)", "2026-11-25 13:43", nil, "2026-11-27 06:00"},
		{"weekly limit, dated midnight", "You've hit your weekly limit · resets Dec 22, 12am (Asia/Tokyo)", "2026-12-16 14:43", nil, "2026-12-21 15:00"},
		{"weekly limit, hours away", "You've hit your weekly limit · resets 12am (Asia/Tokyo)", "2026-12-14 08:28", nil, "2026-12-14 15:00"},

		{"local zone when none is named", "session limit reached · resets 1:50pm", "2026-12-14 01:00", saigon, "2026-12-14 06:50"},
		{"a named zone beats the local one", "You've hit your session limit · resets 9:50pm (Asia/Saigon)", "2026-12-14 01:00", time.UTC, "2026-12-14 14:50"},
		{"dated with at", "resets Aug 10 at 12am (Asia/Tokyo)", "2026-08-05 00:00", nil, "2026-08-09 15:00"},
		{"short weekday, 24 hour clock", "Weekly limit reached · resets Thu 9:00", "2026-12-14 12:00", time.UTC, "2026-12-17 09:00"},
		{"full weekday", "limit reached, resets friday 9am", "2026-12-14 12:00", time.UTC, "2026-12-18 09:00"},
		{"the same weekday later today", "resets Mon 9pm", "2026-12-14 12:00", time.UTC, "2026-12-14 21:00"},
		{"the same weekday already past", "resets Monday 9am", "2026-12-14 12:00", time.UTC, "2026-12-21 09:00"},
		{"available again at", "You've reached your usage limit. Available again at 9pm", "2026-12-14 12:00", time.UTC, "2026-12-14 21:00"},
		{"try again at", "try again at 9pm (UTC)", "2026-12-14 12:00", saigon, "2026-12-14 21:00"},
		{"tomorrow when today's is past", "resets 9am", "2026-12-14 12:00", time.UTC, "2026-12-15 09:00"},
		{"a later marker carries the time", "Try again in a moment. Your limit resets 9pm", "2026-12-14 12:00", time.UTC, "2026-12-14 21:00"},
		{"a zone name past 40 characters", "You have hit the limit for this account · resets Nov 27, 3pm (America/Argentina/ComodRivadavia)", "2026-11-25 13:43", nil, "2026-11-27 18:00"},
		{"over the year end", "resets Jan 2, 3pm (UTC)", "2026-12-30 12:00", nil, "2027-01-02 15:00"},
		{"written seconds after the printed minute", "resets 10:30pm (UTC)", "2026-12-14 22:30:30", nil, "2026-12-14 22:30"},
		// The clocks jump from 2am to 3am: 3:30am that morning is EDT.
		{"after the spring change", "resets 3:30am (America/New_York)", "2026-03-08 05:00", nil, "2026-03-08 07:30"},
		{"across the spring change to tomorrow", "resets 9am (America/New_York)", "2026-03-07 20:00", nil, "2026-03-08 13:00"},
		// 1:30am happens twice on the autumn night; the later one is taken.
		{"the autumn change takes the later time", "resets 1:30am (America/New_York)", "2026-11-01 04:00", nil, "2026-11-01 06:30"},

		{"an unknown zone", "resets 9pm (Mars/Olympus)", "2026-12-14 12:00", time.UTC, ""},
		{"a zone cut off", "resets 9pm (Asia/Tok", "2026-12-14 12:00", time.UTC, ""},
		{"a zone that is not a zone name", "resets 9pm (Local)", "2026-12-14 12:00", time.UTC, ""},
		{"a date with no clock time", "resets Aug 10", "2026-08-05 00:00", time.UTC, ""},
		{"in a moment", "Please try again in a moment.", "2026-12-14 12:00", time.UTC, ""},
		{"no reset words", "You've hit your weekly limit", "2026-12-14 12:00", time.UTC, ""},
		{"a day the month does not have", "resets Feb 30, 3pm", "2026-02-20 00:00", time.UTC, ""},
		{"further out than any limit runs", "resets Nov 27, 3pm (UTC)", "2026-12-14 12:00", nil, ""},
		{"an hour that is not one", "resets 13pm", "2026-12-14 12:00", time.UTC, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := resetTimeIn(tc.text, at(tc.ref), tc.local)
			if tc.want == "" {
				if ok {
					t.Fatalf("resetTimeIn(%q) = %v, want no time", tc.text, got)
				}
				return
			}
			if !ok || !got.Equal(at(tc.want)) {
				t.Fatalf("resetTimeIn(%q) = %v, %v, want %v", tc.text, got, ok, at(tc.want))
			}
		})
	}
	if got, ok := resetTimeIn("resets 9pm", time.Time{}, time.UTC); ok {
		t.Fatalf("a refusal with no timestamp gave %v", got)
	}
}
