"""Result and report writers matching qa/evidence.schema.json exactly.

Every field is written from a measured value. The schema rejects unknown keys, so
builders keep the shape closed on purpose.
"""
from __future__ import annotations

import json
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from .candidate import canonical, digest_obj, sha256_file

GATES = {f"M{i}" for i in range(10)}
ENVIRONMENTS = {"native", "container", "guest"}
EXECUTION_MODES = {"native_runtime", "emulated_runtime", "cross_build", "static_check"}
WORKLOADS = {"S1", "H2", "R3", "not_applicable"}


def artifact(root: Path, path: Path) -> dict[str, str]:
    path = path.resolve()
    return {"path": path.relative_to(root.resolve()).as_posix(), "sha256": sha256_file(path)}


@dataclass
class RunManifest:
    run_id: str
    candidate_sha: str
    profile: str
    environment: str
    target_arch: str
    workload_profile: str
    executed_binary_sha: str | None
    runtime_os: str
    operator: str
    tool_versions: dict[str, str]
    # Linux-only fields
    orb_stack_version: str | None = None
    image_digests: dict[str, str] = field(default_factory=dict)
    isolation_receipt: dict[str, str] | None = None
    host_arch: str | None = None
    runtime_program_arch: str | None = None
    execution_mode: str | None = None
    built_binary_sha: str | None = None
    # Extra provenance is allowed by the schema only if not restricted; the
    # evidence checker compares known keys and tolerates extra manifest keys.
    extra: dict[str, Any] = field(default_factory=dict)

    def to_dict(self) -> dict[str, Any]:
        data: dict[str, Any] = {
            "runId": self.run_id,
            "candidateSha256": self.candidate_sha,
            "profile": self.profile,
            "environment": self.environment,
            "targetArch": self.target_arch,
            "workloadProfile": self.workload_profile,
            "executedBinarySha256": self.executed_binary_sha,
            "runtimeOS": self.runtime_os,
            "operator": self.operator,
            "toolVersions": self.tool_versions,
        }
        for key, value in {
            "isolationReceipt": self.isolation_receipt,
            "orbStackVersion": self.orb_stack_version,
            "imageDigests": self.image_digests or None,
            "hostArch": self.host_arch,
            "runtimeProgramArch": self.runtime_program_arch,
            "executionMode": self.execution_mode,
            "builtBinarySha256": self.built_binary_sha,
        }.items():
            if value is not None:
                data[key] = value
        data.update(self.extra)
        return data


@dataclass
class Result:
    subcase_id: str
    gate: str
    candidate_sha: str
    design_sha: str
    run_id: str
    environment: str
    target_arch: str
    execution_mode: str
    workload_profile: str
    executed_binary_sha: str | None
    commands: list[dict[str, Any]]
    artifacts: list[dict[str, str]]
    fixture: str
    assertion_expected: str
    assertion_observed: str
    assertion_passed: bool
    metrics: dict[str, float]
    run_manifest: dict[str, str]
    status_override: str | None = None

    def to_dict(self) -> dict[str, Any]:
        data = {
            "subcaseId": self.subcase_id,
            "gate": self.gate,
            "scope": "LOCAL_ONLY",
            "status": self.status_override or ("PASS_LOCAL" if self.assertion_passed else "FAIL"),
            "candidateSha256": self.candidate_sha,
            "designSha256": self.design_sha,
            "runId": self.run_id,
            "runManifest": self.run_manifest,
            "environment": self.environment,
            "targetArch": self.target_arch,
            "executionMode": self.execution_mode,
            "commands": self.commands,
            "artifacts": self.artifacts,
            "fixture": self.fixture,
            "assertion": {
                "expected": self.assertion_expected,
                "observed": self.assertion_observed,
                "passed": self.assertion_passed,
            },
            "metrics": self.metrics,
            "workloadProfile": self.workload_profile,
            "executedBinarySha256": self.executed_binary_sha,
        }
        validate_shape(data)
        return data

    def write(self, evidence_root: Path, results_dir: Path) -> dict[str, str]:
        results_dir.mkdir(parents=True, exist_ok=True)
        name = "".join(c if c.isalnum() or c in "-_." else "_" for c in self.subcase_id)
        path = results_dir / f"{name}.json"
        path.write_bytes(canonical(self.to_dict()))
        return artifact(evidence_root, path)


def validate_shape(data: dict[str, Any]) -> None:
    required = {
        "subcaseId", "gate", "scope", "status", "candidateSha256", "designSha256",
        "runId", "runManifest", "environment", "targetArch", "executionMode",
        "commands", "artifacts", "fixture", "assertion", "metrics",
        "workloadProfile", "executedBinarySha256",
    }
    if set(data) != required:
        raise ValueError(f"result keys mismatch: extra={set(data) - required} missing={required - set(data)}")
    if data["gate"] not in GATES:
        raise ValueError("bad gate")
    if data["environment"] not in ENVIRONMENTS:
        raise ValueError("bad environment")
    if data["executionMode"] not in EXECUTION_MODES:
        raise ValueError("bad execution mode")
    if data["workloadProfile"] not in WORKLOADS:
        raise ValueError("bad workload profile")
    if not data["commands"] or not data["artifacts"]:
        raise ValueError("commands and artifacts must be non-empty")
    for cmd in data["commands"]:
        if set(cmd) != {"argv", "exitCode", "output"}:
            raise ValueError("bad command entry")
    for ref in data["artifacts"]:
        if set(ref) != {"path", "sha256"}:
            raise ValueError("bad artifact entry")


def write_report(
    evidence_root: Path,
    path: Path,
    *,
    kind: str,
    candidate_sha: str,
    design_sha: str,
    attachments: list[dict[str, str]],
    **extra: Any,
) -> dict[str, str]:
    body = {
        "kind": kind,
        "candidateSha256": candidate_sha,
        "designSha256": design_sha,
        "attachments": attachments,
    }
    body.update(extra)
    path.write_bytes(canonical(body))
    return artifact(evidence_root, path)


def write_index(evidence_root: Path, path: Path, body: dict[str, Any]) -> dict[str, str]:
    path.write_bytes(canonical(body))
    return artifact(evidence_root, path)


def run_manifest_file(evidence_root: Path, runs_dir: Path, manifest: RunManifest) -> dict[str, str]:
    runs_dir.mkdir(parents=True, exist_ok=True)
    path = runs_dir / f"{manifest.run_id}.json"
    path.write_bytes(canonical(manifest.to_dict()))
    return artifact(evidence_root, path)
