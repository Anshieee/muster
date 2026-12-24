package logtext

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestFieldLeavesAPlainValueAndQuotesTheRest(t *testing.T) {
	for in, want := range map[string]string{
		"s1":           "s1",
		"box/filing💬":  "box/filing💬",
		"":             `""`,
		"two words":    `"two words"`,
		`a"b`:          `"a\"b"`,
		`a\b`:          `"a\\b"`,
		"a\nb":         `"a\nb"`,
		"a\x1b[31m":    `"a\x1b[31m"`,
		"a\u2028b":     `"a\u2028b"`,
		"a\u00a0b":     `"a\u00a0b"`,
		"bad\xffbytes": `"bad\xffbytes"`,
	} {
		if got := Field(in); got != want {
			t.Errorf("Field(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestTextKeepsSentencesAndQuotesALineBreak(t *testing.T) {
	const plain = `no session named "s1" on this machine`
	if got := Text(plain, 100); got != plain {
		t.Errorf("Text(%q) = %s", plain, got)
	}
	if got := Text("first\nsecond", 100); got != `"first\nsecond"` {
		t.Errorf("Text with a line break = %s", got)
	}
	if got := Text(strings.Repeat("a", 500), 100); len(got) != 100 {
		t.Errorf("Text cuts first, got %d bytes", len(got))
	}
}

func TestClipAndClipMiddleBoundOnARuneBoundary(t *testing.T) {
	for _, s := range []string{strings.Repeat("é", 300), "x" + strings.Repeat("é", 300)} {
		for name, got := range map[string]string{"Clip": Clip(s, 101), "ClipMiddle": ClipMiddle(s, 101)} {
			if len(got) > 101 || !utf8.ValidString(got) || !strings.Contains(got, mark) {
				t.Errorf("%s: %d bytes, valid=%v: %q", name, len(got), utf8.ValidString(got), got)
			}
		}
	}
	if got := Clip("short", 5); got != "short" {
		t.Errorf("Clip of a value that fits = %q", got)
	}
	got := ClipMiddle("head-"+strings.Repeat("m", 100)+"-tail", 20)
	if len(got) != 20 || !strings.HasPrefix(got, "head-") || !strings.HasSuffix(got, "-tail") {
		t.Errorf("ClipMiddle keeps both ends, got %q", got)
	}
}
