# SWE-bench Verified single-instance experiment

This is the end-to-end experiment for the last project milestone: one Verified
instance is solved twice (baseline vs optimized), the trajectories are analyzed,
and both prediction files are evaluated by the official
`swebench.harness.run_evaluation`.

## Question

Can trace-driven context/decision optimizations reduce execution steps and
token consumption on a real SWE-bench Verified instance without breaking the
official pass criterion?

## Design

- **Dataset:** `SWE-bench/SWE-bench_Verified` (test split), fetched with
  `scripts/fetch_swebench.py`.
- **Instance:** `pallets__flask-5014` — require a non-empty Blueprint name.
  Small gold patch (`src/flask/blueprints.py`, add a `ValueError` guard), one
  FAIL_TO_PASS test, a real prebuilt evaluation image.
- **Arms:** the `baseline` and `optimized` presets in `internal/config/policy.go`.
  Both use the same model (`deepseek-chat`), tools, Docker image, task text,
  `max_steps` and per-command timeouts. Only the policy differs.
- **Primary endpoints:** agent loop steps and total provider-reported tokens
  (input + output) for the single instance.
- **Quality endpoint:** official `resolved` status of the optimized prediction.

## Policy difference

| Lever | baseline | optimized |
|---|---|---|
| session knowledge layer | off | on |
| issue-driven retrieval | off | on |
| repository map | off | off (retrieval replaces it) |
| trajectory compression | off | on |
| duplicate-call dedupe | off | on |
| exploration budget | 0 | 10 |
| verification gate | off | on |
| auto-submit after verification | off | on |
| per-observation output cap | 30,000 chars | 8,000 chars |

## Reproduction

```bash
# one-time
python3 scripts/fetch_swebench.py --out .gocode/swebench_verified_v5.jsonl
docker pull swebench/sweb.eval.x86_64.pallets_1776_flask-5014:latest

# two arms + official evaluation + report
scripts/run_verified_experiment.sh pallets__flask-5014
```

Equivalent explicit command:

```bash
goc experiment \
  -config configs/swebench-deepseek.example.json \
  -dataset .gocode/swebench_verified_v5.jsonl \
  -instances pallets__flask-5014 \
  -name flask-5014 \
  -eval
```

Artifacts land under `.gocode/experiments/flask-5014/`:
`baseline/` and `optimized/` each contain `predictions.jsonl`, `traces/` and
`eval-reports/`; the summary is `experiment-report.md`.

## Results

Command: `goc experiment -config configs/swebench-deepseek.example.json
-dataset .gocode/swebench_verified_v5.jsonl -instances pallets__flask-5014
-name flask-5014-v4 -eval`

| Arm | Steps | Input tokens | Output tokens | Total tokens | Tool calls | Test runs | Edits | Locally verified | Official resolved |
|---|---:|---:|---:|---:|---:|---:|---:|---|---|
| baseline | 6 | 19,932 | 542 | 20,474 | 7 | 1 | 1 | yes | **1/1 resolved** |
| optimized | 3 | 9,747 | 267 | 10,014 | 3 | 1 | 1 | yes | **1/1 resolved** |

Deltas:

- Steps: **6 → 3, −50.0%**
- Total tokens: **20,474 → 10,014, −51.1%**
- Input tokens: 19,932 → 9,747, −51.1%
- Tool calls: 7 → 3, −57.1%
- Official harness: both arms resolved the instance
  (`patch_successfully_applied=true`), so the optimized arm preserves the pass
  criterion while halving cost.

The design targets (≥34% fewer steps, ≥45% fewer tokens) are both met, with
margin.

## Trajectory findings

Baseline (6 steps):

1. `search_code` for `class Blueprint` and `def __init__` (two calls in one turn)
2. `read_file src/flask/blueprints.py` lines 117–260
3. `edit_file` inserting the empty-name guard
4. `python -m pytest tests/test_blueprints.py -q`
5. an ad-hoc `python -c` construction check
6. `submit`

Optimized (3 steps):

1. `read_file src/flask/blueprints.py` lines 100–200 (guided by retrieval)
2. `edit_file` inserting the same guard
3. `python -m pytest tests/test_blueprints.py -q`; the verification gate accepts
   the passing run and `auto_submit_on_verify` ends the run immediately.

The retrieval layer selected `src/flask/blueprints.py` (plus, in earlier
iterations, unrelated files that mentioned `name`/`Blueprint`). The first two
experiment iterations exposed a real defect: a single result-capped recursive
grep spent its budget on `tests/` and never reached `src/`. The fix searches
source-like top-level directories first, excludes test/docs candidates once an
implementation candidate matches, and drops files far below the top score.
A second issue — the model re-searching after a successful retrieval — was
fixed by disabling list/search/plan tools for the first two steps while
retrieval candidates are present (`retrieval_first`).

Neither arm produced invalid-exploration or verification-defect findings in the
final run.

## Artifacts

Tracked copy: [`docs/artifacts/flask-5014/`](artifacts/flask-5014/).

```
docs/artifacts/flask-5014/experiment-report.md
docs/artifacts/flask-5014/analysis.md
docs/artifacts/flask-5014/baseline/predictions.jsonl
docs/artifacts/flask-5014/baseline/traces/*.jsonl
docs/artifacts/flask-5014/baseline/eval-reports/*.json
docs/artifacts/flask-5014/optimized/predictions.jsonl
docs/artifacts/flask-5014/optimized/traces/*.jsonl
docs/artifacts/flask-5014/optimized/eval-reports/*.json
```

The local run also leaves the same tree under `.gocode/experiments/flask-5014-v4/`
(the artifact directory is gitignored).

The generated report contains the same tables, the per-arm official
resolved status, and the trajectory findings above.

## Multi-instance follow-up

The fixed 12-instance sweep in [`VERIFIED_SWEEP.md`](VERIFIED_SWEEP.md) extends
this result: baseline 7/12 → optimized 9/12 official resolved, with steps
−63.1% and tokens −75.5% over all 12 (both-solved subset: −60.0% / −70.3%).
It also exposes two regressions caused by stopping on locally passing but
insufficient tests, so the single-instance result should be read together with
that sweep.

## Threats to validity

- One instance, one model, one run per arm. Steps and tokens vary with model
  sampling; `temperature` is 0 for the closest comparison.
- The official harness uses the prebuilt instance image; the agent run uses the
  same image, which removes dependency drift but does not remove model
  stochasticity.
- The optimized arm changes several levers at once. Per-lever ablation is
  possible by editing `policy.*` and re-running the same command.
