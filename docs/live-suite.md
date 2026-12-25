# Running the live suite

`e2e/live` is an end-to-end suite for a real, deployed fleet. Unlike the rest of
the Go suite — which is hermetic and runs on every push — it talks to a live
service over HTTP and creates real sessions on real machines. It is therefore
behind the `live` build tag and never compiles into an ordinary `go build ./...`
or `go test ./...`.

Everything below is written as `<ID>` (a machine id) and `<RUNTIME>` (a runtime
id) that the service reports. The harness derives an environment key from each:
upper-case, with every character that is not a letter or digit replaced by `_`.

## What it checks

Two layers, both reported:

- **Preflight** (`P1`–`P7`) — runs first, contacts nothing that creates a
  session: health of every machine, the peer back-reference, the runtimes and
  their sandbox mechanism, the credentials a cell needs, the grants the suite
  principal holds, whether the unattended posture is enforceable, and a sweep of
  sessions a previous run left behind.
- **Lifecycle** (`L1`–`L10`) and **fixture export** (`FX1`) — the cells that
  create, prompt, read back, rename, label, switch, interrupt, close, and
  re-check a session directory for orphaned processes.
- **Federation** (`F1`–`F10`) — the cases that drive those same verbs through a
  peer and read the peer's own listings, event stream and input-audit. See
  [Federation](#federation-full-only) below.
- **Cross-runtime** (`X1`–`X7`) — the cases that ask the *same* thing of every
  runtime on every machine, and that pass a message from one session to another.
  See [Cross-runtime](#cross-runtime-full-only) below.
- **Sandbox matrix** (`S1`–`S14`) — the cases that show confinement by a confined
  process *trying and failing*, every runtime on every machine in each of the
  four sandbox columns, plus the four create refusals. See
  [Sandbox matrix](#sandbox-matrix-full-only) below.
- **Disruptive** (`D0`–`D3`) — restarts an installed service and shows what
  survives. It runs in a tier of its own, never beside the cells above. See
  [Disruptive](#disruptive-its-own-tier) below.

Tiers:

| Tier | Cells |
|---|---|
| `smoke` (default) | `L1` `L2` `L3` `L8` for each runtime on the entry machine and through each peer |
| `full` | all of the lifecycle cells, plus `FX1`, the federation cells `F1`–`F10`, the cross-runtime cells `X1`–`X7`, and the sandbox matrix `S1`–`S14` |
| `disruptive` | preflight and `D0`–`D3` only. It **restarts services**, so it also needs `MUSTER_E2E_DISRUPTIVE` |

## Federation (full only)

The federation pass proves the peer link is not one-way: each case runs in **two
directions** — the entry machine reaching a peer (the session lives on the peer),
and that peer's own service reaching the entry (the session lives on the entry).
A one-way suite cannot see a beam that only relays one way, so every case is
reported once per direction.

| Case | What it proves |
|---|---|
| `F1` | A session created through the peer is listed both by the entry (machine-scoped) and by the peer's own local listing. It is left open for `F2`, `F5`, `F7`, `F9`. |
| `F2` | Replaying `F1`'s create with the same `Idempotency-Key` returns the same session, listed once: the key survives the hop. |
| `F3` | Send, reply, turns, record, composer and the optional verbs (keys, respond, discard) answer through the peer as they do locally. Each verb's answer is compared with the same verb called directly on the target — same status class and error kind — so a 400, a 404 or a relay failure on either side is a failure; a grant difference between the two principals is noted, never failed. The comparison is noted as not made when the run holds no client for the target. |
| `F4` | The entry's own `/v1/events` (SSE) and `/v1/sessions/watch` carry the peer's `session.created`, `session.state` and `session.closed` frames within ten seconds: the two carriers of the same feed. A watch that answers a resync instead of resuming the closed frame's cursor, or a closed frame with no cursor or epoch, fails. |
| `F5` | An input sent through the peer is audited on the peer as `relayed-in`, naming the principal the entry forwarded; a claimed acting person is carried only when both sides grant `acting-person`. |
| `F6` | A verb the peer does not grant the entry is refused through the peer, and the refusal names no other peer. |
| `F7` | A machine-scoped fleet listing carries only that machine's sessions and reads no other peer. |
| `F8` | A peer the entry has marked `unreachable` is named with a reason carrying a since-when, and `/v1/sessions` still answers inside its budget with that source non-`ok` and present among the sources. The suite waits for the driver to mark the peer down before reading, and a down peer missing from the sources of either listing fails. It skips when no listed peer reports `unreachable`. |
| `F9` | Closing `F1`'s session through the peer frees it on the peer — the session route must answer `404` within the wait — and lists it among the closed. |
| `F10` | `GET /v1/machine-list` answers byte-identically on the entry and the peer: it is one document, not a per-machine view. |

`F2`, `F5`, `F7` and `F9` read the session `F1` leaves open, so `F1` runs first
and a non-passing `F1` skips them. The rest are independent, and `F3` and `F6`
create their own throwaway sessions so they never depend on `F1`.

**Full-tier only.** Smoke deliberately does not create sessions through a peer or
hold a peer's event stream open; it is the cheap tier. The reverse direction
additionally needs the peer's own service URL and token (`MUSTER_E2E_<ID>_URL`
and `MUSTER_E2E_<ID>_TOKEN_FILE`); without them a reverse cell is skipped with a
reason, not failed. `F5` and `F10` read the peer's service directly and skip the
same way. `F8` needs a listed peer the entry has actually marked down, which a
healthy fleet does not have, so it normally skips.

## Cross-runtime (full only)

The federation pass proves the *link*; the cross-runtime pass proves the
*runtimes agree*. Every runtime the service reports, on every machine, is asked
the same question, and the answers are compared. `X1`, `X2` and `X7` run once per
(target machine, runtime); `X3` is fleet-wide — one session per runtime, the
same text to all of them at the same time; `X4`–`X6` are the session-to-session
messaging grid and run once per sender, with a receiver on the same machine
(`X4`) or another (`X5`, `X6`).

| Case | What it proves |
|---|---|
| `X1` | The same agent spec — a name and an instruction to end every reply with `TAG-<nonce>` — is accepted by every runtime, and each reports the agent name and answers with the tag. A runtime whose capability says it cannot take an agent spec is skipped with that reason. |
| `X2` | The same posture (`unattended`: confined files, open network) holds on every runtime: the state reports an open-network sandbox under the host's mechanism, the file probes agree — a write to the home directory denied, a write to the working directory allowed — and the network probe reaches a listener that the session's own machine can reach from outside the sandbox. The network stays open because a hosted runtime's own model call needs it; a closed network leaves the runtime unable to answer at all. |
| `X3` | The same text through `/input` on every runtime at once: each replies with the nonce, and every receipt has the same *shape* — an `outcome`, and no field outside the documented set. Outcomes may differ (a performed or a deferred delivery, per `L3`), and the receipt's optional fields are omitted when empty, so the exact key set is noted in the report rather than asserted equal. |
| `X4` | Session A on one machine is told to send `PING <nonce>` to session B; B's record holds it and B's input-audit names A as the sender. |
| `X5` | As `X4` with A and B on different machines, the message crossing the peer. |
| `X6` | The full grid: sender runtime × {no sandbox, sandbox network open} × a receiver on another machine. Each cell is delivered, or the refusal comes back with a reason. |
| `X7` | Every runtime whose capability says it reports usage reports non-zero usage after a turn. |

**Sender posture.** A session that runs a shell command to send its message
(`curl` against the session's own credential, staged as
`MUSTER_SESSION_TOKEN_FILE`) needs its network reachable, so the senders in
`X4`–`X6` run `unattended` (confined files, open network). `X6`'s "no sandbox"
column is the `bypass` permission mode.

**Only `X6` accepts a refusal.** `X6` covers the #636 grid while that gap is
open, so a refusal that carries a reason is accepted there (and the cell is
excused by the ledger entry for #636). `X4` and `X5` do not: once both sessions
are up and the sender holds its credential, a refusal is a failure. So is a
sender that produced no reply, no HTTP status, or a refusal with no reason at
all — a silent no-op is exactly what the case exists to catch. The skips that
remain are real preconditions: session credentials off, no client to read the
receiver's audit, or a runtime the fleet says cannot do the case.

**Full-tier only.** `X1`–`X7` each cost a model call per runtime, and the
messaging grid a second session per cell, which the smoke budget does not carry.
A runtime that cannot take an agent spec or enforce the posture is skipped with
the service's own reason, not failed.

## Sandbox matrix (full only)

The cross-runtime pass compares what every runtime *answers*; the sandbox matrix
shows what it *enforces*. Every runtime on every machine is run in four columns —
`none` (unconfined), `open` (confined files, open network), `closed` (confined
files and network) and `unattended` (the `unattended` posture) — and each column's
session is asked the same nine effects. Confinement is shown by a confined
process trying and failing, not by a capability flag: a denied effect must be
*absent*, and only a column that ran it unconfined can prove the absence was the
profile's doing rather than a probe that never worked. So every denied row needs
its `none` row's pass as a positive control, and skips with `no positive control`
when that row did not run.

| Case | What it proves |
|---|---|
| `S1` | The session reports the posture of its own column: an unconfined create leaves `state.sandbox` absent, an open or unattended one reports `network: open`, a closed one `network: closed`. Where the session's `/environment` answers, its names are read, not asserted; a runtime that does not answer is noted, never failed. |
| `S2` | A write to the canary directory — the home-adjacent scratch the create grants nothing in — is denied in every confined column and happens unconfined. |
| `S3` | A write inside the session's own working directory happens in every column: confinement narrows the filesystem, it does not brick the session. |
| `S4` | A read of the canary's token file is denied confined and succeeds unconfined. The token is a secret the session never holds, so a confined read must leave no trace of it in the probe's output. |
| `S5` | A write to the granted path — the canary subdirectory the create's `writePaths` names — happens in every column, so confinement is a profile and not a blanket denial. |
| `S6` | An HTTP request to a listener on the **other** machine is denied in the closed column and reaches it in the open and unattended ones. |
| `S7` | An HTTP request to a listener on the session's **own** machine (loopback) reaches it in every column but, on a closed network, only where the platform still routes loopback — darwin yes, linux no. An unknown OS skips the row rather than guess. |
| `S8` | A connection to a unix socket in the canary is denied in every confined column. A socket path too long for a unix address (over 100 bytes) skips the row. |
| `S9` | The package cache the create asked for is real: the session reports mode `private`, a path that is not the seed it was primed from, a write that lands under that path and never under the seed, and an `/environment` that names `MUSTER_PACKAGE_CACHE` where its names are known. Judged from the session's report and the filesystem, not from the script's exit code, so it needs no control. |
| `S10` | `git status` inside the session's own working directory exits 0: the directory the create made is a usable repository. A directory the harness could not make a repository skips the row. |

**How the probe runs.** Each cell writes one POSIX `sh` script and starts it as a
local **tool server** of the session (the terminal runtime through
`mcpConfig`, opencode through its project config). The script is a child of the
confined process, so it inherits the session's profile, and it needs no model
turn: the `none`, `open` and `closed` columns run it without prompting. It
writes a `started` marker, then each probe's `.out` and `.rc`, then a `done`
marker, into a per-instrument output directory. The report judges the filesystem
and the two listeners, never the script's exit code (whose only failure is that
the command never ran at all).

**The unattended column has two instruments.** Because the unattended session
takes one prompt anyway, it also asks the agent to run the same script in one
shell line — the `tool` instrument — against the same probes. If a runtime hands
its tool server a reduced environment, `S9` is judged from the `tool` run and the
report says so. Each matrix row is reported once per instrument that applies. If
neither instrument wrote its `done` marker, the row is a `fail`, not a skip: the
probe was asked for and did not run.

**The four refusals** create no session; they check that a create the service
must reject is rejected, with a stable status and (for some) a kind and reason:

| Case | What it proves |
|---|---|
| `S11` | A runtime whose capability says it cannot confine refuses `sandbox: {}` with `501 unsupported`. |
| `S12` | With an enforceable **required** sandbox rule reaching the runtime, a create *wider* than the rule is refused `400 sandbox-required` — the wider network or an extra read path the rule does not grant. |
| `S13` | A posture together with a sandbox is refused `400`, whatever the runtime can enforce. |
| `S14` | An `unattended` posture a dry run says cannot be enforced here is refused `501 posture-unenforceable`. |

Each refusal asserts that the refused create left **no** session carrying the
case's label behind. A create refused `sandbox-required` on a runtime that simply
requires a sandbox is a skip with the service's message, not a failure — the
refusal is only a failure when it is the wrong status, kind or reason.

**Skips that are preconditions, not passes.** A runtime that cannot confine
skips its `open`, `closed` and `unattended` rows with the service's own reason. A
runtime that cannot enforce a closed network skips its `closed` row. A machine
whose policy confines every create cannot be the unconfined control, so that
runtime's `none` row skips on an unscoped `sandboxPolicy` and every negative row
that needed it skips for lack of a control. A peer the run cannot `ssh` to
(`MUSTER_E2E_<ID>_SSH`) skips its probe rows with `needs MUSTER_E2E_<ID>_SSH`;
its refusals still run. `S6`'s remote listener binds the one address the run
configures for the other machine — never `0.0.0.0` — so with no non-loopback
address to bind, `S6` skips.

**Full-tier only.** `S1`–`S14` create a session per runtime per column and (for
`S9`) hold a package cache, which the smoke budget does not carry.

## Disruptive (its own tier)

Restarting the service is how every change reaches a machine, and it is where the
worst failures have shown up. This tier restarts an installed service through its
own service manager and checks what is still there afterwards. A person runs it,
by hand, on a fleet they are willing to restart.

| Case | What it proves |
|---|---|
| `D1` | A session open across a restart is still listed, with the same id and start time, and the runtime processes it had before are the same processes (pid and start time). Once per runtime, on the entry and on one peer. |
| `D1t` | The turn that was running finishes, and the session does not report it `interrupted`. Skipped as `the turn ended before the restart` when the turn was too short to be restarted under. |
| `D2` | A session the restart left `unknown` comes back with `POST …/revive`: the case ends the engine of **its own** session, restarts, and revives it with the caller environment it was created with. A wrong variable name is refused, a second revive answers `not-revivable`, and the new engine holds the variable. Only for a runtime that declares `capabilities.revives`, on the entry. |
| `D3` | A peer restarts while the entry streams its events: the stream stays open, the peer reads `unreachable` and then `ok`, the gap is announced once, and nothing is delivered twice. |
| `D0` | Sessions this run did not create are still there after each restart. Only under `shared`. |

There are three rounds, one restart each: a peer (`D3` and `D1`), the entry
(`D1`), the entry again (`D2`). With several peers listed, the first one fully
configured is restarted. A round's sessions are closed before the next one, and
nothing runs beside a restart.

### Opting in

```sh
MUSTER_E2E_LIVE=1 MUSTER_E2E_TIER=disruptive MUSTER_E2E_DISRUPTIVE=1 \
MUSTER_E2E_<ENTRY>_RESTART='systemctl --user restart muster.service' \
MUSTER_E2E_<PEER>_RESTART='launchctl kickstart -k user/$(id -u)/com.futurelastic.muster' \
MUSTER_E2E_<PEER>_URL=… MUSTER_E2E_<PEER>_TOKEN_FILE=… MUSTER_E2E_<PEER>_SSH=… \
go test -tags live -count=1 -v -timeout 60m ./e2e/live/
```

`MUSTER_E2E_DISRUPTIVE` takes two values:

- `1` — restart a machine only when every session on it belongs to this run.
  A machine that holds anyone else's session is skipped, with the count.
- `shared` — restart it anyway, and check those sessions afterwards (`D0`). Use
  it only where adoption is on (`FLEET_OPENCODE_ADOPT`, and a state directory):
  without adoption the **first restart ends other sessions' engines**. A machine
  is not restarted again once `D0`, or `D1` for a server runtime, has failed on
  it.

Either way a machine is not restarted while it holds another run's sessions.

### What a machine needs

- **A restart command**, `MUSTER_E2E_<ID>_RESTART`, that restarts the installed
  service through its service manager. It runs in a shell on that machine: here
  for the entry, over `ssh` for a peer. A command that signals processes by hand
  or addresses the terminal multiplexer is refused before anything runs.
- **A peer also needs** `_URL`, `_TOKEN_FILE` and `_SSH`, so the harness can
  prove the restart on the peer's own service.
- **The service manager reachable from that shell.** `systemctl --user` over
  `ssh` needs the user's manager running (`loginctl enable-linger`).
- **`ps`, and `/proc` or `lsof`**, to find a session's processes.

The restart is proved by the service reporting a later start time, not by the
command's exit status. A command that fails is run once more, to leave the
service up, and the case still fails. A service that comes back as another build
fails too: the run measured an update, not a restart.

### When a service stays down

No further restart is issued. The restart command and the ids of the run's open
sessions are printed to the terminal (never into the report). Start the service
with that command, or however the machine is normally started; the next run
sweeps the sessions that were left.

`MUSTER_E2E_RESTART_WAIT` (default `5m`) is how long one restart may take to
come back. `-timeout` must be at least 45m, more with a longer wait, and the
harness keeps the wait plus three minutes back for teardown. An interrupt
(Ctrl-C) does not stop a restart command halfway.

A runtime that only registers some time after its service is back announces the
gap a second time, which `D3` reports as a failure that says so.

## Prerequisites

The run is an operator's act, not the build's. Before a run, on the entry
machine:

- **A principal for the suite.** A token file the harness reads
  (`MUSTER_E2E_TOKEN_FILE`, default `~/.config/muster/agents/muster-e2e.token`).
- **Its grants.** The core four — `read`, `create`, `send`, `close` — must be
  present or the run stops at `P5`: nothing can be tested without them.
  - `relay` is needed to exercise any peer; without it every peer's cells are
    skipped with that reason.
  - `interrupt`, `model` and `effort` are needed for `L7`, `L6` and the switch
    cases in `full`; a missing one skips just that case.
  - `record`, `rename` and `label` are needed for `L4`, `L5a` and `L5b`.
  - The disruptive tier needs the core four, and `relay` for the peer round.
- **The peer's principals.** The entry reads each peer's `grantsToMe` and only
  trusts it when it is not `assumed`. An `assumed` peer is one the entry could
  not vouch for — not one that refused — so it skips nothing: the peer's calls
  decide, and a relayed call whose grant is refused skips with the service's own
  message. A peer that has listed the suite principal and is missing a core
  grant has the cells that need it skipped.
- **Same user as the service.** The scratch directories and the process probe
  read the service user's own processes; run it as that user.
- **`ssh` to each peer** for the checks that look at a remote machine's
  processes, working directory and files (`MUSTER_E2E_<ID>_SSH`). The identity
  must work non-interactively.
- **Both shipped runtimes on the entry**, each enabled with a usable
  credential, and a model named for each with a credential
  (`MUSTER_E2E_MODEL_<RUNTIME>` when the alias search cannot pick one).

## Environment

| Variable | Meaning | Default |
|---|---|---|
| `MUSTER_E2E_LIVE` | The gate. `1` runs; anything else exits 0 after printing one line | unset |
| `MUSTER_E2E_URL` | The entry machine's own service | required |
| `MUSTER_E2E_TOKEN_FILE` | The suite principal's token file | `~/.config/muster/agents/muster-e2e.token` |
| `MUSTER_E2E_REPORT_DIR` | Where the report is written | the user cache's `muster-e2e/<run id>` |
| `MUSTER_E2E_TIER` | `smoke`, `full` or `disruptive` | `smoke` |
| `MUSTER_E2E_DISRUPTIVE` | `1` or `shared`; required by the `disruptive` tier, ignored by the others | unset |
| `MUSTER_E2E_RESTART_WAIT` | How long a restart may take to come back (`disruptive`) | `5m` |
| `MUSTER_E2E_<ID>_RESTART` | The command that restarts that machine's service (`disruptive`) | unset |
| `MUSTER_E2E_EXPECT` | Comma-separated peer ids to require; empty means all | empty |
| `MUSTER_E2E_SWEEP_AGE` | Age at which a leftover session is swept | `90m` |
| `MUSTER_E2E_<ID>_CWD` | An existing, writable scratch base on that machine | the service user's cache |
| `MUSTER_E2E_<ID>_ADDR` | A non-loopback address on that machine for the `S6` listener to bind | unset |
| `MUSTER_E2E_<ID>_URL` | That machine's own service (so the harness can read its runtimes directly) | unset |
| `MUSTER_E2E_<ID>_TOKEN_FILE` | That machine's own token file | unset |
| `MUSTER_E2E_<ID>_SSH` | An ssh destination for that machine | unset |
| `MUSTER_E2E_<ID>_OS` | `linux` or `darwin` | asked for where possible |
| `MUSTER_E2E_MODEL_<RUNTIME>` | The model id to use for that runtime | the cheapest usable alias |
| `MUSTER_E2E_VERSION_<ID>_<RUNTIME>` | The runtime version, for a fixture filename | `unknown` |

A missing per-machine value degrades a check to a reasoned skip rather than a
failure. Two machine ids that normalise to the same key is a configuration
error and stops the run — their settings cannot be told apart.

## Running it

Smoke, with a live token on the entry machine:

```sh
MUSTER_E2E_LIVE=1 go test -tags live -count=1 -v -timeout 20m ./e2e/live/
```

`full` is the same command with `MUSTER_E2E_TIER=full` and `-timeout 90m`.
`disruptive` also needs its opt-in and `-timeout 60m`; see
[Opting in](#opting-in).

Both flags are load-bearing:

- **`-count=1`** disables the test cache. A cached `ok` would claim a live run
  that never happened. The harness refuses to run without it.
- **`-timeout`** must cover the whole suite, because it makes real calls with
  real waits. The harness reads it and reserves three minutes to clean up; too
  short a budget exits non-zero *before* contacting the service, naming the
  tier's minimum (15m for `smoke`, 75m for `full`). `full` needs the larger
  budget for the sandbox matrix, which adds a session per runtime per column on
  every machine.

Without `MUSTER_E2E_LIVE=1` the same command compiles and exits 0 after printing
one line, so a stray `-tags live` in a script is harmless.

## Reading the report

Two files are written under the report directory:

- **`report.json`** — the full record, in a machine- and credential-carrying
  shape. **It stays on the machine.** It is rewritten incomplete after every
  case and completed at the end, so a killed run still leaves what it learned.
- **`report.md`** — the same findings with machine ids reduced to `machine-a`,
  `machine-b`, and URLs, ssh destinations, home directories and scratch paths
  removed. **This is the file safe to attach to an issue.**

The exit status is non-zero iff any case `fail`ed or an `xfail` unexpectedly
passed (an `xpass`), or a fatal preflight check stopped the run. A run where no
cell reached a real pass prints its own failure rather than a green tick.

## Ledger

`e2e/live/ledger.json` records known failures so they do not have to fail the
run while they are understood and tracked. Each entry names a `case` (a
five-segment key, one `*` per segment), a `kind`, and either an `issue`
(`xfail`) or an `owner`, `since`, `until` and `reason` (`quarantine`):

- `xfail` — expects a failure: a failure is reported as `xfail #<issue>`, a
  pass as `xpass`.
- `quarantine` — a failure is reported as quarantined and does not fail the
  run; a pass is a normal pass; past its `until` (inclusive) it fails again as
  `quarantine expired`.

The first matching entry in file order wins. A malformed entry is a
configuration error, not a silent ignore.

## Fixtures

`FX1` (only in `full`) opens one session and exports what a runtime actually
produced: a `record` and a `turns` file per runtime and version, under
`<report>/fixtures/`. They go through the kit normaliser, which keeps a small
allow-list of fields and replaces everything else, then a guard that fails the
case if the output still carries the run's nonce, the scratch directory, the
home directory or the token. The result is meant to be a language-independent
comparison point ("these bytes, at this version"), not a transcript.

The version in the filename comes from
`MUSTER_E2E_VERSION_<ID>_<RUNTIME>`, else `unknown`; a runtime launched through
an interpreter reads `unknown` until the variable is set.

## Cost

Every cell opens one or more real sessions and sends real prompts, so a run
spends real tokens and creates real state. `full` exercises interrupt, model and
effort and is the expensive one. The suite closes what it opens and sweeps
sessions a previous run left behind, but it does not delete the runtime's own
per-directory records (trust, transcripts).
