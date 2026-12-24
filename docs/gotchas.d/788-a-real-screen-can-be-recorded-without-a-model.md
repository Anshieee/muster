# A real dialog or a failed turn can be recorded without a model

A classifier fixture built from belief confirms the belief. Dialogs look as
though they need a signed-in runtime and a model that happens to call the right
tool. They need neither: the runtime draws them for whatever its API endpoint
answers.

- Give the runtime a scratch home whose state file marks onboarding done, the
  working directory trusted and a made-up API key approved, and point its base
  URL at a stub on the loopback interface. The stub answers the messages endpoint
  with the tool call wanted (a shell command, a question) and plain text after
  it, and answers everything else with an empty object.
- For a failed turn, point the base URL at a port nothing listens on and cap the
  retries, or the failure takes minutes to appear.
- Start it on a private multiplexer server, as `AGENTS.md` describes, and capture
  with the escape sequences kept: paint is half of what the classifier reads.
- For a usage-limit refusal, sign the scratch runtime in with a made-up
  subscription token instead of an API key, and have the stub answer `429` with
  `anthropic-ratelimit-unified-status: rejected`, a reset time in
  `anthropic-ratelimit-unified-reset` and a representative claim
  (`five_hour`). The runtime draws its own notice from those headers. Answer one
  turn first to get the notice with earlier output above it (muster#826).
- A pseudo-terminal read through a terminal-emulator library is enough when only
  the text of the screen matters; it needs no multiplexer.
- On 2.1.358 the default permission mode asks nothing for a harmless command.
  Start with `--permission-mode default`, or no dialog appears. A settings rule
  that says to ask gives the two-option form.
- The same driver that the service runs can be pointed at that server, which
  checks a change against the live runtime and not only against its capture.

First used for muster#788 and muster#799.
