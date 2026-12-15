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
- A peer on a build that predates the field drops it, which reads as off. No health flag and no
  remote refusal were added (the `isolateConfiguration` pattern costs seven sites); an explicit
  `true` to an old peer is silently off.
- The opt-in is not carried across a resume, and the person's status line `padding` is not
  carried.
