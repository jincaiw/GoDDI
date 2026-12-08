#!/usr/bin/env python3
"""Validate a published OpenAPI document with an independent validator.

R10-018 forbids treating "YAML parsed" as "contract valid". This gate loads
the document with PyYAML and then runs openapi-spec-validator; a missing
validator or any schema error exits non-zero. A deliberately broken copy must
also fail, so the gate proves its own nonzero behavior.
"""
from __future__ import annotations

import sys
from pathlib import Path

import yaml

try:
    from openapi_spec_validator import validate_spec
except ImportError as exc:  # pragma: no cover - environment failure is a hard gate
    print(f"R10_018_FAILED: independent OpenAPI validator missing: {exc}", file=sys.stderr)
    raise SystemExit(2)


def check(path: Path) -> int:
    try:
        spec = yaml.safe_load(path.read_text())
    except Exception as exc:
        print(f"R10_018_FAILED: YAML parse error in {path}: {exc}", file=sys.stderr)
        return 1
    try:
        validate_spec(spec)
    except Exception as exc:
        print(f"R10_018_FAILED: OpenAPI validation error in {path}: {exc}", file=sys.stderr)
        return 1
    return 0


def main() -> int:
    if len(sys.argv) != 2:
        print("usage: verify_openapi.py <openapi.yaml>", file=sys.stderr)
        return 2
    path = Path(sys.argv[1])
    if not path.is_file():
        print(f"R10_018_FAILED: missing {path}", file=sys.stderr)
        return 1
    return check(path)


if __name__ == "__main__":
    raise SystemExit(main())
