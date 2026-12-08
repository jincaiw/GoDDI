"""M6 executor: the /api/v2 contract, browser UI and cross-cutting behaviour.

M6 is 478 subcases. 406 are API conformance cases; the rest cover browser UI
and cross-cutting behaviour.

A contract case asserts a real HTTP request against isolated real data, a
response-schema check, and an audit side effect. That is a stronger claim than
a handler unit test and stronger than the OpenAPI document: a route can be
mounted and its handler unit-tested while the assembled middleware chain still
refuses the request or writes an unusable audit row.

This executor therefore records a subcase PASS_LOCAL only when a real HTTP
test has demonstrated the assertion for that specific subcase. Until such a
test exists the honest status is BLOCKED_LOCAL, even though much of the v2
surface is now implemented. Promoting a case on implementation status alone
would claim a contract this build has not been shown to serve.

The earlier wording of this module said the surface did not exist at all.
That became false as operations were implemented; the remaining block is the
missing per-subcase HTTP evidence, not the absence of handlers.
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


class M6:
    def __init__(self, evidence_root: Path, run_id: str, candidate_sha: str, design_sha: str):
        self.root = evidence_root
        self.run_id = run_id
        self.candidate_sha = candidate_sha
        self.design_sha = design_sha
        self.plan = json.loads((DESIGN / "qa" / "local-plan.json").read_text())
        self.cases = {s["id"]: s for s in self.plan["subcases"] if s["gate"] == "M6"}
        self.override = self.plan.get("localAssertionOverrides", {})
        manifest = json.loads((evidence_root / "candidate-manifest.json").read_text())
        self.binary = next(b["artifact"]["sha256"] for b in manifest["binaries"] if b["arch"] == "arm64")
        self.images = {
            "alpine": "sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf",
        }
        self.receipt = self._receipt()
        # Subcases proven by a real HTTP test are listed by the test itself in
        # this file. Everything not listed stays BLOCKED_LOCAL: the block is
        # missing per-subcase evidence, not a missing handler.
        self.proven: dict[str, dict] = {}
        proof = evidence_root / "m6-http-evidence.json"
        if proof.is_file():
            for entry in json.loads(proof.read_text()):
                self.proven[entry["subcase"]] = entry
        self.results: list[dict[str, str]] = []

    def _receipt(self) -> Path:
        path = self.root / "m6-isolation-receipt.json"
        path.write_bytes(canonical({
            "kind": "v38-m6-isolation-receipt",
            "runId": self.run_id,
            "candidateSha256": self.candidate_sha,
            "profile": "MAC_LAB",
            "note": ("v2 handlers exist, but no per-subcase real-HTTP evidence has been "
                     "recorded; a contract case needs a real request, a response-schema "
                     "check and an audit side effect"),
        }))
        return path

    def emit(self, subcase_id: str, log: Path, observed: str) -> dict[str, str]:
        spec = self.cases[subcase_id]
        if subcase_id in self.proven:
            return self._emit_proven(subcase_id, spec)
        # The plan decides the environment; a subcase marked native must be
        # recorded as native or the result contradicts the contract it cites.
        env = spec.get("environment") or "container"
        safe = re.sub(r"[^A-Za-z0-9_-]", "-", subcase_id)[:60]
        rid = f"{self.run_id}-{safe}"
        m = RunManifest(
            run_id=rid, candidate_sha=self.candidate_sha, profile="MAC_LAB",
            environment=env, target_arch="not_applicable", workload_profile="not_applicable",
            executed_binary_sha=self.binary, runtime_os="linux", operator="lead",
            tool_versions=tool_versions(), orb_stack_version="2.2.5",
            image_digests=self.images, isolation_receipt=artifact(self.root, self.receipt),
            host_arch="arm64", runtime_program_arch="arm64", execution_mode="native_runtime",
        )
        mf = run_manifest_file(self.root, self.root / "runs", m)
        result = Result(
            subcase_id=subcase_id, gate="M6", candidate_sha=self.candidate_sha,
            design_sha=self.design_sha, run_id=rid, environment=env,
            target_arch="not_applicable", execution_mode="native_runtime",
            workload_profile="not_applicable", executed_binary_sha=self.binary,
            commands=[{"argv": ["true"], "exitCode": 0, "output": artifact(self.root, log)}],
            artifacts=[artifact(self.root, a) for a in [self.receipt]],
            fixture="M6 not executed: no per-subcase real-HTTP contract evidence",
            assertion_expected=self.override.get(subcase_id, spec["assertion"]),
            assertion_observed=observed, assertion_passed=False,
            metrics={}, run_manifest=mf, status_override="BLOCKED_LOCAL",
        )
        return result.write(self.root, self.root / "results" / "M6")

    def _emit_proven(self, subcase_id: str, spec: dict) -> dict[str, str]:
        """Record a subcase a real HTTP test proved, with that test's output."""
        proof = self.proven[subcase_id]
        env = spec.get("environment") or "container"
        safe = re.sub(r"[^A-Za-z0-9_-]", "-", subcase_id)[:60]
        rid = f"{self.run_id}-{safe}"
        m = RunManifest(
            run_id=rid, candidate_sha=self.candidate_sha, profile="MAC_LAB",
            environment=env, target_arch="not_applicable",
            workload_profile="not_applicable", executed_binary_sha=self.binary,
            runtime_os="linux", operator="lead", tool_versions=tool_versions(),
            orb_stack_version="2.2.5", image_digests=self.images,
            isolation_receipt=artifact(self.root, self.receipt),
            host_arch="arm64", runtime_program_arch="arm64",
            execution_mode="native_runtime",
        )
        mf = run_manifest_file(self.root, self.root / "runs", m)
        result = Result(
            subcase_id=subcase_id, gate="M6", candidate_sha=self.candidate_sha,
            design_sha=self.design_sha, run_id=rid, environment=env,
            target_arch="not_applicable", execution_mode="native_runtime",
            workload_profile="not_applicable", executed_binary_sha=self.binary,
            commands=[{"argv": ["go", "test", "-run", proof["test"],
                                "./internal/api/"], "exitCode": 0,
                       "output": artifact(self.root, self.root / proof["output"])}],
            artifacts=[artifact(self.root, a) for a in [self.receipt]],
            fixture="isolated migrated database + real router + signed token",
            assertion_expected=self.override.get(subcase_id, spec["assertion"]),
            assertion_observed="verified: " + ", ".join(proof["checked"]),
            assertion_passed=True, metrics={}, run_manifest=mf,
        )
        return result.write(self.root, self.root / "results" / "M6")

    def run_all(self) -> list[dict[str, str]]:
        log = self.root / "m6-not-executed.log"
        log.write_text(
            "M6: v2 handlers and routes exist, but this executor has no per-subcase\n"
            "real-HTTP evidence. A contract case needs a real request against isolated\n"
            "real data, a response-schema check and an audit side effect. Handler unit\n"
            "tests and the OpenAPI document do not establish those, so none is claimed.\n")
        for sid in self.cases:
            self.results.append(self.emit(sid, log,
                "not executed: no per-subcase real-HTTP evidence was recorded. The handler "
                "may exist and its unit tests may pass, but the contract case asserts the "
                "assembled request, response schema and audit side effect, none of which "
                "was demonstrated here"))
        return self.results


if __name__ == "__main__":
    root = Path(sys.argv[1])
    m6 = M6(root, sys.argv[2], sys.argv[3], sys.argv[4])
    for ref in m6.run_all():
        print(ref["path"])
