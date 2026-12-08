#!/usr/bin/env python3
"""Prove the evidence gate refuses bad evidence, using real checkers.

M9 asserts the release gate rejects incomplete or inconsistent evidence. The
honest way to demonstrate that is to run the real checkers against real inputs
and record their actual verdicts -- not to describe what they would do.

Three layers:

  1. The design package's own negative-control suite (test_evidence.py) runs
     dozens of rejection controls against its checker. Running it proves the
     checker itself rejects forged, duplicate, out-of-root and mis-hashed
     artifacts.
  2. Controls against this project's real evidence index: a stale artifact
     hash, a stale candidate id and a wrong design id must each be refused for
     that specific reason.
  3. The real index, correctly built, must still be refused while subcases
     remain BLOCKED_LOCAL. A gate that accepts this evidence would be broken.
"""
from __future__ import annotations

import json
import subprocess
import sys
from pathlib import Path

TOOLS = Path(__file__).resolve().parents[2] / "design" / "goddi-v3.8" / "tools"
CHECKER = TOOLS / "check_evidence.py"
NEGATIVE_CONTROLS = TOOLS / "test_evidence.py"


def run(evidence: Path, index: Path) -> tuple[int, str]:
    proc = subprocess.run(
        [sys.executable, str(CHECKER), str(evidence), index.name],
        cwd=TOOLS, capture_output=True, text=True)
    return proc.returncode, (proc.stdout + proc.stderr).strip()


def main(evidence: Path) -> int:
    if not CHECKER.exists() or not NEGATIVE_CONTROLS.exists():
        print(f"GATE_VERIFY_FAILED: checker controls missing in {TOOLS}", file=sys.stderr)
        return 1
    failures: list[str] = []

    # Layer 1: the design package's own negative controls. This is the design
    # authority's evidence that its checker rejects forged evidence; we run it
    # rather than trusting its presence.
    nc = subprocess.run([sys.executable, str(NEGATIVE_CONTROLS)],
                        cwd=TOOLS, capture_output=True, text=True)
    if nc.returncode != 0 or "DESIGN_PASS" not in nc.stdout:
        failures.append("the design negative-control suite did not pass: "
                        + (nc.stdout + nc.stderr)[-300:])
    else:
        print("GATE_NEGATIVE_CONTROLS: " + nc.stdout.strip())

    base = json.loads((evidence / "index-partial.json").read_text())
    # The checker reads artifacts only inside the evidence root, so each
    # control index is written there and removed afterwards.
    controls = [
        ("candidateManifest-sha256",
         lambda b: b["candidateManifest"].__setitem__("sha256", "0" * 64),
         "hash mismatch"),
        ("candidateSha256",
         lambda b: b.__setitem__("candidateSha256", "0" * 64),
         "candidate"),
        ("designSha256",
         lambda b: b.__setitem__("designSha256", "0" * 64),
         "design"),
    ]
    for label, mutate, expected in controls:
        path = evidence / f"index-control-{label}.json"
        try:
            body = json.loads(json.dumps(base))
            mutate(body)
            path.write_text(json.dumps(body))
            code, out = run(evidence, path)
            if code == 0:
                failures.append(f"a corrupted {label} was accepted")
            elif expected not in out:
                failures.append(f"{label} refused for the wrong reason: {out}")
        finally:
            path.unlink(missing_ok=True)

    # Layer 3: the real index must still be refused while work is blocked.
    code, out = run(evidence, evidence / "index-partial.json")
    if code == 0:
        failures.append("incomplete evidence was accepted by the release gate")
    else:
        print(f"GATE_REFUSED: {out.splitlines()[-1]}")

    if failures:
        for f in failures:
            print(f"GATE_VERIFY_FAILED: {f}", file=sys.stderr)
        return 1
    print("GATE_VERIFY_OK: the checker's negative controls pass and the gate "
          "refuses corrupt and incomplete evidence for the right reasons")
    return 0


if __name__ == "__main__":
    sys.exit(main(Path(sys.argv[1]).resolve()))
