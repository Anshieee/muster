# 575 — the opencode 2.x server is a second wire protocol: the measured mapping, and where it is translated

Part `probe` of the plan on #575, measured under #668. Nothing here changes the driver;
every statement is something a real 2.x server did, answering a stub model provider on
loopback with no credential and no spend. The harness that made them is
`internal/drivers/opencode/v2probe_integration_test.go` (gated; see *Reproducing*), and
the recorded wire is in `internal/drivers/opencode/testdata/v2`.

## What was measured

| | |
|---|---|
| 2.x | **2.6.6**, the newest 2.6 release on 2026-12-21, official `opencode-linux-x64.tar.gz`. Archive sha256 `66c939505a2f03124afbe472501be419ab12c41458563ae09932c8bc6aa5072e` (matches the release's published digest); the extracted binary is `5328c4344c275168580a3c44657079ecfa4edd5d63602cf98acd3aec76463134` |
| 1.x | **1.19.6**, official `opencode-linux-x64.tar.gz`, archive sha256 `47734e08968b30cc22a0bffb6d9feeed76ad4aa743213a12122040392d09a057` (matches the published digest); extracted binary `aab0a58cd7fc5a1f17495b76c08e79989d331653d8b63156aca2f6e9e36d1173` |
| Machine | Linux x64, 16 cores, a shared machine under other load (load average 8 to 28 while measuring); both versions ran in turn on it, never apart |
| Provider | an OpenAI-compatible stub in the test process: text, a tool call, a slow stream, a 400 |

The earlier measurements on 2.5.1 were repeated on 2.6.6. Unchanged: `--log-level WARN`
is refused (lower case only), `--pure` is not a flag, the basic-auth user is always
`opencode` (`OPENCODE_SERVER_USERNAME=someone` makes the right user answer `401`), `GET
/session` answers `200` and a web page with no password, and `auth.json` is read once.

## 1. Fixtures

`testdata/v2/*.json`, one file per case: `text-turn`, `tool-call`, `permission-ask`,
`permission-reject`, `question-form`, `abort`, `failed-turn`. Each holds the requests the
harness made, the server's answers, and the session's events in order, with ids,
times, paths and the version replaced by placeholders. `TestV2Probe_Fixtures` runs the
same steps against a real 2.x server and compares; it passed five runs in a row on the
recording machine.

What the cases show that the rest of this page depends on:

- A prompt returns when the message is *queued*, not when the agent is done. The turn is
  over when the session's newest message is `{type:"idle", outcome}` (`succeeded`, `failed`,
  `interrupted`) and the event `session.execution.succeeded|failed|interrupted` has
  been sent.
- A shell tool call is named `shell` on 2.x. A provider that says `bash` is answered by
  a repair that runs it as `shell` and puts a `<tool-repair>` note in the result.
- A refused ask (`reject`, optional `message`) ends the tool as `failed` with the message,
  and the turn goes on.
- A failed turn is `session.step.failed` then `session.execution.failed` with
  `error:{type:"provider.invalid-request", message, status, response.body}`. A provider
  error that can be retried (a 5xx, an error object inside a `200` stream) is *not*
  a failure: it is `session.retry.scheduled {attempt, at, error}` over and over, with
  the session still active.
- An abort ends with `session.text.ended` (the text so far is kept), `session.step.failed
  {type:"aborted"}`, `session.execution.interrupted {reason:"user"}`, and the idle
  marker `outcome:"interrupted"`.

## 2. Permission rules: when they are in force

**Finding.** The server answers HTTP before its configuration is loaded. For about one to
two seconds after `GET /api/info` first answers (under load it was 2.6 s), the default agent holds only the
default rules (`* allow`; a rule only the configuration names is missing from
`GET /api/agent/build`). The configuration arrives with the events `agent.updated`,
`provider.updated`, `model.updated`, `integration.updated` (together, 1.1 to 2.6 s after the
server started in the runs watched by hand). This is what 2.5.1 showed as `allow`
for rules the configuration denies.

**What holds from the first prompt, measured (`TestV2Probe_PermissionRulesHoldFromFirstPrompt`:
4 fresh servers per arm, a prompt sent the moment the server answered):**

- **Rules sent in the session-create body** (`permissions:[{action,resource,effect}]`,
  `effect` is `allow|deny|ask`, applied on top of the agent's rules) were in force:
  4 of 4 raised the ask, none ran the tool unasked.
- **Rules in the configuration file** also held: 4 of 4 raised the ask, because the
  server **holds the first prompt** until the configuration is loaded (the prompt is
  accepted after about 0.7 s median and 3 s p95, against milliseconds later in the
  session; table in section 5). The default agent did lack the configuration's rule when
  the server first answered in all four, so the window is real and the hold is what
  closes it. 2.5.1 answering `allow` is not reproduced on 2.6.6 in these 8 starts; it
  was seen twice in a small number of starts, so a hold that fails under heavier load is
  not excluded, which is the reason to send the rules on the create body.

**Answer (ruling on #697, option A).** Send **no** rule list in the session-create body.
The measured stop condition below is decisive: a create-body list of the parent agent's
rules made a subagent run under the *parent's* rules (the denied command ran in 4 of 4),
while with **no** `permissions` in the body the child ran under its own agent's deny (0 of
4). So the body carries no rules. The rules a session runs under are the ones the server
resolves from its configuration for *that session's agent*; #696's start already waits for
the configuration to load (the readiness-marker poll), so the load-order window the
create-body list once guarded against is closed by that wait, not by the body.

Before it creates, the driver *proves the rules are in force* rather than trusting the
window it cannot see: it reads `GET /agent?location[directory]=<dir>` for the session's own
directory and requires the start's own marker rule — the inert `permission.external_directory`
deny #696 wrote — to appear in the rules of the session's own agent **and every other listed
agent**, because any listed agent can become a subagent. If a listed agent never carries the
marker by design, that is the stop condition on this issue: the driver refuses and reports,
it does not skip the agent silently.

Rule names are 2.x's own: `bash` is `shell`, `edit`, `read`, `webfetch`, `question`
are as before, and a `deny` on a tool removes it from the model's tool list (the
model is then told `No tool named "shell"`).

**In the driver (part `rules`, #697).** A create sends no `permissions` at all. Before it,
the driver runs the marker proof above and refuses the create when the agent list is
unreadable or empty, when a *named* agent is not listed (matched by `id`, the runtime's own
key — 2.6.6 lists the default as `id:"build"`, `name:"Build"`), or when the server wrote no
marker. The default agent is the configuration's own default, and `build` only when the
configuration names none. A create whose answer holds *any* stored rule list is refused: the
runtime stores no rules the driver did not send, so a non-empty list means the server applied
a posture the operator did not choose. On a relaunch the same proof runs, the session's
stored list is cleared with `PATCH /api/session/{id}` `{"permissions":[]}` (measured: answers
`204`), and the session is read back — the hook stops if any rule remains. That clearing of
an old stored list and the read-back are the facts the probe did not measure; the gated test
on #697 covers them, and the report states what remains unverified without the binary.

**Landing review, 2026-12-21 — the create-body answer, and the ruling on it.** Measured on
2.6.6 with a stub model provider and a parent agent that allows the shell against a child
agent that denies it (the child started by the runtime's own `subagent` tool, 4 fresh servers
per arm): a create-body list of the parent agent's rules let the denied command run in the
child in **4 of 4**, and the child's stored list became the parent's; with **no**
`permissions` in the create body the denied command ran in **0 of 4** and the child ran
under its own agent's deny. A rule list in the create body therefore makes a subagent run
under its parent's rules, not its own — the stop condition on this issue. The route and
correctness facts below are settled regardless: the agent list takes the directory as
`location[directory]`, a create names an agent by its `id` (2.6.6 lists the default as
`id:"build"`, `name:"Build"`), and `PATCH /api/session/{id}` answers `204` and reads back.
**The ruling is option A** — send no rule list in the create body, prove the marker is in
force before the create, refuse a create whose answer holds a stored list, and clear the
stored list on a relaunch — recorded on #697.

## 3. The mapping

*Routes.* Every 2.x route is under `/api/`, answers `{data: ...}` (a list also carries
`cursor`; routes that read a directory also carry `location`), and a missing or wrong
password is `401 {"_tag":"UnauthorizedError"}`. The driver today reads 1.x answers
unwrapped.

| 1.x (what the driver calls) | 2.x | Notes |
|---|---|---|
| `GET /session` as readiness | `GET /api/info` → `{version, pid, urls, paths, capabilities}` | 1.x readiness is an accident; 2.x has a real route, and it needs the password. `GET /session` here is a web page, `200`, no password |
| `POST /session?directory=` `{title, agent, model:{providerID,id}}` | `POST /api/session` `{title, agent, model:{providerID,id,variant}, location:{directory}, permissions, metadata, id, parentID}` | `id` makes a retry safe (the same id returns the same session). `directory` moves into the body |
| `GET /session/{id}` | `GET /api/session/{id}` | gains `outcome` (`succeeded|failed|interrupted`), `time.busy`, `time.idle`, `tokens`, `cost` |
| `GET /session?directory=` | `GET /api/session` (`directory`, `limit`, `order`, `cursor`, `search`, `parentID` as query) | paged |
| `DELETE /session/{id}` | `DELETE /api/session/{id}` | |
| `GET /session/status` | `GET /api/session/active` → `{data:{<id>:{type:"running"}}}` | only running sessions are listed; a session parked on an ask or a form is still `running` |
| `POST /session/{id}/prompt_async` `{parts, agent, system}` | `POST /api/session/{id}/prompt` `{text, files, agents, skills, metadata, delivery, id, resume}` | **No `agent` and no `system` per prompt.** The agent is a session setting (`POST /api/session/{id}/agent`); the system text is a session instruction entry (`PUT /api/experimental/session/{id}/instructions/entries/{key}`), which lasts, where the 1.x field applied to the one prompt that carried it |
| `POST /session/{id}/abort` | `POST /api/session/{id}/interrupt` → `{interrupted:true|false}` | `false` means nothing was running |
| `GET /session/{id}/message[?limit=]` | `GET /api/session/{id}/message` (`limit`, `order`, `cursor`, `type`) | a different shape: newest first, a list of `idle`, `assistant {content:[text|tool|…], finish, tokens, time}` and `user {text}` messages, not `{info, parts}` |
| `GET /session/{id}/message/{mid}` | `GET /api/session/{id}/message/{messageID}` | |
| `GET /permission` | `GET /api/permission/request` and `GET /api/session/{id}/permission` | `{id, sessionID, action, resources, save, source:{type:"tool",messageID,id}}` |
| `POST /permission/{id}/reply {reply}` | `POST /api/session/{sid}/permission/{rid}/reply {decision, message}` → `204` | `once|always|reject`; the session id moves into the path. `save` carries the pattern an `always` would store (such as `echo *`); `GET /api/permission/saved` lists them (storing was not tried) |
| `GET /question` | `GET /api/form`, `GET /api/session/{id}/form` | a question is a form with `metadata.kind:"question"` and fields `q0…` with `options` and `custom`. No other form kind was seen |
| `POST /question/{id}/reply` | `POST /api/session/{sid}/form/{fid}/reply {answer:{q0:"A"}}` → `204` | |
| reject a question | `DELETE /api/session/{sid}/form/{fid}?message=` → `204` | the tool ends `failed` with that message |
| `GET /config/providers` | **none that lists a provider the configuration defines** | `GET /api/provider` and `GET /api/model` returned `[]` for a configured provider that served turns; `GET /api/config` returns it under `info.providers`. The catalog needs its own source, not a route swap |
| `GET /config`, `GET /agent`, `GET /mcp` | `GET /api/config`, `GET /api/agent`, `GET /api/mcp` | directory is `?location=`; `/api/config` is a list of `{type:"directory"}` and `{type:"document", info}` |
| `GET /event` | `GET /api/event` (SSE, `: heartbeat` lines) | see below |
| `auth.json` rewritten by the driver | **ignored after the first read** | see *Sign-in* |
| start flags `--print-logs --log-level WARN --pure` | `--log-level warn` (lower case); `--pure` does not exist | server logs print only with `--standalone` on the CLI; `serve` writes `server listening on …` |

*Events.* A 2.x event is `{id, created, type, location?, data, durable?}`. Both
lines name the session in the payload.

| 1.x event | 2.x event | Notes |
|---|---|---|
| `session.status {busy}` | `session.execution.started` | |
| `session.status {idle}`, `session.idle` | `session.execution.succeeded` / `.failed` / `.interrupted` | 2.x names which of the three ended the turn |
| `session.status {retry}` | `session.retry.scheduled {attempt, at, error}` | |
| `session.error` | `session.step.failed {error}` then `session.execution.failed {error}` | |
| `message.updated` (assistant, tokens, finish, error) | `session.step.started {assistantMessageID, agent, model}` and `session.step.ended {finish, tokens, cost}` | `session.step.first-token` and `session.step.streamed` are new; `session.usage.updated` is the running total |
| `message.part.updated` + `message.part.delta` (text) | `session.text.started {ordinal}`, `.delta {ordinal, delta}`, `.ended {ordinal, text}` | one text block per `ordinal` |
| `message.part.updated` (reasoning) | `session.reasoning.started|delta|ended` | named in the schema; not produced by the stub |
| `message.part.updated` (tool: pending, running, completed, error) | `session.tool.input.started {id,name}`, `.input.delta`, `.input.ended {text}`, `session.tool.called {input}`, `session.tool.progress {metadata}`, `session.tool.success {content, metadata}` / `session.tool.failed {error}` | a tool is announced three or four times, not once with a state; `executed` says the runtime itself ran it |
| `permission.asked` / `.updated` | `permission.asked {id, action, resources, save, source}` | |
| `permission.replied` | `permission.replied {requestID, reply}` | |
| `question.asked` / `.replied` / `.rejected` | `form.created {form}` / `form.replied {id, answer}` / `form.cancelled {id}` | |
| `session.created` / `.updated` / `.deleted` | `session.created {slug, version, title, permissions, model, …}` / `session.renamed` / `session.deleted` | |
| `message.removed`, `message.part.removed` | none seen | 2.x has `session.revert.staged|committed|cleared` |
| `session.diff` | `GET /api/session/{id}/diff` | no event |
| part `subtask`, `patch`, `snapshot`, `file`, `compaction` | `session.compaction.*`; a subtask is a child session created with `parentID` that reports to its parent as a `<background-result kind="subagent">` message | **not measured**: the stub does not start a subagent |

Skipped on purpose, because the stub cannot produce them or they are timing noise:
`session.inbox.*`, `session.instructions.updated`, `session.tool.progress` (present or
absent by timing), the many `*.updated` configuration events.

*Sign-in renewal and removal.* The driver renews a ChatGPT sign-in by rewriting
`auth.json` in the session's data directory, which 1.x reads before every request. On
2.6.6 the file is read **once**: a rewrite changed nothing on the same server or after a
restart (the first value stays in the server's database). The 2.x routes:

- store: `POST /api/credential {id, integrationID, label, value:{type:"oauth", methodID, refresh, access, expires}, activate}`
- renew: store a second credential with `activate:true` (the first goes `active:false`),
  then `DELETE /api/credential/{id}` the old one. `PATCH` changes only the label.
- remove: `DELETE /api/credential/{id}` → `204`; the list is empty after.
- **`GET /api/credential` returns every stored secret in clear** to whoever holds the server
  password. The password is the driver's own, but a driver that logs this route's body, or a
  second client of the server, reads the tokens.

## 4. Tool processes and the server

A process the model starts through the shell tool (`TestV2Probe_ToolProcessesDieWithServer`),
with the server ended by `SIGKILL` to its process group (the way a supervisor ends it) and by
`SIGTERM` to the server alone:

| | foreground, long | backgrounded with `&` | detached with `setsid nohup` |
|---|---|---|---|
| 2.6.6, either way | **ends** | survives | survives |
| 1.19.6, either way (measured by hand) | survives | survives | survives |

2.x runs shell commands under a small `opencode-pty` daemon (its own process group,
unpacked into the cache), and that daemon ends with the server and takes the foreground
command with it. A command the model sends to the background or detaches is a child of
nothing and survives on both lines, as it does on 1.x. 2.x is better than 1.19.6 here and
not complete: whatever the driver does today about orphaned tool processes is still
needed.

## 5. Speed, freeze and memory

Twenty runs of every arm, `TestV2Probe_Speed`, one server at a time, each a fresh server
in an empty directory, the five arms taking turns so a slow minute on the machine falls on
all of them. Milliseconds, median / p95. "Start to ready" is the first `200` from each line's
own readiness route (see the mapping: they are not the same event). "Event lag" is the time
from the server's own end-of-answer stamp to the arrival of the idle event on the stream.
Memory is the server's own resident size (`ps -o rss`), not its children, 2 s after the
first turn and after 30 further turns that each run a shell command.

| arm | runs | froze | start to ready | prompt accepted | to first token | to idle | event lag | RSS after start, MiB | RSS after 30 turns, MiB |
|---|---|---|---|---|---|---|---|---|---|
| 1.19.6 as the driver starts it | 20 | 0 | 4221 / 4632 | 11 / 17 | 1259 / 1795 | 1259 / 1796 | 17 / 249 | 724 / 811 | 1567 / 3231 |
| 1.19.6 + `OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER` | 20 | 0 | 4250 / 5077 | 10 / 43 | 1584 / 2152 | 1584 / 2152 | 13 / 295 | 750 / 862 | 1061 / 2199 |
| 2.6.6 default | 20 | 0 | 303 / 810 | 704 / 2988 | 1341 / 3248 | 1341 / 3249 | 16 / 40 | 439 / 451 | 393 / 487 |
| 2.6.6 + `OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER` | 20 | 0 | 335 / 879 | 753 / 2881 | 1478 / 3026 | 1478 / 3026 | 21 / 536 | 440 / 451 | 399 / 490 |
| 2.6.6 + `OPENCODE_DISABLE_FILEWATCHER` | 20 | 0 | 304 / 407 | 710 / 1921 | 1195 / 2243 | 1203 / 2243 | 13 / 561 | 435 / 444 | 438 / 492 |

Reading it:

- **To the first streamed token the two lines are the same** (about 1.2 to 1.5 s median on
  this loaded machine). 2.x answers its readiness route in 0.3 s instead of 4.2 s, but then
  holds the first prompt until its configuration is loaded (0.7 s median to accept, 3 s
  p95), so the time a caller waits from start to first token does not improve. After the
  first turn a prompt is accepted in milliseconds on both.
- **Event delivery** is the same order on both (median 13 to 21 ms). The p95 of 250 to
  560 ms is a few runs on a loaded machine, in every arm.
- **Memory is the difference.** 1.19.6 starts at 0.7 GiB and grows to a median 1.5 GiB (p95
  3.2 GiB) after 30 short turns; 2.6.6 starts at 0.44 GiB and does not grow (0.39 to 0.44 GiB).
  This is one server on its own with one long session, not the many-connections case the 2.x
  bounded queue is for.
- No server in these 100 runs froze. The freeze needs servers starting together, next.

**Started together** (`TestV2Probe_StartedTogether`): 10 servers started at the same moment,
each in its own `git worktree` of a repository of 3000 small files, each given one turn;
two rounds, so 20 servers per arm. A server counts as frozen when it did not finish the turn
in 40 s. Silence is the longest gap in a probe sent every 250 ms; the busiest second is the
server's own CPU in cores.

| arm | servers | froze | to first token, ms (median / p95) | longest silence, ms (median / max) | busiest second, cores (median / max) | children left unreaped |
|---|---|---|---|---|---|---|
| 1.19.6 as the driver starts it | 20 | **20** | none | whole run | n/a | 0 |
| 1.19.6 + `OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER` | 20 | 0 | 4177 / 4921 | 1686 / 2295 | 1.12 / 1.66 | 0 |
| 2.6.6 default | 20 | **20** | none | whole run | n/a | 0 |
| 2.6.6 + `OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER` | 20 | **20** | none | whole run | n/a | 0 |
| 2.6.6 + `OPENCODE_DISABLE_FILEWATCHER` | 20 | 0 | 3352 / 3683 | 1632 / 2176 | 1.38 / 1.53 | 0 |

- **2.6.6 freezes exactly as 1.19.6 does** when servers start together, and **the variable
  that repairs 1.19.6 (#682) does nothing to 2.6.6**. The one that does is
  `OPENCODE_DISABLE_FILEWATCHER`: 0 of 20 against 20 of 20. Checked by hand on the frozen
  servers: the main thread waits on a futex at about 0 % CPU, there is no child, and one TLS
  connection to the models catalog host holds unread bytes; the log's last line is the
  watcher subscribing. The first-turn freeze of #666 therefore is **not** fixed by moving
  to 2.x, and a repaired 1.19.6 is as good as a repaired 2.6.6 for it.
- Alone, in an empty directory, a server did not freeze in any of 60 runs (above). An
  earlier small run, taken while other servers were starting on the machine, froze 2 of 2 on
  2.6.6 default. Starting together, or under load, is what brings it on.
- No unreaped child was seen after a finished turn on any arm. The busy second of the
  repaired arms is a core and a bit while a turn starts; no stretch of a full core with no
  answer was seen in the arms that finished (the longest silence was 2.3 s). The period of
  10 to 110 s seen on 1.19.6 in #682 is the freeze itself: here it is a server that never
  answers again, at no CPU.

## 6. Session data

`TestV2Probe_SessionDataBothWays`, on copies of the data directory. A 1.19.6 session
that held two turns (five messages, one with a tool call) was opened on 2.6.6: it was
listed, its messages were read (six: the idle marker is one), and a new prompt continued
it. The 2.x migration reports `{"status":"completed"}` at `GET /api/experimental/migration/v1`.
The same directory opened again on 1.19.6 afterwards still started and read its five
messages, as did an untouched copy. Forward-only migrations were the worry in the 2.6.0
notes; for this size of session nothing was lost in either direction. A session with
many messages, large tool outputs or an attachment was not tried.

## Decision: where 2.x is translated

**At the transport, as the plan on #575 chose, with two exceptions that are not a
transport matter.**

For the transport: every read and write the driver makes has a 2.x route that carries the
same fact, and the fixtures show the facts survive the move: the idle state and its
cause, the failure and its error, an abort, an ask with its choices, a form with its
fields, a tool call with its input and output. The 2.x answers are bigger and arrive in
other shapes, but nothing the driver reads was found missing from them, so a translator
in `exchange` that returns the 1.x shapes keeps the call sites, and with them the
nineteen files and the 1.x requests byte for byte.

The two that need the driver to know it is talking to 2.x:

1. **The model catalog.** 2.x lists no provider that the configuration defines. The
   catalog check (a model outside the catalog is refused) needs the configuration's own
   document, and what is in it is not what the catalog route answered. That is a new
   source, to be read through a seam in `catalog.go`.
2. **The per-prompt `agent` and `system`.** 1.x applies them to the one prompt. 2.x has
   session state. A translator can send a state change and then the prompt, under the
   session lock the driver already holds, but the *meaning* changes (the system text lasts)
   and the driver must clear it when a prompt without one follows. That belongs in the
   driver's prompt path, not in a byte-level translation.

**What would overturn this**: an event the driver depends on with no 2.x source. None was
found among those it reads today (`part.removed` and `message.removed` are used for
bookkeeping on 1.x and have no 2.x counterpart; whether the driver needs them was not
checked), and a subagent's record, which was not measured. Both are for the `transcript`
part to settle; if either needs a decision the transcript reader cannot make from 2.x
events, that part is where the seam widens.

## The freeze is not fixed by 2.x

With servers started together, 2.6.6 freezes as 1.19.6 does (20 of 20 each), and the
variable 1.19.6 takes (#682, `OPENCODE_EXPERIMENTAL_DISABLE_FILEWATCHER`) has **no effect**
on 2.6.6. 2.x takes `OPENCODE_DISABLE_FILEWATCHER` (so does `OPENCODE_FILEWATCHER_DISABLE`,
tried by hand: 6 of 6 answered). Any launch of 2.x must set that one; the `launch` part that
builds the environment owns it. A launch that set only the 1.x name would pass every unit
test and freeze in service.

## Reproducing

```sh
export FLEET_OPENCODE_INTEGRATION=1
export FLEET_OPENCODE_V2_BIN=/path/to/opencode-2.6.6
export FLEET_OPENCODE_V1_BIN=/path/to/opencode-1.19.6
go test ./internal/drivers/opencode -run 'TestV2Probe_(Binary|Fixtures|Permission|Tool)' -v
FLEET_OPENCODE_V2_RECORD=1 go test … -run TestV2Probe_Fixtures    # rewrite testdata/v2
FLEET_OPENCODE_V2_BENCH=20 go test … -run 'TestV2Probe_(Speed|StartedTogether)' -v -timeout 2h
```

The tests skip without the gate and a binary. They are Unix-only (`//go:build unix`).

## Consequences

- The probe adds no code to the service and no dependency; CI never runs it.
- The `launch` part starts from this table: the flags, the readiness route, the file
  watcher variable, the credential route, and the rule that a create sends **no** rule list
  (the marker proof stands in for the load-order window the create body once carried).
- Building 2.x support is not scheduled by this page; speed does not decide it (the owner
  on #666). What would stop it: unsafe permission rules (a rule list on the create body did
  let a subagent run under its parent's rules — the stop condition the ruling on #697 fixes
  by sending none) or lost session data (not seen on the session tried).
