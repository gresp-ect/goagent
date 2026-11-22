# `verified-12` sweep artifacts

Tracked copy of `.gocode/experiments/verified-12/`, generated on 2026-11-23
with the fixed subset in `scripts/verified_subset_12.txt`.

- Dataset: `SWE-bench/SWE-bench_Verified` (test split)
- Model: `deepseek-chat`
- Arms: `baseline`, `optimized`; same images, task text, 30 steps, 1,800s
- Official evaluation: `swebench.harness.run_evaluation`, 2 workers

## Result

| Arm | Runs | Steps | Total tokens | Official resolved |
|---|---:|---:|---:|---:|
| baseline | 12 | 225 | 2,362,193 | 7/12 |
| optimized | 12 | 83 | 578,887 | 9/12 |

- All 12 instances: steps −63.1%, tokens −75.5%.
- Instances solved by **both** arms (6): steps 65 → 26 (−60.0%),
  tokens 402,147 → 119,467 (−70.3%).
- Optimized gained `astropy`, `matplotlib`, `seaborn`; regressed on
  `requests` and `pylint`; `sphinx` failed in both.
- Baseline's three empty patches (30-step cap) inflate the all-instance token
  delta; use the both-solved subset for the fair efficiency comparison.

Files:

- `sweep-summary.md` — per-instance steps/tokens/resolved.
- `experiment-report.md` — generated arm comparison.
- `analysis.md` — `goc analyze` over all 24 traces.
- `baseline/`, `optimized/` — predictions, traces, official eval JSON.
- `run.log` — full command output.

Protocol and fixed list: [`../../VERIFIED_SWEEP.md`](../../VERIFIED_SWEEP.md).
