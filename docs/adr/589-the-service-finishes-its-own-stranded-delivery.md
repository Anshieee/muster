# ADR 589 — The service finishes its own stranded delivery when the session is idle

**Status:** accepted (2026-12-15)
**Issue:** muster #589 (child of #587) · builds on #588, #584, #585 · relates to #180, #240

## Context

A delivery the service made can be left in a session's composer: its submit was
never confirmed (an `unknown` on the terminal path), or the runtime queued the text
and handed it back unsent. The service's own record then proves the text is its
own, and finishing it was the sender's retry (`resumeIfStranded`). The senders that
matter are one-shot callers with no loop that outlives the send, so a stranded
delivery stayed stranded, and everything held behind it (#588) waited with it.

## Decision

- **The same action, made by the service.** A driver that keeps the memory
  (`driver.StrandFinisher`, implemented by the terminal driver) lists the sessions
  it holds a memory for and finishes one by calling its own `Send` with
  `resumeIfStranded`, on the text it recorded. Every guard a caller's retry meets
  still applies (digest corroboration, the landed check, the last look before the
  submit key, the composer lock). There is no second submit path.
- **The trigger is the published session state.** It acts only while the session
  reads `waiting_input` / `unsent-input` with `strandedDelivery`. A working session,
  a menu, a person's text of any length and text the memory cannot prove are never
  touched, and the state says `unsent-input` for as long as they sit there.
- **Which proofs may submit on their own: all three the draft rule (a) already
  accepts.** The live record, the longer-kept tombstone of a lapsed or replaced
  strand, and the provisional record of a `queued` delivery the runtime handed back
  (#240, not while the transcript shows the text ran). They are one proof, the one
  `strandedDelivery` reports, so "the session says it is the service's own" and "the
  service will finish it" are the same statement and cannot drift apart. Recorded
  text carries its sender label already, so finishing it changes nothing about what
  the composer holds.
- **Where it lives.** A loop in the service (`strands.go`) that asks the driver which
  sessions have a memory, an in-memory read, and looks at a session only when it has
  one. A session with a memory it cannot act on yet is asked again after a longer
  wait each time, up to 30 seconds. A machine with no stranded delivery does no
  terminal work. It starts when a driver that can finish is registered.
- **Bounded.** An attempt that does not resolve (unknown, refused, an error) is
  repeated twice more, then left: the record stays, the state keeps saying
  `strandedDelivery`, and a sender's `resumeIfStranded` still works. Nothing here is a
  loop that resends.
- **The queue needs nothing else.** Holds behind the stranded text were deferred
  because the composer was busy; the release loop sends them once it is not. A finish
  wakes that loop.
- **Audited.** Each finish writes an input-audit record with `direction: "finished"`,
  the session and the outcome. It has no request behind it, so no principal and no
  text hash.
- **Only the owner.** A peer's sessions are finished by the peer; a relaying driver
  does not implement the capability.

## Consequences

- A delivery that read `unknown` or was handed back is submitted without a client
  retry, once, and the queue behind it moves.
- A false positive costs one wrong submit of text the memory believed was its own: the
  proofs are the ones the draft rule already trusts, and the text is judged again by
  `Send` at the moment of the submit.
- The loop's cost is one in-memory read per poll on a machine with nothing stranded.
