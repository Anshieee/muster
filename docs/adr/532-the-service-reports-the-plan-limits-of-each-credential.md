# 532 — the service reports the subscription plan limits of each credential

## Context

A client that shows a session's token use wants the plan's windows beside it: the 5-hour
window, the weekly window, a per-model window, how much of each is used and when each
resets. The service reported only `quota.state` (blocked or not). Reading the figures can
need a login, which is the security-sensitive part, so the sources were measured before
any was chosen. The owner ruled the shape: `planLimits` on the existing
`credentials[]` rows of `GET /v1/runtimes`, no new route, no new secret.

## Decision

`RuntimeCredential.planLimits` is `{available, reason?, windows?, fetchedAt?}`, present on
every row so a client never reads a missing figure as zero (`machines.go`, contract in
`docs/spec/api-http.md`).

**Source measured (the spike).**

- **A, the engine's own data, no secret read by this service.** The Claude Code terminal
  engine puts `rate_limits` in the JSON its status line receives (measured on 2.1.346 in a
  scratch multiplexer server: `rate_limits.seven_day.{used_percentage, resets_at}`; a window
  is absent until the engine has seen it). The service gets it only by configuring the
  engine's status line in each session, which replaces whatever status line the person
  runs. That changes the engine's own configuration and is a decision of its own, so it is
  **not shipped here**; the terminal runtime reports no credential rows today and carries no
  figures. The opencode engine exposes no plan figures.
- **B, the sign-in the service already holds (shipped).** The ChatGPT sign-in is stored and
  renewed by the service (`grant.Refresher`). `grant.UsagePoller` reads the provider's
  usage endpoint with that access token and account id. The answer holds a primary and a
  secondary window under `rate_limit` and further named limits under
  `additional_rate_limits`; windows are named by length (`5h`, `weekly`, else `Nd`, `Nh`,
  `Ns`) and a named limit prefixes its slug (`gpt-5-codex-5h`).
- **C, the engine's login out of the OS credential store, ruled out** by the owner: a new
  secret this service does not hold.

**What is read, and where it is held.** The one credential used is the grant's access token
and account id. They go out in two request headers to the usage endpoint over TLS and are
never stored, logged or returned. What is kept in memory is the figures (a percentage and a
reset time per window) and a reading time. A failure keeps a sentence naming a status or a
shape, never a body (`internal/grant/usage.go`).

**Refresh.** On a fixed interval of the service's own (`grant.UsageInterval`, five minutes),
started with the refresher and ended with it. The listing returns the last reading and
starts no request, so a client can never trigger a probe. A failure replaces the reading
with `available: false` and a reason, and the next interval tries again.

**The endpoint is undocumented.** Every way it can fail (no sign-in, a refused token, an
unreachable provider, a status other than 200, an answer that is not the narrow shape read)
is `available: false` with a reason, and a figure that is missing a percentage or a reset is
dropped, never zeroed.

## Consequences

- `planLimits` is the one part of a credential row not answered from what is already held;
  it is answered from the last reading, and `fetchedAt` says how old it is.
- The usage endpoint's field names are the provider's to change. The tests pin the shape
  the service reads; a change shows as `available: false`, not an error.
- Claude plan figures need a follow-up decision (source A above) before the terminal runtime
  can report any.
