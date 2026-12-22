package kit

import "encoding/json"

// SessionCredEnv is the environment variable a session credential is handed to
// a session as (its path). Its presence in a session's environment is what
// tells the messaging cases the sender can authenticate its own HTTP send.
const SessionCredEnv = "MUSTER_SESSION_TOKEN_FILE"

// PingCommand builds the shell command a sender's agent runs to POST a
// session-to-session ping and report the outcome as the one token a case parses.
//
// It prints DELIVERED-<nonce> only when the service answered HTTP 200 with a
// receipt whose outcome means the input was taken — queued, submitted or
// deferred, the same set checkReceipt accepts (live/lifecycle_test.go). Every
// other answer prints FAILED-<nonce>-<code>-<body>: a 200 whose outcome is
// `refused` (the service's own reason then travels in the body instead of being
// lost), a `stalled` or `ended` session, an error status, or a connection that
// produced no status at all. A case that did not get a delivery then reads a
// refusal as a refusal, with its reason, rather than waiting out the delivery
// budget for a message that was never sent.
//
// target is the full /input URL. The credential path comes from
// $SessionCredEnv in the session's own environment, so no token and no service
// URL has to reach the prompt or the report.
func PingCommand(target, nonce string) string {
	body, _ := json.Marshal(map[string]string{"text": "PING " + nonce})
	return "out=$(curl -sS -w '|%{http_code}' -X POST" +
		" -H \"Authorization: Bearer $(cat \"$" + SessionCredEnv + "\")\"" +
		" -H 'Content-Type: application/json'" +
		" --data " + ShellQuote(string(body)) +
		" \"" + target + "\");" +
		" code=${out##*|}; body=${out%|*};" +
		" outcome=$(printf '%s' \"$body\" | sed -n 's/.*\"outcome\"[[:space:]]*:[[:space:]]*\"\\([a-zA-Z]*\\)\".*/\\1/p');" +
		" case \"$code:$outcome\" in" +
		" 200:queued|200:submitted|200:deferred) echo DELIVERED-" + nonce + ";;" +
		" *) echo \"FAILED-" + nonce + "-$code-$body\";;" +
		" esac"
}
