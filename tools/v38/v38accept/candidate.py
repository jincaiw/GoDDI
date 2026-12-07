"""Candidate root construction: source inventory, binaries, run manifests.

A candidate is immutable: once `seal` writes the manifest, later code changes
produce a different candidateSha256 and the old evidence is archived rather
than edited. Nothing here invents a hash; every digest is computed from bytes
on disk.
"""
from __future__ import annotations

import hashlib
import json
import os
import platform
import re
import shutil
import subprocess
import sys
import unicodedata
from pathlib import Path
from typing import Iterable

DESIGN_REL = "design/goddi-v3.8"

# Directories that are never product source: VCS, dependencies, build output,
# evidence and the harness itself. Design package is a contract, not source.
EXCLUDED_DIR_NAMES = {
    ".git",
    ".agents",
    "node_modules",
    "dist",
    ".design-venv",
    ".venv",
    "__pycache__",
    "test-results",
    "playwright-report",
    ".pnpm-store",
}
EXCLUDED_TOP = {"design", "dist", "web/dist", "web-admin/dist"}
EXCLUDED_SUFFIXES = (".db", ".db-wal", ".db-shm", ".log", ".out", ".prof", ".test")
EXCLUDED_NAMES = {".DS_Store", ".worktree-owner"}


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def canonical(obj) -> bytes:
    return json.dumps(
        obj, sort_keys=True, separators=(",", ":"), ensure_ascii=False, allow_nan=False
    ).encode("utf-8")


def digest_obj(obj) -> str:
    return hashlib.sha256(canonical(obj)).hexdigest()


def is_excluded(rel: str) -> bool:
    parts = rel.split("/")
    if any(p in EXCLUDED_DIR_NAMES for p in parts):
        return True
    if rel in EXCLUDED_TOP or parts[0] in ("design",):
        return True
    if rel in EXCLUDED_NAMES or parts[-1] in EXCLUDED_NAMES:
        return True
    if rel.endswith(EXCLUDED_SUFFIXES):
        return True
    if "/web/dist/" in "/" + rel or rel.startswith("web/dist/"):
        return True
    if rel.startswith("web-admin/dist/"):
        return True
    return False


def source_inventory(root: Path) -> dict[str, str]:
    """Map repository-relative path -> sha256 for every product source file."""
    out: dict[str, str] = {}
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = sorted(d for d in dirnames if d not in EXCLUDED_DIR_NAMES)
        for name in sorted(filenames):
            full = Path(dirpath) / name
            rel = full.relative_to(root).as_posix()
            if is_excluded(rel):
                continue
            if full.is_symlink() or not full.is_file():
                continue
            out[rel] = sha256_file(full)
    # macOS path-collision rule from qa/EVIDENCE.md.
    seen: dict[str, str] = {}
    for rel in out:
        key = unicodedata.normalize("NFC", rel).casefold()
        if key in seen:
            raise SystemExit(f"source path collision: {seen[key]} vs {rel}")
        seen[key] = rel
    return out


def git_head(root: Path) -> str:
    return subprocess.run(
        ["git", "rev-parse", "HEAD"], cwd=root, capture_output=True, text=True, check=True
    ).stdout.strip()


def build_binaries(root: Path, out_dir: Path) -> dict[str, Path]:
    """Cross-build the Linux release binary for both required architectures."""
    out_dir.mkdir(parents=True, exist_ok=True)
    built: dict[str, Path] = {}
    for arch in ("amd64", "arm64"):
        target = out_dir / f"goddi-linux-{arch}"
        env = dict(os.environ)
        env.update({"GOOS": "linux", "GOARCH": arch, "CGO_ENABLED": "0"})
        cmd = [
            "go",
            "build",
            "-mod=readonly",
            "-trimpath",
            "-ldflags",
            f"-X main.Version=v38-candidate -X main.GitCommit={git_head(root)[:12]}",
            "-o",
            str(target),
            "./cmd/goddi",
        ]
        proc = subprocess.run(cmd, cwd=root, env=env, capture_output=True, text=True)
        (out_dir / f"build-{arch}.log").write_text(
            "$ " + " ".join(cmd) + "\n" + proc.stdout + proc.stderr
        )
        if proc.returncode != 0:
            raise SystemExit(f"build failed for {arch}: {proc.stderr[-2000:]}")
        built[arch] = target
    return built


def elf_arch(path: Path) -> int:
    with path.open("rb") as fh:
        head = fh.read(64)
    if len(head) != 64 or head[:4] != b"\x7fELF" or head[4:7] != b"\x02\x01\x01":
        raise SystemExit(f"{path} is not a 64-bit little-endian ELF")
    return int.from_bytes(head[18:20], "little")


ARCH_MACHINE = {"amd64": 62, "arm64": 183}


def candidate_manifest(
    root: Path,
    design_root: Path,
    evidence_root: Path,
    history_inventory: dict,
    binaries: dict[str, Path],
) -> dict:
    inv = source_inventory(root)
    inv_path = evidence_root / "source-inventory.json"
    inv_path.write_bytes(canonical(inv))

    hist_path = evidence_root / "history-inventory.json"
    hist_path.write_bytes(canonical(history_inventory))

    binary_refs = []
    for arch, path in sorted(binaries.items()):
        if elf_arch(path) != ARCH_MACHINE[arch]:
            raise SystemExit(f"ELF machine mismatch for {arch}")
        dest = evidence_root / "binaries" / path.name
        dest.parent.mkdir(parents=True, exist_ok=True)
        if path.resolve() != dest.resolve():
            shutil.copy2(path, dest)
        binary_refs.append(
            {"arch": arch, "artifact": {"path": dest.relative_to(evidence_root).as_posix(),
                                        "sha256": sha256_file(dest)}}
        )

    manifest = {
        "profile": "MAC_LAB",
        "designSha256": sha256_file(design_root / "MANIFEST.sha256"),
        "sourceInventory": {
            "path": inv_path.relative_to(evidence_root).as_posix(),
            "sha256": sha256_file(inv_path),
        },
        "sourceTreeSha256": digest_obj(inv),
        "historyInventory": {
            "path": hist_path.relative_to(evidence_root).as_posix(),
            "sha256": sha256_file(hist_path),
        },
        "binaries": binary_refs,
        "headCommit": git_head(root),
    }
    manifest["candidateSha256"] = digest_obj(manifest)
    path = evidence_root / "candidate-manifest.json"
    path.write_bytes(canonical(manifest))
    return manifest


def tool_versions() -> dict:
    def run(argv: list[str]) -> str:
        try:
            p = subprocess.run(argv, capture_output=True, text=True, timeout=120)
            return (p.stdout or p.stderr).strip().splitlines()[0]
        except Exception as exc:  # noqa: BLE001 - recorded as text, never invented
            return f"unavailable: {exc}"

    return {
        "go": run(["go", "version"]),
        "node": run(["node", "--version"]),
        "pnpm": run(["pnpm", "--version"]),
        "python": run(["python3", "--version"]),
        "docker": run(["docker", "--version"]),
        "orbstack": run(["orb", "--version"]),
        "os": f"{platform.system()} {platform.release()} {platform.machine()}",
    }


if __name__ == "__main__":  # tiny self-check, no side effects beyond a temp dir
    import tempfile

    with tempfile.TemporaryDirectory() as td:
        tmp = Path(td)
        (tmp / "a.txt").write_text("x")
        assert source_inventory(tmp) == {"a.txt": sha256_file(tmp / "a.txt")}
        assert digest_obj({"b": 1, "a": 2}) == digest_obj({"a": 2, "b": 1})
    print("candidate self-check ok")
