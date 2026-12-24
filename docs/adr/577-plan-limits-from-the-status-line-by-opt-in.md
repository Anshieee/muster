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
  row. Per window the latest reading wins, by the time it was read (amended by #772; it was the
  newest reporting session); a window past its reset is left out, not shown as used. (Amended by
  #793: an account folder's sign-in is one of the machine's, see ADR 793.)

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

## Amended by #772

- **A redraw is not a reading.** The status line document carries the figures of the session's last
  API answer, and the engine redraws it without one. Stamping each redraw with the current time let an
  idle session's old percentage outrank a newer one, and after a login switch put one account's
  figures under another.
- **The proof of a new answer is `cost.total_api_duration_ms`.** Measured on 2.1.357, one session: 0
  and no `rate_limits` before the first answer; larger with each answer; unchanged by a redraw with no
  answer; 0 again after `/clear`, with the old figures still in the document. So the relay keeps a
  baseline (that counter, the `session_id`, the signed-in account) and saves a redraw's figures only
  when the counter grew for the same conversation and account. Anything else only moves the baseline.
- **Each window keeps its own read time**, and that orders readings. A file from a build before this
  has none, so its figures rank below any proven one.
- **The echo filter of #632 is gone.** It dropped a window identical to one another account held; the
  rule above covers that case, and the filter also refused a real reading that happened to match.
- **Why not "the highest percent wins".** A real reset in the middle of a window was observed, 97 to 0
  with the same reset time, and it must show.
- **Why not config:** no setting can tell an old figure from a new one.
- **Accepted limits.** After an upgrade or a login switch a session reports again from its second
  redraw with a new answer at the latest. Two requests in flight across a login switch can still put
  one figure under the new account, until its next answer. Whether a request the engine makes on its
  own, which grows the counter, also refreshes `rate_limits` has not been measured. Whether a refused
  request grows the counter was left open here and is answered under #777.

## Amended by #777

- **Measured on 2.1.358**, the engine's own terminal interface against a stand-in API on the same
  machine. The refusal was a `429` with the `anthropic-ratelimit-unified-*` headers (status
  `rejected`, 5h utilization 1.0), so what is measured is what the engine does with such an answer,
  not what a provider sends.
  - A refused request leaves `cost.total_api_duration_ms` **unchanged**, and the status line is
    redrawn with the refusing window's figure raised (40 to 100) under that same counter. The same
    holds when no request had been answered (counter 0) and right after a `/clear`.
  - `/clear` starts a **new `session_id`** as well as setting the counter to 0.
  - An idle redraw repeats the counter and the figures.
- **At an unchanged counter, a window that moved up is a new reading.** Moved up means a window the
  redraws had not carried, a higher percentage or a later reset time, on a window whose reset time
  has not passed. Only that window is saved. An idle redraw carries what the one before did, so it
  saves nothing. For this the baseline keeps what the redraws carried; a file from an older build has
  none, and its first redraw only records it.
- **Not between a login switch and the first answer after it.** The refused request may still have
  been signed in as the old account, and saving it would show the new account as blocked. So a new
  account that is refused before any answer gets no figure from that session.
- **Inside a conversation the counter never moves back, except to 0.** Two relays of one session can
  overlap; whether the engine can finish them out of order is not known. A lower, non-zero counter is
  a relay that finished late and changes nothing. The baseline also remembers the conversation and
  counter a `/clear` moved away from, so a relay from before it cannot take the baseline back.
- **Accepted limits.** A counter that fell to a lower non-zero value inside one conversation would
  read as late until it passed the old value; no such fall has been seen. A redraw at exactly the
  counter a conversation was left at is passed over, so going back to that conversation can skip one
  answer, or a refusal made before it. The relay reads and writes its file without a lock, so two
  running in the same instant can still keep the older one's write.
