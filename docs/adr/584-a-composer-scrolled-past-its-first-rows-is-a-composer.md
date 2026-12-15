# ADR 584 — A composer scrolled past its first rows is a composer holding input

**Status:** accepted (2026-12-15)
**Issue:** muster #584 · builds on #569, #216, #134, #169

## Context

A finished session whose composer held long, wrapped, unsent text read `unknown`
with *"turn finished; no composer found in the pane"*, while the composer read
answered 200 with the text. Clients showed a false "held" warning instead of
their unsent-input flow, and a retry with `resumeIfStranded` was refused with
*"no composer has been painted"*, as was every later send, until a person cleared
the composer.

The shape was measured on a scratch multiplexer server with a real runtime
(2.1.347, 80x24): the composer's box holds a window of seven text rows. Past that
the runtime scrolls the text and says so on the rule at the edge where rows are
hidden — the opening rule reads `─── ↑ N more ───` and the `❯` row is one of the
rows gone; with the cursor moved up, the closing rule reads `─── ↓ N more ───`
instead and the `❯` row is back. `composerSpan` walked up from the closing rule
for a `❯` row, met the labelled opening rule first and returned `composerAbsent`
— the positive finding "no composer here". That is the next shape the #569 log
line was added to find.

## Decision

**A rule labelled `↑ N more` that has rows between it and the closing rule is the
opening fence of a composer whose first rows are scrolled out of the box.** The
first row under it stands where the `❯` row would, so the scan returns
`composerFound`, `composerText` reads the rows in view, and everything that reads
the composer — the state, the `/composer` route, `send`'s busy guard, `discard`,
the stranded-delivery paths — reads the same composer from the same function.

- **The text is the window, not the whole draft.** The hidden rows cannot be read
  from the screen. The digest is a digest of what is in view, as it is for every
  composer; it changes when the cursor scrolls the window, and a caller already
  treats a changed digest as "someone moved something".
- **The label is strict:** nothing but rule runes, spaces and `↑`/`↓`, a positive
  number and the word `more`. A rule with rows under it and no label is still
  absent. A labelled rule with nothing between it and the closing rule is absent.
- **The clear budget counts the hidden rows.** `composerVisualLines` adds the
  numbers on both labels to the rows in the box, so a `discard` of a draft that is
  mostly out of view is sized to the rows it has to remove, not the seven it can
  see. (The pass is still capped by `maxClearPresses` and still stops on a stall.)
- **The visible-pane rule (#169) applies:** a labelled fence in the history margin
  reads `clipped`, as any fence there does.
- **Redaction keeps the label** (`redactRuleLine`): it is the runtime's own
  vocabulary and a row count, and it is what a replay reads. Two corpus cases pin
  both labels from real captures.

## What this does not claim

The sessions in the report were not read (#552). A screen that is `absent` for
another reason still reads `absent`; the #569 shape log is how the next one is
found.

## Alternatives rejected

- **Read the composer as clipped.** It would stay `unknown`, and `resumeIfStranded`
  and `replaceIfStranded` would stay refused — the designed recovery for exactly
  this case.
- **Count any rule with a label as a fence.** The session name label (#569's
  corpus) is also a rule label; only the scroll label says rows are hidden.

## Reopen when

- A runtime release words the label differently, draws the window height
  differently, or hides rows without labelling the edge.
- A caller needs the whole text of a draft taller than its box: the screen cannot
  supply it, and nothing here pretends to.
