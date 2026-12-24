# Where the shapes these goldens come from

The goldens are what the service answers. This says where the engine shapes under them
come from, so a shape nobody measured is not read as one.

| Shape the stand-in writes | Source |
|---|---|
| `<pid>.json` record `{pid, sessionId, cwd, procStart}`; the start time as a tick count on Linux | the terminal driver's reader, `terminalpath2_transcript.go`, which records the runtime's two forms |
| transcript path `<root>/<cwd, non-alphanumerics as '-'>/<sessionId>.jsonl`, created at the first turn | the driver's `recordDirFor`; that no file exists before the first turn was seen with this stand-in's spike, not measured on the runtime |
| `user` row `{origin:{kind:human}, promptSource:typed, message:{role, content}}`, without the submit's trailing space | the rows hand-written after real rows in the driver's tests |
| `assistant` row with `text` and `tool_use` blocks; `user` row with a `tool_result` block | the same |
| refused turn: `assistant` row with `isApiErrorMessage`, `error`, model `<synthetic>` | the driver's reader, `classifyRefusal`; the category value and the words are `synthetic` |
| usage-limit refusal: the notice row and its `/usage-credits` continuation; `assistant` row with `error` `rate_limit`, model `<synthetic>`, the notice as its text | the driver's screen tests and `resettime.go`; the reset time and its zone are `synthetic` |
| composer of several lines: the mark on the first row, further rows indented, long lines broken at a space | `synthetic`: the layout the driver reads back; not captured from the runtime |
| cut turn: `user` row `[Request interrupted by user]` | the driver's markup list, `recordclassify.go` |
| question: `AskUserQuestion` call, then its result | `synthetic`: the tool's name and input keys as the runtime writes a question; the result's words are made up |
| idle screen, composer between two rules, footer row, status lines `…` and `for` | the screen corpus and the classifier |
| `API Error:` banner, `Interrupted · What should Claude do instead?` | the driver's screen tests |
| permission dialog (3 options, footer `Tab to amend`) | `synthetic`: the footer and option wording the classifier names a tool permission; the corpus capture `hook-flagged-write-permission` has only two options |
| question dialog (one question, `☐` header, footer `Enter to select`) | the screen written out in `option_details_test.go`; no live capture of a single question without a preview pane is in the repository |
| every id, text, model name and error text | `synthetic` |

Simplifications, on purpose:

- **A permission ask records no tool call.** The scenario has none. The real runtime writes
  the gated call before it asks.
- **Words still streaming when a turn is cut are dropped.** Whether the runtime keeps a
  partial block on an interrupt is not measured.

The cases that repeat, delay or omit the echo are `synthetic`: they are what the contract
asks about, not behaviour anyone measured here.
