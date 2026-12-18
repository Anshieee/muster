package driver

import (
	"math/rand"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

// receiverStrip and receiverTrim transcribe the receiving runtime's name
// normaliser as REGULAR EXPRESSIONS, the form it is written in there — kept
// deliberately separate from the unicode.In calls SenderName uses, so these
// tests do not check the production code against itself.
var (
	receiverStrip = regexp.MustCompile(`[\p{Cf}\p{Cc}\p{Cs}\p{Zl}\p{Zp}]`)
	receiverDrop  = regexp.MustCompile(`["<>]`)
	receiverTrim  = regexp.MustCompile(`^[\p{Zs}\t\v\f\x{FEFF}]+|[\p{Zs}\t\v\f\x{FEFF}]+$`)
)

// receiverRebuildName is what the receiver writes back into from-name when it
// re-serialises an envelope: drop quotes and angle brackets, strip invisible
// runes, trim, and cut past 64 code points with an ellipsis. "" means it would
// omit the attribute.
func receiverRebuildName(n string) string {
	s := receiverDrop.ReplaceAllString(n, "")
	s = receiverStrip.ReplaceAllString(s, "")
	s = receiverTrim.ReplaceAllString(s, "")
	if r := []rune(s); len(r) > 64 {
		s = string(r[:64]) + "…"
	}
	return s
}

// TestSenderName pins the normalised form of each class of hostile input.
func TestSenderName(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"agent-a · s1 · box", "agent-a · s1 · box"},
		{"👨‍👩‍👧 family", "👨👩👧 family"},
		{`say "hi" <x>`, "say hi x"},
		{"   padded   ", "padded"},
		{"a\x00b\x1bc", "abc"},
		{"line\u2028sep", "linesep"},
		{"\u200d\u200b\u2060", ""},
		{"\"<>\"", ""},
		{"\U000E0080 unassigned", ""},
		{strings.Repeat("a", 64), strings.Repeat("a", 64)},
		{strings.Repeat("a", 65), strings.Repeat("a", 63) + "…"},
		{strings.Repeat("a", 62) + " bbbb", strings.Repeat("a", 62) + "…"},
	} {
		if got := SenderName(tc.in); got != tc.want {
			t.Errorf("SenderName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestSenderNameIsAFixedPointWithinTheCap is the property the whole #158
// mechanism rests on, checked over generated names drawn from the runes most
// likely to break it: whatever SenderName returns, the receiver leaves it
// untouched, it fits the cap.
func TestSenderNameIsAFixedPointWithinTheCap(t *testing.T) {
	pool := []rune{
		'a', 'Z', '0', ' ', '-', '·', '"', '<', '>', '\'', '&', '/',
		'\t', '\n', '\r', 0x00, 0x1b, 0x7f, 0x85,
		0x00a0, 0x2003, 0x3000, 0x202f, 0x1680, // Zs
		0x200b, 0x200c, 0x200d, 0x2060, 0xfeff, 0x202e, 0x00ad, // Cf
		0x2028, 0x2029, // Zl, Zp
		0xfe0f, 0x0301, // variation selector, combining mark
		'👨', '🏳', '日', 'ệ', 0xe000, 0x10ffff, 0xe0080, 0x1f3fb,
		0xff1c, 0x2329, // bracket lookalikes: fine in a name, not in a body
	}
	rng := rand.New(rand.NewSource(158))
	for i := 0; i < 20000; i++ {
		n := rng.Intn(90)
		rs := make([]rune, n)
		for j := range rs {
			rs[j] = pool[rng.Intn(len(pool))]
		}
		raw := string(rs)
		got := SenderName(raw)
		if got == "" {
			continue
		}
		if rt := receiverRebuildName(got); rt != got {
			t.Fatalf("SenderName(%q) = %q, which the receiver rebuilds as %q", raw, got, rt)
		}
		if c := utf8.RuneCountInString(got); c > 64 {
			t.Fatalf("SenderName(%q) = %q is %d code points, over the cap", raw, got, c)
		}
		if strings.ContainsAny(got, "\"<>\n\r") {
			t.Fatalf("SenderName(%q) = %q holds a character the receiver's grammar forbids", raw, got)
		}
	}
}
