# ADR 637 — A session holds its own credential

**Status:** accepted (2026-12-22)
**Issue:** muster #637 · ruling 2026-12-21 keeps the per-agent token in force
beside it · relates to ADR 395 (a scope only narrows), ADR 153 (a session label
is service-owned with its own grant), the peer relay layer (ADR 81)

## Context

A session's agent is a program that runs tools. It has no way to address muster
as *itself*: the only bearer it could hold is the operator's token or a peer's,
so a request from inside a session is indistinguishable from one from an
operator and can do everything either can. The prompt-injection case is the one
that matters — text a session reads drives a program that holds a credential
narrow enough that drive is all it can do.

The durable token ruling (2026-12-21) settles the shape: the new per-session
credential sits **beside** the existing per-agent token and never replaces it.

What the machine already has to build on:

- The terminal driver knows a session's id before the process starts (it is the
  resolved name), and its environment goes through an owner-only staged file the
  wrapper reads and unlinks; only the file's path is in argv.
- The opencode driver learns its id later, from the runtime, and rebuilds a
  session's environment from its record on relaunch (restart, unpark, revive).
- A relay authenticates as the relaying **machine** and asserts the caller in
  `Fleet-On-Behalf-Of`; the peer authorizes that machine and records
  `<caller> via <machine>`. No peer change is needed.
- `Principal.Scope` (ADR 395) already establishes the pattern: a field on the
  principal that only narrows, checked at one gate in front of every route.

## Decision

### 1. A self-contained `internal/sessioncred` store

- **Token:** a fixed prefix plus 32 bytes from `crypto/rand`, base64url. The
  prefix lets `authenticated()` skip the store for ordinary tokens; a prefixed
  token that is not found falls through to today's path and is refused there.
- **The token is in no environment, argv or staged file.** The session's
  environment carries only `MUSTER_SESSION_TOKEN_FILE`, whose value is the
  **path** of an owner-only file holding the token (`internal/privfs`). Every
  tool shell would print a value with `env`; a path is not a secret.
- **State document `session-credentials`** holds runtime, id, startedAt,
  SHA-256 of the token, the file's base name and a claim time — never the token.
  Lookup compares with `subtle.ConstantTimeCompare`. Errors name neither the
  token nor its hash.
- The record is identified by its own file name, never by `(runtime, id)`: two
  records may hold one id for a while, and only the lifetime rules below decide
  which one is alive. `Mint` opens a *pending* record bound by `Bind(id)`;
  `Keep` settles it (its process started); `Leave` keeps an unknown outcome
  settled without ending anyone; `Drop` removes a record whose process never
  started. The multiplexer can accept a name it did not originally resolve, so
  `Keep` is what ends an earlier holder of the same name.

### 2. The credential authenticates as the session

- `authenticated()` checks the session prefix **first**, before the
  table/single-token split, and works in both modes. On a hit it builds a
  principal named `session:<machine>/<id>` and attaches it; the id is the only
  identity, never an operator's name.
- The principal's `Token` is **empty on purpose**: the authority a relayed
  request carries is the relaying machine's own. A peer with neither token nor
  key therefore refuses the send by `ErrNoCallerAuthority`, as it should —
  never a forwarded session token, and never the shared token.
- `sessionGate`, called before the handler, allows exactly
  `GET /v1/sessions`, `POST /v1/machines/{machine}/sessions/{id}/input` and
  `GET /v1/whoami`, comparing `r.Pattern`. Everything else, including an empty
  pattern, is `unauthorized` with reason `session-credential`, plus a
  `logDenied` line. A route added later is refused by default.
- **Grants follow the deployment.** With a principal table the principal holds
  `read`, `send` and `relay`; the table authorizes every call and the gate is
  the narrowing. In single-token mode there is no table, so the existing flags
  bound the credential exactly as they bound the shared token: `read` always,
  `send` only with `AllowLocalMutations`, `relay` only with `AllowPeerRelay`.
- `callerFor` ignores an inbound `Fleet-On-Behalf-Of` when the principal is a
  session, so a session cannot claim to be another. `withPrincipal` passes the
  constant `session` to `notePrincipal`, so the metrics registry does not grow
  with every session.

### 3. A send to a session on a peer is relayed

The credential carries `relay`, and because only `/input` passes the gate, that
grant can relay nothing but a send. The session presents its credential only to
its **own** machine; that machine relays as itself and asserts
`Fleet-On-Behalf-Of: session:<machine>/<id>`, so the peer audits
`session:<machine>/<id> via <machine>` and the raw token appears in no request
the peer receives.

### 4. The sender label names the session's own id

In `stampSender`, a session principal always sets `from.Session` to the
authenticated id, creating `from` if absent. On the peer, the existing relay
rules carry it.

### 5. The lifetime is the session's

- API close and the idle/done closers read the time **before** the driver's
  `Close` and pass it to `afterLocalClose`, which calls `End`.
- A captured exit calls `End(rt, e.ID, e.Exit.At)` for each entry of
  `DrainExits()`.
- A listing that finished (`complete`, not reconciling) follows its exits with
  `Retain`, which ends records no live session can hold.
- A rename reads the time before `d.Rename` and calls `Rename`.
- A restart reloads records as settled, file and path unchanged; an opencode
  relaunch or revive re-hands the same path from `PathFor`.
- A create with `resume` is a new session, so it mints a new credential.

### 6. The variable name is reserved, whether or not the feature is on

`MUSTER_SESSION_TOKEN_FILE` is refused (case-insensitively) by
`sessioncred.CheckCallerEnv` in `handleCreateSession` and `handleRevive` on the
machine that serves the call, and in both drivers' `Create` on the caller's
environment. `sessionenv.Validate` refuses a `sessionEnv` entry naming it. A
caller may never choose the file a session reads as its own credential.

### 7. Opt-in, restart-only

`sessionCredentials` (bool, default false) turns the feature on. It is
restart-only, and refused at start without a state directory. When off the
binary calls `Purge`. Every other authority here is denied until written down;
on, a session can type into any session this machine or its peers allow.

## Consequences

- A session's blast radius is a listing of sessions and text into one. A prompt
  injection that drives it can read what it lists and type into a session, and
  nothing else — no create, no close, no record, no rename.
- The token is as private as the state directory. An **unconfined** session runs
  as the service user and can read another session's token file; that holds for
  every credential on the machine today, and confinement (the sandbox read
  grant is exactly this one file) is what removes it for a sandboxed session.
- A sandboxed session gets a credential like any other; the one file is added to
  a **copy** of the sandbox's read paths, so the stored spec is untouched.
- An exit nobody lists keeps a valid credential until the next complete listing.
- A send from a session to a session on a peer is relayed under the relaying
  machine's identity; a peer with no token or key for the far machine refuses it
  and shows as a failed source in a fleet list.
- Room left for later issues: #612 (create), #605 (path compare), #638 (input
  path reuse), #639/#640 (the stable variable name). None of them does anything
  on a machine without `sessionCredentials`.
