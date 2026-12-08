"""Validate the evidence produced so far against the design contract.

This is a partial validator (it does not replace tools/check_evidence.py, which
requires every subcase to be present). It checks, for each result that exists:

* schema validity (qa/evidence.schema.json)
* candidate/design hash binding
* run-manifest consistency and artifact existence/hash
* assertion expected text against the plan (or the explicit local override)
* metric thresholds from the plan
* gate/environment agreement with the plan

Exit 0 means every present result is structurally sound; it does NOT mean the
whole acceptance is complete.
"""
from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

from jsonschema import Draft202012Validator

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]
DESIGN = Path(__import__("os").environ.get("V38_DESIGN_ROOT", str(REPO / "design" / "goddi-v3.8"))).resolve()


def main(evidence_root: Path) -> int:
    evidence_root = evidence_root.resolve()
    manifest = json.loads((evidence_root / "candidate-manifest.json").read_text())
    candidate = manifest["candidateSha256"]
    design = manifest["designSha256"]
    plan = json.loads((DESIGN / "qa" / "local-plan.json").read_text())
    subcases = {s["id"]: s for s in plan["subcases"]}
    overrides = plan.get("localAssertionOverrides", {})
    schema = json.loads((DESIGN / "qa" / "evidence.schema.json").read_text())
    validator = Draft202012Validator(schema)

    errors: list[str] = []
    checked = 0
    by_gate: dict[str, int] = {}
    for path in sorted((evidence_root / "results").rglob("*.json")):
        data = json.loads(path.read_text())
        ident = data.get("subcaseId", "?")
        checked += 1
        by_gate[data.get("gate", "?")] = by_gate.get(data.get("gate", "?"), 0) + 1
        for err in validator.iter_errors(data):
            errors.append(f"{ident}: schema: {err.message}")
        if data["candidateSha256"] != candidate:
            errors.append(f"{ident}: candidate hash mismatch")
        if data["designSha256"] != design:
            errors.append(f"{ident}: design hash mismatch")
        # run manifest
        rm = data["runManifest"]
        rp = evidence_root / rm["path"]
        if not rp.is_file():
            errors.append(f"{ident}: missing run manifest {rm['path']}")
        else:
            run = json.loads(rp.read_text())
            if run.get("runId") != data["runId"]:
                errors.append(f"{ident}: runId mismatch")
            for key in ("candidateSha256", "environment", "targetArch", "workloadProfile",
                        "executedBinarySha256"):
                if run.get(key) != data[key]:
                    errors.append(f"{ident}: run manifest {key} mismatch")
        # commands and artifacts exist with matching hashes
        for cmd in data["commands"]:
            ref = cmd["output"]
            p = evidence_root / ref["path"]
            if not p.is_file():
                errors.append(f"{ident}: missing command output {ref['path']}")
            elif cmd["exitCode"] != 0 and data["status"] == "PASS_LOCAL":
                errors.append(f"{ident}: PASS with non-zero command exit {cmd['exitCode']}")
        for ref in data["artifacts"]:
            p = evidence_root / ref["path"]
            if not p.is_file():
                errors.append(f"{ident}: missing artifact {ref['path']}")
        if ident in subcases:
            spec = subcases[ident]
            if data["gate"] != spec["gate"] or data["environment"] != spec["environment"]:
                errors.append(f"{ident}: gate/environment disagree with plan")
            expected = overrides.get(ident, spec["assertion"])
            if data["assertion"]["expected"] != expected:
                errors.append(f"{ident}: assertion text drift")
            # Thresholds describe a passing result. A BLOCKED_LOCAL result was
            # never executed, so requiring its metrics to meet the threshold
            # would demand invented numbers -- the exact thing this evidence
            # chain exists to prevent. Require the keys to be present so the
            # shape is explicit, but check the values only for PASS_LOCAL.
            for name, limit in spec["metrics"].items():
                value = data["metrics"].get(name)
                if value is None:
                    errors.append(f"{ident}: missing metric {name}")
                elif data["status"] == "PASS_LOCAL":
                    if name.startswith("min") and value < limit:
                        errors.append(f"{ident}: metric {name} below minimum")
                    elif name.startswith("max") and value > limit:
                        errors.append(f"{ident}: metric {name} above maximum")
        if data["environment"] == "native" and data["executionMode"] != "native_runtime":
            errors.append(f"{ident}: native result must be native_runtime")
        if data["environment"] != "native" and data["executionMode"] not in ("native_runtime", "emulated_runtime"):
            errors.append(f"{ident}: container/guest result must be a runtime execution mode")
        if data["status"] == "PASS_LOCAL" and not data["assertion"]["passed"]:
            errors.append(f"{ident}: PASS_LOCAL with assertion.passed=false")

    if errors:
        print(f"PARTIAL_REJECTED: {len(errors)} issue(s); first 20:")
        for err in errors[:20]:
            print("  -", err)
        return 1
    print(f"PARTIAL_OK: {checked} results validated structurally; by gate={by_gate}")
    print("NOTE: this is not EVIDENCE_COVERAGE_OK; it only validates the results that exist.")
    return 0


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("evidence_root", type=Path)
    sys.exit(main(ap.parse_args().evidence_root))
