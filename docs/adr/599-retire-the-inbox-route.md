# 599 — retire the inbox route and refuse it by name

**Issue:** #599 (child of the live-lane work; relates to ADR 257, ADR 588)
**Status:** accepted. Supersedes [119](119-inbox-delivery.md), and marks
[146](146-inbox-index-binds-to-one-process-run.md),
[150](150-count-inbox-fallbacks-before-widening.md) and the inbox half of
[184](184-route-by-sender.md) superseded.

## Context

The inbox delivery path was built before the live lane and service-held sends
existed. By this point it cost a caller and an operator more than it carried:

- **Zero callers over the whole audit window.** No caller asked for
  `route: "inbox"` while the audit ran. A named inbox send could only be
  refused or silently become a peer message the receiving runtime does not
  treat as the user's turn.
- **One machine wired.** Only one machine ever set `FLEET_INBOX_INDEX` and
  wired a resolver. The capability flag reported wiring, not use, and the
  operator work around the index writer and permission-mode classes remained.
- **The replacement already does the job.** Both runtimes already queue a
  mid-turn send on the live lane. A session that cannot take a send now is
  answered `deferred` with a `holdId` by the service (ADR 588), so a caller no
  longer needs a separate inbox path for reliability.

## Decision

1. **`route: "inbox"` is refused, not silently rewritten.** `POST …/input`
   with `route: "inbox"` answers `400 invalid` (non-retryable) and nothing is
   sent. The message names the replacement: omit `route` or use `auto`; the
   live lane delivers, and a send the session cannot take now is answered
   `deferred` with a `holdId`. Across a peer relay the request travels to the
   machine that owns the session, and that machine answers the same refusal.
2. **`deliversToInbox` is always `false`.** The field stays on the wire for
   compatibility, documented as deprecated and removed in the following
   release.
3. **`FLEET_INBOX_INDEX` is deprecated and ignored.** When set at startup the
   service logs one warning naming the deprecation. `doctor` reports it as a
   `warn` row (`set but unused — remove it`) and no longer as a requirement;
   unset is the intended state.
4. **The inbox implementation is not deleted in this release.** Driver code
   and historical receipt vocabulary remain for one release; no startup path
   wires a resolver or reads the index. Removal follows in the next release.

## Consequences

- Callers have one mechanism to learn: the live lane plus service-held sends.
  A refusal names it, and no request can accidentally take a retired route.
- Operators unset `FLEET_INBOX_INDEX` and stop the index writer. The index
  counters and `deliversToInbox: true` stop describing anything actionable.
- The `delivery.route: "inbox"` receipt value may still appear on responses
  from an older peer or in historical records, but this build never produces
  one for a new send.
