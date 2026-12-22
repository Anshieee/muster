package kit

import (
	"strings"
	"testing"
	"time"
)

func TestNonceShapeAndUniqueness(t *testing.T) {
	seen := make(map[string]bool, 10000)
	for i := 0; i < 10000; i++ {
		n := Nonce()
		if len(n) != nonceLen {
			t.Fatalf("nonce %q has length %d, want %d", n, len(n), nonceLen)
		}
		if n[0] < 'a' || n[0] > 'z' {
			t.Fatalf("nonce %q does not start with a lower-case letter", n)
		}
		for _, r := range n {
			if !strings.ContainsRune(nonceAlphabet, r) {
				t.Fatalf("nonce %q holds %q, outside %q", n, r, nonceAlphabet)
			}
		}
		if seen[n] {
			t.Fatalf("nonce collision at %d: %q", i, n)
		}
		seen[n] = true
	}
}

func TestRunIDCarriesTimeAndNonce(t *testing.T) {
	now := time.Date(2026, 12, 22, 5, 12, 34, 0, time.UTC)
	id := RunID(now)
	const wantPrefix = "20261222T051234Z-"
	if !strings.HasPrefix(id, wantPrefix) {
		t.Fatalf("run id %q does not start with %q", id, wantPrefix)
	}
	if got := len(id) - len(wantPrefix); got != 6 {
		t.Fatalf("run id %q has %d nonce chars, want 6", id, got)
	}
}

func TestRunIDIsUTCRegardlessOfLocation(t *testing.T) {
	loc := time.FixedZone("x", 3600)
	now := time.Date(2026, 12, 22, 6, 12, 34, 0, loc) // 05:12:34Z
	if got := RunID(now); !strings.HasPrefix(got, "20261222T051234Z-") {
		t.Fatalf("run id %q not stamped in UTC", got)
	}
}
