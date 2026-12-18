# Release notes

## Next version (unreleased)

- **The `inbox` input route is deprecated and refused** (muster #599): `route: "inbox"` now returns `400 invalid`; use omitted/`auto` (the live lane delivers, and a send the session cannot take now is `deferred` with a `holdId`). `deliversToInbox` is always `false`, and `FLEET_INBOX_INDEX` is deprecated and ignored with a startup warning. The inbox route and capability field are removed in the release after this one.
