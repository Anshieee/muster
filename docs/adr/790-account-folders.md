# 790: an account folder shares everything but the sign-in

## Context

A second account for the terminal runtime is a second configuration folder
(`CLAUDE_CONFIG_DIR`). An empty one starts a session that asks every first-run question again, has
none of the user's configuration, and writes its transcript and per-process record where the service
and the programs that attach to a session by process id do not look.

## Decision

The service keeps account folders under its state directory, one level deep, and prepares one before
a session starts on it.

- **Linked to the default folder:** transcripts, per-process records, and the user's configuration.
  Per-process records are linked because a delivery module finds a session through the default
  folder's records; without the link its lane never comes up. It also means nothing in the service
  has to know which folder a process id belongs to.
- **Never linked or copied:** the sign-in.
- **Copied once:** the state file, without identity and account-scoped caches. It is never
  overwritten, because the runtime writes it.
- **Answers are carried afterwards, adding only,** in both directions, at each create and on an
  interval. Only values a person gives once are carried; identity, caches and counters stay put.
- **A sandbox is granted the session's folder only,** and refuses a grant that reaches another
  account's.

A `CLAUDE_CONFIG_DIR` outside the account root keeps its old behaviour.

## Alternatives rejected

- **Link the whole state file.** It holds the identity, so both sessions would present one account.
- **Resolve each session's folder from its process id.** More code in every read path, and programs
  outside the service would still read the default folder only.
- **Prepare any `CLAUDE_CONFIG_DIR`.** The service would write links into folders it does not own.
- **Copy the configuration instead of linking it.** It drifts the first time a person edits either.

## Limits

- Removing an answer or a tool server under one account does not remove it under the others.
- A sandboxed session cannot renew its token, as on the default account.
- Verified on Linux. On macOS, where the sign-in is stored and whether the profile is enough have
  not been measured here.
