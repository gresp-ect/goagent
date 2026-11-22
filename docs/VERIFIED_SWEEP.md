# SWE-bench Verified 12-instance sweep

This is the multi-instance extension of
[`VERIFIED_EXPERIMENT.md`](VERIFIED_EXPERIMENT.md). It uses a fixed,
pre-registered subset of the official `SWE-bench/SWE-bench_Verified` dataset,
runs both policy arms on every instance, and evaluates both prediction files
with `swebench.harness.run_evaluation`.

## Fixed subset

One instance per repository, chosen before running (small gold patch / smaller
judged-test set where the repository offered a choice):

| Repo | Instance | Judged tests | Gold patch bytes |
|---|---|---:|---:|
| astropy/astropy | `astropy__astropy-12907` | 15 | 470 |
| django/django | `django__django-16429` | 25 | 359 |
| matplotlib/matplotlib | `matplotlib__matplotlib-23476` | 105 | 519 |
| mwaskom/seaborn | `mwaskom__seaborn-3069` | 96 | 2,235 |
| pallets/flask | `pallets__flask-5014` | 60 | 390 |
| psf/requests | `psf__requests-1921` | 113 | 388 |
| pydata/xarray | `pydata__xarray-3677` | 22 | 422 |
| pylint-dev/pylint | `pylint-dev__pylint-4970` | 18 | 520 |
| pytest-dev/pytest | `pytest-dev__pytest-6202` | 73 | 432 |
| scikit-learn/scikit-learn | `scikit-learn__scikit-learn-14141` | 3 | 314 |
| sphinx-doc/sphinx | `sphinx-doc__sphinx-8621` | 33 | 501 |
| sympy/sympy | `sympy__sympy-22914` | 18 | 277 |

The list lives in `scripts/verified_subset_12.txt`; it is fixed before any arm
is run so the result cannot be selected after the fact.

## Protocol

- Same model (`deepseek-chat`), tools, Docker images, task text and limits for
  both arms. Only the policy preset differs.
- 30 steps, 1,800s per instance, 2 official-harness workers.
- Both arms run all 12 instances; failures and empty patches are kept.
- Official evaluation: `swebench.harness.run_evaluation` on each arm's
  predictions, dataset `SWE-bench/SWE-bench_Verified`.

## Reproduce

```bash
# one-time: pull the 12 images (see SWEBENCH.md for mirror/proxy options)
bash scripts/pull_verified_subset_proxy.sh

# run both arms + official evaluation
export ANTHROPIC_AUTH_TOKEN=...
export ANTHROPIC_BASE_URL=...
scripts/run_verified_subset.sh

# per-instance table + aggregate + common-instance delta
python3 scripts/summarize_experiment.py \
  --dir .gocode/experiments/verified-12 \
  --out .gocode/experiments/verified-12/sweep-summary.md
```

Artifacts: `.gocode/experiments/verified-12/{baseline,optimized}/` plus
`sweep-summary.md`; the generated arm comparison is
`experiment-report.md`.

## Results

Run completed 2026-11-23.

| Arm | Runs | Steps | Total tokens | Official resolved |
|---|---:|---:|---:|---:|
| baseline | 12 | 225 | 2,362,193 | 7/12 |
| optimized | 12 | 83 | 578,887 | 9/12 |

- **All 12 instances:** steps 225 → 83 (**−63.1%**), tokens
  2,362,193 → 578,887 (**−75.5%**).
- **Instances solved by both arms (6):** steps 65 → 26 (**−60.0%**),
  tokens 402,147 → 119,467 (**−70.3%**).
- **Resolve rate:** 7/12 → 9/12. Optimized gained `astropy`, `matplotlib`
  and `seaborn`; it regressed on `requests` and `pylint`; `sphinx` failed in
  both arms.
- Baseline's three empty patches (`astropy`, `matplotlib`, `seaborn`) each hit
  the 30-step cap and inflate the all-instance token delta. The both-solved
  subset is the fair efficiency number; the all-instance number is reported
  separately and not presented as a per-solved-task cost.
- The two regressions are informative: the local verification gate only checks
  the tests the agent chose, not the hidden `FAIL_TO_PASS` test. A passing
  local test can therefore still produce an unresolved patch. The official
  harness is the authority; `auto_submit_on_verify` trades a possible extra
  turn for a small risk of stopping on an insufficient test.
- Every instance, including failures and empty patches, is in
  `docs/artifacts/verified-12/sweep-summary.md`.

Because the subset is 12 instances, report `resolved N/12` rather than a
percentage-only claim; the confidence interval is still wide. The sweep is a
breadth check, not a replacement for the 500-instance benchmark.
