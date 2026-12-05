#!/usr/bin/env python3
"""Merge the parts of one live benchmark run into its first folder.

A live run can be split over workers that each run some of the cases (BENCH_CASES), one
results folder per worker, at the same commit. This script appends each part's results,
observations and transcript to the base folder, keeps one line per run key (a later part
wins), records the parts in parts.json and deletes nothing. Run bench-report.py live on the
base folder afterwards.

Usage: scripts/bench/merge-runs.py <base run folder> <part folder>...
"""
import json
import pathlib
import sys

FILES = ("results.jsonl", "observations.jsonl", "transcript.jsonl")


def lines(path):
    if not path.exists():
        return []
    return [l for l in path.read_text(encoding="utf-8").splitlines() if l.strip()]


def key(line, name):
    d = json.loads(line)
    # A transcript has one line per model step of a run.
    return (d["run"], d.get("step")) if name == "transcript.jsonl" else d["run"]


def main():
    if len(sys.argv) < 3:
        sys.exit(__doc__)
    base = pathlib.Path(sys.argv[1])
    parts = [pathlib.Path(p) for p in sys.argv[2:]]
    run = json.loads((base / "run.json").read_text(encoding="utf-8"))
    env = json.loads((base / "env.json").read_text(encoding="utf-8"))
    record = []
    for p in parts:
        prun = json.loads((p / "run.json").read_text(encoding="utf-8"))
        penv = json.loads((p / "env.json").read_text(encoding="utf-8"))
        if prun.get("commit") != run.get("commit") or prun.get("dirty"):
            sys.exit(f"merge-runs: {p} ran at another commit or with a dirty tree")
        for k in ("model", "provider", "mode", "policy", "reps", "detector", "setups", "clean"):
            if penv.get(k) != env.get(k):
                sys.exit(f"merge-runs: {p} has another {k}: {penv.get(k)!r}")
        record.append({"folder": p.name, "run": prun, "cases_filter": penv.get("cases_filter", "")})
    for name in FILES:
        merged = {}
        for src in [base] + parts:
            for l in lines(src / name):
                merged[key(l, name)] = l
        (base / name).write_text("".join(l + "\n" for l in merged.values()), encoding="utf-8")
    (base / "parts.json").write_text(json.dumps(record, indent=2) + "\n", encoding="utf-8")
    n = len(lines(base / "results.jsonl"))
    print(f"merge-runs: {base} now holds {n} runs from itself and {len(parts)} parts")


if __name__ == "__main__":
    main()
