# ADR 617 — The subscription sign-in runs in the sessions' context

**Status:** accepted (2026-12-23)
**Issue:** muster #617 · builds on ADR 498 (a client links a runtime's credentials
through the service) and ADR 497 (the service says which provider credentials a
runtime can be given) · sign-out and saved credentials are #628

## Context

One runtime here is a program a person signs in to with their own subscription: a
browser approves an account and the program stores the result where it will look
for it. That credential is not a value the service can hold — there is no token to
copy, and storing one would be a different account's — so #498's routes, which
write values the service owns, do not reach it.

Where the program stores it depends on the environment it runs in. A service
started as a Background job does not share the interactive shell's login context:
the same program, run by the service's own sessions, reads signed out while the
operator's terminal reads signed in. A sign-in performed in the operator's
context would therefore leave every session of this service signed out, and the
failure would look like a working sign-in that does nothing.

Measured on the program itself:

- `auth status --json` answers `loggedIn`, `authMethod` and `apiProvider`, and
  exits 0 when signed in and 1 when not. Only `claude.ai` over `firstParty` is
  this subscription; an operator-supplied token, an API key, a helper or a cloud
  provider are all *logged in* and all shadow it.
- `auth login` prints an address to a pane and then reads a code from it.
- A headless run with no login prints a sentence and exits non-zero — so an exit
  code, not parsing prose, is what says whether a login is usable.

## Decision

### 1. The sign-in is a scratch session of the service's own

`StartLogin` starts the program **in a session on the sessions' own server**, with
exactly the environment a session of this runtime is created with (`sessionEnv`,
staged owner-only, the same resolution a create uses). That is the only context
whose answer is the one its sessions will get.

- The session's name carries a reserved prefix. `enumerateServer` drops those rows,
  so no listing, read, send, rename or close reaches one as a caller's; `Create`
  and `Rename` refuse a caller-supplied name that resolves to the prefix. The first
  credentials call sweeps any left from an earlier run.
- The pane is the transport for the code, so the sign-in session stays alive for
  the attempt (15 minutes) and is ended in every case — signed in, rejected,
  expired, or gone.
- The program's own sign-out is never run. Nothing in this lane builds that argv.

### 2. Start, answer, poll — four routes

`POST …/subscription/login` starts and answers the address; `PUT
…/subscription/login/{id}` carries the code the person was given; `GET
…/subscription/login/{id}` is one attempt; `GET …/subscription/login` is the
machine's state with no attempt id. All four need the `credentials` grant, and a
malformed code (`400`) or a settled attempt (`409`) is refused before anything
reaches the pane.

- **Nothing starts when it could not work.** A `409 conflict` names a variable the
  sessions' environment already carries that would shadow the sign-in
  (`ANTHROPIC_API_KEY`, `ANTHROPIC_AUTH_TOKEN`, `CLAUDE_CODE_OAUTH_TOKEN`), or the
  non-subscription method the runtime already reports. Both are facts about the
  environment and the runtime, read before the session starts.
- **The code is delivered, not spelled.** It is written to an owner-only file,
  pasted into the pane through the multiplexer's paste buffer, submitted, and the
  file is removed at once. It is never on a command line, never logged, echoed or
  returned, and no response or audit line carries it or the attempt's id.

### 3. `approved` is two facts, not one

A stored sign-in is not enough: the status read must report the subscription, and
a throwaway headless run of the program must answer (exit 0 with output). The
attempt is `proving` while that runs, `approved` with the account's email and plan
only when both hold, and `failed` naming the method when the runtime reports
another one. The proof is never run for a signed-out machine, for a shadowing
login, or for a code the program rejected — the last of those is `failed` with a
reason that says to start again for a new address.

### 4. The id-less read is a cache, and never waits

`GET …/subscription/login` answers a live attempt as it is; otherwise a result
younger than 5 minutes; otherwise `proving` while one shared refresh runs. A
refresh ends `signed-out`, `shadowed` (with `authMethod`) or `approved` with
account and proof, or `failed`. It never waits for a proof, so a client can ask
"what is this machine" without holding a request open for a minute.

### 5. The wire stays additive

`CredentialLogin` gains `needsCode`, `authMethod`, `proof` and `account`, its `id`
becomes optional, and three states are added (`proving`, `signed-out`,
`shadowed`). Two optional interfaces carry the new calls
(`CredentialLoginCoder`, `CredentialLoginReader`), so a runtime that does not
implement them — and every other driver — is untouched: a request that needs them
is `501 unsupported`.

## Consequences

- Sign-out and saved-credential handling are #628; on this runtime `DELETE
  …/subscription`, `PUT`/`DELETE …/api-key` and the key routes are `501
  unsupported`, and the specification says so.
- The address pattern matched out of the pane is the one dependency on the
  program's wording. A wording change makes an attempt time out with a fixed
  reason, not a wrong sign-in.
- A plan window that is used up fails the proof although the sign-in is stored.
  The reason names the proof session, so that is diagnosable rather than silent.
- The macOS shape is **not** measured: that the browser is suppressed, the printed
  address, and the `authMethod` of a system-keychain login are assumptions. A real
  sign-in from the service's own background job is a person's check after the
  build.
- The program's messages say a sign-in over an existing login can remove the
  stored previous one. This lane never runs a sign-out, and that is all it pins;
  nothing measures what the program itself does to the account it replaces.
