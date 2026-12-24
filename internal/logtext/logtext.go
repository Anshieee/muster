// Package logtext renders a value that came from outside the process for one
// line of the log (muster #759).
//
// The service's log is read a line at a time, by people and by grep. A value
// printed as it arrived can hold a line break, and what follows the break then
// stands on a line of its own and reads like a record the service wrote. These
// functions keep one value on one line, inside one field, and no longer than the
// caller allows.
//
// A plain value is returned unchanged, so a normal line reads as it always did.
package logtext

import (
	"strconv"
	"unicode/utf8"
)

// mark stands where Clip and ClipMiddle dropped something.
const mark = "..."

// Field returns s fit to be one space-separated field of a log line: as it
// stands when every character is printable and none is a space, a quote or a
// backslash, and quoted as a Go string (strconv.Quote) otherwise. Non-ASCII
// letters and symbols are printable and stay as they are. An empty s is `""`.
//
// Field does not limit the length: cut the value with Clip first.
func Field(s string) string {
	if s == "" || !printable(s, false) {
		return strconv.Quote(s)
	}
	return s
}

// Text is Field for the free text that ends a line, an error above all: spaces,
// quotes and backslashes are left as they are, and the whole is quoted only when
// it holds something that is not printable, a line break among them. The text is
// cut at max bytes first.
func Text(s string, max int) string {
	s = Clip(s, max)
	if !printable(s, true) {
		return strconv.Quote(s)
	}
	return s
}

func printable(s string, text bool) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !strconv.IsPrint(r) {
			return false
		}
		if !text && (r == ' ' || r == '"' || r == '\\') {
			return false
		}
	}
	return true
}

// Clip returns s unchanged when it fits in max bytes, else its longest prefix
// that ends on a rune boundary, with `...` after it, the whole being max bytes
// or fewer.
//
// The cap is on the value's own bytes, before any quoting: escaping can make the
// printed form up to four times as long.
func Clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:headCut(s, max-len(mark))] + mark
}

// ClipMiddle is Clip for a value whose end matters as much as its start: it
// keeps both and puts the `...` between them. An audit actor ends with who
// vouched for the caller, which a long name in front of it must not push off the
// line.
func ClipMiddle(s string, max int) string {
	if len(s) <= max {
		return s
	}
	keep := max - len(mark)
	head := headCut(s, keep-keep/2)
	tail := len(s) - keep/2
	for tail < len(s) && !utf8.RuneStart(s[tail]) {
		tail++
	}
	return s[:head] + mark + s[tail:]
}

// headCut is the largest rune boundary of s at or below n.
func headCut(s string, n int) int {
	if n <= 0 {
		return 0
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}
