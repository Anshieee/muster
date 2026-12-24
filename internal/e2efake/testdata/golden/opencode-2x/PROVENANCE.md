# Where the shapes these goldens come from

The goldens are what the service answers. This says where the engine shapes under them
come from, so a shape nobody measured is not read as one.

"Recorded" means a recording of opencode 2.6.6 in
`internal/drivers/opencode/testdata/v2/`. `TestOpencode2FakeMatchesRecordings` replays
those recordings against the fake and compares fields and types, not values.

| Shape the 2.x wire writes | Source |
|---|---|
| `{data}` wrapper; create, read back and `active` answers of `/api/session` | recorded |
| prompt answer, with the message id | recorded |
| message list, newest first: `user`, `assistant` with `text` and `tool` content, `idle` | recorded |
| a failed turn, an interrupted turn, the interrupt's `{interrupted}` | recorded |
| `GET /api/permission/request`, the reply route's `{decision}` and its 204 | recorded |
| `GET /api/form` for a question | recorded |
| page sizes (50 by default, 200 at most), a `cursor.next` even on the last page | measured on 2.6.6, `docs/adr/575` |
| `--version`; `serve --port --hostname`; basic auth as `opencode` | the driver's own calls, measured on 2.6.6 (`docs/adr/575`) |
| `GET /api/info` `{version, pid}` | `synthetic`: not recorded; field names from `docs/adr/575` |
| `GET /api/agent` and its rules, read from the session's own `opencode.json` | `synthetic`: not recorded; written from what the driver reads |
| `GET /api/credential` (an empty list), `GET /api/session` (the list) | `synthetic`: not recorded; written from what the driver reads |
| `PATCH /api/session/{id}` with its 204 | `synthetic`: not recorded; the status is measured, `docs/adr/575` |
| `DELETE /api/session/{id}` (204) and of an instruction entry (404) | `synthetic`: not recorded; written from what the driver reads and its comments |
| the value of every `location` and `cursor` | `synthetic`: the recordings do not keep them |
| every id, text, model name, path and error text | `synthetic` |

The fake serves no event route: no case subscribes, and the driver opens a feed only for
a subscriber. It does not answer `/api/config`, `/api/provider` or `/api/model`, so the
driver reads its model catalog as unknown, as it does with the 1.x fake.

The cases that repeat, delay or omit the echo are `synthetic`: they are what the contract
asks about, not behaviour anyone measured here.
