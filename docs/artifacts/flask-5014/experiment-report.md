# Go Code SWE-bench Verified experiment

Generated: 2026-11-22T22:50:39+08:00  
Duration: 1m36s

## Setup

- Dataset: `SWE-bench/SWE-bench_Verified`
- Instances: `pallets__flask-5014`
- Model: `deepseek-chat` (anthropic:deepseek-chat)
- Environment: `docker`
- Arms share the same model, tools, environment, task text and instance checkout. Only the policy preset differs.

## Policy levers

| Lever | baseline | optimized |
|---|---|---|
| layered context | off | on |
| compression | off | on |
| duplicate-call dedupe | off | on |
| repository map | off | off (retrieval replaces it) |
| issue-driven retrieval | off | on |
| tool-output cap | 30000 chars | 8000 chars |
| exploration budget | 0 | 10 |
| verification gate | off | on |
| auto-submit after verification | off | on |

## Results

| Arm | Runs | Steps | Input tokens | Output tokens | Total tokens | Tool calls | Test runs | Edits | Submitted | Verified | Invalid exploration | Verification defects |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| baseline | 1 | 6 | 19932 | 542 | 20474 | 7.0 | 1 | 1 | 1 | 1 | 0 | 0 |
| optimized | 1 | 3 | 9747 | 267 | 10014 | 3.0 | 1 | 1 | 1 | 1 | 0 | 0 |

## Controlled comparison

- Steps: 6 → 3 (**50.0% reduction**)
- Total tokens: 20474 → 10014 (**51.1% reduction**)
- Input tokens: 19932 → 9747 (51.1% reduction)
- Tool calls: 7.0 → 3.0 (57.1% reduction)

### Design targets

- Steps reduced by at least 34%: **true** (measured 50.0%)
- Tokens reduced by at least 45%: **true** (measured 51.1%)
- Official evaluation on the optimized arm: **passed**

## Official evaluation

- **baseline**: resolved **1/1** (100.0%)
  - `pallets__flask-5014`: resolved=true patch_applied=true
- **optimized**: resolved **1/1** (100.0%)
  - `pallets__flask-5014`: resolved=true patch_applied=true

## Findings from trajectory analysis

- **baseline** (`pallets__flask-5014`): reads 1 (duplicate 0), searches 1 (empty 0), listings 0, tests 1 (failed 0), first edit step 3
- **baseline**: no invalid exploration or verification defects detected.
- **optimized** (`pallets__flask-5014`): reads 1 (duplicate 0), searches 0 (empty 0), listings 0, tests 1 (failed 0), first edit step 2
- **optimized**: no invalid exploration or verification defects detected.

## Artifacts

- baseline predictions: `.gocode/experiments/flask-5014-v4/baseline/predictions.jsonl`
- baseline traces: `.gocode/experiments/flask-5014-v4/baseline/traces`
- optimized predictions: `.gocode/experiments/flask-5014-v4/optimized/predictions.jsonl`
- optimized traces: `.gocode/experiments/flask-5014-v4/optimized/traces`
- Experiment directory: `.gocode/experiments/flask-5014-v4`

## Reproduce

```bash
goc experiment -config <config> -dataset <verified.jsonl> -instances pallets__flask-5014 -eval
```
