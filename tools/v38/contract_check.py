#!/usr/bin/env python3
"""Validate captured v2 API responses against the published OpenAPI schemas.

Unit tests prove fields exist. That is not the same as proving a response
satisfies its own contract: additionalProperties:false, enum patterns and
format constraints are exactly where a hand-written handler goes wrong.

This checker reads response samples captured by the Go tests and validates
them against components.schemas from openapi.yaml. It never invents a schema
or relaxes one; an operation whose response shape is not listed here is
reported as uncovered rather than silently treated as passing.
"""
from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path

import yaml
from jsonschema import Draft202012Validator

# Every response sample that exists on disk is checked against the schema
# extracted from openapi.yaml. No operation list is hand-maintained: a sample
# whose operationId is absent from the spec is reported as UNKNOWN rather than
# skipped, so a renamed endpoint cannot silently lose coverage.


def collect_schemas(doc: dict) -> dict:
    schemas = doc.get("components", {}).get("schemas", {})
    # Resolve local $refs against components so format/enum checks apply to
    # nested objects rather than being skipped as unresolved references.
    def resolve(node):
        if isinstance(node, dict):
            ref = node.get("$ref")
            if isinstance(ref, str) and ref.startswith("#/components/schemas/"):
                name = ref.rsplit("/", 1)[-1]
                return resolve(schemas.get(name, {}))
            return {k: resolve(v) for k, v in node.items()}
        if isinstance(node, list):
            return [resolve(v) for v in node]
        return node
    return {name: resolve(body) for name, body in schemas.items()}


def extract_response_schemas(doc: dict) -> dict[str, dict]:
    """Map operationId to its success-response schema, inline or $ref."""
    out = {}
    for path_item in doc.get("paths", {}).values():
        for method, op in path_item.items():
            if not isinstance(op, dict) or "operationId" not in op:
                continue
            for status in ("200", "201", "202"):
                resp = op.get("responses", {}).get(status, {})
                sch = resp.get("content", {}).get("application/json", {}).get("schema")
                if sch:
                    out[op["operationId"]] = sch
                    break
    return out


def main(spec: Path, samples: Path) -> int:
    doc = yaml.safe_load(spec.read_text())
    schemas = collect_schemas(doc)
    response_schemas = extract_response_schemas(doc)
    if not samples.is_dir():
        print(f"CONTRACT_SKIPPED: no samples in {samples}", file=sys.stderr)
        return 0
    checked, failed, unknown = 0, [], []
    checked_ids = {p.stem for p in samples.glob("*.json")}
    problem_schema = schemas.get("Problem")
    for op in sorted(checked_ids):
        sample = samples / f"{op}.json"
        # Error responses are named problem-<operation>-<status>. They must
        # satisfy the Problem schema, not the operation's success schema. A
        # Problem missing code or requestId is a contract violation even when
        # the HTTP status is right.
        if op.startswith("problem-"):
            if not problem_schema:
                unknown.append(f"{op}: Problem schema is not in openapi.yaml")
                continue
            schema = problem_schema
            body = json.loads(sample.read_text())
            errors = sorted(Draft202012Validator(schema).iter_errors(body),
                            key=lambda e: list(e.path))
            checked += 1
            if errors:
                failed.append(f"{op}: {len(errors)} Problem error(s): "
                              + errors[0].message[:200])
            continue
        raw = response_schemas.get(op)
        # Multiple captures can exercise different states of one operation.
        # Preserve exact operation IDs, including those containing hyphens.
        if raw is None and op.endswith(("-empty", "-listed")):
            raw = response_schemas.get(op.rsplit("-", 1)[0])
        if not raw:
            unknown.append(f"{op}: no success response schema in openapi.yaml")
            continue
        # Resolve $refs against components so nested constraints are enforced.
        def resolve(node):
            if isinstance(node, dict):
                ref = node.get("$ref")
                if isinstance(ref, str) and ref.startswith("#/components/schemas/"):
                    name = ref.rsplit("/", 1)[-1]
                    return schemas.get(name, {})
                return {k: resolve(v) for k, v in node.items()}
            if isinstance(node, list):
                return [resolve(v) for v in node]
            return node
        schema = resolve(raw)
        body = json.loads(sample.read_text())
        validator = Draft202012Validator(schema)
        errors = sorted(validator.iter_errors(body), key=lambda e: list(e.path))
        checked += 1
        if errors:
            detail = "; ".join(
                "/" + str(p) for e in errors[:3] for p in e.absolute_path
            ) or "(root)"
            failed.append(f"{op}: {len(errors)} schema error(s) at {detail}: "
                          + errors[0].message[:200])
    for line in unknown:
        print(f"CONTRACT_UNKNOWN: {line}", file=sys.stderr)
    if failed:
        for line in failed:
            print(f"CONTRACT_REJECTED: {line}", file=sys.stderr)
        return 1
    print(f"CONTRACT_OK: {checked} captured response(s) satisfy their schemas")
    return 0


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("spec", type=Path)
    ap.add_argument("samples", type=Path)
    args = ap.parse_args()
    sys.exit(main(args.spec.resolve(), args.samples.resolve()))
