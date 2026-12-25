# A declined `/model` is written to the record like an applied one

The terminal runtime writes a command entry (`/model <value>`) whether the value
was set or a person said no at its "Switch model?" prompt. Reading the command
entry as "it happened" records a switch that did not (#775).

Measured on CLI 2.1.358:

- While the prompt is open the record holds **nothing** about the command. The
  entries are written when the person answers.
- Before the first turn the record file does not exist when the command is typed.
- Applied: two `user` entries; the answer starts `Set model to ` (or
  `Set effort level to `).
- Declined: two `system`/`local_command` entries; the answer starts
  `Kept model as `.

So only the answer entry's first words decide, and words this service does not
know count as not applied (counter `switch.answer_unrecognised`). See
`internal/drivers/tmux/switchanswer.go`.
