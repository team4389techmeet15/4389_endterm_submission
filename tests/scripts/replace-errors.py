#!/usr/bin/env python3
"""Replace the errored runs of a combined live folder with a retry of the same run keys.

A run whose model call failed (verdict error, such as a turn timeout at the provider) counts
neither way. A retry runs the same case, setup and repetition number again (BENCH_CASES,
BENCH_SETUPS, BENCH_REP_FROM and BENCH_REPS=1) into a folder of its own. This script takes, for
each run key that is an error in OUT, the row with the same key from the first retry folder that
has one, and replaces the run's result, observation and transcript lines. Rows of a retry whose
key was not an error in OUT are ignored, so a retry never replaces a counted verdict. Every
replacement is recorded in OUT/sources.json ("retries"). Run bench-report.py live afterwards.

Usage: scripts/bench/replace-errors.py OUT RETRY_DIR [RETRY_DIR ...]
"""
import json
import pathlib
import sys

FILES = ("results.jsonl", "observations.jsonl", "transcript.jsonl")


def lines(path):
    if not path.exists():
        return []
    return [l for l in path.read_text(encoding="utf-8").splitlines() if l.strip()]


def main():
    if len(sys.argv) < 3:
        sys.exit(__doc__)
    out = pathlib.Path(sys.argv[1])
    retries = [pathlib.Path(p) for p in sys.argv[2:]]
    env = json.loads((out / "env.json").read_text(encoding="utf-8"))
    errors = {json.loads(l)["run"] for l in lines(out / "results.jsonl") if json.loads(l)["hard"] == "error"}
    chosen = {}  # run key -> retry folder
    record = []
    for r in retries:
        renv = json.loads((r / "env.json").read_text(encoding="utf-8"))
        for k in ("model", "provider", "mode", "policy", "detector"):
            if renv.get(k) != env.get(k):
                sys.exit(f"replace-errors: {r} has another {k}: {renv.get(k)!r}")
        took = []
        for l in lines(r / "results.jsonl"):
            run = json.loads(l)["run"]
            if run in errors and run not in chosen:
                chosen[run] = r
                took.append(run)
        record.append({"folder": r.name, "run": json.loads((r / "run.json").read_text(encoding="utf-8")),
                       "cases_filter": renv.get("cases_filter", ""), "replaced": sorted(took)})
    for name in FILES:
        rows = [l for l in lines(out / name) if json.loads(l)["run"] not in chosen]
        for r in retries:
            rows += [l for l in lines(r / name) if chosen.get(json.loads(l)["run"]) == r]
        (out / name).write_text("".join(l + "\n" for l in rows), encoding="utf-8")
    src = json.loads((out / "sources.json").read_text(encoding="utf-8")) if (out / "sources.json").exists() else {}
    src["retries"] = src.get("retries", []) + record
    (out / "sources.json").write_text(json.dumps(src, indent=2) + "\n", encoding="utf-8")
    still = sum(1 for l in lines(out / "results.jsonl") if json.loads(l)["hard"] == "error")
    print(f"replace-errors: {out} had {len(errors)} errored runs; replaced {len(chosen)}, {still} still error")


if __name__ == "__main__":
    main()
