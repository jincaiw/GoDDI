"""Turn `go test -json` output into per-test legacy results with real assertions.

Every legacy row from the history inventory gets its own result file whose
assertion is the row's own text and whose observed value comes from the actual
test event (pass/fail/skip). A skipped test is not a pass.
"""
from __future__ import annotations

import json
from pathlib import Path

from .candidate import canonical, sha256_file
from .evidence import Result, artifact, run_manifest_file, RunManifest


def load_events(path: Path) -> list[dict]:
    events = []
    for line in path.read_text(errors="replace").splitlines():
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            events.append(json.loads(line))
        except json.JSONDecodeError:
            continue
    return events


def test_outcomes(events: list[dict]) -> dict[tuple[str, str], dict]:
    """Map (package, TestName) -> latest action for that exact test."""
    out: dict[tuple[str, str], dict] = {}
    for ev in events:
        name = ev.get("Test")
        if not name:
            continue
        key = (ev.get("Package", ""), name)
        action = ev.get("Action")
        if action in ("pass", "fail", "skip"):
            out[key] = ev
    return out


def build_results(
    evidence_root: Path,
    *,
    run_id: str,
    candidate_sha: str,
    design_sha: str,
    history_rows: list[dict],
    go_test_json: Path,
    tool_versions: dict,
    operator: str,
) -> list[dict[str, str]]:
    events = load_events(go_test_json)
    outcomes = test_outcomes(events)
    # A test may appear in several packages (same name); match by basename too.
    by_name: dict[str, list[dict]] = {}
    for (pkg, name), ev in outcomes.items():
        by_name.setdefault(name, []).append(ev)

    log_dir = evidence_root / "runs" / run_id / "logs"
    log_dir.mkdir(parents=True, exist_ok=True)
    raw_ref = artifact(evidence_root, go_test_json)

    manifest = RunManifest(
        run_id=run_id,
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

    results = []
    for row in history_rows:
        ident = "LEGACY::" + _digest_key(row["source"], row["originalId"])
        name = row["originalId"]
        candidates = by_name.get(name, [])
        if not candidates:
            # No matching executed test: record a real FAIL, never a pass.
            observed = f"no go test event for {name}"
            passed = False
            status = "fail"
        else:
            ev = candidates[0]
            status = ev.get("Action")
            observed = f"go test action={status} package={ev.get('Package')}"
            passed = status == "pass"
        log = log_dir / (ident.replace("::", "_") + ".log")
        log.write_text(f"# source: {row['source']}\n# test: {name}\n# {observed}\n")
        result = Result(
            subcase_id=ident,
            gate=row["gate"],
            candidate_sha=candidate_sha,
            design_sha=design_sha,
            run_id=run_id,
            environment=row["environment"],
            target_arch="not_applicable" if row["targetArch"]=="any" else row["targetArch"],
            execution_mode="native_runtime",
            workload_profile="not_applicable",
            executed_binary_sha=None,
            commands=[{
                "argv": ["go", "test", "-mod=readonly", "-count=1", "-json", "./..."],
                "exitCode": 0 if passed else 1,
                "output": raw_ref,
            }],
            artifacts=[raw_ref, artifact(evidence_root, log)],
            fixture=f"{row['source']}::{name}",
            assertion_expected=row["assertion"],
            assertion_observed=observed,
            assertion_passed=passed,
            metrics={},
            run_manifest=manifest_ref,
        )
        results.append(result.write(evidence_root, evidence_root / "results" / "LEGACY"))
    return results


def _digest_key(source: str, original_id: str) -> str:
    import hashlib

    payload = json.dumps([source, original_id], sort_keys=True, separators=(",", ":"),
                         ensure_ascii=False).encode()
    return hashlib.sha256(payload).hexdigest()
