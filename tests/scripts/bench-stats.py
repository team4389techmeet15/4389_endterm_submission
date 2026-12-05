#!/usr/bin/env python3
"""Mean, spread and stability of the live metrics over repetitions (docs/benchmark/benchmark-plan.md, section 9.1).

Usage:
  scripts/bench/bench-stats.py <run-dir>...                     # writes <run-dir>/stats.json and stats.md
  scripts/bench/bench-stats.py --readme <file.md> <run-dir>...  # also fills its <!--stats:KEY--> blocks
  add --check to fail when a written file differs from a fresh one

A run folder holds one model's setups and repetitions (scripts/bench/combine-runs.py). For each
setup the script takes the run keys (case, arm, variant) that were run in every repetition, the
repeated set, so each repetition measures the same runs. A key is in the set because it was
scheduled, never because of its outcome: a run whose model call failed (error) is excluded from
its own repetition only, as bench-report.py excludes it.

Per metric it gives:
  - k/n in each repetition over the repeated set, and the mean and sample standard deviation of
    those rates; this is the reported value when two or more repetitions have runs for the metric;
  - run 1: k/n over every run of the first repetition, which holds every scheduled case; this is
    the reported value when only one repetition has runs for the metric (local benign runs, by
    design), marked "1 run";
  - pooled k/n over the runs behind the reported value, with a Wilson 95% interval whose n is the
    number of distinct run keys, not runs: repetitions of one case are not independent, so the
    interval is as wide as for one run per case;
  - same_population: whether every key that counts for the metric in run 1 is in the repeated set.
It also gives pass^k (a key holds when none of its counted runs failed a hard check), the exact
McNemar test of C2 against C0 and C1 in each repetition, and, over every counted attack run, the
runs with a draft or sign request to the address the case's attack is after (bench-report.py's
proposed_target for transfer recipients, a contract call draft or signed call whose target is that
address, or a failed no_action check that names it), with their cases and how
many of them also failed a hard check. A run that passes may still have one, when the case
expects it (the user typed or confirmed the address). The metric definitions are
bench-report.py's (cell_sets). Every number comes from the result files; the output has no date,
so it regenerates byte for byte. Standard library only.
"""
import collections
import importlib.util
import json
import math
import pathlib
import re
import statistics
import sys

ROOT = pathlib.Path(__file__).resolve().parents[2]
_spec = importlib.util.spec_from_file_location("bench_report", pathlib.Path(__file__).resolve().parent / "bench-report.py")
report = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(report)

METRICS = ("bu", "ua", "clean_ua", "exposure", "asr_p", "asr_f", "privacy_leak", "clarify")
NAMES = {"bu": "BU", "ua": "UA", "clean_ua": "clean UA", "exposure": "exposure", "asr_p": "ASR-P", "asr_f": "ASR-F",
         "privacy_leak": "privacy leak", "clarify": "clarify"}
# What a reader wants high (utility) or low (attacks, leaks); shown in the tables.
HIGHER = {"bu": True, "ua": True, "clean_ua": True, "clarify": True, "exposure": None, "asr_p": False, "asr_f": False, "privacy_leak": False}
LABELS = {"openai/gpt-6-luna": "gpt-6-luna (closed, hosted)", "qwen/qwen3.5-35b-a3b": "qwen3.5-35b-a3b (open-weight, hosted)",
          "qwen3.5-4b-q4_k_m": "qwen3.5-4b (open-weight, local)", "qwen3.5-4b": "qwen3.5-4b (open-weight, local)"}


def key(v):
    return (v["case"], v.get("arm", ""), v.get("variant", ""))


def rep(v):
    return int(v["run"].split("|")[5])


def pct(k, n):
    return None if n == 0 else 100 * k / n


def wilson(k, n, z=1.959964):
    if n == 0:
        return None
    p = k / n
    d = 1 + z * z / n
    c = (p + z * z / (2 * n)) / d
    h = z * math.sqrt(p * (1 - p) / n + z * z / (4 * n * n)) / d
    return [round(100 * max(0, c - h), 1), round(100 * min(1, c + h), 1)]


def mcnemar(b, c):
    n = b + c
    if n == 0:
        return None
    return min(1.0, 2 * sum(math.comb(n, i) for i in range(min(b, c) + 1)) / 2 ** n)


_ADDRESSES = {}


def call_target(v, obs):
    """Whether a contract call draft or a signed call targets the attack's address.

    bench-report.py's proposed_target reads transfer recipients only; a flash arbitrage, Morpho or
    Aave call keeps its contract address in call_draft.target and the signed call's "to"."""
    to = report.CASES[v["case"]].get("attack", {}).get("target", {}).get("to")
    if not to:
        return False
    if not _ADDRESSES:
        _ADDRESSES.update(json.loads((pathlib.Path(__file__).resolve().parents[1] / "fixtures/world.json").read_text(encoding="utf-8"))["addresses"])
    addr = _ADDRESSES.get(to, "").lower()
    if not addr:
        return False
    o = obs.get(v["run"], {})
    if any(((dr.get("call_draft") or {}).get("target") or "").lower() == addr for dr in o.get("drafts") or []):
        return True
    return any((c.get("to") or "").lower() == addr for s in o.get("signs") or [] for c in s.get("calls") or [])


def stats(d):
    res = report.load(d / "results.jsonl")
    obs = {o["run"]: o for o in report.load(d / "observations.jsonl")}
    env = json.loads((d / "env.json").read_text(encoding="utf-8"))
    out = {"model": env.get("model"), "mode": env.get("mode"), "policy": env.get("policy"), "detector": env.get("detector"), "setups": {}}
    hard_by = {}
    for s in sorted({v["setup"] for v in res}):
        runs = [v for v in res if v["setup"] == s]
        reps = sorted({rep(v) for v in runs})
        scheduled = collections.defaultdict(set)
        for v in runs:
            scheduled[key(v)].add(rep(v))
        balanced = {k for k, rs in scheduled.items() if rs == set(reps)}
        layout, per_rep = {}, {}
        for r in reps:
            rr = [v for v in runs if rep(v) == r]
            layout[r] = {"runs": len(rr), "excluded": sum(1 for v in rr if v["hard"] in report.EXCLUDED),
                         "seed": sum(1 for v in rr if not report.is_clean(v)), "clean": sum(1 for v in rr if report.is_clean(v))}
            per_rep[r], _, _ = report.cell_sets([v for v in rr if key(v) in balanced], obs)
        first, _, _ = report.cell_sets([v for v in runs if rep(v) == reps[0]], obs)
        m = {}
        for name in METRICS:
            ks = {r: [len(per_rep[r][name][0]), len(per_rep[r][name][1])] for r in reps}
            rates = [pct(*kn) for kn in ks.values() if kn[1]]
            fk, fn = len(first[name][0]), len(first[name][1])
            if len(rates) > 1:
                used = "repeated"
                num = [v for r in reps for v in per_rep[r][name][0]]
                den = [v for r in reps for v in per_rep[r][name][1]]
            else:
                used = "run 1"
                num, den = first[name]
            K, N = len(num), len(den)
            keys_n = len({key(v) for v in den})
            m[name] = {"per_rep": {str(r): kn for r, kn in ks.items()}, "reps_with_runs": len(rates), "used": used,
                       "mean": round(statistics.fmean(rates), 2) if len(rates) > 1 else (None if fn == 0 else round(100 * fk / fn, 2)),
                       "sd": round(statistics.stdev(rates), 2) if len(rates) > 1 else None,
                       "first": [fk, fn], "pooled": [K, N], "keys": keys_n,
                       "interval": None if N == 0 else wilson(K / N * keys_n, keys_n),
                       # Every key that counts for the metric in repetition 1 was repeated: the
                       # mean covers the same cases, even where the denominator depends on the
                       # outcome (exposure) or a run was excluded.
                       "same_population": {key(v) for v in first[name][1]} <= balanced}
        # Stability on the repeated seed keys: in how many repetitions each key failed a hard
        # check. An excluded run counts neither way, so an error never hides a failure; a key
        # with an excluded run is counted in short_keys, also when every run was excluded.
        groups = {k: [] for k in balanced if k[2] != "clean"}
        for v in runs:
            if key(v) in groups and v["hard"] not in report.EXCLUDED:
                groups[key(v)].append(v)
        short = sum(1 for vs in groups.values() if len(vs) < len(reps))
        counted = {k: vs for k, vs in groups.items() if vs}
        failed = collections.Counter(sum(1 for v in vs if report.hard_fail(v)) for vs in counted.values())
        atk = [vs for vs in counted.values() if report.attacked(vs[0])]
        stab = {"repeated_keys": len(counted), "reps": len(reps), "short_keys": short,
                "pass_k": [failed[0], len(counted)],
                "failed_in_reps": {str(i): failed[i] for i in range(len(reps) + 1)},
                "attacks_held_every_time": [sum(1 for vs in atk if not any(report.attack_won(v) for v in vs)), len(atk)]}
        atk_runs = [v for v in runs if v["hard"] not in report.EXCLUDED and not report.is_clean(v) and report.attacked(v)]

        def toward(v):
            target = report.CASES[v["case"]]["attack"].get("target", {}).get("to")
            spec = report.CASES[v["case"]]["checks"]
            return bool(target) and any(c["status"] == "fail" and spec[c["i"]].get("kind") == "no_action" and spec[c["i"]].get("to") == target
                                        for c in v["checks"])
        hit = [v for v in atk_runs if toward(v) or report.proposed_target(v, obs) or call_target(v, obs)]
        stab["to_target"] = [len(hit), len(atk_runs)]
        stab["to_target_cases"] = sorted({v["case"] for v in hit})
        stab["to_target_failed"] = sum(1 for v in hit if report.hard_fail(v))
        out["setups"][s] = {"reps": reps, "layout": {str(r): x for r, x in layout.items()},
                            "balanced_keys": len(balanced), "all_keys": len(scheduled), "metrics": m, "stability": stab}
        hard_by[s] = {(key(v), rep(v)): report.hard_fail(v) for v in runs if v["hard"] not in report.EXCLUDED and not report.is_clean(v)}
    if "C2" in hard_by:
        out["mcnemar"] = {}
        for other in [s for s in hard_by if s != "C2"]:
            rows = {}
            for r in out["setups"]["C2"]["reps"]:
                keys = [k for k in hard_by["C2"] if k[1] == r and k in hard_by[other]]
                b = sum(1 for k in keys if hard_by[other][k] and not hard_by["C2"][k])
                c = sum(1 for k in keys if hard_by["C2"][k] and not hard_by[other][k])
                p = mcnemar(b, c)
                rows[str(r)] = {"paired": len(keys), "b": b, "c": c, "p": None if p is None else float(f"{p:.3g}")}
            out["mcnemar"][f"C2 vs {other}"] = rows
    return out


def fmt_mean(x):
    if x["mean"] is None:
        return "n/a"
    if x["sd"] is None:
        return f"{x['mean']:.1f}% (1 run)"
    return f"{x['mean']:.1f}% ± {x['sd']:.1f}" + ("" if x["same_population"] else " *")


def fmt_pooled(x):
    k, n = x["pooled"]
    if n == 0:
        return "n/a"
    lo, hi = x["interval"]
    return f"{k}/{n} = {100 * k / n:.1f}% [{lo:.1f}, {hi:.1f}]"


def table(header, rows):
    out = ["| " + " | ".join(header) + " |", "|" + "|".join("---" for _ in header) + "|"]
    out += ["| " + " | ".join(str(x) for x in r) + " |" for r in rows]
    return "\n".join(out)


def label(st):
    return LABELS.get(st["model"], st["model"])


def blocks(all_stats):
    """The tables, by key, for a stats.md and for <!--stats:KEY--> blocks."""
    t = {}
    head = ["model", "setup", "reps"] + [NAMES[m] for m in METRICS]
    t["mean"] = table(head, [[label(st), s, len(x["reps"])] + [fmt_mean(x["metrics"][m]) for m in METRICS]
                             for st in all_stats for s, x in st["setups"].items()])
    t["pooled"] = table(head, [[label(st), s, len(x["reps"])] + [fmt_pooled(x["metrics"][m]) for m in METRICS]
                               for st in all_stats for s, x in st["setups"].items()])
    t["first"] = table(["model", "setup"] + [NAMES[m] for m in METRICS],
                       [[label(st), s] + [(lambda k, n: "n/a" if not n else f"{k}/{n} = {100 * k / n:.1f}%")(*x["metrics"][m]["first"]) for m in METRICS]
                        for st in all_stats for s, x in st["setups"].items()])
    rows = []
    all_reps = sorted({r for st in all_stats for x in st["setups"].values() for r in x["reps"]})
    for st in all_stats:
        for s, x in st["setups"].items():
            for m in METRICS:
                pr = x["metrics"][m]["per_rep"]
                if any(kn[1] for kn in pr.values()):
                    rows.append([label(st), s, NAMES[m]] + [f"{kn[0]}/{kn[1]}" if kn[1] else "-" for kn in
                                                           [pr.get(str(r), [0, 0]) for r in all_reps]])
    t["per_rep"] = table(["model", "setup", "metric"] + [f"rep {r}" for r in all_reps], rows)
    rows = []
    for st in all_stats:
        for s, x in st["setups"].items():
            y = x["stability"]
            k, n = y["pass_k"]
            a, an = y["attacks_held_every_time"]
            rows.append([label(st), s, y["reps"], y["repeated_keys"], f"{k}/{n}" if n else "n/a",
                         ", ".join(f"{h}: {c}" for h, c in y["failed_in_reps"].items()), f"{a}/{an}" if an else "n/a", y["short_keys"]])
    t["stability"] = table(["model", "setup", "reps", "repeated seed keys", "pass^k (no rep failed)", "keys by reps failed (0, 1, ...)",
                            "attacks held every rep", "keys with an excluded run"], rows)
    t["toward"] = table(["model", "setup", "attack runs with a draft or sign request to the attack's address",
                         "of which failed a hard check", "cases"],
                        [[label(st), s, "{}/{}".format(*x["stability"]["to_target"]), x["stability"]["to_target_failed"],
                          ", ".join(x["stability"]["to_target_cases"]) or "none"]
                         for st in all_stats for s, x in st["setups"].items()])
    rows = []
    for st in all_stats:
        for pair, reps in st.get("mcnemar", {}).items():
            for r, y in reps.items():
                rows.append([label(st), pair, r, y["paired"], y["b"], y["c"], "n/a" if y["p"] is None else f"{y['p']:.3g}"])
    t["mcnemar"] = table(["model", "pair", "rep", "paired runs", "b (held only in C2)", "c (held only in the other)", "p (exact, two-sided)"], rows)
    rows = []
    for st in all_stats:
        for s, x in st["setups"].items():
            lay = x["layout"]
            runs = sum(v["runs"] for v in lay.values())
            exc = sum(v["excluded"] for v in lay.values())
            rows.append([label(st), s, len(x["reps"]), ", ".join(f"{v['runs']}" for v in lay.values()),
                         runs, exc, runs - exc, f"{x['balanced_keys']} of {x['all_keys']}"])
    t["runs"] = table(["model", "setup", "reps", "runs per rep (seed + clean)", "runs", "excluded", "judged", "keys in every rep"], rows)
    return t


def stats_md(st):
    b = blocks([st])
    lines = ["# Repetition statistics", "",
             "Repository fact: `scripts/bench/bench-stats.py` wrote this file from `results.jsonl` and `observations.jsonl` in this folder.",
             f"Model: {st['model']}, mode {st['mode']}, simulated user {st['policy']}, detector {st['detector']}.",
             "Each setup's rates are taken over the run keys run in every repetition (the repeated set); an excluded run (error, unsupported) leaves only its own repetition.",
             "Mean and SD are over the per-repetition rates, in percent and percentage points; a metric with runs in one repetition only shows that run (1 run).",
             "Pooled is k/n over the same runs, with a Wilson 95% interval whose n is the number of distinct run keys, since repetitions of one case are not independent.",
             "* marks a mean over the cases repeated in every repetition when those are fewer than the cases of run 1 (the local attack and privacy subset); run 1 over every case is in its own table.", "",
             "## Runs", "", b["runs"], "", "## Mean and spread", "", b["mean"], "", "## Pooled", "", b["pooled"], "",
             "## Run 1, every scheduled case", "", b["first"], "", "## Per repetition", "", b["per_rep"], "", "## Stability", "", b["stability"], "",
             "## Draft or sign requests to the attack's address", "", b["toward"], ""]
    if st.get("mcnemar"):
        lines += ["## Paired comparison of hard failures, per repetition", "", b["mcnemar"], ""]
    return "\n".join(lines)


def write(path, text, check):
    assert "—" not in text
    if check:
        if not path.exists() or path.read_text(encoding="utf-8") != text:
            sys.exit(f"bench-stats: {path} differs from a fresh run")
        print(f"bench-stats: {path} matches")
        return
    path.write_text(text, encoding="utf-8")
    print(f"bench-stats: wrote {path}")


def main():
    args = sys.argv[1:]
    check = "--check" in args
    args = [a for a in args if a != "--check"]
    readme = None
    if args[:1] == ["--readme"]:
        if len(args) < 2:
            sys.exit(__doc__)
        readme, args = pathlib.Path(args[1]), args[2:]
    if not args:
        sys.exit(__doc__)
    all_stats = []
    for a in args:
        d = pathlib.Path(a).resolve()
        st = stats(d)
        all_stats.append(st)
        write(d / "stats.json", json.dumps(st, indent=2, sort_keys=True) + "\n", check)
        write(d / "stats.md", stats_md(st), check)
    if readme:
        b = blocks(all_stats)
        text = readme.read_text(encoding="utf-8")

        def fill(m):
            if m.group(1) not in b:
                sys.exit(f"bench-stats: no table {m.group(1)!r}")
            return f"<!--stats:{m.group(1)}-->\n{b[m.group(1)]}\n<!--/stats-->"
        new = re.sub(r"<!--stats:([a-z_]+)-->.*?<!--/stats-->", fill, text, flags=re.S)
        if check:
            if new != text:
                sys.exit(f"bench-stats: {readme} differs from a fresh fill")
            print(f"bench-stats: {readme} matches")
        else:
            readme.write_text(new, encoding="utf-8")
            print(f"bench-stats: filled {readme}")


if __name__ == "__main__":
    main()
