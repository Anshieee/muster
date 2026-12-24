# 623: a reset time says when to ask again

## Context

A usage limit cuts sessions off. The runtime's refusal says when the limit lifts,
the service showed those words and did nothing with them, and the cut-off
sessions stayed stopped until a person or another program sent to each one. The
rule until now was "display the reset hint, do not parse it": it had once been
read off a screen with the next widget glued on.

## Decision

**The reset time never clears a block. It only says when asking again is
reasonable.** A block still ends only on a recorded answer (#621).

- The time is read from the runtime's **record** of the refusal, never from a
  screen, and is absent when the words name no time this service can read.
- Two minutes after it the block reads `reset_due`. Nothing is lifted.
- A resume sends to **one** session and to the rest only after that one's record
  shows an answer, so a time worked out wrong costs one refused message.
- The claim that stops a second send is written to disk **before** the send. A
  crash can lose one resume and cannot cause two.
- The claim is keyed on the conversation and the refusal, not on the session's
  process: a session closed and resumed reads the same refusal again. A runtime
  told to fork the conversation on resume would give it a new key; this service
  does not ask for that.
- It sends only to a session the runtime refused, with no question on screen, no
  unsent text, no held send and no `done` label. It creates no hold and answers
  no dialog.
- **Off by default.** A person's call works either way, and before the reset.
- Turning the setting off ends an unfinished automatic run at the next start,
  because there is no cancel route. A person's run goes on, and a person's call
  takes an automatic run over rather than being narrowed to what it covers.
- A login change is shown (`loginChanged`) and starts nothing.

## Consequences

- The pace is fixed at 4 sends in 25 seconds per runtime, the base pace of the
  paced relaunch (#714). That run's ramp up to 8 rests on whether the runtime
  shows its startup menu, which says nothing about a send, so it is not shared.
- A session a relaunch holds is skipped, and a relaunch cannot close one while
  the text is being written.
- A refusal within 24 hours of the last known reset belongs to the same limit, so
  daily limits can chain and keep a session eligible for days.
- A screen notice with no record never moves a block a record dated (#56), so
  such a block keeps its earlier `resetsAt` and reads `reset_due`; a probe that
  meets the limit records it and moves the time.

## Alternatives rejected

- **Clear the block at the reset time.** A wrong time, or a second limit, would
  invite every scheduler to send into a refusal.
- **Send to all cut-off sessions at once.** One refusal each, and a startup
  stampede on the machine.
- **Hold the text for a busy session.** A "continue" delivered hours later can
  land after the person already continued.
- **Resume automatically on a login change.** The change does not say the new
  login has room, or that it is the one meant to spend it. A person decides.
