# ADR: deliver the final hop over a session's own inbox, capability-detected,
# never in place of the pane path

**Issue:** #119 (unblocked by #117's ruling and #116's shipped identity
primitive; #115 is the discovery note; #118 spiked the namespace; #120, the
reply-path question, is unresolved and out of scope here)
**Status:** decided; superseded by [599](599-retire-the-inbox-route.md)

> Superseded by [599](599-retire-the-inbox-route.md): `route: "inbox"` is
> refused with a 400 naming the live lane and `deferred`, `deliversToInbox` is
> always `false`, and `FLEET_INBOX_INDEX` is deprecated and ignored. The inbox
> code is retained for one release, without startup wiring.

## Context

#115 measured that a plain process — not a session, not any part of the
runtime — can deliver a message into a live session's own inbox and have it
arrive as a genuine user turn, on both machines this fleet runs on. That is
strictly better than the terminal-surface path this driver already had:
Send's own doc comment in tmux.go spends hundreds of lines proving a paste
landed and a submit registered, because the composer can silently drop
either. Delivering over the inbox removes the composer from the path
entirely — the failure mode is not detected-and-retried, per the issue body,
it stops existing.

Three things stood between that measurement and shipping it:

- **#117** — whether this service may hold a per-session credential at all.
  Ruled 2026-08-26: yes, full grant, every session on the machine. Not
  narrowed to sessions this service itself started.
- **#116** — resolving a session to its process authoritatively, verified
  immediately before a write, refusing rather than guessing. Shipped
  (`1970c7f`). Filed after a relay that resolved a session name by walking
  the process table delivered cleanly to the WRONG session — a misroute
  that reported success at every layer.
- **#120** — whether a reply nominated to a non-runtime endpoint actually
  arrives. Still open. #119 is briefed to assume one-way delivery only, and
  this change does not touch reply routing at all.

## Decision

Send tries an inbox delivery first, capability-detected per target, and
falls back to the existing pane path — unchanged, byte for byte — whenever
that capability is absent. Four pieces:

1. **`internal/inboxclient`** — the wire protocol only (#115's own
   framing: newline-delimited JSON, an auth line carrying the per-session
   token, a message line, one response line). No path knowledge, no
   `fleet` import, tested entirely over `net.Pipe`.
2. **`fleet.Outcome` gains five values** (`delivered`, `held`, `denied`,
   `expired`, `dropped`) rather than reusing the existing four. `refused`
   IS reused — same word, same shape — but the other five have no honest
   match among `submitted`/`queued`/`refused`/`unknown`, and #117's ruling
   was explicit: "do not flatten `held` or `refused` into a generic
   success... because current callers expect three values." Collapsing
   any of the five into an existing value would be exactly that.
3. **`internal/drivers/tmux/inbox.go`** — `InboxResolver`, an injected
   function from `ProcessIdentity` to `(InboxAddress, ok, err)`. See
   "Why a resolver function, not a path convention" below.
4. **`Send` calls it first**, gated by `inboxEligible` (below), before the
   pane-path enumerate/readiness logic runs at all.

### Why a resolver function, not a path convention (the load-bearing choice)

`internal/probe`'s own #118 spike test already set the precedent this
decision follows: its doc comment states outright that a committed test
hardcoding the real namespace's path or naming convention would "leak an
implementation detail of a system this repo is not allowed to name," and
commits only the generalized shape ("a directory, one file per address")
instead. This repo is PUBLIC and Tier 1 for privacy (CLAUDE.local.md); that
constraint does not relax for a *feature* instead of a *test*.

So neither where a session's inbox socket lives, nor where its credential
comes from, is knowledge this file can hold — not as a hardcoded path, not
as a documented naming convention, not even as a private helper only this
package calls. `InboxResolver` is the seam that knowledge crosses: the
composition root (`cmd/muster`) supplies a real implementation built
from machine-local configuration this repository never commits, the same
shape `WithTrustSeed`'s roots and `FLEET_PEERS`'s addresses already use. A
`Driver` built with no resolver — every existing test, and any consumer
that hasn't wired one — never touches an inbox at all.

### `inboxEligible`: three flags name a pane concept the inbox has none of

`opts.Submit == false` asks to land text in a composer without submitting —
there is no composer on the inbox path to land text in. `ResumeIfStranded`
and `ReplaceIfStranded` both name finishing or discarding a delivery that
stranded in a PANE composer earlier; the inbox path cannot have stranded
anything (that is the entire property #115's issue advertises: the failure
mode stops existing, not "is retried better"). A caller setting any of
these three is explicitly asking for the pane, so `Send` skips the inbox
attempt entirely for that call rather than let the inbox path reinterpret a
pane-shaped request.

### The two-call identity discipline is not relaxed by #117's grant

`sendViaInbox` calls `ResolveProcessIdentity` once, then `inboxResolver`,
then `VerifyProcessIdentity` again immediately before dialing — the same
resolve-then-verify shape #116 was built for, applied here rather than
merely available to be applied. #117's own ruling says this plainly: "This
ruling makes that check more load-bearing, not less." A resolver error or a
capability-absent answer is NOT a refusal (§ below); a verification
failure IS one, always, with no pane fallback — falling back there would
be delivering on the exact best guess #116 exists to forbid, just reached
through a different surface underneath the same call.

### Resolver error and capability-absent are the same outcome, deliberately

`InboxResolver` returning `(_, false, nil)` and returning `(_, false, err)`
are both treated as "no usable capability for this call" by `sendViaInbox`,
never surfaced to `Send`'s caller as a refusal. A resolver-side failure
(its own credential store unreadable, say) is a fact about THIS SERVICE's
plumbing, not about the target session; reporting it as a refusal would
misattribute a local problem to the session being sent to. The honest
response to half a capability is the same as to none of it: fall back to
the pane, which has no dependency on whatever the resolver could not
answer.

## What this deliberately does not do

- **No reply path.** #120 is unresolved; this change is Send only, and
  nothing here binds a reply address or attempts to receive one.
- **No scope narrowing beyond what #117 ruled.** The full grant covers
  every session on the machine; enforcement is structural rather than an
  extra check — `ResolveProcessIdentity` only ever resolves sessions this
  driver's own `enumerate()` already tracks, so there is no broader set to
  accidentally reach.
- **No change to the pane path's own behavior, wording, or test suite.**
  Every existing Send test in this package passes unmodified — see the
  full suite result recorded on the issue at wrap — which is the direct
  evidence for "off by default" being true rather than aspirational.
- **No socket/credential discovery code in this repository.** See "Why a
  resolver function" above; that is not an omission to fill in later, it
  is the shape the privacy constraint requires permanently.

## Alternatives considered

**Reuse `OutcomeRefused`/`OutcomeUnknown` for the whole inbox vocabulary
rather than adding five values.** Rejected: it is precisely the flattening
#117's ruling names and forbids. A caller receiving `held` mapped to
`refused` cannot tell "a human is reviewing this" from "the driver declined
before trying," and #117's own text calls that specific conflation out by
name.

**A hardcoded path convention (e.g. `<root>/<pid>.sock`), matching #118's
generalized description of the real namespace.** Rejected: #118's own test
generalizes the shape as something safe to commit, not the literal
convention as a green light to hardcode it into a shipped feature. A
resolver function costs one type and one option; a hardcoded convention
costs nothing until the real namespace's naming ever changes underneath it
with no signal at build time — the exact fragility #119's own issue body
already names as the reason the pane path stays a fallback.

## Consequences

- A composition root that wants #119's behavior live wires
  `WithInboxResolver` with a real implementation reading machine-local
  configuration; nothing in `cmd/muster` does this yet as of this
  change (out of scope for #119's own issue, which asked for the delivery
  change itself, not composition-root wiring).

  **Addendum, muster #122:** that gap was not hypothetical — it shipped
  and deployed exactly as described, and stayed unreachable because nothing
  outside this file's own tests ever called `WithInboxResolver`. #122 closed
  it with `cmd/muster/inboxresolver.go`: a resolver reading one JSON
  file per pid from an operator-supplied directory (`FLEET_INBOX_INDEX`),
  and `DriverCapabilities.deliversToInbox` (`capabilities.go`, surfaced on
  `GET /v1/runtimes`) so an operator can confirm the wiring is live without
  reading a receipt's wording — the same "a caller should be able to ask"
  argument #121 already made for `build`. Neither addition weakens this
  ADR's own "no socket/credential discovery code in this repository" line
  above: the resolver never lists a directory or guesses a name from a
  pid, it performs one keyed lookup against an index whose location an
  operator supplies and whose shape this repository invents for itself,
  not the real runtime's own convention.
- `fleet.Outcome`'s wire vocabulary grew from four values to nine;
  `docs/spec/session-abstraction.md` §2.4 and `docs/spec/api-http.md`'s
  `input` example are both updated to state the five new values and why
  they are not folded into the existing four.

  **Addendum, muster #144:** #143 found that neither half of this ADR's
  own path had ever been exercised against anything real — `internal/
  inboxclient`'s framing was wrong on both request lines (its own doc
  comment already disclosed the field names were "this package's choice,
  not a transcription"), and a delivery that fully succeeds returns the
  sending connection **zero bytes over a 12-second window**, with or
  without a correlation id. Both gaps had shipped invisibly because the
  full test suite ran over `net.Pipe` against this package's own
  assumptions, never against anything that could disagree.

  Three changes, all inside the seams this ADR already drew — nothing here
  reopens a decision made above:

  1. `internal/inboxclient`'s two request lines now match the runtime's own
     documented shape (read on a machine that has one; CLAUDE.local.md,
     unchanged, forbids restating it here).
  2. `Deliver` no longer reads a response line at all. #143's own reading:
     the runtime's status appears to travel as a separate frame to a bound
     reply address, which a plain sender does not have — that is #120,
     still unresolved. Rather than design around #120 as though it were
     solved, a clean two-line write is reported `OutcomeDelivered` outright,
     honestly stating the one thing this package can know without a reply
     address: the bytes reached the socket. The five-value vocabulary above
     stays the closed set `mapInboxOutcome` maps onto — only the path that
     would ever produce the other four is what is deferred, to #120.
  3. `sendViaInbox`'s fallback was final ("ok=true") for a dial failure and
     for a post-dial write failure, not only for capability absence — #143
     named this by exact quote: "a dial that succeeds and then fails to
     resolve returns `ok=true` and the pane path never runs." Both now
     report `ok=false` and fall through to the pane, on the same reasoning
     already given above for a resolver error: a transport fact about this
     attempt is not an answer from the target. The one path that stays
     final with no pane fallback is unchanged — identity verification
     failing immediately before the write, which is a deliberate #116
     refusal, not a failed attempt.

  `internal/inboxclient`'s own test suite now includes one case against a
  real `net.Listen("unix", …)` socket rather than only `net.Pipe` — the same
  "what makes it run" gap #122's addendum above names for the resolver,
  answered here for the wire protocol.

---

## Addendum — #148: the capability had a fourth requirement nobody knew about

This ADR's rule that *the honest response to half a capability is the same as to
none of it* turned out to be under-applied, because the capability had a part
this ADR did not know existed.

Reaching a target's inbox needs an address, a credential, and a verified
identity — all three of which this ADR already handles. It also needs, it turns
out, the **permission-mode class the target runs in**, asserted on the message
itself. The receiving runtime's inbound policy defaults to mode parity: it holds
a message asserting no class whenever the receiver runs with permission prompts
bypassed, and holds a message asserting the *wrong* class in every case. Held
means never handed to the model, then dropped.

So between this ADR landing and #148, every send to an unattended session was
held while `sendViaInbox` reported `delivered` — 206 of them in three days, one
session unreachable for three and a half.

Three consequences for this ADR's own text:

1. **The resolver supplies four things, not three.** `InboxAddress` carries the
   class beside the network, socket and token, from the same machine-local index
   and for the same reason: it is knowledge about a target that this repository
   must not derive for itself. Absent is a legitimate answer and makes the path
   unavailable.
2. **The fallback list grew by one, on this ADR's own reasoning.** A send that
   cannot be attested joins the dial failure and the write failure as
   `ok=false` — a fact about *this attempt*, not an answer from the target, so
   the terminal path carries it. The one case that stays final with no fallback
   is still identity verification failing immediately before the write.
   #148 places the attestation deliberately *after* that check, so an
   unattestable send can never turn that refusal into a fallback.
3. **`deliversToInbox` now means less than a reader might assume, and
   deliberately still means what it always said.** It reports whether the wiring
   exists, never whether a given target will be reached over it — which was
   already its documented contract. #148 makes the gap wide enough to notice: on
   the day it lands, no index writer emits the class, so the flag reads true
   while every send falls back. That is the intended state, and the counter in
   the resolver is what makes it observable rather than merely true.

The five-value receipt vocabulary is still unproduced, and #120 is still why.
#148 explicitly does not close it: the runtime's status frame is routed to a
reply address that must be bound in the receiver's own socket namespace, which
confirms rather than contradicts #143's measurement of zero bytes back on a
fully successful delivery. See `docs/adr/148-attest-or-fall-back.md`.

## Addendum (#184): the fallback stops at the first byte

This ADR's rule that a failed write falls back to the pane (item 3 of the #148
addendum, from #144) held while a failed write meant "nothing reached the
receiver". It was never checked. A write can fail after the auth line and part of
the message have gone out, and a receiver given part of a line then a closed
connection is not something a sender can prove discards it. Since #184 the
fallback is taken only when the socket accepted **no** byte
(`inboxclient.NothingWritten`); any byte makes the outcome `unknown` on the
inbox's account, and the same text is never sent down the other path. A complete
write is confirmed from the receiver's transcript, and `delivered` reports that
rather than "the attested bytes reached the socket". Identity verification is done
twice, once before attestation and once immediately before the dial. The rest of
this ADR — capability detection, no reply channel, the resolver — stands. See
`docs/adr/184-route-by-sender.md`.

