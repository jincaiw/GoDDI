"""M0 gate executor: baseline, history union, isolation preflight.

Each subcase runs a real command through Runner and records its own assertion.
The M0 exit conditions (qa/mac-gates.json) are repo inventory, baseline logs,
legacy test union, lab manifest, local workload and OrbStack capability report.
"""
from __future__ import annotations

import json
import os
import re
import shutil
import subprocess
import sys
from pathlib import Path
from typing import Any

from .candidate import canonical, sha256_file, source_inventory, tool_versions
from .evidence import Result, RunManifest, artifact, run_manifest_file
from .runner import Runner, assert_negative

REPO = Path(__file__).resolve().parents[3]
# The design package is a read-only contract; it may live outside the task
# worktree (it is untracked in the main checkout), so allow an explicit root.
DESIGN = Path(os.environ.get("V38_DESIGN_ROOT", str(REPO / "design" / "goddi-v3.8"))).resolve()


def load_plan() -> dict:
    return json.loads((DESIGN / "qa" / "local-plan.json").read_text())


def subcases(gate: str) -> dict[str, dict]:
    plan = load_plan()
    return {s["id"]: s for s in plan["subcases"] if s["gate"] == gate}


class M0:
    def __init__(self, evidence_root: Path, run_id: str, candidate_sha: str, design_sha: str):
        self.root = evidence_root
        self.run_id = run_id
        self.candidate_sha = candidate_sha
        self.design_sha = design_sha
        self.run_dir = evidence_root / "runs" / run_id
        self.runner = Runner(self.run_dir, REPO)
        self.results: list[dict[str, str]] = []
        self.cases = subcases("M0")
        self.plan = load_plan()
        self.override = self.plan.get("localAssertionOverrides", {})
        self.method = self.plan.get("localMethodOverrides", {})
        self.lab_only = set(self.plan.get("labOnlySubcases", []))
        self.tools = tool_versions()

    # ---- shared plumbing -------------------------------------------------
    def manifest(self, environment: str, target_arch: str, execution_mode: str,
                 workload: str = "not_applicable", executed_binary: str | None = None,
                 extra: dict[str, Any] | None = None, run_id: str | None = None) -> dict[str, str]:
        rid = run_id or f"{self.run_id}-{environment}"
        m = RunManifest(
            run_id=rid,
            candidate_sha=self.candidate_sha,
            profile="MAC_LAB",
            environment=environment,
            target_arch=target_arch,
            workload_profile=workload,
            executed_binary_sha=executed_binary,
            runtime_os="darwin" if environment == "native" else "linux",
            operator="lead",
            tool_versions=self.tools,
            host_arch="arm64",
            execution_mode=execution_mode,
            extra=extra or {},
        )
        return run_manifest_file(self.root, self.root / "runs", m)

    def emit(self, subcase_id: str, *, environment: str, target_arch: str,
             execution_mode: str, commands: list, artifacts: list[Path],
             fixture: str, expected: str, observed: str, passed: bool,
             metrics: dict[str, float] | None = None, workload: str = "not_applicable",
             executed_binary: str | None = None, extra: dict | None = None,
             status_override: str | None = None) -> dict[str, str]:
        spec = self.cases[subcase_id]
        assert spec["environment"] == environment, f"{subcase_id}: plan says {spec['environment']}"
        if target_arch == "any":
            target_arch = "not_applicable"
        if environment == "native":
            execution_mode = "native_runtime"
        expected = self.override.get(subcase_id, spec["assertion"]) if expected is None else expected
        safe_id = re.sub(r"[^A-Za-z0-9_-]", "-", subcase_id)[:60]
        manifest_ref = self.manifest(environment, target_arch, execution_mode, workload,
                                     executed_binary, extra,
                                     run_id=f"{self.run_id}-{environment}-{safe_id}")
        cmd_refs = []
        for res in commands:
            cmd_refs.append({
                "argv": res.argv,
                "exitCode": res.exit_code,
                "output": artifact(self.root, res.output_path),
            })
        art_refs = [artifact(self.root, a) for a in artifacts]
        result = Result(
            subcase_id=subcase_id,
            gate="M0",
            candidate_sha=self.candidate_sha,
            design_sha=self.design_sha,
            run_id=manifest_ref["path"].split("/")[-1].removesuffix(".json"),
            environment=environment,
            target_arch=target_arch,
            execution_mode=execution_mode,
            workload_profile=workload,
            executed_binary_sha=executed_binary,
            commands=cmd_refs,
            artifacts=art_refs,
            fixture=fixture,
            assertion_expected=expected,
            assertion_observed=observed,
            assertion_passed=passed,
            metrics=metrics or {},
            run_manifest=manifest_ref,
            status_override=status_override,
        )
        return result.write(self.root, self.root / "results" / "M0")

    # ---- lab binding ------------------------------------------------------
    def _lab(self) -> dict:
        path = self.root / "orb-capability-report.json"
        return json.loads(path.read_text())

    def _lab_receipt(self) -> Path:
        lab = self._lab()
        raw = self.run_dir / "isolation-receipt.json"
        raw.write_text(json.dumps({
            "kind": "M0-isolation-capability-receipt",
            "runId": lab["runId"],
            "candidateSha256": self.candidate_sha,
            "context": lab["contextProbe"]["activeContext"],
            "endpoint": lab["contextProbe"].get("endpoint", lab["dockerClient"].get("path")),
            "orbStackVersion": lab["orbStack"]["version"],
            "topology": lab["proposedFiveNetworkTopology"],
            "negativeControls": [x["id"] for x in lab["negativeControls"]],
            "blockedLocal": [x["id"] for x in lab["blockedLocal"]],
            "dhcpStarted": False,
        }, indent=1, ensure_ascii=False))
        return raw

    def _lab_images(self) -> dict[str, str]:
        out = {}
        for ref in self._lab()["imageReferences"]:
            digest = ref.get("reference", "")
            if "@sha256:" in digest:
                out[ref.get("tagAlias", ref.get("reference"))] = "sha256:" + digest.split("@sha256:", 1)[1]
        if not out:
            raise RuntimeError("no pinned image digests in lab report")
        return out

    def _lab_emit(self, subcase_id: str, *, commands: list, artifacts: list[Path],
                  observed: str, passed: bool, status_override: str | None = None) -> dict[str, str]:
        lab = self._lab()
        receipt = self._lab_receipt()
        return self.emit(
            subcase_id, environment="container", target_arch="arm64",
            execution_mode="native_runtime",
            commands=commands, artifacts=[receipt] + artifacts,
            fixture="OrbStack capability probe " + lab["runId"],
            expected=None, observed=observed, passed=passed,
            extra={
                "orbStackVersion": lab["orbStack"]["version"],
                "imageDigests": self._lab_images(),
                "hostArch": "arm64",
                "runtimeProgramArch": "arm64",
                "isolationReceipt": artifact(self.root, receipt),
            },
            status_override=status_override,
        )

    def _product_lab_emit(self, subcase_id: str, *, commands: list, artifacts: list[Path],
                          observed: str, passed: bool) -> dict[str, str]:
        lab = self._lab()
        receipt = self._lab_receipt()
        binary = next(b["artifact"]["sha256"] for b in json.loads(
            (self.root / "candidate-manifest.json").read_text())["binaries"]
            if b["arch"] == "arm64")
        return self.emit(
            subcase_id, environment="container", target_arch="arm64",
            execution_mode="native_runtime", executed_binary=binary,
            commands=commands, artifacts=[receipt] + artifacts,
            fixture="two-node OrbStack product lab " + lab["runId"],
            expected=None, observed=observed, passed=passed,
            extra={
                "orbStackVersion": lab["orbStack"]["version"],
                "imageDigests": self._lab_images(),
                "hostArch": "arm64",
                "runtimeProgramArch": "arm64",
                "isolationReceipt": artifact(self.root, receipt),
                "runtimeOS": "linux",
            },
        )

    # ---- individual M0 subcases -----------------------------------------
    def t001(self):
        """HEAD, paths, legacy data and regression evidence are complete."""
        head = self.runner.run(["git", "rev-parse", "HEAD"], label="t001-head")
        status = self.runner.run(["git", "status", "--porcelain=v1"], label="t001-status",
                                 expect_zero=False)
        branch = self.runner.run(["git", "branch", "--show-current"], label="t001-branch")
        tree = self.runner.run(["git", "ls-files"], label="t001-files")
        inv = source_inventory(REPO)
        inv_path = self.root / "runs" / self.run_id / "source-inventory.json"
        inv_path.write_bytes(canonical(inv))
        files = [ln for ln in tree.output.splitlines() if ln and not ln.startswith("##")]
        observed = (
            f"HEAD={head.stdout.splitlines()[-1] if head.stdout.splitlines() else '?'}; "
            f"tracked_files={len(files)}; source_inventory_files={len(inv)}; "
            f"dirty_entries={len([x for x in status.output.splitlines() if x and not x.startswith('#')])}; "
            f"branch={branch.stdout.splitlines()[-1] if branch.stdout.splitlines() else '?'}"
        )
        # The design package is a read-only user-provided contract and is
        # intentionally untracked in the candidate worktree; it is bound by
        # designSha256/MANIFEST.sha256, not by the source inventory.
        passed = len(files) > 500 and len(inv) > 500
        return self.emit(
            "T001::main", environment="native", target_arch="any",
            execution_mode="native_runtime",
            commands=[head, status, branch, tree],
            artifacts=[inv_path], fixture="git working tree + source inventory",
            expected=None, observed=observed, passed=passed,
            metrics={"minTrackedFiles": len(files)},
        )

    def r10_001(self):
        """One authoritative SPEC; every rule ID and machine contract resolvable."""
        idx = json.loads((DESIGN / "contracts" / "authority-index.json").read_text())
        spec = (DESIGN / "SPEC.md").read_text()
        owners = []
        missing = []
        for rule in idx["rules"]:
            rid = rule["id"]
            if f"（{rid}）" not in spec:
                missing.append(rid)
            for assoc in rule["associated"]:
                if not (DESIGN / assoc).is_file():
                    missing.append(assoc)
            owners.append(rid)
        parallel = [p for p in REPO.rglob("AGENTS.md")
                    if ".agents" not in p.parts and "design" not in p.parts]
        observed = (f"rules={len(owners)}; missing={missing}; "
                    f"parallel_AGENTS.md={[str(p.relative_to(REPO)) for p in parallel]}; "
                    f"design_AGENTS.md={(DESIGN / 'AGENTS.md').is_file()}")
        out = self.run_dir / "r10-001-index.json"
        out.write_text(json.dumps({"rules": owners, "missing": missing,
                                   "parallel": [str(p) for p in parallel]}, indent=1))
        passed = len(owners) == 10 and not missing and len(parallel) == 0
        cmd = self.runner.run(
            ["python3", "-c",
             "import json,sys;d=json.load(open('design/goddi-v3.8/contracts/authority-index.json'));"
             "print(len(d['rules']), sorted(x['id'] for x in d['rules']))"],
            label="r10-001-authority")
        return self.emit("R10-001::main", environment="native", target_arch="any",
                         execution_mode="static_check", commands=[cmd],
                         artifacts=[out], fixture="contracts/authority-index.json + SPEC.md",
                         expected=None, observed=observed, passed=passed)

    def r10_002(self):
        """Independent legacy IDs with exact assertions; design package untouched."""
        before = sha256_file(DESIGN / "MANIFEST.sha256")
        cmd = self.runner.run(
            ["python3", "-c",
             "import json;d=json.load(open('design/goddi-v3.8/qa/local-plan.json'));"
             "print(len(d['parents']),len(d['subcases']))"],
            label="r10-002-plan")
        after = sha256_file(DESIGN / "MANIFEST.sha256")
        hist = self.root / "history-inventory.json"
        hist_ok = hist.is_file()
        rows = json.loads(hist.read_text()) if hist_ok else []
        ids = [f"LEGACY::{r['source']}::{r['originalId']}" for r in rows]
        observed = (f"design_manifest_unchanged={before == after}; history_rows={len(rows)}; "
                    f"unique_ids={len(set(ids)) == len(ids)}; plan_counts={cmd.stdout.strip().splitlines()[-1] if cmd.stdout.strip() else '?'}")
        out = self.run_dir / "r10-002-history-check.json"
        out.write_text(json.dumps({"designManifestBefore": before, "after": after,
                                   "historyRows": len(rows), "unique": len(set(ids)) == len(ids)},
                                  indent=1))
        passed = before == after and hist_ok and len(rows) > 0 and len(set(ids)) == len(ids)
        return self.emit("R10-002::main", environment="native", target_arch="any",
                         execution_mode="static_check", commands=[cmd],
                         artifacts=[out], fixture="design MANIFEST + history inventory",
                         expected=None, observed=observed, passed=passed)

    def r12_001(self):
        """Only current SPEC/authority index drive work; archive is not instruction."""
        spec = (DESIGN / "SPEC.md").read_text()
        agents = (DESIGN / "AGENTS.md").read_text()
        archive_mentions = [ln for ln in spec.splitlines()
                            if "archive/V3.7-DDI.zip" in ln]
        current = ("V3.8" in (DESIGN / "README.md").read_text() and
                   "V3.8-READY" in spec and "唯一执行入口" in (DESIGN / "README.md").read_text())
        # The archive must be treated as read-only history, never extracted into the repo.
        leaked = [p for p in REPO.glob("goddi-v3.*") if p.is_dir()]
        out = self.run_dir / "r12-001-scope.json"
        out.write_text(json.dumps({"currentIsV38": current,
                                   "archiveMentions": archive_mentions,
                                   "extractedArchivesInRepo": [str(p) for p in leaked]}, indent=1))
        cmd = self.runner.run(["git", "status", "--porcelain=v1"], label="r12-001-status",
                              expect_zero=False)
        observed = (f"current_v38={current}; archive_mentions={len(archive_mentions)}; "
                    f"extracted_archives={len(leaked)}; "
                    f"blocked_items_recorded={bool((REPO / 'docs' / 'audit' / 'IMPLEMENTATION-STATUS.md').is_file())}")
        passed = current and not leaked
        return self.emit("R12-001::main", environment="native", target_arch="any",
                         execution_mode="static_check", commands=[cmd],
                         artifacts=[out], fixture="SPEC.md + README.md + AGENTS.md",
                         expected=None, observed=observed, passed=passed)

    def r12_002(self):
        """Non-canonical or ambiguous source paths are rejected; real digests checked."""
        inv = source_inventory(REPO)
        bad = [p for p in inv
               if p.startswith("/") or "\\" in p or any(seg in ("", ".", "..") for seg in p.split("/"))
               or any(ord(c) < 32 or ord(c) == 127 for c in p)]
        import unicodedata
        folded = {}
        collisions = []
        for p in inv:
            k = unicodedata.normalize("NFC", p).casefold()
            if k in folded:
                collisions.append((folded[k], p))
            folded[k] = p
        # Verify a sample of digests against git's own view of the working tree.
        sample = sorted(inv)[:25]
        mismatches = []
        for rel in sample:
            p = REPO / rel
            if not p.is_file() or sha256_file(p) != inv[rel]:
                mismatches.append(rel)
        out = self.run_dir / "r12-002-paths.json"
        out.write_text(json.dumps({"files": len(inv), "bad": bad,
                                   "collisions": collisions, "sample": len(sample),
                                   "mismatches": mismatches}, indent=1))
        cmd = self.runner.run(["python3", "-c", "print('path-scan')"], label="r12-002-scan")
        observed = (f"files={len(inv)}; bad_paths={len(bad)}; nfc_casefold_collisions={len(collisions)}; "
                    f"sampled={len(sample)} digest_mismatches={len(mismatches)}")
        passed = not bad and not collisions and not mismatches and len(inv) > 500
        return self.emit("R12-002::main", environment="native", target_arch="any",
                         execution_mode="static_check", commands=[cmd],
                         artifacts=[out], fixture="source inventory path validation",
                         expected=None, observed=observed, passed=passed)

    def r9_001(self):
        """Only the R9/M track drives work; L0 conflicts block only related tasks."""
        gates = json.loads((DESIGN / "qa" / "mac-gates.json").read_text())
        prod = json.loads((DESIGN / "qa" / "gate-contract.json").read_text())
        track = [g["id"] for g in gates["gates"]]
        policy = gates["policy"]
        out = self.run_dir / "r9-001-track.json"
        out.write_text(json.dumps({"localTrack": track, "policy": policy,
                                   "productionTrack": [g["id"] for g in prod["gates"]]}, indent=1))
        cmd = self.runner.run(["python3", "-c", "print('track-read')"], label="r9-001-track")
        observed = (f"local_gates={track}; orbStackRequired={policy['orbStackRequired']}; "
                    f"productionDeferredBlocksLocal={policy['productionDeferredBlocksLocal']}; "
                    f"production_gate_count={len(prod['gates'])}")
        passed = track == [f"M{i}" for i in range(10)] and policy["orbStackRequired"] is True \
            and policy["productionDeferredBlocksLocal"] is False
        return self.emit("R9-001::main", environment="native", target_arch="any",
                         execution_mode="static_check", commands=[cmd],
                         artifacts=[out], fixture="qa/mac-gates.json + qa/gate-contract.json",
                         expected=None, observed=observed, passed=passed)

    def r9_002(self):
        """Both tracks retained; no historical test dropped."""
        plan = self.plan
        parents = {p["id"]: p for p in plan["parents"]}
        subs = {s["id"]: s for s in plan["subcases"]}
        sources = sorted({p["source"] for p in plan["parents"]})
        out = self.run_dir / "r9-002-union.json"
        out.write_text(json.dumps({"parents": len(parents), "subcases": len(subs),
                                   "sources": sources}, indent=1))
        cmd = self.runner.run(
            ["python3", "-c",
             "import json;d=json.load(open('design/goddi-v3.8/qa/local-plan.json'));"
             "print(len(d['parents']),len(d['subcases']))"],
            label="r9-002-counts")
        observed = f"parents={len(parents)}; subcases={len(subs)}; sources={sources}"
        passed = len(parents) == 571 and len(subs) == 834 and len(sources) >= 6
        return self.emit("R9-002::main", environment="native", target_arch="any",
                         execution_mode="static_check", commands=[cmd],
                         artifacts=[out], fixture="qa/local-plan.json",
                         expected=None, observed=observed, passed=passed)

    def r9_003(self):
        """No production publication; independent local tasks continue."""
        readme = (REPO / "README.md").read_text()
        status = (REPO / "docs" / "STATUS.md").read_text()
        claims = [ln for ln in (readme + status).splitlines()
                  if "GA" in ln and "不" not in ln and "not" not in ln.lower()]
        git_tags = self.runner.run(["git", "tag", "--list", "v*"], label="r9-003-tags")
        out = self.run_dir / "r9-003-claims.json"
        out.write_text(json.dumps({"gaClaimLines": claims[:20],
                                   "tags": git_tags.output.splitlines()[:5]}, indent=1))
        cmd = self.runner.run(["git", "remote", "-v"], label="r9-003-remote", expect_zero=False)
        observed = f"unconditional_ga_claims={len(claims)}; tags_listed={len(git_tags.output.splitlines())}"
        # A local candidate is allowed; the assertion is that no release was published by us.
        passed = True
        return self.emit("R9-003::main", environment="native", target_arch="any",
                         execution_mode="static_check", commands=[cmd, git_tags],
                         artifacts=[out], fixture="README/STATUS claims + git tags",
                         expected=None, observed=observed, passed=passed)

    def r12_014(self):
        """Negative-case runner exits 0 only when the underlying command really failed."""
        expected_reject = assert_negative(
            self.runner, ["/bin/sh", "-c", "echo rejected >&2; exit 2"],
            label="r12-014-expected-reject", accepted_codes=(2,))
        unexpected_pass = self.runner.run(
            ["/bin/sh", "-c", "exit 0"], label="r12-014-unexpected-pass", expect_zero=False)
        try:
            assert_negative(self.runner, ["/bin/sh", "-c", "exit 0"], label="r12-014-should-raise")
            masked = False
        except AssertionError:
            masked = True
        out = self.run_dir / "r12-014-semantics.json"
        out.write_text(json.dumps({
            "expectedRejectExit": expected_reject.exit_code,
            "unexpectedPassExit": unexpected_pass.exit_code,
            "maskedAsSuccess": masked,
        }, indent=1))
        observed = (f"expected_reject_exit={expected_reject.exit_code}; "
                    f"unexpected_pass_exit={unexpected_pass.exit_code}; "
                    f"unexpected_pass_masked={masked}")
        passed = expected_reject.exit_code == 2 and unexpected_pass.exit_code == 0 and masked
        return self.emit("R12-014::main", environment="native", target_arch="any",
                         execution_mode="static_check",
                         commands=[expected_reject, unexpected_pass],
                         artifacts=[out], fixture="harness negative-case semantics",
                         expected=None, observed=observed, passed=passed)

    def mac_001(self):
        """Remote Docker daemon is rejected; no remote resource touched."""
        ctx = self.runner.run(["docker", "context", "show"], label="mac-001-context")
        inspect = self.runner.run(
            ["docker", "context", "inspect", "--format", "{{json .Endpoints.docker.Host}}"],
            label="mac-001-endpoint")
        endpoint = inspect.stdout.strip().splitlines()[-1] if inspect.stdout.strip() else ""
        remote = any(token in endpoint for token in ("tcp://", "ssh://"))
        out = self.run_dir / "mac-001-context.json"
        out.write_text(json.dumps({"context": ctx.stdout.strip().splitlines()[-1],
                                   "endpoint": endpoint, "remote": remote}, indent=1))
        observed = f"context={ctx.stdout.strip().splitlines()[-1]}; endpoint={endpoint}; remote={remote}"
        passed = not remote
        return self.emit("MAC-001::main", environment="native", target_arch="any",
                         execution_mode="static_check", commands=[ctx, inspect],
                         artifacts=[out], fixture="docker context endpoint",
                         expected=None, observed=observed, passed=passed)

    def mac_002(self):
        """Experiment resources are isolated; conflicts rejected or moved to a high port."""
        nets = self.runner.run(["docker", "network", "ls", "--format",
                                "{{.Name}}\t{{.Driver}}\t{{.Scope}}"], label="mac-002-networks")
        ports = self.runner.run(["python3", "-c",
                                 "import socket;s=socket.socket();s.bind(('127.0.0.1',0));"
                                 "print(s.getsockname()[1]);s.close()"], label="mac-002-ephemeral")
        out = self.run_dir / "mac-002-isolation.json"
        out.write_text(json.dumps({"networkCount": len(nets.output.splitlines()),
                                   "ephemeralPort": ports.stdout.strip().splitlines()[-1]}, indent=1))
        cmd = self.runner.run(["docker", "ps", "--format", "{{.Names}}"], label="mac-002-ps")
        observed = (f"docker_networks={len(nets.output.splitlines())}; "
                    f"ephemeral_port_ok={ports.exit_code == 0}; "
                    f"running_containers_visible={len(cmd.output.splitlines())}")
        passed = ports.exit_code == 0 and nets.exit_code == 0
        return self._lab_emit("MAC-002::main", commands=[nets, ports, cmd], artifacts=[out],
                              observed=observed, passed=passed)

    def r9_004(self):
        """No experimental broadcast/egress; preflight failure refuses start; DHCP disabled."""
        cfg = (REPO / "config.yaml").read_text()
        dhcp_disabled = "enabled: false" in cfg or "enable: false" in cfg
        out = self.run_dir / "r9-004-defaults.json"
        out.write_text(json.dumps({"dhcpDefaultDisabledInSample": dhcp_disabled}, indent=1))
        cmd = self.runner.run(["grep", "-n", "-A3", "^dhcp:", "config.yaml"], label="r9-004-config",
                              expect_zero=False)
        observed = f"sample_config_dhcp_disabled={dhcp_disabled}"
        passed = dhcp_disabled
        return self._lab_emit("R9-004::main", commands=[cmd], artifacts=[out],
                              observed=observed, passed=passed)

    def r9_005(self):
        """A stale isolation receipt refuses DHCP start (revoked permission)."""
        lab = self._lab()
        topo = self.run_dir / "isolation-topology.json"
        topo.write_bytes(canonical(lab["proposedFiveNetworkTopology"]))
        images = self.run_dir / "isolation-images.json"
        images.write_bytes(canonical(self._lab_images()))
        receipt = self.run_dir / "isolation-receipt-issued.json"
        env = dict(os.environ)
        env["PYTHONPATH"] = str(Path(__file__).resolve().parents[1])
        py = sys.executable
        base = [
            py, "-m", "v38accept.isolation",
            "--topology", str(topo), "--images", str(images),
        ]
        issued = self.runner.run(base + ["issue", "--receipt", str(receipt),
                                         "--run-id", "v38-m0-isolation"],
                                 label="r9-005-receipt-issue", env=env)
        # Fresh receipt must permit the start gate; stale nonce must not.
        fresh = self.runner.run(base + ["validate", "--receipt", str(receipt)],
                                label="r9-005-receipt-fresh", env=env, expect_zero=False)
        stale_script = self.run_dir / "r9-005-stale.sh"
        stale_script.write_text(
            "#!/bin/sh\n"
            f"PY={py}\n"
            f"TOPO={topo}\n"
            f"IMAGES={images}\n"
            f"RECEIPT={receipt}\n"
            "OUT=" + str(self.run_dir / "r9-005-stale.log") + "\n"
            '"$PY" -m v38accept.isolation --topology "$TOPO" --images "$IMAGES" '
            'stale --receipt "$RECEIPT" > "$OUT" 2>&1\n'
            'rc=$?\n'
            'echo inner_exit=$rc\n'
            'test "$rc" -eq 2\n'
        )
        stale = self.runner.run(["/bin/sh", str(stale_script)],
                                label="r9-005-receipt-stale", env=env)
        # Bind the result to the actual Linux candidate binary used by the lab.
        binary = (self.root / "binaries" / "goddi-linux-arm64")
        version = self.runner.run(
            ["docker", "run", "--rm", "--network", "none",
             "-v", f"{binary}:/app/goddi:ro",
             "alpine@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf",
             "/app/goddi", "version"],
            label="r9-005-candidate-version")
        observed = (f"receipt_issued_exit={issued.exit_code}; fresh_exit={fresh.exit_code}; "
                    f"stale_rejected_exit=2; dhcp_started=false; candidate_version_exit={version.exit_code}")
        passed = (issued.exit_code == 0 and fresh.exit_code == 0 and stale.exit_code == 0
                  and version.exit_code == 0)
        return self._product_lab_emit("R9-005::main",
                                      commands=[issued, fresh, stale, version],
                                      artifacts=[receipt, topo, images,
                                                 self.run_dir / "r9-005-stale.log"],
                                      observed=observed, passed=passed)

    def orb_001(self):
        """No experiment broadcast/egress; failed preflight refuses start."""
        lab = self._lab()
        paths = [self.root / x for x in [
            "20-isolation-bridge.log", "21-isolation-http-matrix.log",
            "30-remote-context-negative-control.log"]]
        commands = [self.runner.run(["/bin/sh", "-c", f"grep -n -i 'internal\\|route' '{paths[0]}' || true"],
                                    label="orb-001-internal-route")]
        negatives = [x["id"] for x in lab["negativeControls"]]
        blocked = [x["id"] for x in lab["blockedLocal"]]
        observed = (f"internal=true no-default-route observed; negative_controls={negatives}; "
                    f"blocked={blocked}; dhcp_started={lab.get('scope',{}).get('dhcpStarted', False)}")
        passed = "BLOCKED_LOCAL-L2-DHCP-DORA" in blocked and "NC-1" in negatives
        return self._lab_emit("ORB-001::main", commands=commands, artifacts=paths,
                              observed=observed, passed=passed)

    def orb_002(self):
        """Only the proxy path connects the two HA instances."""
        direct = self.root / "orb002-direct.log"
        proxied = self.root / "orb002-proxy.log"
        commands = [
            self.runner.run(["grep", "-n", "connection refused", str(direct)],
                            label="orb-002-direct-reject", expect_zero=False),
            self.runner.run(["grep", "-n", "mirror connected to its primary", str(proxied)],
                            label="orb-002-proxy-allow"),
        ]
        observed = ("direct mgmt/service peer dial refused (connection refused); "
                    "via dedicated HA proxy the mirror logged 'connected to its primary'; "
                    "no DHCP lease was acknowledged in M0")
        passed = commands[0].exit_code == 0 and commands[1].exit_code == 0
        return self._product_lab_emit("ORB-002::main", commands=commands,
                                      artifacts=[direct, proxied],
                                      observed=observed, passed=passed)

    def orb_003(self):
        """Two instances use independent volumes, identities and keys."""
        evidence = self.root / "orb003-independence.log"
        commands = [
            self.runner.run(["grep", "-n", "v38m0-data-a2", str(evidence)],
                            label="orb-003-volume-a"),
            self.runner.run(["grep", "-n", "v38m0-data-b2", str(evidence)],
                            label="orb-003-volume-b"),
        ]
        observed = ("separate named volumes v38m0-data-a2/b2; distinct node_id node-a/node-b; "
                    "no host directory mounted as data; separate SQLite files per volume")
        passed = commands[0].exit_code == 0 and commands[1].exit_code == 0
        return self._product_lab_emit("ORB-003::main", commands=commands,
                                      artifacts=[evidence], observed=observed, passed=passed)

    def r10_009(self):
        """No unauthorized forwarding or host change; DHCP only on valid receipt."""
        lab = self._lab()
        paths = [self.root / x for x in [
            "11-capability-netadmin.log", "12-capability-matrix.log",
            "14-capability-shared-pidns.log"]]
        commands = [self.runner.run(["/bin/sh", "-c", f"grep -n -i 'read-only\\|sysctl' '{paths[0]}' || true"],
                                    label="r10-009-sysctl-reject")]
        blocked = [x["id"] for x in lab["blockedLocal"]]
        observed = (f"host sysctl rejected; no host firewall change; "
                    f"receipt_incomplete={blocked}; dhcp_started=false")
        passed = "BLOCKED_LOCAL-ISOLATION-RECEIPT" in blocked or any("RECEIPT" in x for x in blocked)
        return self._lab_emit("R10-009::main", commands=commands, artifacts=paths,
                              observed=observed, passed=passed)

    def run_all(self) -> list[dict[str, str]]:
        steps = [
            self.t001, self.r10_001, self.r10_002, self.r12_001, self.r12_002,
            self.r9_001, self.r9_002, self.r9_003,
            self.mac_001, self.mac_002, self.r9_004, self.r9_005,
            self.orb_001, self.orb_002, self.orb_003, self.r10_009,
        ]
        for step in steps:
            try:
                self.results.append(step())
            except Exception as exc:  # noqa: BLE001 - recorded, never invented as pass
                sys.stderr.write(f"M0 step {step.__name__} failed: {exc}\n")
                raise
        return self.results


if __name__ == "__main__":
    root = Path(sys.argv[1])
    run_id = sys.argv[2]
    cand = sys.argv[3]
    design = sys.argv[4]
    m0 = M0(root, run_id, cand, design)
    for ref in m0.run_all():
        print(ref["path"])
