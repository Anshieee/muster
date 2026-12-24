# The parts that are unusual


Most tools in this space manage sessions on one laptop, for one vendor's agent,
behind a TUI. The properties below are the ones that turned out to be rare, and
they are all consequences of taking failure seriously rather than features that
were designed for their own sake. ["Rare" is measured, not asserted —
`positioning.md`](positioning.md) is the survey behind this claim,
including the combination nothing else in it had.

### A session has a state, not a pulse

```mermaid
stateDiagram-v2
    [*] --> idle
    idle --> working: send prompt
    working --> idle: turn completes
    working --> waiting_input: permission dialog
    waiting_input --> working: respond
    working --> quota_blocked: quota exhausted
    quota_blocked --> idle: quota window resets

    note right of waiting_input
        Dead end. Only a respond call moves it:
        answer by index, checked against a nonce.
        This is the state that strands work.
    end note

    note right of quota_blocked
        Not idle. On screen both are a quiet
        terminal with an empty composer.
        The API keeps them apart.
    end note
```

On screen, an agent that finished, an agent out of quota, an agent whose turn
died on a transient error, and an agent holding text nobody submitted all look
identical: a quiet terminal with an empty composer. Collapsing them is how
abandoned work goes unnoticed for a day.

So they are different states, each carrying its evidence, and every state says
whether it was `observed` from a structured read or `inferred` from a screen.

One more separation inside that, because the temptation is to collapse it too:
**a blocked account and a refused session are different facts, and the API keeps
them apart.** A usage limit belongs to a credential, so it is stated once —
machine-wide, on `sources[].quotas` and `machine.quota` — and rides on each of
that credential's sessions as an annotation. A refusal belongs to a single
session, and only that session's `status` becomes `quota_blocked`. The naive
version copies the account's state onto every session on it, which is where this
was first written: 97 sessions reported `quota_blocked`, and 2 had been refused.
A consumer reading the status as "the account is out" got the right answer 97
times and the wrong shape once; one reading it as "this session is stuck" was
wrong 95 times. Stating a fact at the level it is true of is why a client asks
the account with `state.quota` and the session with `quota_blocked` — and, since
a cut-off session keeps `state.quota` with `lifted` set after the account
recovers, treats the block as in force only while that field is present, not
lifted and not `reset_due` (the limit's own reset time has passed, so one
session may be asked): sending to a `lifted` session is how its cut-off resumes.

### Sending a prompt is not fire-and-forget

```mermaid
flowchart TB
    A(["POST input — send a prompt"]) --> R{result}
    R -->|submitted| S["delivered — the agent has it"]
    R -->|queued| Q["accepted — submit registered"]
    R -->|unknown| U["not verified — on the terminal the text<br/>may be stranded in the composer"]
    U -. "retry: send resumes its own<br/>unconfirmed delivery, never a human's text" .-> A

    classDef bad stroke-width:2px,stroke-dasharray:6 4
    class U bad
```

`unknown` means the outcome could not be verified. On the terminal that usually
means the text is sitting in the composer and was **not** submitted; on a
delivery module's lane it may have arrived. A system that reports success here
loses instructions silently, and you find out hours later when nothing happened.
Retrying resubmits only text the service itself placed there — never text a
human typed.

There are more outcomes than these three. `refused` is for when the driver
actively protects the session from input that would corrupt it. A refusal is
information to act on, not a fault to retry, so it arrives as an ordinary `200`.
`deferred` means the session cannot take the text yet, so the service holds it
and writes it itself, in order. `stalled` and `ended` mean nothing was written,
because the session stopped drawing or its process exited. The full list is in
[`api.md`](api.md).

### A session blocked on a dialog can be answered remotely

The dialog is read with every option enumerated, and you answer by index —
carrying a nonce, so your answer cannot land on a question that changed while
you were deciding. A session lost to a question nobody can reach is the most
expensive failure in a fleet, and an ordinary `send` cannot fix it: the property
that makes `send` safe for messages makes it useless for control.

### Every route is authenticated, and exposure is never accidental

There is no unauthenticated mode — not on loopback, not in development. A
service with no token refuses to start. The default bind is loopback on an
ephemeral port, and binding all interfaces logs a warning that names the risk.
Callers are named principals with per-verb grants, and every mutation is audited
with an actor, not an address: the principal's name, or `shared-token` on an
install with a single token and no principal table.
