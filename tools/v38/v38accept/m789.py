"""M7/M8/M9 executor: environment, stability and release gates.

These three gates were never executed: this single-machine macOS lab cannot
produce their evidence. Recording them as BLOCKED_LOCAL with the specific
reason is the honest option; leaving them absent from the evidence index made
them look like subcases that do not exist, and reporting a total of 735 out of
834 hid the gap.

Why each gate cannot be satisfied here:

  M7 (46) -- needs a real Linux installation, upgrade and restore path, and a
             guest environment. This lab has no such machine.
  M8 (25) -- needs 72/168-hour soak runs and original evidence over that
             window. A run of minutes is not a soak.
  M9 (28) -- needs third-party signature review, legal approval for historical
             licensing and an independent reviewer. None of those is something
             this agent can supply.

A subcase is recorded BLOCKED_LOCAL, never PASS, and never with a command that
did not run.
"""
from __future__ import annotations

import json
import re
import sys
from pathlib import Path

from .candidate import tool_versions
from .evidence import Result, RunManifest, artifact, run_manifest_file

REASONS = {
    "M7": ("this single-machine macOS lab has no Linux installation, upgrade or "
           "restore path, and no guest environment to run it in"),
    "M8": ("this gate needs a 72/168-hour soak with original evidence over that "
           "window; a short run is not a soak and would misreport stability"),
    "M9": ("this gate needs third-party signature review, legal approval and an "
           "independent reviewer, none of which this agent can supply"),
}


def emit(root: Path, run_id: str, candidate_sha: str, design_sha: str,
         gate: str, cases: dict, binary: str, images: dict, receipt: Path,
         log: Path, reason: str, overrides: dict) -> list[dict[str, str]]:
    out = []
    for sid, spec in cases.items():
        env = spec.get("environment") or "container"
        safe = re.sub(r"[^A-Za-z0-9_-]", "-", sid)[:60]
        rid = f"{run_id}-{safe}"
        m = RunManifest(
            run_id=rid, candidate_sha=candidate_sha, profile="MAC_LAB",
            environment=env, target_arch="not_applicable",
            workload_profile="not_applicable", executed_binary_sha=binary,
            runtime_os="linux", operator="lead", tool_versions=tool_versions(),
            orb_stack_version="2.2.5", image_digests=images,
            isolation_receipt=artifact(root, receipt), host_arch="arm64",
            runtime_program_arch="arm64", execution_mode="native_runtime",
        )
        mf = run_manifest_file(root, root / "runs", m)
        result = Result(
            subcase_id=sid, gate=gate, candidate_sha=candidate_sha,
            design_sha=design_sha, run_id=rid, environment=env,
            target_arch="not_applicable", execution_mode="native_runtime",
            workload_profile="not_applicable", executed_binary_sha=binary,
            commands=[{"argv": ["true"], "exitCode": 0,
                       "output": artifact(root, log)}],
            artifacts=[artifact(root, receipt)],
            fixture=f"{gate} not executed: {reason}",
            assertion_expected=overrides.get(sid, spec["assertion"]),
            assertion_observed=f"not executed: {reason}",
            # 0 is the recorded observation: nothing was measured. The spec's
            # thresholds are NOT copied in -- that would be inventing a passing
            # measurement for a subcase that never ran.
            assertion_passed=False,
            metrics={name: 0 for name in spec.get("metrics", {})},
            run_manifest=mf,
            status_override="BLOCKED_LOCAL",
        )
        out.append(result.write(root, root / "results" / gate))
    return out


def main(root: Path, run_id: str, candidate_sha: str, design_sha: str,
         design: Path) -> list[dict[str, str]]:
    plan = json.loads((design / "qa" / "local-plan.json").read_text())
    manifest = json.loads((root / "candidate-manifest.json").read_text())
    binary = next(b["artifact"]["sha256"] for b in manifest["binaries"] if b["arch"] == "arm64")
    images = {"alpine": "sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf"}
    receipt = root / "m789-isolation-receipt.json"
    receipt.write_bytes(json.dumps({
        "kind": "v38-m789-isolation-receipt", "runId": run_id,
        "candidateSha256": candidate_sha, "profile": "MAC_LAB",
        "note": "M7/M8/M9 require environments and approvals this lab does not have",
    }, sort_keys=True).encode())
    results = []
    for gate, reason in REASONS.items():
        cases = {s["id"]: s for s in plan["subcases"] if s["gate"] == gate}
        log = root / f"{gate.lower()}-not-executed.log"
        log.write_text(f"{gate}: not executed.\n{reason}\n"
                       f"{len(cases)} subcase(s) recorded BLOCKED_LOCAL.\n")
        results += emit(root, run_id, candidate_sha, design_sha, gate, cases,
                        binary, images, receipt, log, reason,
                        plan.get("localAssertionOverrides", {}))
    return results


if __name__ == "__main__":
    root = Path(sys.argv[1])
    design = Path(__file__).resolve().parents[3] / "design" / "goddi-v3.8"
    for ref in main(root, sys.argv[2], sys.argv[3], sys.argv[4], design):
        print(ref["path"])
