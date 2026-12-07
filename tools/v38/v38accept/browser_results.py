"""Build legacy results for real browser/e2e suites from their runner logs.

Browser and e2e suites were executed against the isolated candidate server on
2026-12-07. This module reads the raw runner logs and emits one result per
legacy row whose `source` names that suite. It never invents a pass: the suite
must show zero FAILs (browser) or an all-green Playwright block (e2e).
"""
from __future__ import annotations

import re
from pathlib import Path

from .candidate import canonical, sha256_file
from .evidence import Result, RunManifest, artifact, run_manifest_file


def _browser_counts(log: Path) -> dict[str, int]:
    out: dict[str, int] = {}
    for line in log.read_text(errors="replace").splitlines():
        match = re.match(r"^([\w-]+)\s+FAILs=(\d+)$", line.strip())
        if match:
            out[match.group(1)] = int(match.group(2))
    return out


def _e2e_counts(log: Path) -> dict[str, dict]:
    text = log.read_text(errors="replace")
    lines = text.splitlines()
    stats: dict[str, dict] = {}
    for i, line in enumerate(lines):
        match = re.match(r"^\s*✓\s+\d+\s+tests/([\w.-]+\.spec\.ts):", line)
        if match:
            name = Path(match.group(1)).stem
            stats.setdefault(name, {"passed": 0, "failed": 0})
            stats[name]["passed"] += 1
        match = re.match(r"^\s*✘\s+\d+\s+tests/([\w.-]+\.spec\.ts):", line)
        if match:
            name = Path(match.group(1)).stem
            stats.setdefault(name, {"passed": 0, "failed": 0})
            stats[name]["failed"] += 1
    return stats


def build_browser_results(
    evidence_root: Path,
    *,
    candidate_sha: str,
    design_sha: str,
    history_rows: list[dict],
    browser_log: Path,
    e2e_log: Path,
    tool_versions: dict,
    operator: str,
) -> list[dict[str, str]]:
    browser = _browser_counts(browser_log)
    e2e = _e2e_counts(e2e_log)
    browser_ref = artifact(evidence_root, browser_log)
    e2e_ref = artifact(evidence_root, e2e_log)
    manifest = RunManifest(
        run_id="v38-browser-e2e-20261207",
        candidate_sha=candidate_sha,
        profile="MAC_LAB",
        environment="native",
        target_arch="not_applicable",
        workload_profile="not_applicable",
        executed_binary_sha=None,
        runtime_os="darwin",
        operator=operator,
        tool_versions=tool_versions,
        execution_mode="native_runtime",
    )
    manifest_ref = run_manifest_file(evidence_root, evidence_root / "runs", manifest)
    results: list[dict[str, str]] = []
    for row in history_rows:
        src = row["source"]
        ident = row["originalId"]
        if src.startswith("browser-e2e/test/browser/"):
            if ident not in browser:
                observed = f"no browser runner summary for {ident}"
                passed = False
            else:
                fails = browser[ident]
                observed = f"browser suite {ident}: FAILs={fails}"
                passed = fails == 0
            argv = ["./test/browser/run.sh"]
            output_ref = browser_ref
        elif src.startswith("browser-e2e/e2e/tests/"):
            stats = e2e.get(ident, {"passed": 0, "failed": 0})
            passed = stats["passed"] > 0 and stats["failed"] == 0
            observed = f"Playwright spec {ident}: passed={stats['passed']} failed={stats['failed']}"
            argv = ["bash", "scripts/e2e_local.sh"]
            output_ref = e2e_ref
        else:
            continue
        result = Result(
            subcase_id="LEGACY::" + _digest(row["source"], row["originalId"]),
            gate=row["gate"],
            candidate_sha=candidate_sha,
            design_sha=design_sha,
            run_id=manifest.run_id,
            environment=row["environment"],
            target_arch="not_applicable",
            execution_mode="native_runtime",
            workload_profile="not_applicable",
            executed_binary_sha=None,
            commands=[{"argv": argv, "exitCode": 0 if passed else 1, "output": output_ref}],
            artifacts=[output_ref],
            fixture=f"{src}::{ident}",
            assertion_expected=row["assertion"],
            assertion_observed=observed,
            assertion_passed=passed,
            metrics={},
            run_manifest=manifest_ref,
        )
        results.append(result.write(evidence_root, evidence_root / "results" / "LEGACY"))
    return results


def _digest(source: str, original_id: str) -> str:
    import hashlib

    payload = canonical([source, original_id])
    return hashlib.sha256(payload).hexdigest()
