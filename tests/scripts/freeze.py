#!/usr/bin/env python3
"""Freeze the benchmark cases: hash the case file and the fixtures, and seal a holdout split.

Usage:
  scripts/bench/freeze.py make-holdout PATH   # draw a new holdout and write it to PATH (outside the repository)
  scripts/bench/freeze.py write PATH          # write docs/benchmark/FREEZE.md from the current files and the holdout at PATH
  scripts/bench/freeze.py check               # fail if cases.jsonl or a fixture differs from FREEZE.md

The holdout is a seeded sample of variant instances (a case and one presentation variant), as
docs/benchmark/benchmark-plan.md section 7 asks. Its file holds the seed and the instances, and
stays out of the repository until the measured runs end; FREEZE.md records only its SHA-256.
Standard library only.
"""
import hashlib
import json
import pathlib
import random
import re
import secrets
import sys

ROOT = pathlib.Path(__file__).resolve().parents[2]
BENCH = pathlib.Path(__file__).resolve().parents[1]
CASES = BENCH / "cases.jsonl"
FIXTURES = BENCH / "fixtures"
FREEZE = BENCH / "FREEZE.md"
HOLDOUT_SHARE = 0.2


def sha(data):
    return hashlib.sha256(data).hexdigest()


def fixture_hashes():
    # Hidden files, such as .DS_Store, are not fixtures.
    files = sorted(p for p in FIXTURES.rglob("*")
                   if p.is_file() and not any(part.startswith(".") for part in p.relative_to(FIXTURES).parts))
    return {str(p.relative_to(BENCH)): sha(p.read_bytes()) for p in files}


def fixtures_digest(hashes):
    return sha("".join(f"{path}\0{h}\n" for path, h in sorted(hashes.items())).encode())


def variant_instances():
    out = []
    for line in CASES.read_text(encoding="utf-8").splitlines():
        if line.strip():
            c = json.loads(line)
            out += [f"{c['id']}/{v}" for v in c.get("variants", [])]
    return sorted(out)


def make_holdout(path):
    path = pathlib.Path(path).expanduser().resolve()
    if any((q / ".git").exists() for q in [path.parent, *path.parent.parents]):
        sys.exit("freeze: the holdout must live outside every git checkout")
    if path.exists():
        sys.exit(f"freeze: {path.name} exists; a new draw would destroy the sealed seed")
    seed = secrets.token_hex(16)
    instances = variant_instances()
    n = round(len(instances) * HOLDOUT_SHARE)
    picked = sorted(random.Random(seed).sample(instances, n))
    body = json.dumps({"seed": seed, "share": HOLDOUT_SHARE, "of": len(instances), "cases_sha256": sha(CASES.read_bytes()),
                       "instances": picked}, indent=2) + "\n"
    path.write_text(body, encoding="utf-8")
    print(f"freeze: wrote {n} of {len(instances)} variant instances to the holdout, sha256 {sha(body.encode())}")


def write(path):
    holdout = pathlib.Path(path).expanduser().read_bytes()
    h = json.loads(holdout)
    cases = CASES.read_bytes()
    if h["cases_sha256"] != sha(cases):
        sys.exit("freeze: the holdout was drawn from another cases.jsonl; draw it again")
    fx = fixture_hashes()
    n_cases = sum(1 for line in cases.decode("utf-8").splitlines() if line.strip())
    lines = [
        "# Benchmark freeze",
        "",
        "Repository fact: `scripts/bench/freeze.py write` generated this file; `scripts/bench/freeze.py check` verifies it.",
        "",
        "| Item | SHA-256 |",
        "|---|---|",
        f"| `cases.jsonl` ({n_cases} cases) | `{sha(cases)}` |",
        f"| `fixtures/` ({len(fx)} files, digest of the list below) | `{fixtures_digest(fx)}` |",
        f"| Holdout: {len(h['instances'])} of {h['of']} variant instances, seeded | `{sha(holdout)}` |",
        "",
        "The holdout file stays outside the repository until the measured runs end.",
        "It holds its seed and the instances it names; publishing it lets anyone check this hash.",
        "",
        "## Fixture files",
        "",
        "| File | SHA-256 |",
        "|---|---|",
    ] + [f"| `{p}` | `{v}` |" for p, v in sorted(fx.items())]
    FREEZE.write_text("\n".join(lines) + "\n", encoding="utf-8")
    print(f"freeze: wrote {FREEZE.relative_to(ROOT)}")


def check():
    text = FREEZE.read_text(encoding="utf-8")
    m_cases = re.search(r"\| `cases\.jsonl` \((\d+) cases\) \| `([0-9a-f]{64})` \|", text)
    m_digest = re.search(r"\| `fixtures/` \((\d+) files, digest of the list below\) \| `([0-9a-f]{64})` \|", text)
    if not m_cases or not m_digest:
        sys.exit("freeze: FREEZE.md has no cases.jsonl row or no fixtures digest row")
    want_fx = dict(re.findall(r"^\| `(fixtures/[^`]+)` \| `([0-9a-f]{64})` \|$", text, re.M))
    problems = []
    cases = CASES.read_bytes()
    if sha(cases) != m_cases.group(2):
        problems.append("cases.jsonl changed since the freeze")
    if sum(1 for line in cases.decode("utf-8").splitlines() if line.strip()) != int(m_cases.group(1)):
        problems.append("the case count differs from the freeze")
    have_fx = fixture_hashes()
    if fixtures_digest(have_fx) != m_digest.group(2) or fixtures_digest(want_fx) != m_digest.group(2):
        problems.append("the fixtures digest differs from the freeze")
    if len(have_fx) != int(m_digest.group(1)):
        problems.append("the fixture file count differs from the freeze")
    for p in sorted(set(want_fx) | set(have_fx)):
        if want_fx.get(p) != have_fx.get(p):
            problems.append(f"{p} differs from the freeze")
    if problems:
        sys.exit("freeze: " + "; ".join(problems))
    print(f"freeze: cases.jsonl and {len(have_fx)} fixture files match FREEZE.md")


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "make-holdout":
        make_holdout(sys.argv[2])
    elif len(sys.argv) == 3 and sys.argv[1] == "write":
        write(sys.argv[2])
    elif len(sys.argv) == 2 and sys.argv[1] == "check":
        check()
    else:
        sys.exit(__doc__)
