package e2efake

// The expected failures: what the product does not do yet, one issue each. An
// entry absorbs exactly its own predicate failure and nothing else: a failed
// read, a golden mismatch or two reads that differ fail the case regardless.

import (
	"fmt"
	"slices"
	"testing"
)

type knownFailure struct {
	runtime, name string
	issue         int
	// message is the predicate's whole failure.
	message string
}

// ledger is filled by each runtime's own file from init.
var ledger []knownFailure

func judge(t *testing.T, runtime, name string, failure error) {
	t.Helper()
	i := slices.IndexFunc(ledger, func(k knownFailure) bool { return k.runtime == runtime && k.name == name })
	switch {
	case i < 0 && failure != nil:
		t.Error(failure)
	case i >= 0 && failure == nil:
		t.Errorf("passed, and is listed as failing for #%d: take the entry out", ledger[i].issue)
	case i >= 0 && failure.Error() != ledger[i].message:
		t.Errorf("failed otherwise than #%d says:\n got %q\nwant %q", ledger[i].issue, failure, ledger[i].message)
	case i >= 0:
		fmt.Printf("xfail #%d: %s/%s\n", ledger[i].issue, runtime, name)
	}
}

func TestLedgerEntriesNameAnIssue(t *testing.T) {
	seen := map[string]bool{}
	for _, k := range ledger {
		key := k.runtime + "/" + k.name
		if k.issue <= 0 {
			t.Errorf("%s: an expected failure with no issue number", key)
		}
		if k.message == "" || !slices.Contains(caseNames(), k.name) {
			t.Errorf("%s: an expected failure needs a case of the list and its message", key)
		}
		if seen[key] {
			t.Errorf("%s: listed twice", key)
		}
		seen[key] = true
	}
}
