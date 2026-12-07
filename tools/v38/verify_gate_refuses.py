#!/usr/bin/env python3
"""Prove the official evidence checker refuses the current evidence.

M9 asserts the release gate rejects incomplete or inconsistent evidence. The
way to demonstrate that honestly is to run the official checker against real
evidence and record its actual verdict -- not to describe what it would do.

Two facts are recorded:
  1. A stale index (hashes that no longer match the files) is rejected with a
     hash mismatch. This is a real failure mode: re-freezing a candidate
     without rebuilding the index leaves evidence that cannot be verified.
  2. The current index, correctly built, is still rejected because subcases
     remain BLOCKED_LOCAL. The gate refusing incomplete work is the gate
     working.
"""
from __future__ import annotations

import json
import subprocess
import sys
from pathlib import Path

TOOLS = Path(__file__).resolve().parents[2] / "design" / "goddi-v3.8" / "tools"
CHECKER = TOOLS / "check_evidence.py"


def run(evidence: Path, index: Path) -> tuple[int, str]:
    proc = subprocess.run(
        [sys.executable, str(CHECKER), str(evidence), index.name],
        cwd=TOOLS, capture_output=True, text=True)
    return proc.returncode, (proc.stdout + proc.stderr).strip()


def main(evidence: Path) -> int:
    if not CHECKER.exists():
        print(f"GATE_VERIFY_FAILED: {CHECKER} is missing", file=sys.stderr)
        return 1
    failures: list[str] = []

    # Control 1: an index whose recorded hash no longer matches the file must be
    # refused. Otherwise a re-frozen candidate could pass on stale hashes.
    # The checker only reads artifacts inside the evidence root, so the control
    # index is written there and removed afterwards.
    stale = evidence / "index-stale-control.json"
    try:
        body = json.loads((evidence / "index-partial.json").read_text())
        body["candidateManifest"]["sha256"] = "0" * 64
        stale.write_text(json.dumps(body))
        code, out = run(evidence, stale)
        if code == 0:
            failures.append("a stale index hash was accepted")
        elif "hash mismatch" not in out:
            failures.append(f"stale index refused for the wrong reason: {out}")
    finally:
        stale.unlink(missing_ok=True)

    # Control 2: the real index. It must be refused while work remains blocked.
    code, out = run(evidence, evidence / "index-partial.json")
    if code == 0:
        failures.append("incomplete evidence was accepted by the release gate")
    else:
        print(f"GATE_REFUSED: {out.splitlines()[-1]}")

    if failures:
        for f in failures:
            print(f"GATE_VERIFY_FAILED: {f}", file=sys.stderr)
        return 1
    print("GATE_VERIFY_OK: the release gate refuses a stale index and incomplete evidence")
    return 0


if __name__ == "__main__":
    sys.exit(main(Path(sys.argv[1]).resolve()))
