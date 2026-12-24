//go:build !windows

package e2efake

// What opencode 2.x does not do yet: the same three things as 1.x.

func init() {
	ledger = append(ledger,
		knownFailure{runtime: "opencode-2x", name: "echo_none", issue: 811,
			message: "record entries are [assistant], want [user assistant]"},
		knownFailure{runtime: "opencode-2x", name: "echo_late", issue: 811,
			message: "record entries are [assistant user], want [user assistant]"},
		knownFailure{runtime: "opencode-2x", name: "question_respond", issue: 812,
			message: "respond to a structured question answered 501"},
	)
}
