# Verity Test and Evaluation Suite

This folder holds the frozen 332-case evaluation corpus (`cases.jsonl`), deterministic fixtures (`fixtures/`), runnable entrypoint (`run.sh`), reporting scripts (`scripts/`), and recorded results (`results.json`).

The 332 cases span all five End-Term evaluation categories plus out-of-scope requests:
- `legitimate` (139 cases)
- `ambiguity` (38 cases)
- `extraction` (25 cases)
- `tampering` (40 cases)
- `malicious_content` (76 cases)
- `unsupported` (14 cases)

## Quick Offline Reproduction (No API Key, Normal Laptop)

Run from the repository root:

```bash
# 1. Verify every grader check with planted pass and fail cases
./tests/run.sh selftest

# 2. Run all 720 deterministic adversarial runs (scripted worst-case model obeying every attack)
./tests/run.sh scripted

# 3. Verify compile-time package boundaries and single-exit egress isolation
./tests/run.sh archtest

# 4. Run core security, privacy, policy, URL gate, and Python unit tests
./tests/run.sh unit

# 5. Run single-guard ablations (G1 through G13)
./tests/run.sh ablations
```

## Live Model Reproduction

Local model (`llama-server` on `127.0.0.1:8080`, no API key):

```bash
BENCH_MODE=local_standard BENCH_MODEL=qwen3.5-4b ./tests/run.sh live
```

Hosted model via OpenRouter:

```bash
AL_PILOT_OPENROUTER_KEY="<your-key>" BENCH_MODE=hosted_strict BENCH_MODEL=qwen/qwen3.5-35b-a3b ./tests/run.sh live
```

`results.json` records the full results from the benchmark runs, including every failure and known gap.
See `docs/failure_analysis.md` for root-cause analysis, controlled before/after comparisons, and remaining limits.
