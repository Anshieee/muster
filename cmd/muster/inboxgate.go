package main

// muster #599: the inbox route is deprecated and refused. FLEET_INBOX_INDEX no
// longer turns anything on, so the #196 principal-table requirement is retired:
// the variable is ignored, with one warning at startup and a doctor warn row.

// inboxIndexDeprecatedSummary is the doctor row's one-line statement.
const inboxIndexDeprecatedSummary = "FLEET_INBOX_INDEX is set but unused — remove it"

// inboxIndexStartupWarning is the single startup log line. It names the
// deprecation and the way out without echoing the machine-local path.
const inboxIndexStartupWarning = "muster: FLEET_INBOX_INDEX is deprecated and ignored — the inbox route is " +
	"retired (#599); unset it and stop the index writer (docs/deploy.md)"

// inboxIndexWarning returns the startup warning for a configured index, or ""
// when the variable is unset (the intended state).
func inboxIndexWarning(indexDir string) string {
	if indexDir == "" {
		return ""
	}
	return inboxIndexStartupWarning
}
