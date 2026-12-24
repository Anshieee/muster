# ADR: every input is recorded with a hash of its text, and the record can be read back

**Issue:** #330
**Status:** decided — on the issue's plan; the open choices below were not ruled by the owner and are recorded for review

## Context

A client wants to prove later that a prompt in a session was typed by a person
and not sent by another agent through `POST …/input` — for example, a tool that
accepts a typed approval as consent for an irreversible act. Three things were
true: the engine's transcript marks every user turn the same way; the label
convention in the text is controlled by the sender; and the service's mutation
audit line (actor, route, target, outcome) is a log line — no text hash, nothing
durable, nothing a client can query.

Two earlier rulings already did half the work. The service stamps and labels
senders itself (#158, #257), and whether a call is "a person's own message" is a
grant (`human-relay`), never a header. What was missing is a durable, queryable
record of that finding.

## Decision

1. **One record per input that reaches a driver**: principal, machine, session,
   time, sha256 and length of the text as sent, the `humanRelay` finding, the
   requested route, direction (`local`, `relayed-out`, `relayed-in`) and outcome.
   The text is never stored. A request refused for its own shape reached nobody
   and leaves nothing; a driver failure after the attempt is recorded as `error`,
   because the text may have arrived.
2. **Append-only JSON lines, not history.go's document.** `/input` is hot and a
   record is immutable once final, so rewriting a whole document per call would
   be the wrong shape. The log is `input-audit.jsonl` in the state directory,
   owner-only, indexed in memory and folded in order when read. No state
   directory: in memory, and the read says `durable: false`.
   **One record costs the same whatever the size of the log (#752).** Every
   input waits on the store's lock, and a rewrite under it took a few hundred
   milliseconds near the cap. So nothing done for one call rewrites the file:
   - A later line with a record's id completes it; a `{"drop":id}` line removes
     it (a replayed create, decision 7).
   - Records that retention or the cap drop leave memory at once, so no read
     returns them; their lines stay until a compaction.
   - A compaction (an atomic rewrite) runs on the first begin or query an hour
     after the last one, and sooner once the lines it would remove number at
     least 1000 and at least as many as the records it keeps. So while
     compactions succeed the file holds at most about twice the live records
     plus that floor, and an expired record leaves the disk within about an hour
     of use instead of at once.
   - A failed compaction waits for the next batch or hour, so while they keep
     failing the file has no such bound.
   - A closed log is different, as nothing is being written to it: a write that
     could not be cut off closes it, and so does a failed reopen after a
     compaction. The next begin or query compacts at once, then at most once a
     minute while the log stays closed. A compaction replaces the file, so it
     cannot bury a fragment; if its rename fails, it opens the old file again
     only if that was open when it began (#331). The rewrite that stands in for a
     drop line which cannot be written (decision 7) waits the same way (#782).
     After close nothing rewrites the file: the next process may have it open,
     and would go on writing to the file that was replaced.
   - A log with replaced or removed lines at start is compacted by the first
     begin or query. Records that have only expired do not count, as retention is
     not yet known at load: in a log with no such lines they wait for that run's
     next batch or hour.
   - The cap is applied while the log is read, when the running store applied it,
     so a restart reads the records that were read before it. A create's id comes
     from its key and can be taken again once the first record has expired or
     been capped away; on load a line with a held id and a different time
     replaces that record as a new one, at the end.
   - A compaction still holds the lock for a time that grows with the log. It is
     paid once per batch or hour, not per call.
   - The format only gained the drop line, so an older log loads unchanged. A
     version that predates it ignores the line and reads the dropped record back.
3. **Two phases.** A `pending` line is synced before the driver is asked to
   deliver; a final line follows. A proof that nobody sent a text must not have a
   hole exactly at the delivery, which a record written only afterwards would
   have if the process died in between. A pending record found after a restart
   reads `unknown`.
4. **The read says what it covers.** `coveredFrom` is the later of when
   recording began, the retention cut, the record cap's cut and any failed write.
   A window starting earlier than it cannot prove absence. A failed write never
   fails the input (the same stance as the history store).
   The log also never costs availability: a partial final line (a crash or a
   short write) is trimmed at load, `coveredFrom` moves to that moment, and a
   failed write is cut back out of the file; a newline-terminated line that does
   not parse still refuses to start (#331).
5. **Both ends of a peer relay record.** The machine the call entered knows the
   authenticated principal; the owner knows the peer and its assertion, which it
   repeats only from a configured peer. The read is machine-local, with no
   fan-out: a verifier asks the machine the call entered.
6. **Retention** is 14 days by default (`inputAuditRetentionDays`), capped at
   100000 records.
7. **A create's initial prompt is recorded too (#743).** A create that carries a
   `prompt` takes the same two phases as an `input`, completed with the new
   session's id and the initial prompt's `promptDelivery` as the driver reported
   it at the `201` (`pending` on the terminal runtime, read as `unknown` after a
   restart; `unknown` on `opencode`; the record is not updated when the prompt
   later settles). A session has no id before the create, so the key's first
   create is recorded under an id derived from the request's `Idempotency-Key`
   and every later one under a fresh id. The record follows the delivery, not the
   key: every create writes its own pending record before the driver runs, and it
   is dropped only when the driver says it replayed the key and handed nothing
   over. A create's proof is judged with `verb: "create"` and targets the
   `Idempotency-Key`, before the driver answers, so a valid proof sent with what
   turns out to be a replay is spent. On the
   owning machine a replay never completes or changes a record: it only drops its
   own (the entry machine of a relayed create differs, below). The drop line is
   not synced, like every other line that settles a call: if the machine (not
   just the service) dies before the next synced append, the dropped record is
   read back as `unknown` with no session, which is how a create that died in the
   driver reads. If the line cannot be written at all, the file is rewritten
   without the record; while the log stays closed that rewrite waits (decision
   2), and after close there is none. If no rewrite happens before the process
   ends, the dropped record is again read back as `unknown` with no session
   (#782). So a create
   that failed or timed out after possible delivery keeps its record, with its
   text hash and its own judged proof, outcome `error` or `unknown`, and no
   session id, also when a retry later replays the session. That is all the
   service knows: a replay names the key's session, not the call whose text
   reached it, and completing an earlier record from it recorded sessions as
   proven that a proofless create had delivered. A false `proof` for a session is
   worse than a missing session id. Only an exact retry of the key's first create
   (same text and header) that itself delivers, while the key has not been seen
   to have a session, may take that first decision in place of "this proof's id
   is spent"; it rests on memory the service does not keep across a restart. A relayed create is recorded on the
   owning machine, and on the entry machine only once, on success: a relayed
   create the peer refused, and a key whose memory has lapsed on the peer, leave
   no entry-machine record — the limit of "both ends" on this path.
   On the entry machine of a relayed create the replay mark does not travel. If
   that machine has no record for the key yet, a replayed answer is recorded
   there against the returned session, although this call delivered nothing and
   the session may have received other text. Such a record never says
   `via: "proof"`; ask the owning machine what was delivered. The create
   side lives in `internal/service/createaudit.go`.

## Choices the issue left open, taken here

- **The read grant is `read`.** The issue asks for it and §5 says reads are one
  grant. A dedicated `audit` grant is the narrower option and is cheap to add
  later (it would need a config migration for every reader); not taken because
  nothing yet shows a reader that should see sessions but not who messaged them.
- **A relayed call is recorded on the relaying machine as well**, not only on
  the owner — otherwise the original principal is held only by a machine the
  verifier may not be able to reach.
- **The session is recorded under the id the caller addressed.** A name or
  conversation id that resolves to a session is not rewritten, so a query uses
  the id the sender used.

## Not covered

The log is as trustworthy as the machine's filesystem: a principal with write
access to the state directory can edit it. It proves what this service accepted,
not what the engine did with it, and a person who relays another agent's text
through a `human-relay` principal is, by that grant's own definition, a person.
