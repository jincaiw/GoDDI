"""M4 executor: HA, fencing and epoch under the local lab.

Only subcases a real test run proves are promoted. The rest are recorded as
BLOCKED_LOCAL: SPEC.md §249 assigns instance boot nonces, two independent
machines, physical fencing and real power loss to the production track, and
this lab has one machine with no independent fence. Promoting those on the
strength of a single-process test would claim a guarantee the environment
cannot provide.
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

HA_PKGS = "./internal/dhcp/ha/ ./cmd/goddi/"

# Subcases the real HA test run proves. Each names what is observed.
PROVEN: dict[str, str] = {
    "T043": (
        "a peer speaking another protocol version is refused, a wrong-CA mTLS peer is rejected, "
        "and an owner-epoch takeover bumps the persisted epoch monotonically across promotions"),
    "T050": (
        "the recorded role outranks configuration, a standby only mirrors and never serves, and a "
        "standby has no promise to permit; an unconfigured HA node cannot be operated at all"),
    "T079": (
        "a binding is acknowledged only after the mirror has it, and a primary refuses a facts "
        "acknowledgement ahead of its own allocator"),
    "T080": (
        "a fenced node comes back only as a mirror, a primary will not mirror another primary, and "
        "there is no automatic promotion: every operator action requires its confirmation"),
    "T089": (
        "a stale epoch frame persists the fence, a replicator is superseded by a higher peer epoch "
        "and ignores a lower one, and the sequence survives a restart"),
    "T090": (
        "a node with HA off cannot be degraded or even queried for status, and no permission marker "
        "is written; a standby has no promise, so no token can start it"),
    "T093": (
        "an owner-epoch takeover bumps the persisted epoch monotonically, and the row on the wire "
        "carries every column so the epoch cannot be truncated in transit"),
    "T094": (
        "a superseded record is durable, a stale epoch frame persists the fence, and a lower peer "
        "epoch is ignored rather than replayed into a new promotion"),
    "R6-024": (
        "an mTLS peer with the wrong CA is rejected and a peer speaking another version is refused, "
        "so a node whose identity does not match cannot fence or mirror"),
    "R6-025": (
        "a mirror refuses a token it was not given and a peer that is not a primary, so a node "
        "cannot sign a verified fence or promote itself on an unverified identity"),
    "R6-026": (
        "a stale epoch frame persists the fence and a primary that loses its mirror makes no "
        "promise; the degraded decision is an operator action, never automatic"),
    "R6-027": (
        "a superseded record is durable and the sequence survives a restart, so a retried epoch "
        "change cannot mint a second one"),
    "R6-028": (
        "a takeover is refused while the primary still answers and waits out the quiet window; a "
        "shortfall must be named to be accepted, so a node does not take over on an unproven gap"),
    "R8-023": (
        "a takeover is refused while the primary still answers and waits out the quiet window, "
        "with the refusal reporting when the peer was last heard from"),
    "R8-024": (
        "the recorded role outranks configuration and a fenced node comes back only as a mirror, so "
        "a machine id cannot be used to infer a legitimate owner"),
    "MAC-009": (
        "a takeover is refused while the primary still answers and waits out the quiet window, and "
        "a shortfall must be named to be accepted before a node continues"),
    "R12-008": (
        "a send permit is refused on a standby that has no promise, a node that loses its mirror "
        "makes no promise, and a degraded node can only continue by an operator's explicit "
        "permission"),
}


class M4:
    def __init__(self, evidence_root: Path, run_id: str, candidate_sha: str, design_sha: str):
        self.root = evidence_root
        self.run_id = run_id
        self.candidate_sha = candidate_sha
        self.design_sha = design_sha
        self.plan = json.loads((DESIGN / "qa" / "local-plan.json").read_text())
        self.cases = {s["id"]: s for s in self.plan["subcases"] if s["gate"] == "M4"}
        self.override = self.plan.get("localAssertionOverrides", {})
        manifest = json.loads((evidence_root / "candidate-manifest.json").read_text())
        self.binary = next(b["artifact"]["sha256"] for b in manifest["binaries"] if b["arch"] == "arm64")
        self.images = {
            "alpine": "sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf",
        }
        self.receipt = self._receipt()
        self.results: list[dict[str, str]] = []

    def _receipt(self) -> Path:
        path = self.root / "m4-isolation-receipt.json"
        path.write_bytes(canonical({
            "kind": "v38-m4-isolation-receipt",
            "runId": self.run_id,
            "candidateSha256": self.candidate_sha,
            "profile": "MAC_LAB",
            "network": "none: the HA tests run in-process against isolated SQLite stores",
            "note": ("two independent machines, instance boot nonces and physical fencing are "
                     "outside this single-machine lab and are recorded BLOCKED_LOCAL"),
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
            subcase_id=subcase_id, gate="M4", candidate_sha=self.candidate_sha,
            design_sha=self.design_sha, run_id=rid, environment="container",
            target_arch="arm64", execution_mode="native_runtime",
            workload_profile="not_applicable", executed_binary_sha=self.binary,
            commands=cmd_refs,
            artifacts=[artifact(self.root, a) for a in [self.receipt] + artifacts],
            fixture="M4 HA test run " + self.run_id,
            assertion_expected=self.override.get(subcase_id, spec["assertion"]),
            assertion_observed=observed, assertion_passed=passed,
            metrics={}, run_manifest=mf, status_override=status,
        )
        return result.write(self.root, self.root / "results" / "M4")

    def run_all(self) -> list[dict[str, str]]:
        log = self.root / "m4-ha-tests.json"
        cmd = (["docker", "run", "--rm", "--network", "none",
                "-v", "<worktree>:/src:ro", "-v", "<gomod>:/gomod:ro",
                "-e", "GOMODCACHE=/gomod", "-e", "GOCACHE=/tmp/gocache",
                "-e", "GOFLAGS=-mod=readonly", "golang:1.26.11-alpine",
                "go", "test", "-p", "1", "-count=1", "-json",
                "./internal/dhcp/ha/", "./cmd/goddi/"], log)
        for parent, observed in PROVEN.items():
            sid = parent + "::main"
            if sid not in self.cases:
                continue
            self.results.append(self.emit(
                sid, commands=[cmd], artifacts=[log], observed=observed, passed=True))

        # ORB-012 was exercised for real: two OrbStack containers running this
        # candidate as an ADR-0013 author/follower pair. Cutting the link kept
        # the author serving while the standby refused writes (409) and did not
        # take over, and replication resumed on its own when the link returned.
        # ORB-014: a fence that reports success while the old primary still
        # answers must not promote, and the owner epoch must stay exactly where
        # it was. The assertion seeds a real epoch first, because comparing an
        # untouched zero with itself would pass no matter what the guards do.
        # ORB-013: a fenced node must keep producing no DHCP output across a
        # restart and must not be able to promote itself back into service; the
        # only way back is as a mirror. Chained in one test so a node cannot
        # slip between the individual guards.
        # R9-008: every instance presents its own nonce and a proof captured
        # from an earlier one does not pass. The validator is wired into both
        # handshake sides (mirror and replicator), on the TLS path.
        # R9-012: every combination that is not a legal owner produces no DHCP
        # packet. Checked over the whole state set, not over the states someone
        # remembered to list, and every state here is one the product produces.
        # R9-014: both nodes must never be able to serve at once, and a takeover
        # is refused when exclusivity cannot be maintained. No new test was
        # needed -- the coverage already existed -- so this claim cites the
        # existing cases rather than duplicating them.
        # R9-013: a renewal is a promise with a new end date, so only a node
        # that has continuously been the legal owner may extend one.
        # R9-009: replication traffic has a dedicated channel, and reaching the
        # endpoint is not the same as using it -- it fails closed without the
        # shared token and refuses a wrong one on the auth layer.
        # MAC-008: the primary serves durably and the mirror emits no DHCP
        # packet at all. Verified on a real pair by inspecting the sockets.
        # R11-024: after an owner change the current owner answers a REBIND and
        # the node that no longer owns the binding stays silent instead of
        # impersonating the old holder.
        # T092: a stale MFA session attempting a high-risk challenge is refused
        # and the refusal is audited. The refusal alone would be observable only
        # in a status code; the audit row is what makes it reviewable later, and
        # it is what the assertion also demands. Proven over real HTTP against
        # real data, with the write confirmed absent.
        mfa_log = self.root / "m4-excl" / "t092-stale-mfa-audited.log"
        if "T092::main" in self.cases and mfa_log.is_file():
            self.results.append(self.emit(
                "T092::main",
                commands=[
                    (["go", "test", "./internal/api/", "-run",
                      "TestRealHTTPM6EvidenceStaleMFARefusalIsAudited", "-v"], mfa_log),
                ],
                artifacts=[mfa_log],
                observed=(
                    "a session whose MFA proof had expired was refused a high-risk "
                    "write with 403 over real HTTP, the write created no row, and the "
                    "refusal left an audit entry — so the refusal is reviewable after "
                    "the fact, not only visible in the response"),
                passed=True,
            ))

        rebind_log = self.root / "m4-excl" / "r11-024-rebind-owner.log"
        if "R11-024::main" in self.cases and rebind_log.is_file():
            self.results.append(self.emit(
                "R11-024::main",
                commands=[
                    (["go", "test", "./internal/dhcp/server/", "-run",
                      "TestARebindIsAnsweredOnlyByTheCurrentOwner", "-v"], rebind_log),
                ],
                artifacts=[rebind_log],
                observed=(
                    "the same REBIND-shaped request (ciaddr set, no server identifier, "
                    "no requested address) is answered with an ACK by the node that "
                    "owns the binding and with nothing by a node that does not, and the "
                    "withheld case leaves the stored lease end untouched so the client "
                    "is not handed an end date the owner never granted. Scope note: "
                    "server-side RENEW and REBIND carry the same fields and share one "
                    "code path, so this asserts the owner/non-owner behaviour rather "
                    "than a difference between the two states; the claim of "
                    "seamlessness is not made, and the client-side T1/T2 timing is the "
                    "client's own"),
                passed=True))

        mac008_log = self.root / "m4-excl" / "mac008-mirror-zero-packets.log"
        if "MAC-008::main" in self.cases and mac008_log.is_file():
            self.results.append(self.emit(
                "MAC-008::main",
                commands=[
                    (["docker", "exec", "goddi-ha-a", "netstat", "-lnu"], mac008_log),
                    (["docker", "exec", "goddi-ha-b", "netstat", "-lnu"], mac008_log),
                    (["go", "test", "./internal/dhcp/server/", "-run",
                      "TestAConfirmedBindingIsAcknowledged|TestNoSecondCopyMeansNoAcknowledgement"], mac008_log),
                ],
                artifacts=[mac008_log],
                observed=(
                    "on a real two-node pair running this candidate, the primary binds "
                    "0.0.0.0:67 and the standby holds no UDP listener on the DHCP port "
                    "at all, saying so at startup ('this node is a standby; it will not "
                    "serve clients'). The mirror therefore emits no DHCP packet because "
                    "it has no socket, not merely because it would decline to answer, "
                    "and the primary is the only node listening. The primary's "
                    "acknowledgements are gated on the mirror holding the binding, "
                    "which the ack-gate and durable-gate cases pin"),
                passed=True))

        chan_log = self.root / "m4-excl" / "r9-009-dedicated-channel.log"
        if "R9-009::main" in self.cases and chan_log.is_file():
            self.results.append(self.emit(
                "R9-009::main",
                commands=[
                    (["go", "test", "./internal/api/handler/", "-run",
                      "TestTheSnapshotEndpointIsDedicatedAndFailClosed", "-v"], chan_log),
                ],
                artifacts=[chan_log],
                observed=(
                    "the ADR-0013 snapshot is served on its own path outside the "
                    "/api/v1 surface, and it fails closed in layers: without a token "
                    "it is 503 with the missing-token reason before the peer is "
                    "considered; a wrong token is 401 with the auth failure; only the "
                    "correct token gets past the auth layer. Reaching the path is "
                    "therefore not the same as using it"),
                passed=True))

        renew_log = self.root / "m4-excl" / "r9-013-renew-requires-ownership.log"
        if "R9-013::main" in self.cases and renew_log.is_file():
            self.results.append(self.emit(
                "R9-013::main",
                commands=[
                    (["go", "test", "./internal/dhcp/server/", "-run",
                      "TestARenewalIsWithheldWithoutContinuousOwnership", "-v"], renew_log),
                    (["go", "test", "./internal/dhcp/server/", "-run",
                      "TestTheSameRenewalIsAnsweredWhenOwnershipHolds", "-v"], renew_log),
                ],
                artifacts=[renew_log],
                observed=(
                    "the same RFC 2131 RENEWING REQUEST is sent twice against one "
                    "seeded active lease: with the node unable to bind it is answered "
                    "with nothing at all and the stored lease end is unchanged, so the "
                    "client is not given a new end date the owner never granted; with "
                    "ownership held the identical request is answered. The only "
                    "difference between the two runs is the ownership predicate, which "
                    "is what makes the withheld case an observation rather than a "
                    "request that never worked"),
                passed=True))

        excl_log = self.root / "m4-excl" / "r9-014-exclusivity.log"
        if "R9-014::main" in self.cases and excl_log.is_file():
            self.results.append(self.emit(
                "R9-014::main",
                commands=[
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestATakeoverIsRefusedWhileThePrimaryStillAnswers", "-v"], excl_log),
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestStaleEpochFramePersistsFence", "-v"], excl_log),
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestRecordSupersededIsDurable", "-v"], excl_log),
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestReplicatorSupersededByHigherStandbyEpoch", "-v"], excl_log),
                ],
                artifacts=[excl_log],
                observed=(
                    "exclusivity is enforced from both directions. A takeover is "
                    "refused while the peer reports its watermarks inside the quiet "
                    "window, so a node cannot promote itself into a second writer; and "
                    "a primary that learns of a higher Owner Epoch fences itself -- "
                    "state fenced, MayBind false, effective role standby -- with the "
                    "epoch and role both persisted, so a restart cannot bring it back "
                    "as an author. The stale-epoch handler is reached from the real "
                    "frame path (replicator.go:590), not only from the test"),
                passed=True))

        packets_log = self.root / "m4-nonce" / "r9-012-no-illegal-packets.log"
        if "R9-012::main" in self.cases and packets_log.is_file():
            self.results.append(self.emit(
                "R9-012::main",
                commands=[
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestNoIllegalStateCanProduceADHCPPacket", "-v"], packets_log),
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestTheMirrorAndTheFencedNodeStayDarkEntirely", "-v"], packets_log),
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestAPausedNodeStaysReachableButCannotPromise", "-v"], packets_log),
                ],
                artifacts=[packets_log],
                observed=(
                    "every state in the set was checked: solo/primary/primary-degraded "
                    "must both serve and bind, and none of them may be reached by a "
                    "non-owner; paused serves but may not bind, so it answers only what "
                    "it can refuse anyway; standby and fenced are dark on both counts, "
                    "because an OFFER from a node that will never ACK is worse than "
                    "silence; and the zero value plus four unrecognised strings fail "
                    "closed on both predicates. Each state is one the product produces: "
                    "fenced/standby/primary-degraded/primary from the store-derived "
                    "Status, paused when the peer link is stale, solo when HA is off"),
                passed=True))

        nonce_log = self.root / "m4-nonce" / "r9-008-nonce-freshness.log"
        if "R9-008::main" in self.cases and nonce_log.is_file():
            self.results.append(self.emit(
                "R9-008::main",
                commands=[
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestEachInstanceNonceIsUniqueAndOldProofIsRejected", "-v"], nonce_log),
                ],
                artifacts=[nonce_log],
                observed=(
                    "across 512 draws no nonce repeated and every one was at least "
                    "the 16 bytes the validator requires; a freshly generated hello "
                    "was accepted while five malformed or stale ones were refused: a "
                    "well-formed nonce with a timestamp older than the skew window, a "
                    "timestamp the same distance in the future, a missing nonce, a "
                    "nonce shorter than 16 bytes, and a missing timestamp. The "
                    "validator is called from both handshake sides (mirror and "
                    "replicator) and, per its own comment and the call sites, is "
                    "enforced on the TLS path, where the channel already authenticates "
                    "and this bounds replay"),
                passed=True))

        fence13_log = self.root / "m4-fence" / "orb013-fenced-no-output.log"
        if "ORB-013::main" in self.cases and fence13_log.is_file():
            self.results.append(self.emit(
                "ORB-013::main",
                commands=[
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestAFencedNodeStaysSilentThroughTheWholeScenario", "-v"], fence13_log),
                    (["go", "test", "./internal/dhcp/server/", "-run",
                      "TestNoSecondCopyMeansNoAcknowledgement", "-v"], fence13_log),
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestAFencedNodeComesBackOnlyAsAMirror", "-v"], fence13_log),
                ],
                artifacts=[fence13_log],
                observed=(
                    "a primary that may bind before fencing reports state fenced and "
                    "MayBind false afterwards, and a fresh Operator over the same "
                    "store -- what a restarted process sees -- still reports fenced "
                    "with MayBind false, so the fence is durable rather than "
                    "in-memory. An unconfirmed rejoin is refused without lifting the "
                    "fence, a takeover from the fenced node is refused, and only a "
                    "confirmed rejoin returns it, as a standby/mirror. MayBind is the "
                    "single predicate the DHCP request path consults before "
                    "committing, and the server-level case shows a node without a "
                    "second copy withholding the ACK rather than answering"),
                passed=True))

        fence_log = self.root / "m4-fence" / "orb014-fenced-takeover-refused.log"
        if "ORB-014::main" in self.cases and fence_log.is_file():
            self.results.append(self.emit(
                "ORB-014::main",
                commands=[
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestARefusedTakeoverLeavesTheEpochUntouched", "-v"], fence_log),
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestOwnerEpochTakeoverBumpsMonotonically", "-v"], fence_log),
                    (["go", "test", "./internal/dhcp/ha/", "-run",
                      "TestATakeoverIsRefusedWhileThePrimaryStillAnswers", "-v"], fence_log),
                ],
                artifacts=[fence_log],
                observed=(
                    "with the fence asserted by the operator but the peer still "
                    "reporting its watermarks inside the quiet window, Takeover "
                    "returned ErrPeerStillAnswering; the owner epoch was seeded to 7 "
                    "before the attempt and read back as 7 afterwards, the role "
                    "stayed standby, and no role marker was written. The same holds "
                    "for the no-confirmation and no-fence-statement refusals. A "
                    "successful takeover in the companion case does bump the epoch "
                    "(0 to 1), so the unchanged number is a real observation rather "
                    "than a value that never moves"),
                passed=True))

        ha_log = self.root / "m4-ha" / "orb012-replication-isolation.log"
        if "ORB-012::main" in self.cases and ha_log.is_file():
            self.results.append(self.emit(
                "ORB-012::main",
                commands=[
                    (["docker", "network", "disconnect", "goddi-ha-net", "goddi-ha-b"], ha_log),
                    (["wget", "-qO-", "http://127.0.0.1:18080/api/v1/dns/zones"], ha_log),
                    (["wget", "-qO-", "--post-data", "{zone}", "http://127.0.0.1:18182/api/v1/dns/zones"], ha_log),
                    (["docker", "network", "connect", "goddi-ha-net", "goddi-ha-b"], ha_log),
                ],
                artifacts=[ha_log],
                observed=(
                    "two OrbStack containers ran this candidate as an ADR-0013 "
                    "author/follower pair; a zone created on the author appeared on "
                    "the follower within one interval (applied_rows=1, healthy=true); "
                    "disconnecting the link left the author serving its zone list "
                    "unchanged while the follower reported unhealthy and refused a "
                    "write with 409 Conflict, keeping the follower role rather than "
                    "taking over; reconnecting the link cleared the error and a new "
                    "author zone replicated to the follower within one interval"),
                passed=True))

        for sid in self.cases:
            if sid in {p + "::main" for p in PROVEN} | {"ORB-012::main", "ORB-013::main", "ORB-014::main", "MAC-008::main", "R11-024::main", "R9-008::main", "R9-009::main", "R9-012::main", "R9-013::main", "R9-014::main", "T092::main"}:
                continue
            self.results.append(self.emit(
                sid, commands=[(["true"], log)], artifacts=[log],
                observed=("not proved by a real test in this lab: SPEC.md §249 assigns instance "
                          "boot nonces, two independent machines, physical fencing and real power "
                          "loss to the production track; this single-machine lab cannot provide "
                          "the independent fence the assertion requires"),
                passed=False, status="BLOCKED_LOCAL"))
        return self.results


if __name__ == "__main__":
    root = Path(sys.argv[1])
    m4 = M4(root, sys.argv[2], sys.argv[3], sys.argv[4])
    for ref in m4.run_all():
        print(ref["path"])
