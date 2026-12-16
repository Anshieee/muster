# 577 — plan limits for the terminal runtime come from the engine's status line, by opt-in only

## Context

#532 measured a source of plan figures for the terminal runtime's engine: the JSON the
engine hands its status line command carries `rate_limits.<window>.{used_percentage,
resets_at}`. The service can receive it only by being the status line in a session it starts,
and a status line is one slot, so doing that displaces the person's own. The owner ruled
(2026-12-15): not by default; a per-session or per-machine opt-in is fine, and the person's own
status line must keep working with it on.

## Decision

- **Opt-in at two levels, off by default.** `statusLinePlanLimits` on a create (tri-state; the
  create's word wins) and in the machine configuration (read at start). With it off the driver
  adds no settings, creates nothing, and the credential row says `{available:false, reason}`
  with a reason that names the opt-in.
- **The relay is the service's own binary** (`muster statusline-relay`), so there is no script
  to install and the figures' parser is tested Go. It records window name, percentage and reset
  time only, never the rest of the document, in an owner-only file per session.
- **Passthrough is resolved by the relay on every run**, not by the service at create: the
  settings a session reads (managed, local, project, user; managed and project only under
  `isolateConfiguration`) can change during a session, and the service would otherwise copy a
  command it does not own into a file it writes.
- **One `--settings`.** Measured on 2.1.347: two `--settings` on one command line applied
  neither. With the opt-in on, the create's own launch settings and the status line are merged
  into one file and that is the only `--settings`. A create whose settings already name
  `statusLine` is refused; which claimant wins is the caller's to say.
- **The row is the machine's own sign-in.** The figures belong to an account; a session handed a
  credential of its own (`credentialVars`) runs on another, so its figures are not used for the
  row. Per window the newest reporting session wins; a window past its reset is left out, not
  shown as used.

## Consequences

- The relay path is in the session's settings file for the session's life: an upgrade that moves
  the binary leaves running sessions on the old command until they end.
- The person's status line `padding` is not carried.

## Amended by #594

- **Health flag and remote refusal.** `/v1/health` reports `supportsStatusLinePlanLimits`, and the
  remote driver refuses an explicit `true` to a peer that lacks it (`requireStatusLinePlanLimits`, the
  `requireSandbox` pattern), so an old peer no longer reads as the opt-in being off. The create wire
  body of the remote driver carries the field. The seven copies of "store what health said" are one
  function, so a capability added later cannot be learned by one site and missed by another.
- **A resume keeps the opt-in.** The driver remembers, per conversation, that a session ran with the
  relay (file `statusline-optin`, 90 days from last seen). The evidence is the session's own directory
  under the state directory, which exists exactly for an opted-in session and survives a restart, read
  by the listing together with the conversation it resolved. So the machine's default and sessions
  adopted after a restart are covered, not only an explicit `true` on a create. Precedence: explicit
  value on the resume, then the remembered opt-in, then the machine's setting. A remembered opt-in is
  "when you can": never a refusal, and not applied when the resume's own settings name `statusLine`.
  Only an opt-in is remembered.
- **Why not the service's launch record** (the one `permissionMode` and `settings` are carried from):
  it records what a create said, so a session started under the machine default is invisible to it,
  and a carried explicit `true` would make a resume fail on a driver that cannot relay, which is the
  outcome the carry for modes already avoids (#329).
