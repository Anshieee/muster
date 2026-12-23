# A test clock fixed in the past hands every create an already expired context

The terminal driver bounds a call with `deadline = driver clock + deadline`. A
test that pins the clock to a fixed past instant therefore gives `Create` a
context that is **already ended** before the first command runs. The fake
multiplexer ignores the context, so nothing shows it.

It bit in #717. A create treats "the context ended during `new-session`" as an
outcome never learned, and "it had ended before the call" as nothing asked. Under
a past clock every create is the second kind, so a test that cancels inside
`new-session` to get the first kind passes or fails without its cancel doing
anything.

Rule: a test that depends on whether a create's context ended passes
`WithDeadline` with a span that reaches past the real clock.
