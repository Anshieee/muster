# Release notes

Deprecations and behaviour changes adopters need to know about, newest version
first. When a final is tagged, rename the "Next version (unreleased)" heading to
that version and start a fresh "Next version (unreleased)" section above it, so
every entry sits under the release that actually carries it.

## Next version (unreleased)

- **`muster doctor` gains an `env.overrides` row** (muster #675). It judges the `FLEET_*` variables the environment sets against the binary's own key table (`cmd/muster/envkeys.go`), warning on a temporary **escape hatch** (naming its value and the issue it works around — today only `FLEET_TMUX_COMMAND_CHANNEL`, #543), a **retired** variable the binary no longer reads (only its name and the release that dropped it), and any `FLEET_*` name the binary does not know at all. It is a warning, never a failure, and it prints a value only for an escape hatch (`FLEET_TOKEN` and `FLEET_PEERS` may hold credentials). See `docs/install.md`.
- **The start-up trust-seed pass runs after the port opens** (muster #679): the fixed start-up steps no longer include the pass over the configured trust roots, so a pass that a contended disk makes slow cannot keep `/v1/health` from answering (#508's bound). A worktree created before the pass ends is still seeded per-create. See `docs/deploy.md` and ADR 508.
- **Muster closes a session that is `done` or past its idle lease** (muster #694). A session carrying `done` that has been quiet for `FLEET_DONE_IDLE` (default 5m), or `idle-close=<minutes>` and quiet that long, is closed by the service, and `session.closed` says why (`reason: done|idle-lease`, `principal: muster`). Never closed: a `keep` label, input the service holds, a pending prompt, unsent text, a turn in progress, or (for `done`) a turn that ended 15 minutes after the label. It is **on by default and acts only on those two labels**; `FLEET_AUTO_CLOSE=off` turns it off and `dry-run` reports what it would close on `GET /v1/health` and closes nothing. A client that swept for `done` itself may stop; its sweep stays safe alongside this. See `docs/spec/session-abstraction.md` §2.1.
- **The `opencode` runtime's file watcher is off by default** (muster #682): the driver starts every runtime with `OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER=1`, because on runtime 1.19.6 the watcher hung about half of first turns. A `sessionEnv` entry or a create's `env` that sets the variable to `0` turns it back on. See `docs/install.md`.

## v0.28.1

- **Removed: the `inbox` input route** (muster #600; deprecated by #599 in the release before this one). `route: "inbox"` is now an ordinary unrecognised value — `400 invalid`, `route "inbox" is not recognised`, with the accepted values named — instead of the deprecation message. Also removed: the `deliversToInbox` capability field, the `FLEET_INBOX_INDEX` variable (no longer read, and no longer warned about), the `inbox.*` and `inbox_index.*` health counters, and the `muster doctor` rows `inbox.index`, `inbox.mode-class` and `principals.human-relay` (a `--skip` naming one is now a usage error). `inbox` is no longer a reserved delivery-module name. A receipt from an older peer that names `delivery.route: "inbox"` reads as a receipt that names no path. See `docs/deploy.md`.

## v0.28.0

- **A slow `opencode` runtime is asked less, not more** (muster #562): reads of a session's message list that are identical share one request while it is in flight (a caller that gives up no longer adds a second read for the runtime to serialise); the record window keeps at most one read per session in flight and backs off to at most five seconds while the runtime is slow; the usage memory no longer holds its lock across a request and does not repeat a failed whole-history read for a minute (it reads the tail); a `since` cursor minted on an empty record starts from the tail window; and at most sixteen requests are in flight to one runtime (the event stream is outside the cap).
- **The `inbox` input route is deprecated and refused** (muster #599): `route: "inbox"` now returns `400 invalid`; use omitted/`auto` (the live lane delivers, and a send the session cannot take now is `deferred` with a `holdId`). `deliversToInbox` is always `false`, and `FLEET_INBOX_INDEX` is deprecated and ignored with a startup warning. The inbox route and capability field are removed in the release after this one.
