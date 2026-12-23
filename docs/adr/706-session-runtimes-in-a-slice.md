# 706: session runtimes start in a slice of their own

## Context

A runtime started by the service is in the service's control group. A build or a
test run inside a session then competes with the service for the CPU, and a weight
put on the service's unit is shared with every session.

## Decision

On Linux every runtime is started with `systemd-run --user --scope` into one slice,
`muster_sessions.slice`, at CPU and IO weight 20. The command execs in place, so
supervision, adoption and process-group stops do not change. Where it cannot be
done the runtime starts as before.

- **No dash in the name.** systemd reads a dash as nesting. Measured on one pinned
  core: a slice at weight 20 nested under another slice split the core about evenly
  with a sibling at 100, while a dash-free slice at 20 got about a fifth.
- **Control clients, delivery modules and short probes stay with the service.**
  They carry every state read; slowing them would slow what this protects.
- **Memory kills are counted in the slice.** A scope's `memory.events` cannot be
  read once the kill has emptied it. The slice's count includes its scopes' and
  outlives them. It is therefore coarser: a kill of anything in the slice counts.
- **Scopes get `OOMPolicy=continue`.** The default ends the whole scope, so one
  tool killed for memory would end its runtime, or the multiplexer server.
- **Limits are reported, not copied.** A memory limit on the service's unit no
  longer covers the runtimes; `doctor` says so instead of moving it, which would
  guess at what the operator meant.

## Alternatives rejected

- Start a process and then move it over the bus: children forked in between stay
  behind, and so does memory already charged.
- `Delegate=` with sub-groups: the runtimes would still sit inside the service's
  weight.
- An explicit multiplexer `start-server`: with no session it exits at once unless a
  server option is changed.
- Keeping a dashed name and also weighting the parent slice: two unit files and a
  special case, for the same effect.

## Consequences

Runtimes already running at an upgrade are not moved. Stopping the slice ends every
session in it, so nothing the service ships does that. `IOWeight` has an effect only
where the `io` controller is delegated to the user manager.
