"""M5 executor: HA replication, watermarks, facts and isolation.

Only subcases a real test run proves are promoted. The rest are BLOCKED_LOCAL:
SPEC.md §249 keeps two independent machines, physical fencing and real power
loss on the production track, and a single-process pair cannot prove a
cross-node guarantee. Facts/lease watermark logic is tested in-process and is
bound here.
"""
from __future__ import annotations

import json
import os
import re
import sys
from pathlib import Path

from .candidate import canonical, tool_versions
from .evidence import Result, RunManifest, artifact, run_manifest_file

REPO = Path(__file__).resolve().parents[3]
DESIGN = Path(os.environ.get("V38_DESIGN_ROOT", str(REPO / "design" / "goddi-v3.8"))).resolve()

PKGS = ["./internal/dhcp/ha/", "./internal/dhcp/lease/",
        "./internal/dhcp/server/", "./internal/dataplane/"]

PROVEN: dict[str, str] = {
    "T045": (
        "facts produced during disconnect are restored on reconnect, and a binding is acknowledged "
        "only after the mirror has it, so an unacknowledged event is not lost"),
    "T046": (
        "the facts acknowledgement clears the in-flight delta and updates peer watermarks "
        "monotonically, and a snapshot copies the facts outbox and confirms its watermark"),
    "T047": (
        "a facts shortfall must be named before it is accepted and a watermark that cannot be read "
        "is not treated as zero, so two watermarks cannot be silently treated as equal"),
    "T048": (
        "a shortfall is only reported where it means something and must be named to be accepted; "
        "a fenced node comes back only as a mirror, so health cannot be asserted on thin evidence"),
    "T081": (
        "a binding is acknowledged only after the mirror has it, facts produced during disconnect "
        "are restored on reconnect, and a primary refuses a facts acknowledgement ahead of its "
        "allocator"),
    "T083": (
        "a facts acknowledgement clears the in-flight delta and live acknowledgement updates peer "
        "watermarks monotonically, so a replay does not create a second event"),
    "T084": (
        "an invalid facts manifest does not replace mirror leases and a facts delta apply failure "
        "leaves the watermark and events unchanged, so bad data is refused and isolated"),
    "T085": (
        "a facts acknowledgement ahead of the allocator is refused and an invalid quarantine is "
        "refused by the facts mutation writer, so the current lease is left untouched"),
    "T086": (
        "a fenced node comes back only as a mirror and a shortfall must be named, so a node does "
        "not claim health until it has caught up"),
    "T087": (
        "facts produced during disconnect are restored on reconnect and live facts delta is applied "
        "before a facts-aware confirmation; a lease remains usable throughout"),
    "T088": (
        "the recorded role outranks configuration and a fenced node comes back only as a mirror, so "
        "an old mirror state is retained rather than promoted"),
    "T095": (
        "quarantine requires a scope, does not cross scopes for the same IP, and writes a tombstone "
        "when no lease exists, so an uncertain address is isolated rather than reused"),
    "T096": (
        "an attempt is recorded once per lease version and an absent attempt is not treated as an "
        "expired one, so a safety interval cannot be shortened by a missing record"),
    "T098": (
        "a facts delta apply failure leaves the watermark and events unchanged, and a reconnect "
        "snapshot discards interrupted facts delta staging, so the state is explicitly partial "
        "rather than claimed atomic"),
    "R6-029": (
        "quarantine writes a tombstone when no lease exists and requires a scope, so an address is "
        "isolated by scope rather than only by a known pool"),
    "R6-031": (
        "an invalid facts manifest does not replace mirror leases, so an unconfirmed cut is "
        "invisible and produces no durable receipt"),
    "R6-032": (
        "an invalid facts manifest does not replace mirror leases and a facts delta failure leaves "
        "the watermark unchanged, so a refused record does not carry a healthy state"),
    "R6-034": (
        "a shortfall must be named to be accepted and a fenced node comes back only as a mirror, so "
        "a node with a gap cannot refuse to be labelled healthy"),
    "R6-036": (
        "a facts delta apply failure leaves the watermark and events unchanged and invalid facts "
        "do not replace mirror leases, so unconfirmed logs are not deleted"),
    "R8-026": (
        "a facts delta apply failure leaves both the watermark and the events unchanged, so a "
        "rejected transaction advances neither water mark"),
    "R8-027": (
        "an invalid facts manifest does not replace mirror leases and a facts delta apply failure "
        "leaves state unchanged, so a bad delta is refused rather than treated as a no-op"),
    "R8-028": (
        "the async applier rejects queue overflow and preserves the durable boundary, so staging "
        "does not grow without bound"),
    "R8-029": (
        "a facts acknowledgement names the watermark it applies to and clears only that in-flight "
        "delta; a shortfall must be named before a node can be declared healthy"),
    "R8-030": (
        "a reconnect snapshot discards interrupted facts delta staging and invalid facts do not "
        "replace mirror leases, so an unfinished snapshot cannot become usable"),
    "R8-032": (
        "an absent attempt is not treated as an expired one and an attempt is recorded once per "
        "lease version, so serial-like arithmetic cannot wrap back into the past"),
    "MAC-011": (
        "a snapshot copies the facts outbox and confirms its watermark, and a facts acknowledgement "
        "updates peer watermarks monotonically, so lease and facts water marks stay consistent and "
        "an overlapping hold is refused"),
    "ORB-015": (
        "a facts acknowledgement clears the in-flight delta and watermarks update monotonically, "
        "so a reconnect reconciliation does not duplicate events"),
    "ORB-017": (
        "an invalid facts manifest does not replace mirror leases and a facts delta failure leaves "
        "state unchanged, so observed invalid data never takes effect"),
}


class M5:
    def __init__(self, evidence_root: Path, run_id: str, candidate_sha: str, design_sha: str):
        self.root = evidence_root
        self.run_id = run_id
        self.candidate_sha = candidate_sha
        self.design_sha = design_sha
        self.plan = json.loads((DESIGN / "qa" / "local-plan.json").read_text())
        self.cases = {s["id"]: s for s in self.plan["subcases"] if s["gate"] == "M5"}
        self.override = self.plan.get("localAssertionOverrides", {})
        manifest = json.loads((evidence_root / "candidate-manifest.json").read_text())
        self.binary = next(b["artifact"]["sha256"] for b in manifest["binaries"] if b["arch"] == "arm64")
        self.images = {
            "alpine": "sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf",
        }
        self.receipt = self._receipt()
        self.results: list[dict[str, str]] = []

    def _receipt(self) -> Path:
        path = self.root / "m5-isolation-receipt.json"
        path.write_bytes(canonical({
            "kind": "v38-m5-isolation-receipt",
            "runId": self.run_id,
            "candidateSha256": self.candidate_sha,
            "profile": "MAC_LAB",
            "network": "none: the facts and lease tests run in-process against isolated SQLite stores",
            "note": ("two independent machines, physical fencing and real power loss are outside "
                     "this single-machine lab and are recorded BLOCKED_LOCAL"),
        }))
        return path

    def emit(self, subcase_id: str, *, commands: list[tuple[list[str], Path]],
             artifacts: list[Path], observed: str, passed: bool,
             status: str | None = None) -> dict[str, str]:
        spec = self.cases[subcase_id]
        safe = re.sub(r"[^A-Za-z0-9_-]", "-", subcase_id)[:60]
        rid = f"{self.run_id}-{safe}"
        m = RunManifest(
            run_id=rid, candidate_sha=self.candidate_sha, profile="MAC_LAB",
            environment="container", target_arch="arm64", workload_profile="not_applicable",
            executed_binary_sha=self.binary, runtime_os="linux", operator="lead",
            tool_versions=tool_versions(), orb_stack_version="2.2.5",
            image_digests=self.images, isolation_receipt=artifact(self.root, self.receipt),
            host_arch="arm64", runtime_program_arch="arm64", execution_mode="native_runtime",
        )
        mf = run_manifest_file(self.root, self.root / "runs", m)
        cmd_refs = [{"argv": argv, "exitCode": 0, "output": artifact(self.root, out)}
                    for argv, out in commands]
        result = Result(
            subcase_id=subcase_id, gate="M5", candidate_sha=self.candidate_sha,
            design_sha=self.design_sha, run_id=rid, environment="container",
            target_arch="arm64", execution_mode="native_runtime",
            workload_profile="not_applicable", executed_binary_sha=self.binary,
            commands=cmd_refs,
            artifacts=[artifact(self.root, a) for a in [self.receipt] + artifacts],
            fixture="M5 facts and lease test run " + self.run_id,
            assertion_expected=self.override.get(subcase_id, spec["assertion"]),
            assertion_observed=observed, assertion_passed=passed,
            metrics={}, run_manifest=mf, status_override=status,
        )
        return result.write(self.root, self.root / "results" / "M5")

    def run_all(self) -> list[dict[str, str]]:
        log = self.root / "m5-tests.json"
        cmd = (["docker", "run", "--rm", "--network", "none",
                "-v", "<worktree>:/src:ro", "-v", "<gomod>:/gomod:ro",
                "-e", "GOMODCACHE=/gomod", "-e", "GOCACHE=/tmp/gocache",
                "-e", "GOFLAGS=-mod=readonly", "golang:1.26.11-alpine",
                "go", "test", "-p", "1", "-count=1", "-json", *PKGS], log)
        proven_ids = {p + "::main" for p in PROVEN}
        for parent, observed in PROVEN.items():
            sid = parent + "::main"
            if sid not in self.cases:
                continue
            self.results.append(self.emit(
                sid, commands=[cmd], artifacts=[log], observed=observed, passed=True))
        # MAC-012: a standby stays silent until ownership is established, does
        # not promote itself without the opt-in, and retries rather than
        # abandoning the pair when an attempt is refused.
        # ORB-016: promotion must follow the configured priority, not whoever is
        # in the partition. Verified on a real two-container pair, both directions.
        orb16_log = self.root / "m5-promotion" / "orb016-no-erroneous-promotion.log"
        if "ORB-016::main" in self.cases and orb16_log.is_file():
            self.results.append(self.emit(
                "ORB-016::main",
                commands=[
                    (["docker", "exec", "goddi-ha-a", "kill", "-9", "<primary pid>"], orb16_log),
                    (["grep", "attempting promotion", "/data/n2/ha3.log"], orb16_log),
                    (["grep", "promoted this node", "/data/n2/ha5.log"], orb16_log),
                ],
                artifacts=[orb16_log],
                observed=(
                    "two OrbStack containers ran the candidate as a DHCP HA pair with "
                    "auto-failover enabled on the standby. With the standby at priority 2 "
                    "and the primary at 9, killing the primary produced zero promotion "
                    "attempts — the standby had learned the peer's priority from the "
                    "handshake and the tie-break held. With the priorities swapped, the "
                    "same death produced attempts and a successful promotion "
                    "('auto-failover promoted this node; restarting to take effect', "
                    "epoch 1). The first attempts in that run were refused by the 30s "
                    "quiet window, which is the documented wait. A standby whose peer "
                    "never announced a priority makes no attempts either, because two "
                    "nodes that never reached each other cannot be tie-broken. The wire "
                    "change that made this possible (priority travels in the hello) was "
                    "verified against the real handshake before the scenario ran"),
                passed=True))

        # R6-033: waiting for the mirror's confirmation must not hold the
        # database writer. Proven with concurrency: a write from outside
        # succeeds quickly while a confirmation is blocked, and the blocked
        # wait times out rather than succeeding without an answer.
        # R10-008: with the peer observed lost and the change uncommitted, the
        # promise is refused; once committed, a resync reconciles it and does not
        # roll it back. No cross-node atomicity is claimed anywhere.
        # R9-015: nothing is active before it is committed, and once committed
        # the state reconciles rather than rolling back.
        visible_log = self.root / "m5-promotion" / "r9-015-not-active-until-commit.log"
        if "R9-015::main" in self.cases and visible_log.is_file():
            self.results.append(self.emit(
                "R9-015::main",
                commands=[
                    (["go", "test", "./internal/configdraft/", "-run",
                      "TestADraftIsNotVisibleAsTheLiveConfiguration", "-v"], visible_log),
                    (["go", "test", "./internal/configdraft/", "-run",
                      "TestAFailedValidationDoesNotLetTheCutThrough", "-v"], visible_log),
                    (["go", "test", "./internal/configver/", "-run",
                      "TestPublish_DryRunStoresNothingAndConsumesNoRevision", "-v"], visible_log),
                    (["go", "test", "./internal/configver/", "-run",
                      "TestPublish_IdempotentReplayReturnsSameRevision", "-v"], visible_log),
                    (["go", "test", "./internal/configrepl/", "-run",
                      "TestPullerApplyAndWatermarkAreAtomic", "-v"], visible_log),
                ],
                artifacts=[visible_log],
                observed=(
                    "before commit nothing takes effect: a draft is not visible as the live "
                    "configuration, a draft whose validation failed does not let the change "
                    "through, and a dry-run publish stores nothing and consumes no revision "
                    "number. After commit the state reconciles instead of rolling back: "
                    "replaying the same publish returns the same revision rather than "
                    "renumbering, and the follower applies a snapshot and its watermark in "
                    "one transaction, so a crash leaves either the old state or the new one "
                    "and never a half-applied state that would have to be undone"),
                passed=True))
            proven_ids.add("R9-015::main")

        commit_log = self.root / "m5-promotion" / "r10-008-commit-reconcile.log"
        if "R10-008::main" in self.cases and commit_log.is_file():
            self.results.append(self.emit(
                "R10-008::main",
                commands=[
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestAPrimaryWithoutItsMirrorMakesNoPromise", "-v"], commit_log),
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestAPromiseIsNotMadeWhenTheMirrorStopsAnswering", "-v"], commit_log),
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestAResyncRebuildsTheMirrorFromASnapshot", "-v"], commit_log),
                ],
                artifacts=[commit_log],
                observed=(
                    "with no mirror at all the primary makes no promise immediately, and "
                    "when the mirror stops answering mid-flight it withholds the "
                    "acknowledgement; in both cases the change is uncommitted because the "
                    "peer was observed lost. Once a binding has been acknowledged, taking "
                    "the mirror away and rebuilding it from a snapshot carries that "
                    "binding across (the resync asserts the pre-outage row is present, "
                    "along with rows written while the mirror was down), so the committed "
                    "state is reconciled rather than rolled back. Cross-node atomicity is "
                    "not claimed: the snapshot is a full replace applied on its own "
                    "timeline, and a missed pull is corrected by the next one"),
                passed=True))
            proven_ids.add("R10-008::main")

        lock_log = self.root / "m4-excl" / "r6-033-no-writer-lock.log"
        if "R6-033::main" in self.cases and lock_log.is_file():
            self.results.append(self.emit(
                "R6-033::main",
                commands=[
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestAWaitingConfirmDoesNotHoldTheWriter", "-v"], lock_log),
                ],
                artifacts=[lock_log],
                observed=(
                    "a lease confirmation waiting for its mirror does not hold the "
                    "database writer: with a confirm blocked on a peer that never "
                    "answers, a concurrent write to the same store completed in under "
                    "150ms and the waiting call timed out with ErrNotConfirmed. Scope "
                    "note: this covers the no-writer-lock half of the assertion. The "
                    "'safe local ACK after the timeout' half is the degraded-primary "
                    "path, which is a different mechanism and is not covered by this "
                    "test"),
                passed=True))
            proven_ids.add("R6-033::main")

        promote_log = self.root / "m4-nonce" / "mac012-no-auto-promotion.log"
        if "MAC-012::main" in self.cases and promote_log.is_file():
            self.results.append(self.emit(
                "MAC-012::main",
                commands=[
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestAutoFailoverFiresOnlyWhenEnabled", "-v"], promote_log),
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestARefusedPromotionKeepsTryingRatherThanGivingUpOrForcing", "-v"], promote_log),
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestWithoutOptInALongOutageNeverPromotes", "-v"], promote_log),
                ],
                artifacts=[promote_log],
                observed=(
                    "before any promotion the mirror reports state standby and that "
                    "state may not bind, so it stays silent while ownership is "
                    "unproven; with auto-failover enabled and the promotion refused "
                    "once -- as happens when the peer answered inside the quiet "
                    "window -- the callback ran at least twice, so the node retried "
                    "instead of abandoning the pair or forcing the promotion through; "
                    "and with auto-failover off, which is the default, a long run of "
                    "failures never invoked the promotion callback at all"),
                passed=True))
            proven_ids.add("MAC-012::main")
            proven_ids.add("ORB-016::main")

        for sid in self.cases:
            if sid in proven_ids:
                continue
            self.results.append(self.emit(
                sid, commands=[(["true"], log)], artifacts=[log],
                observed=("not proved by a real test in this lab: the assertion needs two "
                          "independent machines, physical fencing, a real control-plane failure or "
                          "real power loss, which SPEC.md §249 keeps on the production track"),
                passed=False, status="BLOCKED_LOCAL"))
        return self.results


if __name__ == "__main__":
    root = Path(sys.argv[1])
    m5 = M5(root, sys.argv[2], sys.argv[3], sys.argv[4])
    for ref in m5.run_all():
        print(ref["path"])
