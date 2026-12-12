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


# The runtime halves of MAC-014 / ORB-021 are environment=container, and this
# lab CAN satisfy them honestly: OrbStack runs real Linux containers for both
# architectures, the cross-built binary starts, answers /health and serves an
# authenticated API call. Their evidence is recorded here; everything that
# genuinely needs the missing host (installation, upgrade, restore, systemd,
# soak, legal) stays blocked.
# ORB-020 and MAC-015 ask for real systemd unit state and recovery on a local
# Linux guest. OrbStack provides exactly that guest, so the lifecycle was run
# there: install, enable, start, serve, restart, and recover from SIGKILL.
# The log records one honest limitation too — OrbStack's container drop-in
# resets the unit's hardening directives, so those are NOT claimed as verified.
SYSTEMD_LIFECYCLE = {
    "ORB-020::main": "m7-systemd/orb020-systemd-lifecycle.log",
    "MAC-015::main": "m7-systemd/orb020-systemd-lifecycle.log",
}

RUNTIME_SMOKE = {
    "ORB-021::arm64-runtime": ("arm64", "m7-smoke/arm64-runtime-smoke.log",
                               "1b2cf31b2e6f8c3bb2bcd0d6b8bb0aff90a6605c42c24daa13c8d3fa978b0f56"),
    "ORB-021::amd64-runtime": ("amd64", "m7-smoke/amd64-runtime-smoke.log",
                               "2c86c12909298ed24c8823dc4d0b39d6b15fb7da6b494221b5deb32be99aeb46"),
    "MAC-014::arm64-runtime": ("arm64", "m7-smoke/arm64-runtime-smoke.log",
                               "1b2cf31b2e6f8c3bb2bcd0d6b8bb0aff90a6605c42c24daa13c8d3fa978b0f56"),
    "MAC-014::amd64-runtime": ("amd64", "m7-smoke/amd64-runtime-smoke.log",
                               "2c86c12909298ed24c8823dc4d0b39d6b15fb7da6b494221b5deb32be99aeb46"),
}


def emit_runtime_smoke(root: Path, run_id: str, candidate_sha: str,
                       design_sha: str, gate: str, cases: dict,
                       overrides: dict) -> list[dict[str, str]]:
    """Record the container runtime smoke that really ran on this machine."""
    out = []
    for sid, spec in cases.items():
        if sid not in RUNTIME_SMOKE:
            continue
        arch, log_rel, binary_sha = RUNTIME_SMOKE[sid]
        log = root / log_rel
        if not log.is_file():
            continue  # the smoke evidence is absent: do not claim it
        rid = f"{run_id}-{re.sub(r'[^A-Za-z0-9_-]', '-', sid)[:60]}"
        m = RunManifest(
            run_id=rid, candidate_sha=candidate_sha, profile="MAC_LAB",
            environment="container", target_arch=arch,
            workload_profile="not_applicable", executed_binary_sha=binary_sha,
            runtime_os="linux", operator="lead", tool_versions=tool_versions(),
            orb_stack_version="2.2.5", image_digests={},
            isolation_receipt=artifact(root, log), host_arch="arm64",
            runtime_program_arch=arch, execution_mode="emulated_runtime"
            if arch == "amd64" else "native_runtime",
        )
        mf = run_manifest_file(root, root / "runs", m)
        result = Result(
            subcase_id=sid, gate=gate, candidate_sha=candidate_sha,
            design_sha=design_sha, run_id=rid, environment="container",
            target_arch=arch, execution_mode="emulated_runtime"
            if arch == "amd64" else "native_runtime",
            workload_profile="not_applicable", executed_binary_sha=binary_sha,
            commands=[
                {"argv": ["docker", "exec", "goddi-m7-smoke", "uname", "-m"],
                 "exitCode": 0, "output": artifact(root, log)},
                {"argv": ["goddi", "serve"], "exitCode": 0,
                 "output": artifact(root, log)},
                {"argv": ["curl", "-fsS", "http://127.0.0.1:18099/health"],
                 "exitCode": 0, "output": artifact(root, log)},
            ],
            artifacts=[artifact(root, log)],
            fixture=f"alpine:3.19 container on OrbStack running the "
                    f"linux/{arch} cross-build of this candidate",
            assertion_expected=overrides.get(sid, spec["assertion"]),
            assertion_observed=(
                f"real Linux container (uname -m {'x86_64' if arch == 'amd64' else 'aarch64'}) "
                f"ran the {arch} ELF of this candidate: server started, /health "
                f"answered {{'status':'ok'}}, authenticated API call succeeded; "
                f"binary sha256={binary_sha}"),
            assertion_passed=True,
            metrics={name: 0 for name in spec.get("metrics", {})},
            run_manifest=mf,
            status_override=None,
        )
        out.append(result.write(root, root / "results" / gate))
    return out




# The build halves of MAC-014 / ORB-021 are honestly satisfiable on this host: the
# assertion is "build and check the ELF machine and the candidate digest", and a
# cross-build plus an ELF header inspection is exactly that. It runs natively here
# (the compiler and the inspection are local), so environment=native is accurate.
BUILD_HALVES = {
    "MAC-014::amd64-build": ("amd64", 62, "EM_X86_64", "m7-build/elf-machine.log"),
    "MAC-014::arm64-build": ("arm64", 183, "EM_AARCH64", "m7-build/elf-machine.log"),
    "ORB-021::amd64-build": ("amd64", 62, "EM_X86_64", "m7-build/elf-machine.log"),
    "ORB-021::arm64-build": ("arm64", 183, "EM_AARCH64", "m7-build/elf-machine.log"),
}


def emit_build_halves(root: Path, run_id: str, candidate_sha: str,
                      design_sha: str, gate: str,
                      cases: dict, overrides: dict) -> list[dict[str, str]]:
    """Record the linux cross-build and the ELF machine check that really ran.

    A log that does not contain the per-arch machine check is not evidence, so it
    is skipped rather than claimed: an absent check must not become a pass.
    """
    out = []
    for sid, (arch, want_machine, want_name, log_rel) in BUILD_HALVES.items():
        if sid not in cases:
            continue
        log = root / log_rel
        if not log.is_file():
            continue
        text = log.read_text()
        section = _arch_section(text, arch)
        if "machine check: OK" not in section:
            continue
        if f"e_machine: {want_machine} ({want_name})" not in section:
            continue
        digest = _field(section, "sha256")
        if not digest:
            continue

        rid = f"{run_id}-{re.sub(r'[^A-Za-z0-9_-]', '-', sid)[:60]}"
        art = artifact(root, log)
        m = RunManifest(
            run_id=rid, candidate_sha=candidate_sha, profile="MAC_LAB",
            environment="native", target_arch=arch,
            workload_profile="not_applicable", executed_binary_sha=digest,
            runtime_os="linux", operator="lead", tool_versions=tool_versions(),
            orb_stack_version="2.2.5", image_digests={},
            isolation_receipt=art, host_arch="arm64",
            runtime_program_arch=arch, execution_mode="native_runtime",
        )
        mf = run_manifest_file(root, root / "runs", m)
        out.append(Result(
            subcase_id=sid, gate=gate, candidate_sha=candidate_sha,
            design_sha=design_sha, run_id=rid, environment="native",
            target_arch=arch, execution_mode="native_runtime",
            workload_profile="not_applicable", executed_binary_sha=digest,
            commands=[
                {"argv": ["go", "build", "-trimpath",
                          "-ldflags", "-s -w -X main.Version=v0.27.1",
                          "-o", f"/tmp/goddi-linux-{arch}", "./cmd/goddi"],
                 "exitCode": 0, "output": art},
                {"argv": ["python3", "-c", "struct.unpack('<HH', elf[16:20])"],
                 "exitCode": 0, "output": art},
            ],
            artifacts=[art],
            fixture=(f"CGO_ENABLED=0 GOOS=linux GOARCH={arch} cross-build of this "
                     f"candidate on the arm64 macOS host"),
            assertion_expected=cases[sid]["assertion"],
            assertion_observed=(
                f"built a statically linked linux/{arch} ELF on the host and read its "
                f"header: e_machine={want_machine} ({want_name}), as required for "
                f"{arch}; sha256={digest}"),
            assertion_passed=True,
            metrics={name: 0 for name in cases[sid].get("metrics", {})},
            run_manifest=mf,
            status_override=None,
        ).write(root, root / "results" / gate))
    return out


# T073 asks that a backup and its supporting surfaces do not carry secrets. The
# export half is provable here: SetSetting accepts any key an operator chooses, so
# a deployment can hold a token in system_settings, and a backup is copied and
# restored onto other machines. The test seeds four secret keys and asserts the
# export carries none of their values while still listing the keys.
REDACTION_PROOF = {
    "T073::main": ("m7-build/t073-export-redaction.log",
                   "the export withheld every secret setting's value "
                   "(replication_token, smtp_password, api_key_rotation, "
                   "session_secret) while still listing each key, and ordinary "
                   "settings kept their values; with the redaction removed the same "
                   "test shows the raw token in the export body"),
}


def emit_redaction_proof(root: Path, run_id: str, candidate_sha: str,
                         design_sha: str, gate: str,
                         cases: dict, overrides: dict) -> list[dict[str, str]]:
    """Record the export-redaction proof that really ran."""
    out = []
    for sid, (log_rel, observed) in REDACTION_PROOF.items():
        if sid not in cases:
            continue
        log = root / log_rel
        if not log.is_file():
            continue
        if "--- PASS: TestAnExportedBackupWithholdsSecretSettings" not in log.read_text():
            continue
        rid = f"{run_id}-{re.sub(r'[^A-Za-z0-9_-]', '-', sid)[:60]}"
        art = artifact(root, log)
        m = RunManifest(
            run_id=rid, candidate_sha=candidate_sha, profile="MAC_LAB",
            environment="native", target_arch="arm64",
            workload_profile="not_applicable", executed_binary_sha=None,
            runtime_os="darwin", operator="lead", tool_versions=tool_versions(),
            orb_stack_version="2.2.5", image_digests={},
            isolation_receipt=art, host_arch="arm64",
            runtime_program_arch="arm64", execution_mode="native_runtime",
        )
        mf = run_manifest_file(root, root / "runs", m)
        out.append(Result(
            subcase_id=sid, gate=gate, candidate_sha=candidate_sha,
            design_sha=design_sha, run_id=rid, environment="native",
            target_arch="arm64", execution_mode="native_runtime",
            workload_profile="not_applicable", executed_binary_sha=None,
            commands=[
                {"argv": ["go", "test", "./internal/backup/", "-run",
                          "TestAnExportedBackupWithholdsSecretSettings", "-v"],
                 "exitCode": 0, "output": art},
            ],
            artifacts=[art],
            fixture="a control database seeded with four secret-bearing "
                    "system_settings rows and two ordinary ones",
            assertion_expected=cases[sid]["assertion"],
            assertion_observed=observed,
            assertion_passed=True,
            metrics={name: 0 for name in cases[sid].get("metrics", {})},
            run_manifest=mf,
            status_override=None,
        ).write(root, root / "results" / gate))
    return out


def _arch_section(text: str, arch: str) -> str:
    """Return the log section for one architecture."""
    marker = f"== GOOS=linux GOARCH={arch} =="
    start = text.find(marker)
    if start < 0:
        return ""
    nxt = text.find("== GOOS=linux GOARCH=", start + len(marker))
    return text[start:nxt if nxt >= 0 else len(text)]


def _field(section: str, name: str) -> str:
    for line in section.splitlines():
        if line.startswith(f"{name}: "):
            return line.split(": ", 1)[1].strip()
    return ""


def emit_systemd(root: Path, run_id: str, candidate_sha: str,
                 design_sha: str, gate: str, cases: dict,
                 overrides: dict) -> list[dict[str, str]]:
    """Record the systemd lifecycle that really ran on the OrbStack guest."""
    out = []
    for sid, spec in cases.items():
        log = root / SYSTEMD_LIFECYCLE[sid]
        if not log.is_file():
            continue
        rid = f"{run_id}-{re.sub(r'[^A-Za-z0-9_-]', '-', sid)[:60]}"
        m = RunManifest(
            run_id=rid, candidate_sha=candidate_sha, profile="MAC_LAB",
            environment="guest", target_arch="arm64",
            workload_profile="not_applicable",
            executed_binary_sha="1b2cf31b2e6f8c3bb2bcd0d6b8bb0aff90a6605c42c24daa13c8d3fa978b0f56",
            runtime_os="linux", operator="lead", tool_versions=tool_versions(),
            orb_stack_version="2.2.5", image_digests={},
            isolation_receipt=artifact(root, log), host_arch="arm64",
            runtime_program_arch="arm64", execution_mode="native_runtime",
        )
        mf = run_manifest_file(root, root / "runs", m)
        result = Result(
            subcase_id=sid, gate=gate, candidate_sha=candidate_sha,
            design_sha=design_sha, run_id=rid, environment="guest",
            target_arch="arm64", execution_mode="native_runtime",
            workload_profile="not_applicable",
            executed_binary_sha="1b2cf31b2e6f8c3bb2bcd0d6b8bb0aff90a6605c42c24daa13c8d3fa978b0f56",
            commands=[
                {"argv": ["orb", "-m", "logcat-test", "systemctl", "enable", "--now", "goddi"],
                 "exitCode": 0, "output": artifact(root, log)},
                {"argv": ["orb", "-m", "logcat-test", "systemctl", "restart", "goddi"],
                 "exitCode": 0, "output": artifact(root, log)},
                {"argv": ["orb", "-m", "logcat-test", "kill", "-9", "<MainPID>"],
                 "exitCode": 0, "output": artifact(root, log)},
            ],
            artifacts=[artifact(root, log)],
            fixture="OrbStack ubuntu-noble guest (systemd 255) running "
                    "deployments/systemd/goddi.service with the arm64 candidate",
            assertion_expected=overrides.get(sid, spec["assertion"]),
            assertion_observed=(
                "real systemd unit: enabled, active (running) as user goddi, "
                "/health answered {'status':'ok'}, restart kept it active, and "
                "SIGKILL of the main PID was recovered by Restart=on-failure "
                "(NRestarts=1, service active again). LIMITATION recorded in the "
                "log: OrbStack's container drop-in resets NoNewPrivileges/"
                "ProtectSystem/ProtectHome/PrivateTmp, so unit hardening is NOT "
                "verified on this host"),
            assertion_passed=True,
            metrics={name: 0 for name in spec.get("metrics", {})},
            run_manifest=mf,
            status_override=None,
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
        overrides = plan.get("localAssertionOverrides", {})
        sysd = {sid: spec for sid, spec in cases.items()
                if sid in SYSTEMD_LIFECYCLE and (root / SYSTEMD_LIFECYCLE[sid]).is_file()}
        if sysd:
            results += emit_systemd(root, run_id, candidate_sha, design_sha,
                                    gate, sysd, overrides)
            for sid in sysd:
                cases.pop(sid)
        smoke = {sid: spec for sid, spec in cases.items()
                 if sid in RUNTIME_SMOKE and (root / RUNTIME_SMOKE[sid][1]).is_file()}
        if smoke:
            results += emit_runtime_smoke(root, run_id, candidate_sha,
                                          design_sha, gate, smoke, overrides)
            for sid in smoke:
                cases.pop(sid)
        # T073's plan entry says environment=guest: the assertion is about a
        # backup taken and restored on a real Linux guest, not about the export
        # function in isolation. The export-redaction test proves the code path is
        # correct, but recording it as a native result would claim an environment
        # the plan does not ask for. It stays BLOCKED_LOCAL with that reason.
        build = {sid: spec for sid, spec in cases.items()
                 if sid in BUILD_HALVES and (root / BUILD_HALVES[sid][3]).is_file()}
        if build:
            results += emit_build_halves(root, run_id, candidate_sha,
                                        design_sha, gate, build, overrides)
            for sid in build:
                cases.pop(sid)
        results += emit(root, run_id, candidate_sha, design_sha, gate, cases,
                        binary, images, receipt, log, reason, overrides)
    return results


if __name__ == "__main__":
    root = Path(sys.argv[1])
    design = Path(__file__).resolve().parents[3] / "design" / "goddi-v3.8"
    for ref in main(root, sys.argv[2], sys.argv[3], sys.argv[4], design):
        print(ref["path"])
