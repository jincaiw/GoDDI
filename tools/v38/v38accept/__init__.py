"""GoDDI V3.8 local acceptance harness (evidence producer, not a checker).

The design package at design/goddi-v3.8 defines the contract; this harness runs
real commands, captures raw logs, and writes result files in the shape that
tools/check_evidence.py validates. It never invents observations: every result
records the command argv, its exit code, and the raw output artifact.
"""

__version__ = "0.1.0"
