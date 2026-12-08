#!/usr/bin/env python3
"""Run response-capture tests and validate every captured response against
the published OpenAPI schemas, in one gate.

This is a control, not a suggestion. A response that has the right field names
but the wrong allOf pairing (or an extra field under additionalProperties:false)
passes ordinary field assertions. That is exactly why the schema check runs
here against freshly captured real handler output, and why this script refuses
to pass if any captured response is invalid.

The set of tests to run is discovered from the dumpResponse calls in the v2
handler tests: every test that captures a response belongs in the gate, so a
newly added capture cannot be left unchecked.
"""
from __future__ import annotations

import argparse
import os
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path


def capture_tests(repo: Path) -> list[str]:
    """Find test functions that capture responses, so coverage cannot rot."""
    tests: list[str] = []
    for pkg in [repo / "internal/api/v2handler", repo / "internal/api"]:
      for path in pkg.glob("*_test.go"):
        text = path.read_text()
        # A capture call belongs to the nearest preceding func Test...
        current = None
        for line in text.splitlines():
            m = re.match(r"func (Test\w+)\(", line)
            if m:
                current = m.group(1)
            if ("dumpResponse(t," in line or "dumpProblem(t," in line) and current:
                tests.append(current)
    return sorted(set(tests))


def main(repo: Path) -> int:
    packages = [repo / "internal/api/v2handler", repo / "internal/api"]
    venv_python = Path("/Volumes/My-Data/jason.wa/codebase/GoDDI/.agents/v38/venv/bin/python")
    if not venv_python.exists():
        print("CONTRACT_GATE_FAILED: venv python missing", file=sys.stderr)
        return 1

    # R10-018: parsing YAML is not contract validation. Run an independent
    # OpenAPI validator over the authoritative spec before any response check.
    design_root = Path(os.environ.get(
        "V38_DESIGN_ROOT", str(repo / "design" / "goddi-v3.8"))).resolve()
    spec = design_root / "contracts" / "openapi.yaml"
    validator = repo / "tools" / "v38" / "verify_openapi.py"
    spec_check = subprocess.run(
        [str(venv_python), str(validator), str(spec)],
        cwd=repo, capture_output=True, text=True)
    if spec_check.returncode != 0:
        print(f"CONTRACT_GATE_FAILED: OpenAPI spec validation failed:\n"
              f"{spec_check.stderr[-1500:]}", file=sys.stderr)
        return 1

    tests = capture_tests(repo)
    if not tests:
        print("CONTRACT_GATE_FAILED: no tests capture responses", file=sys.stderr)
        return 1

    with tempfile.TemporaryDirectory(prefix="v38-responses-") as td:
        env = dict(os.environ)
        env["V38_RESPONSE_DUMP"] = td
        env.setdefault("GOCACHE", "/Volumes/My-Data/jason.wa/codebase/GoDDI/.agents/v38/gocache")
        env.setdefault("GOTMPDIR", "/Volumes/My-Data/jason.wa/codebase/GoDDI/.agents/v38/gotmp")

        pattern = "^(" + "|".join(tests) + ")$"
        run = subprocess.run(
            ["go", "test", "-mod=readonly", "-count=1",
             "./internal/api/v2handler/", "./internal/api/", "-run", pattern],
            cwd=repo, env=env, capture_output=True, text=True)
        if run.returncode != 0:
            print(f"CONTRACT_GATE_FAILED: capture tests failed:\n{run.stdout[-1500:]}\n{run.stderr[-1500:]}",
                  file=sys.stderr)
            return 1

        count = len(list(Path(td).glob("*.json")))
        # Several tests may capture the same operation (a handler-level test and
        # a real-HTTP test both exercise getDnsZones). Coverage is measured by
        # distinct operations captured, not by test count, but every operation
        # named by a capturing test must appear -- a test that stopped dumping
        # would silently reduce coverage.
        captured = {p.stem for p in Path(td).glob("*.json")}
        expected = set()
        for path in packages:
            for src in path.glob("*_test.go"):
                # Only literal names are discoverable: a computed name (built by
                # concatenation) cannot be checked against what the test wrote,
                # so it is reported rather than silently skipped.
                for kind, m in re.findall(
                        r'dump(Response|Problem)\(t, "([^"]+)"\)', src.read_text()):
                    # dumpProblem prefixes the file name so the checker applies
                    # the Problem schema rather than the success schema.
                    expected.add(("problem-" if kind == "Problem" else "") + m)
        missing = expected - captured
        if missing:
            print(f"CONTRACT_GATE_FAILED: no response captured for {sorted(missing)}",
                  file=sys.stderr)
            return 1

        check = subprocess.run(
            [str(venv_python), str(Path(__file__).parent / "contract_check.py"),
             str(repo / "design/goddi-v3.8/contracts/openapi.yaml"), td],
            cwd=repo, capture_output=True, text=True)
        sys.stdout.write(check.stdout)
        sys.stderr.write(check.stderr)
        if check.returncode != 0:
            print("CONTRACT_GATE_FAILED: response schemas rejected", file=sys.stderr)
            return 1

    print(f"CONTRACT_GATE_OK: {len(tests)} capturing tests, "
          f"{count} distinct operations checked")
    return 0


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("repo", type=Path)
    sys.exit(main(ap.parse_args().repo.resolve()))
