#!/usr/bin/env python3
"""Rebuild the partial evidence index so every artifact reference carries the
hash of the file as it exists now.

The index is what the official checker reads. An index whose recorded hashes
no longer match the files is not merely stale: the checker rejects the whole
run, so a candidate that was re-frozen without rebuilding the index has no
verifiable evidence at all. This script exists so that cannot happen silently.

It does not decide whether a result is valid -- that is the checker's job. It
only makes the index describe the files that are actually present.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import sys
from pathlib import Path


def digest(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def artifact_ref(root: Path, path: Path) -> dict[str, str]:
    return {"path": path.relative_to(root).as_posix(), "sha256": digest(path)}


def main(evidence_root: Path) -> int:
    manifest_path = evidence_root / "candidate-manifest.json"
    if not manifest_path.exists():
        print("INDEX_BUILD_FAILED: candidate-manifest.json is missing", file=sys.stderr)
        return 1
    manifest = json.loads(manifest_path.read_text())
    candidate = manifest["candidateSha256"]
    design = manifest["designSha256"]

    results_dir = evidence_root / "results"
    if not results_dir.is_dir():
        print("INDEX_BUILD_FAILED: results/ is missing", file=sys.stderr)
        return 1

    # Every result file belongs to exactly one candidate. A file written for a
    # different candidate is not evidence for this one, so it is excluded rather
    # than silently carried over.
    results: list[dict[str, str]] = []
    foreign: list[str] = []
    for path in sorted(results_dir.rglob("*.json")):
        try:
            body = json.loads(path.read_text())
        except (json.JSONDecodeError, UnicodeDecodeError):
            foreign.append(f"{path.name}: unreadable")
            continue
        if body.get("candidateSha256") != candidate:
            foreign.append(f"{path.name}: candidate {body.get('candidateSha256')}")
            continue
        results.append(artifact_ref(evidence_root, path))

    history_path = evidence_root / "history-inventory.json"
    index = {
        "version": "3.8-READY",
        "scope": "LOCAL_ONLY",
        "candidateSha256": candidate,
        "designSha256": design,
        "candidateManifest": artifact_ref(evidence_root, manifest_path),
        "historyInventory": artifact_ref(evidence_root, history_path),
        "results": results,
    }
    out = evidence_root / "index-partial.json"
    out.write_text(json.dumps(index, ensure_ascii=False, sort_keys=True, indent=1))

    print(f"INDEX_BUILT: {len(results)} results for candidate {candidate[:16]}")
    if foreign:
        print(f"INDEX_EXCLUDED: {len(foreign)} file(s) not bound to this candidate",
              file=sys.stderr)
        for line in foreign[:10]:
            print(f"  {line}", file=sys.stderr)
    return 0


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("evidence_root", type=Path)
    sys.exit(main(ap.parse_args().evidence_root))
