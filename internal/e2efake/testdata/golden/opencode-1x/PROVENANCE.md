# Where the shapes these goldens come from

The goldens are what the service answers. This says where the engine shapes under them
come from, so a shape nobody measured is not read as one.

| Shape the 1.x wire writes | Source |
|---|---|
| routes under `/session`, `/permission`, `/question`; basic auth; `--version`; `serve --port --hostname` | the driver's own calls, written against opencode 1.19.6 |
| session `{id, directory, title, agent, time}` | the driver's wire types, opencode 1.19.6 |
| message list: `{info, parts}`, oldest first, `?limit=` keeps the tail | measured on opencode 1.19.6, as the driver's code comments record it |
| `info.time.completed`, `info.error {name, data.message}`, `info.modelID` | the driver's wire types, opencode 1.19.6 |
| tool part `{callID, tool, state {status, input, output, time}}` | the driver's wire types, opencode 1.19.6 |
| status map `{id: {type: "busy"}}`, absent when idle | the driver's wire types, opencode 1.19.6 |
| permission ask `{id, sessionID, permission, patterns}` and its `{reply}` route | the driver's wire types, opencode 1.19.6 |
| question list `{id, sessionID, questions}` | `synthetic`: the driver reads only `id` and `sessionID` |
| every id, text, model name and error text | `synthetic` |

No 1.x recording is in the repository. The cases that repeat, delay or omit the echo are
`synthetic`: they are what the contract asks about, not behaviour anyone measured here.
