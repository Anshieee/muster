//go:build !windows

package e2efake

// What opencode 1.x does not do yet.

func init() {
	ledger = append(ledger,
		knownFailure{runtime: "opencode-1x", name: "echo_none", issue: 811,
			message: "record entries are [assistant], want [user assistant]"},
		knownFailure{runtime: "opencode-1x", name: "echo_late", issue: 811,
			message: "record entries are [assistant user], want [user assistant]"},
		knownFailure{runtime: "opencode-1x", name: "question_respond", issue: 812,
			message: "respond to a structured question answered 501"},
	)
}
