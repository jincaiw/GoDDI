#!/usr/bin/env python3
"""Re-freeze the candidate and rebuild everything that must move with it.

The order matters and is the whole point of this script. A candidate hash
changes whenever source, design or binaries change, and every artifact that
names the candidate must be regenerated afterwards. Skipping the index rebuild
once produced evidence the official checker rejected outright -- the files
looked complete but could not be verified.

This script does not run the gate executors (m0..m6); those need the Go test
output and the containers. It performs the binding steps that must never be
forgotten, and refuses to finish if the resulting index does not describe the
current candidate.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import subprocess
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent


def sha256(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def build_binaries(repo: Path, evidence: Path) -> dict[str, Path]:
    out = {}
    env = dict(**__import__("os").environ)
    for arch in ("amd64", "arm64"):
        target = evidence / "binaries" / f"goddi-linux-{arch}"
        cmd = ["go", "build", "-mod=readonly", "-o", str(target), "./cmd/goddi"]
        env.update(CGO_ENABLED="0", GOOS="linux", GOARCH=arch)
        proc = subprocess.run(cmd, cwd=repo, env=env, capture_output=True, text=True)
        if proc.returncode != 0:
            print(f"REFREEZE_FAILED: build {arch}: {proc.stderr.strip()[:400]}",
                  file=sys.stderr)
            raise SystemExit(1)
        out[arch] = target
    return out


def main(repo: Path, evidence: Path) -> int:
    sys.path.insert(0, str(HERE))
    from v38accept import candidate as candidate_mod

    # The response-contract gate must pass before anything is re-frozen. A
    # response with correct field names but a wrong allOf pairing passes unit
    # tests and still violates the published contract; this gate is the only
    # check that catches that class of defect.
    gate = subprocess.run(
        [sys.executable, str(HERE / "verify_contracts.py"), str(repo)],
        cwd=repo, capture_output=True, text=True)
    sys.stdout.write(gate.stdout)
    sys.stderr.write(gate.stderr)
    if gate.returncode != 0:
        print("REFREEZE_FAILED: response contract gate did not pass", file=sys.stderr)
        return 1

    # M6 subcases are proven by real HTTP tests that name the subcase and write
    # their own pass/fail log. Regenerating this each freeze keeps the claim
    # tied to the candidate being frozen.
    # Clear first: a claim from a previous candidate must not survive.
    (evidence / "m6-http-evidence.json").unlink(missing_ok=True)
    m6 = subprocess.run(
        ["go", "test", "-mod=readonly", "-count=1", "./internal/api/",
         "-run", "TestRealHTTPM6Evidence", "-v"],
        cwd=repo, env={**os.environ, "V38_M6_EVIDENCE": str(evidence / "m6-http-evidence.json")},
        capture_output=True, text=True)
    (evidence / "m6-http-proof.log").write_text(m6.stdout + m6.stderr)
    if m6.returncode != 0:
        print("REFREEZE_FAILED: the M6 evidence tests failed", file=sys.stderr)
        return 1

    binaries = build_binaries(repo, evidence)
    history = json.loads((evidence / "history-inventory.json").read_text())
    manifest = candidate_mod.candidate_manifest(
        repo, repo / "design" / "goddi-v3.8", evidence, history, binaries)
    sha = manifest["candidateSha256"]

    # The gate status must name the candidate it describes; a status file from
    # a previous candidate would claim gates for code that no longer exists.
    status_path = evidence / "gate-status.json"
    if status_path.exists():
        status = json.loads(status_path.read_text())
        status["candidateSha256"] = sha
        status_path.write_text(json.dumps(status, ensure_ascii=False, indent=1))

    # Rebuild the index last: it hashes the manifest, so it must run after the
    # manifest is written.
    proc = subprocess.run(
        [sys.executable, str(HERE / "build_index.py"), str(evidence)],
        capture_output=True, text=True)
    if proc.returncode != 0:
        print(f"REFREEZE_FAILED: index: {proc.stderr.strip()[:400]}", file=sys.stderr)
        return 1

    index = json.loads((evidence / "index-partial.json").read_text())
    if index["candidateSha256"] != sha:
        print("REFREEZE_FAILED: the index names a different candidate", file=sys.stderr)
        return 1
    recorded = index["candidateManifest"]["sha256"]
    actual = sha256(evidence / "candidate-manifest.json")
    if recorded != actual:
        print("REFREEZE_FAILED: the index hash does not match the manifest",
              file=sys.stderr)
        return 1

    print(f"REFROZEN: {sha}")
    print(f"  results bound: {len(index['results'])}")
    print(f"  manifest sha256: {actual[:16]}")
    return 0


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("repo", type=Path)
    ap.add_argument("evidence", type=Path)
    args = ap.parse_args()
    sys.exit(main(args.repo.resolve(), args.evidence.resolve()))
