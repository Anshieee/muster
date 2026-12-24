# 656 — on opencode, `auto` is bypass with a guard plugin

Status: accepted (2026-12-24, muster #656). Builds on ADR 631 (a definition names
plugins; a named plugin is there or the session is not).

## What was decided

1. **`permissionMode: "auto"` is bypass's posture plus at least one named plugin
   that can check a tool call.**
   The permission block and the outside-directory rules are bypass's. The session
   is started without `--pure`, which would keep the plugin out. Project plugins
   already loaded under `--pure` (#692), and the user's configuration is not in the
   session's environment, so dropping it adds no plugin source a session without
   `auto` does not already have.
2. **No guard, no auto, and never a fallback to bypass.** Refused `unsupported`
   where no definition names a plugin, where the machine has none configured, where
   no named plugin registers a `tool.execute.before` hook, on the
   2.x line and in shared mode. The refusal names no other mode and carries no
   `reason`, so no client retries it into a session without the guard. 2.x has
   been measured since (ADR 575, *Plugins on 2.x*) and `auto` stays refused there
   by its need 5: a guard that stands alone must also deal with `execute` and
   `automation_create`, because a hook on `shell` sees neither a script's `fetch`
   nor a scheduled command. Plugins on 2.x are #781.
3. **The guard is judged again at every start.** A session can write its own
   directory, so a relaunch of an `auto` record whose stored definition names no
   plugin is refused rather than run with every tool approved. A revive, and the
   start that wakes a parked session, are judged the same way.
4. **A guard is a plugin with a hook before a tool call; whether its rules are good
   is the operator's judgement.** The loader the driver writes holds the hooks the
   plugin returned, so its receipt says whether `tool.execute.before` is a
   function, and an `auto` start needs at least one named plugin where it is. A
   plugin without it (one that only watches events, say) checks nothing, and alone
   it would make `auto` another name for `bypass`. An ordinary session takes any
   plugin. What the hook allows the service cannot tell: the operator chooses what
   `opencode.plugins` lists. Rejected: counting every named plugin; and a second
   configuration shape that marks a plugin as a guard, which would be a claim
   where the hook is a measurement.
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
the denied command does not run. A plugin that returns only an `event` hook loads
and writes its receipt: it is refused alone in `auto` and taken by an ordinary
session.
