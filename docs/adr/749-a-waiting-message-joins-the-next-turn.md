# 749: a waiting message joins the next turn, and never starts one

## Context

Every send starts a turn in an idle session. For news that need not be acted on now — a build finished,
a neighbour changed something — the turn is pure cost, and a session woken often enough spends a usage
limit on reading notices. A sender needs a way to say: tell it the next time it is doing something anyway.

Holds (ADR 588) already keep a message and deliver it later, but they deliver it by sending it, which
starts a turn.

## Decision

`turn: "next"` on a send. The service keeps the message and answers `deferred`; the session's runtime
delivers it inside a turn something else starts.

- **A queue of its own**, with the rules of a hold and a document of its own in the state directory. It
  therefore never holds back an ordinary send, and a build that does not know the field never loads one and
  releases it as a send.
- **The driver delivers, the service keeps.** `driver.NextTurnDeliverer` is optional. A runtime without it
  is refused; nothing is turned into an ordinary send.
- **Files between the service and whoever delivers** (`internal/nextturn`): a message is waiting, taken or
  done, and every step is a rename. Withdrawing a waiting one is final; a taken one can only end.
- **A relaying machine sends the choice on only to a peer whose health says it carries it.**
- **A session's own credential may read `…/holds`** (this widens ADR 637's list by one read). A sender
  has to be able to learn that its message expired, and the sender is usually a session. The list shows
  the caller's own sends and never their text; from a relay the owner does not trust, a session is shown
  none, because the holds of every session behind it are kept under one name.

### The terminal runtime (`claude-code`)

The session is started with `SessionStart`, `UserPromptSubmit` and `PostToolUse` hooks that run this
service's binary with the session's directory. The hook takes what waits and returns it as added context.
Nothing is typed.

Measured on version 2.1.358, against a stand-in model endpoint:

- Context returned by the two hooks reaches the model in the same turn. Hooks given in launch settings are
  added to those in the person's own settings, not put in place of them.
- One hook answer is kept whole up to 10,000 characters; past that the runtime saves it to a file and shows
  the model a preview. A delivery is therefore capped under that, at 9,600 characters for one message.
- A prompt typed while a turn runs fires `UserPromptSubmit` when it is **queued**, with the running turn's
  prompt id. A queued prompt can be taken back, and its context then never reaches the model. The hook
  therefore gives nothing to a prompt that carries the running turn's id.
- A sub-agent's tool results fire `PostToolUse` too, and name the sub-agent; the hook skips those.
- Context that did reach the model is in the session's transcript. That line is what turns a message taken
  into one delivered; a turn that ended without it gets the message once more, and after that it is
  `unknown`.

Not used: the runtime's peer-message route (removed in #600); typing into the composer, which starts a
turn when idle and mixes with a person's draft; channel notifications, which start a turn.

### `opencode`

The message is recorded as a user message that starts no turn: `noReply: true` on 1.x, `resume: false` on
2.x. It is posted just before a prompt this service sends, and as soon as the session is seen busy with a
turn something else started. It is not posted to an idle session, where it could no longer be cancelled.

Measured on 1.19.6 and 2.6.6, against a stand-in model endpoint:

- Posted to an idle session: no model request. The next prompt's request carries it.
- Posted while a tool runs: the running turn's next request carries it; no new turn.
- Posted on 2.6.6 while the model is streaming: one more model step inside the same execution.

Not measured: the streaming case on 1.19.6 (the build would not complete a second turn on the measuring
machine, with or without such a post).

### The whole path, after it was built

- Terminal runtime 2.1.358, through the built service and its HTTP API on a scratch multiplexer server:
  nothing is written to an idle session, also after a service restart; an ordinary send goes at once and
  its request carries the waiting message; a working session reads one in the turn it is running; a
  cancelled one never reaches the model.
- `opencode` 1.19.6 and 2.6.6, at the driver (`FLEET_OPENCODE_INTEGRATION=1`): the same for an idle
  session, for the next prompt and for a running tool call.

Expiry and the relay to a peer are covered by tests with stand-in drivers, not by these two runs.

## Consequences

- A session started before this, or not by this service, cannot take a waiting message on the terminal
  runtime until it is started again through it. It is refused with that reason.
- The terminal runtime's hooks must be allowed to run. A session whose settings switch hooks off never
  reports them, and is refused.
- On the terminal runtime the text is context, not a message of its own: it does not show in the session's
  screen as typed input.
- A message offered to a session that then ends, with no proof either way, is `unknown`.

## Alternatives rejected

- **Release a hold only when the session is working.** A send into a working session is queued by the
  runtime and becomes a turn of its own after this one, which is what the caller asked to avoid.
- **One queue with a flag.** An older build would read the file and release the message as a send.
- **Deliver on the next ordinary send by joining the texts.** A turn a person starts at the terminal would
  miss it, and the sender's label could no longer be told from the other sender's text.
