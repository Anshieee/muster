# 738 — a delivered record entry names its sender

Status: accepted (2026-12-24, muster #738). Builds on ADR 441 (the record and its
grant) and on the input audit.

## What was decided

1. **The sender is the service's own finding.** It is taken from the credential,
   the human proof and, across a relay, what the peer signed about its caller.
   Nothing is read from the message's text or from the names in `from`, so a typed
   label line changes nothing.
2. **No sender is better than a wrong one.** Every doubt resolves to `unknown` or
   to no `sender` at all. Absent never means a person typed it.
3. **A delivery is tied to an entry by evidence, not by matching text.** On the
   terminal runtime: the time of the runtime's queue line, which the entry it
   becomes repeats, or the uuid of the user line written by an idle submit. On the
   second runtime: a message id this service chooses and posts. Text is a check on
   top of that evidence (a digest, never the text), not the evidence.
4. **A link lives in the input audit** and ends with its retention. It never holds
   the text. A link whose write did not happen is removed.
5. **The fields are resolved on the machine that owns the session** and added to
   the record page there. A relay passes them on; the driver reports only which
   delivery an entry belongs to, never who.
6. **The label line is named, not removed.** `labelLine` is the line itself, so a
   client can leave it out of what it shows. The stored record is not rewritten.
7. **The proven person's id is part of every "same message" key**, so two people's
   identical text is never folded into one delivery with one sender.
8. **The service names itself for its own words.** The quota resume (#623) types
   a configured text into a session. Its entry reads `service`, `muster`, and not
   the principal that started the run, who wrote none of it. No `sender` would
   have read as "not delivered by this service", which is untrue.

9. **An entry whose send is still running is not served yet** (terminal runtime).
   The transcript line can be written before the send has checked it, and a client
   that follows by cursor never reads an entry again. So every page ends before it,
   for at most ten seconds, and the event feed says when the send finished. The
   ten seconds start at the first read that meets the entry, not at the write: a
   message can wait longer than that for its turn. Only the send's own check names
   a sender.
10. **A spent or expired proof still says whose retry it is.** A proof works once,
    so a retried request cannot prove its person again. When spent or expired is
    all that is wrong with it, its person id matches the retry to the first send,
    and is used for nothing else. The match goes one way: a send with a good proof
    is a repeat only of one whose proof was good too. A send with a lapsed proof
    reached the session as nobody's, and must not swallow the person's own.

## Rejected

- **Reading the label back out of the text.** Anyone can type one, and most
  deliveries from a person carry none.
- **Matching by text and time alone.** Identical short messages are common, and a
  wrong name is worse than none.
- **A marker written into the message.** It changes what the model reads and what
  the person sees, and it can be copied.
- **Checking the evidence again at read time**, to serve a held entry at once.
  A read could name an entry that the send's own check then refuses, such as a
  second line with the same words.
- **Serving `unknown` first and correcting it later.** No cursor goes back.
- **Naming the opening prompt, `turns`, live events and sub-task entries.** Left
  for later; request and reply fields are muster #739.

## Limits

- Whatever can write the runtime's record can write an entry that reads like a
  delivered one. `sender` says what this service delivered; it does not sign the
  record.
- Two sends of the same text from different senders, close enough that either
  could be the entry, both read `unknown`.
- On the second runtime's older wire a chosen message id can be posted to again;
  the entry names a sender only while the message holds exactly what was delivered
  and was made within the bound of the post.
