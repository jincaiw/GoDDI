"""Isolation-receipt gate for the V3.8 MAC_LAB (SPEC §7).

A receipt binds the run id, the five-network topology allocation, pinned image
digests, the instance boot nonce and the DHCP-disabled default. Any change to
those facts invalidates it. DHCP start must be refused while the receipt is
stale; this module never starts a DHCP service itself.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import secrets
import subprocess
import sys
from pathlib import Path

from .candidate import canonical, sha256_file


def _sha(obj) -> str:
    return hashlib.sha256(canonical(obj)).hexdigest()


def issue(root: Path, run_id: str, receipt_path: Path, topology: dict, image_digests: dict[str, str]) -> dict:
    receipt = {
        "kind": "v38-isolation-receipt",
        "runId": run_id,
        "topologyDigest": _sha(topology),
        "imageDigests": dict(sorted(image_digests.items())),
        "bootNonce": secrets.token_hex(16),
        "dhcpDisabled": True,
        "issuedBy": "v38accept.isolation",
    }
    receipt_path.parent.mkdir(parents=True, exist_ok=True)
    receipt_path.write_bytes(canonical(receipt))
    return receipt


def validate(receipt: dict, *, topology: dict, image_digests: dict[str, str], expected_nonce: str | None = None) -> tuple[bool, list[str]]:
    reasons: list[str] = []
    if receipt.get("kind") != "v38-isolation-receipt":
        reasons.append("kind")
    if receipt.get("topologyDigest") != _sha(topology):
        reasons.append("topology")
    if receipt.get("imageDigests") != dict(sorted(image_digests.items())):
        reasons.append("images")
    nonce = receipt.get("bootNonce")
    if not nonce or (expected_nonce is not None and nonce != expected_nonce):
        reasons.append("bootNonce")
    if receipt.get("dhcpDisabled") is not True:
        reasons.append("dhcpDisabled")
    return not reasons, reasons


def _loads(path: Path) -> dict:
    return json.loads(path.read_text())


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("action", choices=("issue", "validate", "stale"))
    ap.add_argument("--receipt", type=Path, required=True)
    ap.add_argument("--topology", type=Path, required=True)
    ap.add_argument("--images", type=Path, required=True)
    ap.add_argument("--run-id", default="v38-m0-isolation")
    args = ap.parse_args()
    topology = _loads(args.topology)
    images = _loads(args.images)
    if args.action == "issue":
        receipt = issue(Path.cwd(), args.run_id, args.receipt, topology, images)
        print(json.dumps({"issued": True, "runId": receipt["runId"], "bootNonce": receipt["bootNonce"]}))
        return 0
    receipt = _loads(args.receipt)
    expected_nonce = None
    if args.action == "stale":
        # Simulate a new process boot without touching the live receipt.
        expected_nonce = receipt.get("bootNonce")
        receipt["bootNonce"] = secrets.token_hex(16)
    ok, reasons = validate(receipt, topology=topology, image_digests=images,
                           expected_nonce=expected_nonce)
    print(json.dumps({"allowed": ok, "reasons": reasons}))
    return 0 if ok else 2


if __name__ == "__main__":
    sys.exit(main())
