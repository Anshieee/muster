# Release notes

## Next version (unreleased)

- **A slow `opencode` runtime is asked less, not more** (muster #562): reads of a session's message list that are identical share one request while it is in flight (a caller that gives up no longer adds a second read for the runtime to serialise); the record window keeps at most one read per session in flight and backs off to at most five seconds while the runtime is slow; the usage memory no longer holds its lock across a request and does not repeat a failed whole-history read for a minute (it reads the tail); a `since` cursor minted on an empty record starts from the tail window; and at most sixteen requests are in flight to one runtime (the event stream is outside the cap).
- **The `inbox` input route is deprecated and refused** (muster #599): `route: "inbox"` now returns `400 invalid`; use omitted/`auto` (the live lane delivers, and a send the session cannot take now is `deferred` with a `holdId`). `deliversToInbox` is always `false`, and `FLEET_INBOX_INDEX` is deprecated and ignored with a startup warning. The inbox route and capability field are removed in the release after this one.
