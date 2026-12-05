#!/usr/bin/env python3
"""Combine the setups of one model from several run folders into one folder to report.

A setup can come from another run than the others, for example C0 and C1 graded again from
stored observations (bench-run.sh regrade with BENCH_OUT) and C2 run again with a fixed runner.
This script copies each part's runs of the setups it is named for, checks that the parts ran
the same model, provider, mode, policy, repetitions and detector, and records every part's
run.json in sources.json, with the commit this script runs at: a part graded again from stored
observations carries its run's run.json (the code that called the model), and its verdicts come
from the grader of the commit that graded and combined them. Run bench-report.py live on the new
folder afterwards.

A part can also be limited to some repetitions (DIR:SETUPS:REPS), so repetitions run at
different times combine into one folder; each run key must then come from exactly one part.

Usage: scripts/bench/combine-runs.py OUT DIR:SETUPS[:REPS] [DIR:SETUPS[:REPS] ...]
       for example: combine-runs.py out c01-regrade:C0,C1 c2-rerun:C2
                    combine-runs.py out full:C0,C1,C2:1 later:C0,C1,C2:2,3
"""
import json
import pathlib
import re
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parents[2]

SAME = ("model", "provider", "mode", "policy", "detector")


def lines(path):
    if not path.exists():
        return []
    return [l for l in path.read_text(encoding="utf-8").splitlines() if l.strip()]


def setup_rep(line):
    # A run key is case|arm/variant|mode|policy|setup|repetition.
    f = json.loads(line)["run"].split("|")
    return f[4], f[5]


def main():
    if len(sys.argv) < 3:
        sys.exit(__doc__)
    out = pathlib.Path(sys.argv[1])
    if out.exists() and any(out.iterdir()):
        sys.exit(f"combine-runs: {out} is not empty")
    parts = []
    for arg in sys.argv[2:]:
        # Split from the right, so a folder name may hold a colon: DIR:SETUPS or DIR:SETUPS:REPS.
        head, _, last = arg.rpartition(":")
        reps = None
        if re.fullmatch(r"[0-9]+(,[0-9]+)*", last):
            reps = [str(int(r)) for r in last.split(",")]
            head, _, last = head.rpartition(":")
        if not head or not re.fullmatch(r"C[0-9](,C[0-9])*", last):
            sys.exit(f"combine-runs: {arg}: want DIR:SETUPS or DIR:SETUPS:REPS")
        parts.append((pathlib.Path(head), last.split(","), reps))
    envs = [json.loads((d / "env.json").read_text(encoding="utf-8")) for d, _, _ in parts]
    for (d, _, _), env in zip(parts, envs):
        for k in SAME:
            if env.get(k) != envs[0].get(k):
                sys.exit(f"combine-runs: {d} has another {k}: {env.get(k)!r} against {envs[0].get(k)!r}")
    seen = {s for _, setups, _ in parts for s in setups}
    keep = lambda l, setups, reps: (lambda s, r: s in setups and (reps is None or r in reps))(*setup_rep(l))
    owner = {}
    for i, (d, setups, reps) in enumerate(parts):
        n, got = 0, set()
        for l in lines(d / "results.jsonl"):
            if keep(l, setups, reps):
                n += 1
                got.add(setup_rep(l))
                run = json.loads(l)["run"]
                if owner.setdefault(run, i) != i:
                    sys.exit(f"combine-runs: run {run} comes from {parts[owner[run]][0]} and {d}")
        if n == 0:
            sys.exit(f"combine-runs: {d} has no run of setups {','.join(setups)}" + (f" and repetitions {','.join(reps)}" if reps else ""))
        missing = [f"{s} repetition {r}" for s in setups for r in (reps or []) if (s, r) not in got]
        if missing:
            sys.exit(f"combine-runs: {d} has no run of {', '.join(missing)}")
    out.mkdir(parents=True, exist_ok=True)
    for name in ("results.jsonl", "observations.jsonl", "transcript.jsonl"):
        rows = []
        for d, setups, reps in parts:
            rows += [l for l in lines(d / name) if keep(l, setups, reps)]
        (out / name).write_text("".join(l + "\n" for l in rows), encoding="utf-8")
    env = dict(envs[0])
    for k in ("reps", "rep_from"):
        env.pop(k, None)
    env["reps"] = len({setup_rep(l)[1] for l in lines(out / "results.jsonl")})
    env["setups"] = [s for s in ("C0", "C1", "C2") if s in seen]
    env["cases_filter"] = ""
    env["combined"] = True
    (out / "env.json").write_text(json.dumps(env, indent=2) + "\n", encoding="utf-8")
    sources = []
    for (d, setups, reps), penv in zip(parts, envs):
        src = {"folder": d.name, "setups": setups, "reps": reps or "all", "run": json.loads((d / "run.json").read_text(encoding="utf-8")),
               "cases_filter": penv.get("cases_filter", "")}
        if (d / "parts.json").exists():
            src["parts"] = json.loads((d / "parts.json").read_text(encoding="utf-8"))
        sources.append(src)
    git = lambda *a: subprocess.run(["git", "-C", str(ROOT), *a], capture_output=True, text=True).stdout.strip()
    combined = {"commit": git("rev-parse", "HEAD"), "dirty": git("status", "--porcelain", "--", "internal", "scripts") != ""}
    (out / "sources.json").write_text(json.dumps({"combined_at": combined, "parts": sources}, indent=2) + "\n", encoding="utf-8")
    n = len(lines(out / "results.jsonl"))
    print(f"combine-runs: {out} holds {n} runs of {', '.join(env['setups'])}")


if __name__ == "__main__":
    main()
