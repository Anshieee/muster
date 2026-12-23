# 616 — a paced relaunch is a durable run the service owns

**Issue:** #714 (the `relaunch` half of #616; builds on the launch recipe, #713, and the close
path of #694)
**Status:** accepted.

## Context

Restarting every session of a runtime — to pick up a new version of the agent program, or after
a usage limit cut them all off — was something a caller did by hand: close one, create one with
`resume`, look at it, go on. Two things went wrong at any size. Starting many at once makes the
runtime show a startup menu on the ones over its limit, and each of those waits for a person. And
a caller that closes a session and then cannot create it again, because it did not know how the
session had been launched, has lost it.

Only the service knows how a session was launched (the recipe, #713), which calls are in
progress on it, what is held for it, and what the machine's policies say today.

## Decision

**The relaunch is one run the service owns**, over the sessions of one runtime on one machine,
persisted row by row and walked by one loop.

1. **A session is closed only when the run can bring it back and closing it loses nothing.** Every
   check runs before the close, and the create is put through this machine's create policies
   first, so a refusal is found while the session is still there.
2. **Each state is written before the step it names, and a close waits for the write.** A
   row that cannot be saved keeps its session and stops the run. After a restart a row says what was about
   to happen; the loop looks for the session before it closes or creates anything, so nothing is
   closed twice and a session already started is adopted.
3. **The session is marked for the time it is being replaced.** A changing call gets a retryable
   `409 relaunching`; held sends wait; the closer leaves it alone. The mark is taken only when no
   such call is already in progress.
4. **Pace follows what the runtime shows.** Small first, larger after clean batches; the first
   startup menu puts the batch back to its first size for the rest of the run and the gap only
   grows. Only that menu is ever answered, with its own option and nonce, and never one first
   seen after a restart of the service: nobody was watching what led to it.
5. **Environment values are never written.** A run holds them in memory; its document holds the
   names, so a restart knows which sessions it must not close.
6. **A session never comes back less confined.** The permission mode is asked for by name, the
   default included, because leaving it out lets the runtime's own configuration decide. Where
   the mode, the sandbox or a marker-scoped environment cannot be kept, the session is left.
7. **The authority is the starter's, checked at the start.** A run needs `close`, `create` and
   `send`; it goes on if the principal's grants change while it runs, and `DELETE` stops it.

A rename is found from a complete listing (the same start time and conversation under another
id) rather than from the rename event, which covers a rename however it was made, including one
made while the service was down.

## Rejected

- **A client-side script.** It cannot see calls in progress, held sends or the recipe, and it
  dies with the session that runs it — often one of the sessions being relaunched.
- **Restarting all at once and answering the menus.** The menu is the runtime saying it cannot
  take that many; answering faster does not change that.
- **A driver-level restart verb.** The create path already applies policy, carries the
  conversation and records the launch; a second path would drift from it.

## Consequences

- A runtime that cannot resume a conversation declares `relaunches: false` and no run starts.
- A session whose launch was never recorded is left alone unless the caller says to assume an
  ordinary one.
- One run per runtime at a time, and it needs a state directory.
