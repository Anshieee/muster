# A test clock fixed in the past hands every create an already expired context

The terminal driver bounds a call with `deadline = driver clock + deadline`. A
test that pins the clock to a fixed past instant therefore gives `Create` a
context that is **already ended** before the first command runs. The fake
multiplexer ignores the context, so nothing shows it.

It bit when a create began to treat "context ended during `new-session`" as an
outcome never learned (#717): three tests that assert a refused start leaves
nothing behind started failing, and a new test that cancelled the context passed
without the cancel doing anything.

Rule: a test that depends on whether a create's context ended passes
`WithDeadline` with a span that reaches past the real clock.

A second one from the same work: every per-session directory this driver keeps is
named after the **session name**. Nothing owned a name until `new-session`, so any
cleanup "by name" could reach another session's files. A create now holds its name
(`claimName`); a new per-session directory must be dropped, kept and swept the way
the existing three are, and added to `clearNameLeftovers`.
