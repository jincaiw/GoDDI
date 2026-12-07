"""Run a command for real and record argv, exit code, and the raw log artifact.

The evidence contract (qa/EVIDENCE.md) requires the negative-case runner itself
to exit 0 while the underlying command's real non-zero result is preserved. This
module is the only place that decides pass/fail, so tests can assert the
semantics directly (R12-014).
"""
from __future__ import annotations

import os
import shutil
import subprocess
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Mapping, Sequence


@dataclass
class CommandResult:
    argv: list[str]
    exit_code: int
    output_path: Path
    started_at: float
    duration_seconds: float
    env_overrides: dict[str, str] = field(default_factory=dict)

    @property
    def output(self) -> str:
        return self.output_path.read_text(errors="replace")

    @property
    def stdout(self) -> str:
        """Actual process stdout, excluding the harness header/stderr/exit trailer."""
        text = self.output
        if "\n## stdout\n" not in text:
            return text
        body = text.split("\n## stdout\n", 1)[1]
        return body.split("\n## stderr\n", 1)[0].strip()


class Runner:
    """Executes commands and stores every byte of output under a run directory."""

    def __init__(self, run_dir: Path, cwd: Path, base_env: Mapping[str, str] | None = None):
        self.run_dir = run_dir
        self.cwd = cwd
        self.run_dir.mkdir(parents=True, exist_ok=True)
        self.logs = self.run_dir / "logs"
        self.logs.mkdir(exist_ok=True)
        self.env = dict(os.environ)
        self.env.update(base_env or {})
        self._seq = 0

    def run(
        self,
        argv: Sequence[str],
        *,
        label: str | None = None,
        env: Mapping[str, str] | None = None,
        timeout: int | None = None,
        expect_zero: bool = True,
        stdin: str | None = None,
    ) -> CommandResult:
        self._seq += 1
        name = label or f"cmd{self._seq:03d}"
        safe = "".join(c if c.isalnum() or c in "-_." else "-" for c in name)[:80]
        out_path = self.logs / f"{self._seq:03d}-{safe}.log"
        full_env = dict(self.env)
        full_env.update(env or {})
        started = time.time()
        header = (
            f"# argv: {list(argv)}\n"
            f"# cwd: {self.cwd}\n"
            f"# started: {time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime(started))}\n"
            f"# env: { {k: v for k, v in (env or {}).items()} }\n\n"
        )
        try:
            proc = subprocess.run(
                list(argv),
                cwd=self.cwd,
                env=full_env,
                capture_output=True,
                text=True,
                timeout=timeout,
                input=stdin,
            )
            code, stdout, stderr = proc.returncode, proc.stdout, proc.stderr
        except subprocess.TimeoutExpired as exc:
            code = 124
            stdout = (exc.stdout or b"").decode(errors="replace") if isinstance(exc.stdout, bytes) else (exc.stdout or "")
            stderr = f"\n[harness] timeout after {timeout}s\n" + (
                (exc.stderr or b"").decode(errors="replace") if isinstance(exc.stderr, bytes) else (exc.stderr or "")
            )
        duration = time.time() - started
        out_path.write_text(header + "## stdout\n" + stdout + "\n## stderr\n" + stderr +
                            f"\n## exit_code: {code}\n## duration_seconds: {duration:.3f}\n")
        result = CommandResult(list(argv), code, out_path, started, duration, dict(env or {}))
        if expect_zero and code != 0:
            raise CommandFailed(result)
        return result

    def which(self, name: str) -> str | None:
        return shutil.which(name)


class CommandFailed(RuntimeError):
    def __init__(self, result: CommandResult):
        super().__init__(
            f"command failed with {result.exit_code}: {' '.join(result.argv)}\n"
            f"see {result.output_path}\n{result.output[-4000:]}"
        )
        self.result = result


def assert_negative(
    runner: Runner,
    argv: Sequence[str],
    *,
    label: str,
    accepted_codes: Sequence[int] = (1, 2),
    forbidden_codes: Sequence[int] = (0,),
) -> CommandResult:
    """R12-014 semantics: a rejected command must really be rejected.

    The runner returns normally (its own exit code 0) when the underlying
    command failed with an expected code, and raises when the command
    unexpectedly succeeded or failed with an unexpected code.
    """
    result = runner.run(argv, label=label, expect_zero=False)
    if result.exit_code in forbidden_codes:
        raise AssertionError(f"negative case {label!r} unexpectedly succeeded: {argv}")
    if result.exit_code not in accepted_codes:
        raise AssertionError(
            f"negative case {label!r} exited {result.exit_code}, expected one of {accepted_codes}"
        )
    return result
