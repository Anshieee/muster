# ADR 639 — every opencode session starts with the messaging tool

Status: accepted (muster #639). The message bound below is interim: #750 replaces it.

## Context

The service has a tool endpoint a session can message others through (#638),
authenticated by the session's own credential (#637). An agent only uses it if
its runtime was started knowing about it.

Measured on the two supported runtime lines (1.19.6 and 2.6.6):

- A remote tool server whose header is `Bearer {file:{env:NAME}}` connects and
  sends the token; the token is in no configuration file.
- A server that cannot be reached when the runtime connects is `failed` and is
  **never tried again**.
- 1.19.6 sends a loopback request to `HTTP_PROXY` unless `NO_PROXY` covers it;
  2.6.6 does not.
- 2.6.6 offers a tool server's tools to the model through its `execute` tool.

## Decision

1. The driver writes the server into each session's own `mcp` configuration, on
   every start, with the credential as a reference. It never refuses a start:
   the session's state carries `messagingTool` with the reason instead.
2. **A minted, unbound token gets the handshake.** The runtime connects before
   some runtimes have named the session, and a refusal then would be permanent.
   The handshake and tool list are the same for every session; a tool call is
   refused until the bind.
3. **The loopback listeners are bound before the driver is built**, serving the
   handshake alone, because the sessions are started again during that build.
   Everything else is dropped without an answer, so a probe still reads "not up".
4. A runtime taken over across a restart keeps what it was started with; its
   state says when that no longer reaches the service.
5. **An interim bound of 30 messages an hour per receiving session.** The issue
   allowed landing after #750 or before it with a bound #750 replaces; #750 was
   not planned yet, so this lands before. In memory, refused and not held, and it
   counts only messages made with a session's own credential.

## Consequences

- On a machine with `sessionCredentials` off, which is the default, nothing
  changes except that opencode sessions say why they are without the tool.
- Until #750, two sessions answering each other can still cost about sixty turns
  an hour, and a restart forgets the count.
- A project's own tool server named `muster-sessions` is merged over this one by
  the runtime. It is a different name from anything a project is likely to use,
  not a protection.
