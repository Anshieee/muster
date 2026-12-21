# 622 — a block is the credential's fact, a cut-off is the session's

**Issue:** #622 (follows #621; relates to ADR [490](490-a-quota-block-belongs-to-a-credential-not-to-the-machine.md), #489, #56)
**Status:** accepted. Amends the per-session half of ADR 490.

## Context

Two releases of fixes had made a usage limit behave well at the account level
and badly at the session level.

- **#490** moved the block from the machine to the credential: one credential
  being out says nothing about the others, and the block reaches only the
  sessions on it.
- **#621** made the block clear only on evidence — a turn the account served,
  dated after the newest refusal, in any session's record on the credential —
  and never on a session merely observed `working`, because a spinner is a turn
  that only just started and a retry a still-refusing account will fail looks the
  same.

Both were right about the account. Neither distinguished the account from the
session, and the block was applied by writing `status: quota_blocked` onto every
session on the credential. The status reads *this session cannot work*. Measured
on the machine that prompted this change:

| | |
|---|---|
| sessions reading `quota_blocked` | **97** |
| sessions with a refusal in their own record | **2** |

The block was true 97 times; the refusal was true twice. A supervisor that read
the status as "the account is blocked" got the right answer in the wrong shape; a
supervisor that read it as "this session is stuck" was wrong 95 times, and
stopped dispatching to 95 sessions that could work.

## Decision

**The account block and the session refusal are two facts, reported at the level
each is true of.**

1. **The block stays the credential's.** It is listed once machine-wide on
   `sources[].quotas` and announced on `machine.quota`, and it rides on each
   session started with that credential as `state.quota`. This is the field a
   scheduler reads to decide which credentials to stop dispatching to.
2. **`status: quota_blocked` narrows to a session's own cut-off.** A session
   reads it only while its own record shows the newest entry is the refusal (or,
   where no record store can be read, while its own screen still shows the
   notice). Every other session on the blocked credential keeps the status its
   own screen shows — `idle`, `working`, `waiting_input` — and carries the block
   beside it. A session observed `working` after being refused keeps `working`
   and its annotation: its work is real.
3. **The annotation says which case a read is.** `QuotaBlock.cutOffAt` is present
   exactly when this session was itself refused; `QuotaBlock.lifted` is true when
   the account block has ended while this session's own refusal still stands (so
   the session reads `quota_blocked` with the annotation saying the account is
   serving again).
4. **A cut-off ends on evidence, plus one thing a session has.** The same rule as
   the account block — a turn the account served, dated after the refusal, in
   this session's record (#621) — and a **send the caller submits to this
   session**, whose start is a deliberate attempt at the account. The entry stops
   counting at that moment whether or not the send succeeds, so a refusal the
   send predates cannot re-create a cut-off. A session command (`/rename`,
   `/remote-control`, `/clear`) or runtime syntax (`!cmd`, any other slash
   command) is not an ordinary message and never ends an entry.
5. **The cut-off is durable where it can be re-dated.** A refusal read from the
   runtime's own record survives a restart; a screen-only cut-off dies with the
   screen that showed it. The entry is keyed to the session's process start, so a
   recycled id cannot revive it, and it is dropped when the session is gone or
   renamed to another process.
6. **The wire.** `QuotaBlock` gains `cutOffAt` and `lifted`. No other field or
   endpoint changes.

## Why these, and not the alternatives

- **One field is enough for the client, if the client is told.** The tempting
  shape is to keep `quota_blocked` meaning the account and add a session flag for
  the refusal. That gives the wrong answer to the common question — a scheduler
  wants "is this session stopped", not "is its account out" — and it makes the
  status a copy of the block again, which is the bug. Narrowing the status to the
  session and offering the block as a field asks each question at the level it
  belongs.
- **`state.quota` is the compatibility bridge.** A client written against
  the old build read `quota_blocked` for the account. That read is now
  `state.quota` (or `sources[].quotas`), which is set on every session on the
  blocked credential — a wider set, not a different one. A client that never
  moves keeps working for the case it was written for; it just stops pinning the
  status to the account. The bridge carries one refinement the old build could
  not: a block is in force only while `state.quota` is present **and not
  `lifted`**. A cut-off session whose account has recovered keeps the field with
  `lifted: true`, so a client must **not** send while the block is in force and
  **must** send to a `lifted` session — that send is how the cut-off resumes.
- **A send ends a cut-off, though it does not end the account block.** The two
  cannot use the same evidence, because a caller's send is not proof the account
  serves — it may fail. What it does prove is that nothing further is waiting on
  *this session's* entry: the caller has tried. Keeping the status at
  `quota_blocked` past a deliberate send would report a session as stopped after
  the caller has attempted exactly what a stopped session needs.
- **The annotation, not a second status.** A session can be simultaneously on a
  blocked credential and holding a draft, at a prompt, or working. A status
  cannot carry two facts; fields can. This is the same reasoning §5 of the
  session contract applies to `lastTurn` and `stalled`.

## Consequences

- **A scheduler reading `quota_blocked` per session must read `state.quota`.** The
  migration is one predicate — `state.quota != null && !state.quota.lifted`, "is a
  block in force" — and it is the test a client should use before sending; the
  release notes name it and this is a minor bump.
- **Account truth and session truth can now differ visibly**, which is the point:
  97 sessions on one blocked account, 2 of them refused, reads as one block and
  two statuses rather than 97 copies of a fact that was only true of the account.
- **A cut-off is one more thing a restart must carry**, alongside the credential
  block. It is stored in the same file, as a map keyed by session id, and read
  back on start; a version of that file without it still loads, with no cut-offs.
- **A peer on the old build reads no `cutOffAt`/`lifted`** and, as in ADR 490,
  sees the per-session status it already acted on. It will still read
  `quota_blocked` for a session this build reports as blocked-but-not-refused;
  the direction of that disagreement is the pre-#622 behaviour, and it is the
  reason this fix could not wait for a lockstep upgrade.
