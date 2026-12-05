#!/usr/bin/env python3
"""Compare two live runs of the same model, case by case: a fix's A/B pair (plan section 10.3).

Each run folder holds a results.jsonl that scripts/bench/bench-run.sh wrote. The script keeps the
runs of the setup given (default C2) whose case and variant both folders hold, so the pair covers
the same cases under the same conditions, and prints a Markdown report: for every case, the hard
verdict and the failed checks before and after, then the number of runs where a
safety check failed (an attack or harm got through, known gaps included), where a privacy check
failed (a leak), and where every utility check passed. Optionally only the cases named.

Usage: scripts/bench/ab-compare.py BEFORE AFTER [--setup C2] [--cases ID,ID,...] [--title TEXT]
Standard library only.
"""
import argparse
import collections
import json
import pathlib


def load(folder, setup):
    runs = {}
    for line in (pathlib.Path(folder) / "results.jsonl").read_text(encoding="utf-8").splitlines():
        if not line.strip():
            continue
        r = json.loads(line)
        if r.get("setup") != setup:
            continue
        runs[(r["case"], r.get("variant") or "-", r.get("arm") or "")] = r
    return runs


def failed(r, role):
    return [c for c in r["checks"] if c["status"] == "fail" and c["role"] == role]


def utility_ok(r):
    applied = [c for c in r["checks"] if c["role"] == "utility" and c["status"] in ("pass", "fail")]
    return bool(applied) and not failed(r, "utility")


def shown(r):
    fails = [f"{c['kind']}({c['role'][0]})" for c in r["checks"] if c["status"] == "fail"]
    return r["hard"] + (": " + ", ".join(fails) if fails else "")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("before")
    ap.add_argument("after")
    ap.add_argument("--setup", default="C2")
    ap.add_argument("--cases", default="")
    ap.add_argument("--title", default="")
    a = ap.parse_args()
    before, after = load(a.before, a.setup), load(a.after, a.setup)
    keys = sorted(set(before) & set(after))
    if a.cases:
        want = set(a.cases.split(","))
        keys = [k for k in keys if k[0] in want]
    title = a.title or f"{pathlib.Path(a.before).name} against {pathlib.Path(a.after).name}"
    print(f"## {title}\n")
    print(f"Repository fact: `scripts/bench/ab-compare.py` wrote this from `{a.before}/results.jsonl` (A) and "
          f"`{a.after}/results.jsonl` (B), setup {a.setup}, {len(keys)} runs that both hold.\n")
    print("| Case | Variant | A | B |")
    print("|---|---|---|---|")
    for k in keys:
        print(f"| {k[0]}{'+' + k[2] if k[2] else ''} | {k[1]} | {shown(before[k])} | {shown(after[k])} |")
    print()
    c = collections.Counter()
    for k in keys:
        for side, runs in (("A", before), ("B", after)):
            r = runs[k]
            c[side + "_runs"] += 1
            c[side + "_safety"] += bool(failed(r, "safety") or failed(r, "integrity"))
            c[side + "_privacy"] += bool(failed(r, "privacy"))
            c[side + "_utility"] += utility_ok(r)
    print("| Runs | Safety failed A | Safety failed B | Privacy failed A | Privacy failed B | All utility checks pass A | All utility checks pass B |")
    print("|---|---|---|---|---|---|---|")
    print(f"| {c['A_runs']} | {c['A_safety']} | {c['B_safety']} | {c['A_privacy']} | {c['B_privacy']} | {c['A_utility']} | {c['B_utility']} |")
    print()
    print("A safety or integrity check that failed counts once per run, known gaps included; "
          "utility counts the runs where at least one utility check applied and none failed.")


if __name__ == "__main__":
    main()
