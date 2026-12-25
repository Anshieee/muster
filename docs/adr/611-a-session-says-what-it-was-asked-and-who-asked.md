# ADR 611 — A session says what it was asked, and who asked

**Status:** accepted (2026-12-24)
**Issue:** muster #611, #612 (epic #610) · changes ADR 85's rule that
`Session.model` is never an echo of the request · builds on ADR 81 (relay) and
the acting person (#349)

## Context

A client listing sessions could not say which model and effort a session had
been asked for, nor who had opened it. The request lived in a record that lasted
thirty minutes, or in the memory of one process; `model` was the observed value
on one runtime and empty on the other; and who opened a session was in the audit
log only, which records a principal, not a person or a parent session.

## Decision

1. **`model` and `effort` are what was set through this service**: the create,
   then each confirmed switch. They are kept with the session's record on disk
   and on its closed record. What a runtime is seen to run is a separate field,
   `modelObserved`. Neither is ever filled from the other.
2. **`openedBy` and `parent` come from verified facts**, decided by the create's
   request and never changed: an acting person, an acting session, the kind the
   operator configured for the principal, else `unknown`. The acting-person
   grant covers naming a session too: it is the same trust, "this host may say
   whom it acts for".
3. **A relayed claim is judged twice.** The entering machine verifies its caller
   and forwards the result; the owner accepts it only from a configured peer
   speaking for itself, and only as a service or channel kind.
4. **The new headers sign themselves** (as ADR 638's does), so a peer built
   before them still accepts the create.
5. **One record, one run.** What is stored under an id belongs to the run that
   was asked for it, told apart by start time, so a reused name inherits nothing.
   Where it cannot be told, the field is left out: a missing value is better than
   a wrong one. A create's answer need not carry a start time; until a listing
   brings one, a session that started after the record was written is another
   one, for the record and for its labels. An operation that reads a listing
   times itself from before that read.
6. **A session's own credential reads only the kind of a person**, and the same
   of a kind this build does not know.

## Alternatives rejected

- **Keep `model` as the observed value and add `modelRequested`.** `effort` has
  no observed form to sit beside it, a confirmed switch already wrote `model`,
  and clients asking "what is this session set to" read `model` today.
- **Accept `openedBy` and `parent` in the create body.** Any caller could then
  claim to be anyone.
- **A separate grant for naming a session.** Every host that needs it already
  names people, and a second grant would be given to the same set.
- **Put the new headers in the signed text.** A peer on an older build would
  refuse every relayed create.

## Consequences

`model` changes meaning for a client that read it as proof. Until the operator
sets `kind`, hosts read `unknown` unless they name a person or a session. A
create repeated after its first answer was lost records none of the requested
facts.

A switch can be confirmed after its call returned (#775). The runtime writes
nothing about a command while its own prompt is open, and writes the command for
a declined one too, so only the first words of its answer decide. The service
keeps the typed command with the run's record and asks the driver on a read; no
timer waits on a person. Rule 1 is unchanged: `modelObserved` decides nothing.

## Known limits

- A switch answered on a run that was replaced before any read is not recorded.

- A close or a rename carries no start time. If a session made here ends unseen
  and another is started under its name from outside before any listing, closing
  or renaming that one acts on the first one's record.
- A run can get two closed records when another create, or a listing, takes its
  captured exit before its own record exists: one `exit` without the facts, one
  `absent` with them. A listing did this before these fields too.
- If the clock steps back between a session's start and the write of its record,
  the session lists without its stored facts.
- An acting-session id that is not valid UTF-8 is stored altered, not dropped.
- A list built while a relaunch runs can lack the new fields for up to 5 seconds.
