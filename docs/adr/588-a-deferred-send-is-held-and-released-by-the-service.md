# ADR 588 — A send a session cannot take now is held and released by the service

**Status:** accepted (2026-12-15)
**Issue:** muster #588 (child of #587) · builds on #586, #585, #584 · relates to ADR 119, ADR 257

## Context

`input` answered `refused` (nothing written) whenever the session could not take
the text now: unsent text in the composer, a lane send still unresolved, a session
not ready. Every sender was a one-shot caller with no loop that outlives the send
and no way to see the composer clear, so a refused send was a lost send. Measured
on one machine in one day: 18 sends refused, nine of them reports to one session
over 25 minutes, none ever delivered. Only the service sees the session clear.

## Decision

- **`deferred` is a new receipt outcome, with `holdId` and `reason`.** It is not
  `held`. ADR 119 gave `held` to a target's own inbox keeping a message for a
  human-approval step, a decision made on the receiving side; reusing the word
  for "the service will release this later" would make one value mean both
  "will arrive" and "was lost". `deferred` is the service's own store-and-release
  step and its release can use any route, so it is not the inbox either.
- **The driver says only whether a refusal clears by itself.** `DeliveryReceipt.ClearsByItself`
  (not on the wire) is set for: a composer lock another operation held, unsent
  text in the composer (a person's draft, or the service's own stranded text that
  is *different* from this send's), a session young enough that its composer is
  not painted yet, and an unresolved lane write (#586). A stranded delivery of
  *this same text* stays `refused` (the caller's answer is `resumeIfStranded`), as
  does everything else. Not on the wire so that a refusal that crossed a peer hop
  stays a refusal: the owning machine holds.
- **The service owns the queue.** One persisted FIFO per session (`holds.json` in
  the state directory, which is owner-only), a release loop that runs only while a
  hold is open. The release is the ordinary `Send` with the options the original
  request decided (sender label, route, human-relay flags), so every guard of the
  driver judges every attempt, and nothing the caller varies later changes it.
  A hold waits while the driver refuses with `ClearsByItself`; any other answer
  ends it as the receipt it got.
- **Only plain sends are deferred.** `submit:false`, `resumeIfStranded`,
  `replaceIfStranded`, `expect` and `route:"inbox"` name a composer state as it is
  now or a route that cannot take it: they keep answering `refused`.
- **At most once.** A deferred text was never written. A release attempt is made
  durable before the driver is asked, so a restart in the middle reads the hold as
  `unknown` and does not send it again. A repeat while a hold is open (same
  principal, session and text sha, or the same `Idempotency-Key`) returns that
  hold. An `unknown` outcome of a release is never resent.
- **FIFO is a property of the queue, not of the session's state.** A send to a
  session with an open hold goes behind it even if the session reads deliverable.
- **Ends:** `queued`/`submitted`/`delivered`/`unknown` (released), `ended` (the
  session closed), `expired` (default 24 h, `deferredExpiryHours`), `refused`
  (the driver refused the held text for a cause that does not clear), `cancelled`
  (`DELETE …/holds/{holdId}`, own holds only, not while being delivered). Events
  `delivery.deferred`, `delivery.released`, `delivery.ended` carry no text.
- **Audit.** The deferred call's record carries `holdId`; the release writes a
  second record with the same `holdId` and `direction: "released"`, so the audit
  reads `deferred` → `queued`. Both carry the sender facts decided when the call
  arrived.

## Consequences

- A client that reads an unknown outcome as accepted behaves correctly and the
  dedupe covers one that resends.
- The queue holds message text in the state directory until the hold ends. It is
  as private as the rest of that directory and no more.
- A restart that interrupts a release may report `unknown` for a text that was in
  fact never written; the safe side of at-most-once.
- Not done here: the service finishing its own proven stranded delivery (#589),
  which builds on this queue.
