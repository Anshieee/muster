package driver

import (
	"strings"
	"unicode"
)

// nameCap is the length cap on a sender name, in code points. SenderName
// truncates to nameCap INCLUDING its own ellipsis.
const nameCap = 64

// nameEllipsis is what a truncated name ends with.
const nameEllipsis = "…"

// SenderName returns raw as one short printable line, or "" when that cannot
// be guaranteed (muster #158). It is the name in the terminal path's
// `[from: …]` line, and the test the service applies to decide whether a
// sender's label prints at all.
//
// The steps, in order:
//
//  1. drop '"', '<' and '>';
//  2. drop every rune in Cf, Cc, Cs, Zl, Zp — format, control, surrogate, line
//     and paragraph separators. Cf includes the zero-width joiner, so a
//     joiner-based compound emoji comes out as its component emoji, side by
//     side. Dropping every line and paragraph separator is also what keeps the
//     label one line;
//  3. trim leading and trailing Zs (after step 2, the only whitespace left);
//  4. cap the length at nameCap code points, the last being the ellipsis.
//
// # Why "" rather than a best effort
//
// A label that cannot be guaranteed must not be guessed at, so every doubtful
// case resolves to "" (the caller then labels the sender "unidentified" rather
// than printing something unvetted):
//
//   - nothing survives normalisation;
//   - the name holds a rune this build's Unicode tables do not assign: a newer
//     table might class it as a format character that this build would keep;
//   - the result is somehow not a fixed point of the steps above. That cannot
//     happen for a name built above, and is checked anyway.
func SenderName(raw string) string {
	name := normaliseName(raw)
	if name == "" {
		return ""
	}
	// Normalising alone would cut to nameCap and add an ellipsis, giving
	// nameCap+1. Cut here so the ellipsis lands inside the cap.
	name = cutName(name, nameCap)
	for _, r := range name {
		if !assigned(r) {
			return ""
		}
	}
	if normaliseName(name) != name || strings.ContainsAny(name, "\"<>\n\r") {
		return ""
	}
	return name
}

// LabelName returns raw as the name a label line may print, or "" when that
// cannot be guaranteed (muster #604, #638). It is what both label lines,
// `[from: …]` and `[person: …]`, put after their colon.
//
// It is SenderName with one step in front: every rune in the Ps (open
// punctuation) or Pe (close punctuation) category except a round bracket — `(`,
// `)`, the full-width `（`, `）` — is dropped. Square brackets are Ps and Pe, so
// a name cannot close a label early, hold `[from: …]`, or open a second
// `[person: …]` or a numbered `[from #9: …]` of its own. Round brackets are kept
// because they cannot forge a label. Everything SenderName then guarantees holds
// unchanged, including the fixed-point and 64-code-point properties.
//
// A name that is already a fixed point of this function is returned unchanged.
func LabelName(raw string) string {
	return SenderName(dropBrackets(raw))
}

// dropBrackets is the step LabelName puts in front of SenderName.
func dropBrackets(raw string) string {
	return strings.Map(func(r rune) rune {
		if !isRoundBracket(r) && unicode.In(r, unicode.Ps, unicode.Pe) {
			return -1
		}
		return r
	}, raw)
}

// cutName returns name in at most limit code points, the last being the
// ellipsis when anything was cut. A name ending in the ellipsis has no trailing
// space for a later trim to remove, so it stays put.
func cutName(name string, limit int) string {
	r := []rune(name)
	if len(r) <= limit {
		return name
	}
	return strings.TrimRightFunc(string(r[:limit-1]), isNameSpace) + nameEllipsis
}

// PersonName returns raw as one short printable line for the terminal path's
// `[person: …]` line (muster #604), or "" when that cannot be guaranteed. It is
// LabelName, under the name its callers read.
func PersonName(raw string) string { return LabelName(raw) }

// isRoundBracket reports whether r is a round bracket LabelName keeps: the
// ASCII pair and its full-width pair.
func isRoundBracket(r rune) bool {
	switch r {
	case '(', ')', '\uff08', '\uff09':
		return true
	}
	return false
}

// normaliseName applies the steps SenderName documents: cleanName, then
// truncate past nameCap with an ellipsis. It is idempotent, which is what makes
// the result of SenderName a fixed point.
func normaliseName(raw string) string {
	s := cleanName(raw)
	if r := []rune(s); len(r) > nameCap {
		s = string(r[:nameCap]) + nameEllipsis
	}
	return s
}

// cleanName is normaliseName without the cut: drop quote and angle-bracket
// characters, drop invisible runes, and trim.
func cleanName(raw string) string {
	s := strings.Map(func(r rune) rune {
		switch {
		case r == '"' || r == '<' || r == '>':
			return -1
		case isInvisible(r):
			return -1
		}
		return r
	}, raw)
	return strings.TrimFunc(s, isNameSpace)
}

// isInvisible matches the strip class: Cf, Cc, Cs, Zl, Zp.
func isInvisible(r rune) bool {
	return unicode.In(r, unicode.Cf, unicode.Cc, unicode.Cs, unicode.Zl, unicode.Zp)
}

// isNameSpace is what the trim can still find once isInvisible
// runes are gone: its whitespace set is the Zs category plus a handful of
// control and format runes, and those are already stripped.
func isNameSpace(r rune) bool { return unicode.Is(unicode.Zs, r) }

// assigned reports whether this build's Unicode tables give r a category other
// than Cn (unassigned).
//
// The C subcategories are listed one by one ON PURPOSE: Go's major table
// unicode.C also covers Cn, so unicode.In(r, ..., unicode.C) is true for every
// unassigned rune and would make this check a no-op. That was the first
// version of this function; the test for an unassigned rune caught it.
func assigned(r rune) bool {
	return unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Z,
		unicode.Cc, unicode.Cf, unicode.Co, unicode.Cs)
}
