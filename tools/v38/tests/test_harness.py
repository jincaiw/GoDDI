"""Harness self-tests: the runner must not hide a real failure (R12-014)."""
from __future__ import annotations

import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from v38accept.evidence import Result, RunManifest, validate_shape  # noqa: E402
from v38accept.runner import Runner, assert_negative  # noqa: E402


@pytest.fixture()
def runner(tmp_path: Path) -> Runner:
    return Runner(tmp_path / "run", tmp_path)


def test_success_records_exit_zero(runner: Runner):
    res = runner.run(["/bin/sh", "-c", "echo hello"], label="echo")
    assert res.exit_code == 0
    assert "hello" in res.output
    assert "## exit_code: 0" in res.output


def test_failure_raises_and_keeps_log(runner: Runner):
    with pytest.raises(Exception) as excinfo:
        runner.run(["/bin/sh", "-c", "echo boom >&2; exit 3"], label="boom")
    result = excinfo.value.result
    assert result.exit_code == 3
    assert "boom" in result.output
    assert result.output_path.exists()


def test_negative_case_passes_only_on_expected_rejection(runner: Runner):
    ok = assert_negative(runner, ["/bin/sh", "-c", "exit 2"], label="expected-reject")
    assert ok.exit_code == 2

    with pytest.raises(AssertionError):
        assert_negative(runner, ["/bin/sh", "-c", "exit 0"], label="unexpected-pass")

    with pytest.raises(AssertionError):
        assert_negative(runner, ["/bin/sh", "-c", "exit 9"], label="unexpected-code")


def test_timeout_is_not_success(runner: Runner):
    res = runner.run(["/bin/sh", "-c", "sleep 5"], label="slow", timeout=1, expect_zero=False)
    assert res.exit_code == 124


def test_result_shape_is_closed(tmp_path: Path):
    data = {
        "subcaseId": "T001::main",
        "gate": "M0",
        "scope": "LOCAL_ONLY",
        "status": "PASS_LOCAL",
        "candidateSha256": "a" * 64,
        "designSha256": "b" * 64,
        "runId": "run1",
        "runManifest": {"path": "runs/run1.json", "sha256": "c" * 64},
        "environment": "native",
        "targetArch": "any",
        "executionMode": "native_runtime",
        "commands": [{"argv": ["x"], "exitCode": 0,
                      "output": {"path": "logs/x.log", "sha256": "d" * 64}}],
        "artifacts": [{"path": "logs/x.log", "sha256": "d" * 64}],
        "fixture": "self-test",
        "assertion": {"expected": "e", "observed": "o", "passed": True},
        "metrics": {},
        "workloadProfile": "not_applicable",
        "executedBinarySha256": None,
    }
    validate_shape(data)
    bad = dict(data, extra=True)
    with pytest.raises(ValueError):
        validate_shape(bad)


def test_run_manifest_omits_unset_linux_fields():
    m = RunManifest(
        run_id="r1",
        candidate_sha="a" * 64,
        profile="MAC_LAB",
        environment="native",
        target_arch="any",
        workload_profile="not_applicable",
        executed_binary_sha=None,
        runtime_os="darwin",
        operator="lead",
        tool_versions={"go": "go1"},
    )
    data = m.to_dict()
    assert "imageDigests" not in data
    assert data["runtimeOS"] == "darwin"


def test_contract_gate_uses_current_python_without_local_venv(tmp_path, monkeypatch):
    import subprocess
    import verify_contracts

    calls = []

    def reject_spec(command, **kwargs):
        calls.append(command)
        assert command[0] == sys.executable
        assert command[1] == str(tmp_path / "tools/v38/verify_openapi.py")
        return subprocess.CompletedProcess(command, 1, stderr="invalid spec")

    monkeypatch.setattr(verify_contracts.subprocess, "run", reject_spec)
    assert verify_contracts.main(tmp_path) == 1
    assert len(calls) == 1


@pytest.mark.parametrize("variant", ["empty", "listed"])
def test_cluster_response_variants_reject_missing_items(tmp_path, variant):
    import contract_check

    spec = Path(__file__).resolve().parents[3] / "design/goddi-v3.8/contracts/openapi.yaml"
    (tmp_path / f"getClusterNodes-{variant}.json").write_text('{"nextCursor":null}')
    assert contract_check.main(spec, tmp_path) == 1
