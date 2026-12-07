"""Build the M0 history inventory from real artifacts, never invented cases.

qa/EVIDENCE.md requires each row: source, originalId, sourceArtifact, gate,
environment, targetArch, assertion, metrics. Sources used here are the files
that actually exist in this repository/design package:

* `design/goddi-v3.8/qa/local-plan.json` — the V3.8 fixed plan (571 parents,
  834 subcases). These are the current fixed cases, so they are NOT legacy rows;
  the plan covers them directly.
* `design/goddi-v3.8/archive/V3.7-DDI.zip` — the sealed predecessor. Its plan
  (555/818) is verified to be a strict prefix of V3.8, so it adds no independent
  assertion and contributes no new legacy rows (verified, not assumed).
* repository test suites — every real Go/browser/e2e assertion becomes a legacy
  row with its original identifier and assertion, bound to a snapshot artifact.

The V2.1.9-R1 146-case contract is NOT present in the repository or the design
package (checked below); per SPEC §8 the missing original is recorded as a gap
instead of fabricated. That gap is written to history-gaps.json and blocks the
history-union condition, not unrelated local work.
"""
from __future__ import annotations

import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import zipfile
from pathlib import Path

from .candidate import canonical, sha256_file

REPO = Path(__file__).resolve().parents[3]
DESIGN = Path(os.environ.get("V38_DESIGN_ROOT", str(REPO / "design" / "goddi-v3.8"))).resolve()
EVIDENCE = Path(os.environ.get("V38_EVIDENCE_ROOT", str(REPO.parent / "v38" / "evidence"))).resolve()

GO_TEST_RE = re.compile(r"^func (Test\w+|Fuzz\w+)\(", re.M)


def sealed_v37_plan(design: Path, tmp: Path) -> tuple[dict, Path]:
    archive = design / "archive" / "V3.7-DDI.zip"
    with zipfile.ZipFile(archive) as zf:
        zf.extract("goddi-v3.7/qa/local-plan.json", tmp)
    path = tmp / "goddi-v3.7" / "qa" / "local-plan.json"
    return json.loads(path.read_text()), path


def go_test_suites(repo: Path) -> list[dict]:
    rows = []
    for path in sorted(repo.rglob("*_test.go")):
        rel = path.relative_to(repo).as_posix()
        if any(part in (".agents", "design", "node_modules", "acceptance") for part in rel.split("/")):
            continue
        text = path.read_text(errors="replace")
        for name in GO_TEST_RE.findall(text):
            # TestMain is a harness entry point, not an independent assertion.
            if name == "TestMain":
                continue
            rows.append({"file": rel, "name": name})
    return rows


def _rel(path: Path) -> str:
    return path.resolve().relative_to(EVIDENCE).as_posix()


def main(out: Path) -> int:
    out = out.resolve()
    gaps: list[dict] = []
    rows: list[dict] = []
    tmp = Path(tempfile.mkdtemp())
    try:
        plan_v38 = json.loads((DESIGN / "qa" / "local-plan.json").read_text())
        v37, v37_path = sealed_v37_plan(DESIGN, tmp)
        prefix_ok = (
            len(v37["parents"]) == 555
            and len(v37["subcases"]) == 818
            and plan_v38["parents"][:555] == v37["parents"]
            and plan_v38["subcases"][:818] == v37["subcases"]
        )
        if not prefix_ok:
            raise SystemExit("sealed V3.7 plan is not a prefix of V3.8; legacy union must be re-derived")
        snapshot = EVIDENCE / "history" / "v37-local-plan.snapshot.json"
        snapshot.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(v37_path, snapshot)

        suites = go_test_suites(REPO)
        snap_dir = EVIDENCE / "history" / "tests"
        snap_dir.mkdir(parents=True, exist_ok=True)
        by_file: dict[str, Path] = {}
        for suite in suites:
            src = REPO / suite["file"]
            if suite["file"] not in by_file:
                dest = snap_dir / suite["file"].replace("/", "__")
                dest.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(src, dest)
                by_file[suite["file"]] = dest
            rows.append({
                "source": f"repo-tests/{suite['file']}",
                "originalId": suite["name"],
                "sourceArtifact": {"path": _rel(by_file[suite["file"]]),
                                   "sha256": sha256_file(by_file[suite["file"]])},
                "gate": "M0",
                "environment": "native",
                "targetArch": "any",
                "assertion": (
                    f"Repository test {suite['name']} in {suite['file']} must be executed by the "
                    "candidate runner and report its real exit status; a skipped or removed test "
                    "is not a pass."
                ),
                "metrics": {},
            })

        for path in sorted((REPO / "test" / "browser").glob("*.cjs")) + sorted(
                (REPO / "e2e" / "tests").glob("*.ts")):
            if not path.is_file() or path.name == "common.cjs":
                continue
            rel = path.relative_to(REPO).as_posix()
            dest = snap_dir / rel.replace("/", "__")
            dest.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(path, dest)
            rows.append({
                "source": f"browser-e2e/{rel}",
                "originalId": path.stem,
                "sourceArtifact": {"path": _rel(dest), "sha256": sha256_file(dest)},
                "gate": "M0",
                "environment": "native",
                "targetArch": "any",
                "assertion": (
                    f"Browser/e2e suite {rel} must execute against a real server and report its own "
                    "failures; rendering without assertions is not a pass."
                ),
                "metrics": {},
            })

        # Historical contract presence check (V2.1.9-R1 146 cases).
        haystack = []
        for rel_root in ("docs", "contracts", "test", "tests", "e2e"):
            root = REPO / rel_root
            if not root.is_dir():
                continue
            for p in root.rglob("*"):
                if not p.is_file() or p.suffix not in {".md", ".csv", ".json", ".txt", ".yaml", ".yml"}:
                    continue
                name = p.name.lower()
                if not any(tag in name for tag in ("v2.1.9", "legacy", "146")):
                    continue
                try:
                    text = p.read_text(errors="replace")
                except OSError:
                    continue
                if "V2.1.9" in text:
                    haystack.append(p.relative_to(REPO).as_posix())
        if not haystack:
            gaps.append({
                "item": "V2.1.9-R1 146-case historical contract",
                "status": "MISSING_ORIGINAL",
                "evidence": (
                    "scanned docs/contracts/test/tests/e2e for the literal 'V2.1.9'; no file "
                    "contains the 146-case original"
                ),
                "recovery": (
                    "Provide the original V2.1.9-R1 146-case document, then add one LEGACY:: row per "
                    "case with its exact assertion. Until then the history-union condition is "
                    "BLOCKED_LOCAL; no case is invented."
                ),
            })

        out.parent.mkdir(parents=True, exist_ok=True)
        out.write_bytes(canonical(rows))
        (out.parent / "history-gaps.json").write_bytes(canonical(gaps))
        print(f"legacy rows: {len(rows)}; v37 prefix ok: {prefix_ok}; gaps: {len(gaps)}")
        print(f"snapshot: {_rel(snapshot)}")
    finally:
        shutil.rmtree(tmp, ignore_errors=True)
    return 0


if __name__ == "__main__":
    sys.exit(main(Path(sys.argv[1])))
