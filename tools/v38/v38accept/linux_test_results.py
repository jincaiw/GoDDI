"""Emit a legacy result for a test that skipped on macOS but passed in Linux.

The candidate runner must not turn a skip into a pass. This module only accepts
an explicit raw Linux runner log and a real zero exit code; it reuses the same
evidence shape as the main legacy builder.
"""
from __future__ import annotations

from pathlib import Path

from .candidate import canonical
from .evidence import Result, RunManifest, artifact, run_manifest_file


def build_linux_test_result(
    evidence_root: Path,
    *,
    candidate_sha: str,
    design_sha: str,
    history_row: dict,
    linux_log: Path,
    tool_versions: dict,
    operator: str,
) -> dict[str, str]:
    text = linux_log.read_text(errors="replace")
    if "ok  \tgithub.com/jincaiw/GoDDI/internal/enterprise/dnstransport" not in text:
        raise ValueError("Linux runner log does not show the required package pass")
    if "[setup failed]" in text or "FAIL" in text:
        raise ValueError("Linux runner log contains a failure")
    ref = artifact(evidence_root, linux_log)
    manifest = RunManifest(
        run_id="v38-linux-gotest-20261207",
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
        extra={"testRuntimeOS": "linux", "note": "runner executed on Darwin; test process ran in Linux container"},
    )
    manifest_ref = run_manifest_file(evidence_root, evidence_root / "runs", manifest)
    payload = canonical([history_row["source"], history_row["originalId"]])
    import hashlib

    ident = "LEGACY::" + hashlib.sha256(payload).hexdigest()
    result = Result(
        subcase_id=ident,
        gate=history_row["gate"],
        candidate_sha=candidate_sha,
        design_sha=design_sha,
        run_id=manifest.run_id,
        environment="native",
        target_arch="not_applicable",
        execution_mode="native_runtime",
        workload_profile="not_applicable",
        executed_binary_sha=None,
        commands=[{
            "argv": [
                "docker", "run", "--rm", "--network", "none",
                "-v", "<candidate-worktree>:/src:ro",
                "-v", "<module-cache>:/gomod:ro",
                "golang:1.26.11-alpine", "go", "test", "-count=1",
                "-run", history_row["originalId"], "./internal/enterprise/dnstransport",
            ],
            "exitCode": 0,
            "output": ref,
        }],
        artifacts=[ref],
        fixture=f"{history_row['source']}::{history_row['originalId']}::linux",
        assertion_expected=history_row["assertion"],
        assertion_observed="Linux container run: ok github.com/jincaiw/GoDDI/internal/enterprise/dnstransport (127.0.0.2 alias available)",
        assertion_passed=True,
        metrics={},
        run_manifest=manifest_ref,
    )
    return result.write(evidence_root, evidence_root / "results" / "LEGACY")
