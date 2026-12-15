# ADR: the default package cache is a private, opt-in key of `createPolicy` that confines nothing

**Issue:** #499 (follows #432, #448, #438; split out of #436)
**Status:** decided. The owner ruled the direction on 2026-11-21: a per-machine default seed,
`private` mode only, no seed configured means no change, a create that names its own (or none) wins,
the configuration lever is #438's, and the effective default is reported. The shape below is what
the ruling left open.

## Context

Every isolated opencode session has its own home, so each downloads and unpacks its own language caches
and toolchains. A seed (#432) removes that, but only for a caller that names one. Making it a default
changes an isolation property between sandboxed sessions, which is why the owner ruled on it.

## Decision

1. **A third key on a `createPolicy` rule, `packageCache`**, beside `access` and `sandbox`: the lever
   #438 added, with the same scope, the same first-match-per-key reading and the same dead-key refusal at
   start. It is `{seed, managers, allowFullCopy}`. It has **no `mode`**: the ruling is "private only", and
   a key that cannot be spelt cannot be misconfigured. The file's decoder refuses unknown keys, so a
   `mode: "shared"` is refused at load with the key named.
2. **It is given to a create that already has a sandbox, and never makes one.** A package cache is a grant
   to a sandboxed session (the field lives on `SandboxSpec`), and the alternative, making a create
   sandboxed because a seed exists, removes access from sessions that ran unconfined. That is the
   `sandbox` key's decision. The cost is that an operator who wants every create covered writes both keys,
   which `muster doctor` says when only the cache is there. The default is applied after the sandbox policy,
   so a profile the machine gave counts as the create's own.
3. **"Explicitly no seed" is `sandbox.noPackageCache` and `posture.packageCache.none`.** A missing
   `packageCache` cannot mean "none" because it is exactly what a default is given to, and a mode value
   `none` would put a non-mode into every place that switches on the mode. A posture is exclusive with
   `sandbox` (#344), so it needs its own spelling; it grants nothing and confines nothing, and it is carried
   on the lowered mapping because a posture that does not confine leaves no sandbox to carry it, and the
   machine's sandbox policy may still give one afterwards.
4. **Never a refusal for lacking the default.** A runtime that cannot start from a private copy serving the
   managers does not get it applied, like a `default` sandbox it cannot enforce. A seed that is unusable is
   the driver's refusal, as for an explicit one, and the doctor row catches it before a create does.
5. **The operator's seed is not held to a `required` profile's paths.** It is the operator's own choice, the
   session sees only its private copy under its own directory, and refusing every create because the seed is
   outside the granted paths would be the policy contradicting itself.
6. **It is reported where the sandbox policy is:** `packageCachePolicy` on each runtime row of
   `GET /v1/runtimes` (rules in the order tried, with `enforceable`), and a `packagecache.policy` row in
   `muster doctor` (`fail`: a seed that is not a directory or lacks a manager's directory; `warn`: a reached
   runtime cannot start from it).

## Consequences

- No configuration, no change: every existing machine behaves as before.
- The trust is the one #432 documents: whatever refreshes the seed must not be a session.
- A resumed session keeps the copy it has: the default is applied at the create and recorded in the
  session's own sandbox, so a restart does not re-decide it.
