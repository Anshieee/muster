# 797 — the 2.x compat check runs one real turn, on a model it serves itself

Measured on 2.6.6. What the check asserts is in [compat.md](../compat.md); this
page is why it is built this way.

## Decision

`muster compat --opencode` on a 2.x build runs one turn against an
OpenAI-compatible server inside the check, bound to loopback, as the only
provider the session's configuration enables. Every 2.x answer is judged twice:
as the runtime sent it, then translated by the driver's own seam.

## Why a turn

The message check needs a stored user message and tool call. On 1.x both can be
stored without a turn. On 2.x:

| Way tried | What 2.6.6 did | Why not |
|---|---|---|
| `POST /api/session/{id}/prompt` with `resume:false` | `200`; the message stayed in `/inbox` and the message list had no user entry | nothing to compare |
| `POST /api/session/{id}/shell` | stored a `type:"shell"` entry | the driver reads only `user` and `assistant` entries |
| `POST /api/experimental/session/import` | returned the transcript written into it | it would certify the check's own fixture, on an experimental route |
| a prompt to a stub model | user message, `shell` call and reply, recorded by the runtime | **chosen** |

The turn also gives a real permission ask and a session listed as running, which
a check with no turn can only pass on empty lists. It uses no credential and
spends nothing, so the report's `turns` (turns spent) stays `0`.

## Why both raw and translated

A translator reads the fields it knows and leaves the rest out. Given a renamed
field, it produced a result that still held the 1.x shape: an empty permission
name, a message dropped from the list, an empty configuration. The raw shapes
catch the change and name its 2.x path; the translated shapes show that the
driver's structs still decode what the translator makes.
