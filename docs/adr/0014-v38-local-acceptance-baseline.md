# ADR-0014: V3.8 local acceptance baseline and /api/v2 reconciliation

- Status: Accepted for local implementation (not a production approval)
- Date: 2026-12-07
- Rules: RULE-00, RULE-01, RULE-06, RULE-08, RULE-09

## Problem

The V3.8 design package requires the M0–M9 local gates, an evidence root bound to
one immutable candidate, and 169 target `/api/v2` operations. The repository at
`19a4c15` exposes 216 documented `/api/v1` operations and has no `/api/v2`
router. M0 must record the real mapping instead of assuming compatibility.

## Evidence (real, reproducible)

- `tools/v38` harness; `acceptance/m0` audit and `acceptance/api` mapping in the
  task worktree; evidence root `.agents/v38/evidence` with `candidate-manifest.json`.
- M0 audit: 220 registered routes, 216 documented `/api/v1` operations, zero
  PATCH routes, OpenAPI document 3.0.3, no `/api/v2` router.
- Mapping: 169 targets → reuse 14, adapt 77, new 64, block 14; all 169 are M6
  in `qa/local-plan.json`.

## Decision

1. The V3.8 candidate is the task worktree `task/v38-local-complete` based on
   `19a4c15`; the design package is a read-only contract bound by
   `designSha256` (`MANIFEST.sha256`), never edited in place.
2. `/api/v2` is implemented as a versioned surface over the existing service
   layer, not a second business implementation. M0 mapping dispositions are
   recorded per operation in `acceptance/api/route-contract-map.csv`; `new`
   and `block` rows must be implemented or explicitly BLOCKED_LOCAL before M6
   can pass. No old `/api/v1` route is deleted.
3. Existing preserved work from the `task/enterprise-acceptance` branch that
   V3.8 requires (offline licence with control-plane-only expiry, the ADR-0005
   coordinator, and the retention enforcement) is integrated by targeted
   cherry-pick. The divergent branch is not merged wholesale; every picked
   commit is visible in the history for review and rollback.
4. M0 lab capability is a real read-only probe. Measured constraints are
   binding: ordinary containers have no NET_ADMIN; `unshare -n` needs
   SYS_ADMIN+NET_ADMIN; internal:true is required for isolation; the OrbStack
   unified bridge is reachable from the default network. These conditions are
   encoded in the lab manifest and must gate any DHCP start.
5. Historical V2.1.9-R1 146-case union: the original artifact is absent from the
   repository and every nested archive (M0 command log). It is recorded as
   BLOCKED_LOCAL and no case is invented. Independent local work continues.

## Compatibility and security impact

- `/api/v1` behavior is unchanged; the `/api/v2` contract is additive and must
  keep the draft CAS, idempotency, CSRF/MFA and no-store rules.
- No protected `ErrNoAuthority` gate, production default or licence key is
  weakened. Licence expiry stops control-plane writes only; DNS/DHCP/lease
  renewal and recovery keep serving.
- Any product source change requires a new candidate and re-runs all gates for
  that candidate; old evidence is archived, never edited.

## Test and rollback

- Harness self-tests: `python -m pytest tools/v38/tests` (negative-case runner
  semantics included).
- Candidate build and full Go suite are recorded in `.agents/v38/evidence`.
- Rollback: revert the task branch to `19a4c15`; licence/coordinator/retention
  picks are independent commits and can be reverted one by one.

## Round 2 update (2026-12-07)

- M0 is now **16/16 PASS_LOCAL** with real evidence: two independent product
  containers on separate internal HA networks, direct mgmt peer dial refused,
  proxy-only peer path connected, separate named volumes/node IDs, and a stale
  isolation-receipt negative control that refuses DHCP start.
- The 2229 legacy rows are PASS_LOCAL: real Go suite, 24 browser suites
  (TOTAL_FAILS=0) and 3 Playwright specs (4+8 tests) against the isolated
  candidate server; the one macOS-skipped Linux-only test was re-run in a real
  Linux container and passed.
- The official evidence checker now advances past all present results to the
  missing M1–M9 fixed cases, as expected.

## Open blockers

- V2.1.9-R1 146-case original missing (BLOCKED_LOCAL).
- `/api/v2` surface: 78 operations need implementation (new+block).
- M1–M9 are not yet executed.
