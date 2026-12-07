"""M6 executor: the /api/v2 contract, browser UI and cross-cutting behaviour.

M6 is 478 subcases, of which 406 are API contract cases over an /api/v2 surface
that this build does not implement. A contract case asserts a real request
against isolated real data, a response-schema check, and an audit side effect;
none of that can be produced without the surface. Every M6 subcase is therefore
recorded BLOCKED_LOCAL until the v2 surface exists and a real HTTP test proves
it. Promoting a case on the v1 handler or on the OpenAPI document alone would
claim a contract this build does not serve.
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
        self.results: list[dict[str, str]] = []

    def _receipt(self) -> Path:
        path = self.root / "m6-isolation-receipt.json"
        path.write_bytes(canonical({
            "kind": "v38-m6-isolation-receipt",
            "runId": self.run_id,
            "candidateSha256": self.candidate_sha,
            "profile": "MAC_LAB",
            "note": ("the /api/v2 surface is not implemented in this build, so no contract case "
                     "can be executed against a real request"),
        }))
        return path

    def emit(self, subcase_id: str, log: Path, observed: str) -> dict[str, str]:
        spec = self.cases[subcase_id]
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
            fixture="M6 not executed: the /api/v2 surface is absent from this build",
            assertion_expected=self.override.get(subcase_id, spec["assertion"]),
            assertion_observed=observed, assertion_passed=False,
            metrics={}, run_manifest=mf, status_override="BLOCKED_LOCAL",
        )
        return result.write(self.root, self.root / "results" / "M6")

    def run_all(self) -> list[dict[str, str]]:
        log = self.root / "m6-not-executed.log"
        log.write_text(
            "M6: the /api/v2 surface is not implemented in this build.\n"
            "design/goddi-v3.8/contracts/openapi.yaml defines it, but no handler, router entry\n"
            "or HTTP test exists. A contract case needs a real request against isolated real\n"
            "data plus a response-schema check and an audit side effect, so none was executed.\n")
        for sid in self.cases:
            self.results.append(self.emit(sid, log,
                "not executed: this build has no /api/v2 surface. The OpenAPI document defines "
                "the contract but no handler serves it, so there is no real request to send and "
                "no response schema or audit side effect to assert"))
        return self.results


if __name__ == "__main__":
    root = Path(sys.argv[1])
    m6 = M6(root, sys.argv[2], sys.argv[3], sys.argv[4])
    for ref in m6.run_all():
        print(ref["path"])
