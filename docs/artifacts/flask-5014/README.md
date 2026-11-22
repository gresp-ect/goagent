# `pallets__flask-5014` experiment artifacts

These files are the tracked copy of
`.gocode/experiments/flask-5014-v4/`, generated on 2026-11-22.

- Dataset: `SWE-bench/SWE-bench_Verified` (test split)
- Instance: `pallets__flask-5014`
- Model: `deepseek-chat` via the Anthropic Messages API
- Environment: Docker image
  `swebench/sweb.eval.x86_64.pallets_1776_flask-5014:latest`
- Command:

  ```bash
  goc experiment \
    -config configs/swebench-deepseek.example.json \
    -dataset .gocode/swebench_verified_v5.jsonl \
    -instances pallets__flask-5014 -name flask-5014-v4 -eval
  ```

Result:

| Arm | Steps | Input tokens | Output tokens | Total tokens | Official resolved |
|---|---:|---:|---:|---:|---|
| baseline | 6 | 19,932 | 542 | 20,474 | 1/1 |
| optimized | 3 | 9,747 | 267 | 10,014 | 1/1 |

Files:

- `experiment-report.md` — generated comparison, targets and official status.
- `analysis.md` — `goc analyze` report over both traces.
- `baseline/`, `optimized/` — prediction JSONL, JSONL trajectory, and the
  official harness' final report JSON for that arm.

The full protocol and threat discussion are in
[`../../VERIFIED_EXPERIMENT.md`](../../VERIFIED_EXPERIMENT.md).
