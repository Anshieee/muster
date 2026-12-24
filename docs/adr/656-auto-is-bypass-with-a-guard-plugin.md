# 656 — on opencode, `auto` is bypass with a guard plugin

Status: accepted (2026-12-24, muster #656). Builds on ADR 631 (a definition names
plugins; a named plugin is there or the session is not).

## What was decided

1. **`permissionMode: "auto"` is bypass's posture plus at least one named plugin.**
   The permission block and the outside-directory rules are bypass's. The session
   is started without `--pure`, which would keep the plugin out. Project plugins
   already loaded under `--pure` (#692), and the user's configuration is not in the
   session's environment, so dropping it adds no plugin source a session without
   `auto` does not already have.
2. **No guard, no auto, and never a fallback to bypass.** Refused `unsupported`
   where no definition names a plugin, where the machine has none configured, on the
   2.x line (not measured: #754) and in shared mode. The refusal names no other mode
   and carries no `reason`, so no client retries it into a session without the guard.
3. **The guard is judged again at every start.** A session can write its own
   directory, so a relaunch of an `auto` record whose stored definition names no
   plugin is refused rather than run with every tool approved.
4. **Every plugin a definition names counts as a guard.** The service cannot read
   one; the operator chooses what `opencode.plugins` lists. Rejected: a second
   configuration shape that marks a plugin as a guard. It would record the same
   operator's same judgement, and `auto` already needs the `send` grant, so a caller
   who may ask for it may ask for `bypass`.
5. **For a tool server's `appliesTo`, `auto` is `bypass`.** Its tools run without
   asking too. Rejected: an `auto` word of its own in the selector, and reading it
   as `default`, which would widen who gets a server the operator kept from
   pre-approved sessions.

## Limits

Those of ADR 631 stand: a plugin is not a boundary against the project the session
works in, nor against a session set on defeating it. Without a sandbox an `auto`
session can write whatever the service user can, the operator's plugin files
included, unless the guard denies it; the next session takes a copy of the file as
it then stands.

## Measured

On 1.19.6, with a stub model: a shell write outside the working directory parks an
ordinary guarded session on an ask and runs in an `auto` one; the guard's denial
reaches the model in the session and in a sub-agent started with the `task` tool;
the denied command does not run.
