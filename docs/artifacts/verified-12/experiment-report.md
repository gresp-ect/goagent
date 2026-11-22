# Go Code SWE-bench Verified experiment

Generated: 2026-11-23T00:56:31+08:00  
Duration: 30m55s

## Setup

- Dataset: `SWE-bench/SWE-bench_Verified`
- Instances: `astropy__astropy-12907`, `django__django-16429`, `matplotlib__matplotlib-23476`, `mwaskom__seaborn-3069`, `pallets__flask-5014`, `psf__requests-1921`, `pydata__xarray-3677`, `pylint-dev__pylint-4970`, `pytest-dev__pytest-6202`, `scikit-learn__scikit-learn-14141`, `sphinx-doc__sphinx-8621`, `sympy__sympy-22914`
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
| retrieval-first tool gating | off | on (2 steps) |

## Results

| Arm | Runs | Steps | Input tokens | Output tokens | Total tokens | Tool calls | Test runs | Edits | Submitted | Verified | Invalid exploration | Verification defects |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| baseline | 12 | 225 | 2336894 | 25299 | 2362193 | 21.3 | 25 | 13 | 8 | 8 | 8 | 4 |
| optimized | 12 | 83 | 568969 | 9918 | 578887 | 7.8 | 12 | 15 | 12 | 12 | 2 | 0 |

## Controlled comparison

- Steps: 225 → 83 (**63.1% reduction**)
- Total tokens: 2362193 → 578887 (**75.5% reduction**)
- Input tokens: 2336894 → 568969 (75.7% reduction)
- Tool calls: 21.3 → 7.8 (63.3% reduction)

### Design targets

- Steps reduced by at least 34%: **true** (measured 63.1%)
- Tokens reduced by at least 45%: **true** (measured 75.5%)
- Official evaluation on the optimized arm: **failed**

## Official evaluation

- **baseline**: resolved **7/9** (77.8%)
  - `django__django-16429`: resolved=true patch_applied=true
  - `pallets__flask-5014`: resolved=true patch_applied=true
  - `psf__requests-1921`: resolved=false patch_applied=true
  - `pydata__xarray-3677`: resolved=true patch_applied=true
  - `pylint-dev__pylint-4970`: resolved=true patch_applied=true
  - `pytest-dev__pytest-6202`: resolved=true patch_applied=true
  - `scikit-learn__scikit-learn-14141`: resolved=true patch_applied=true
  - `sphinx-doc__sphinx-8621`: resolved=false patch_applied=true
  - `sympy__sympy-22914`: resolved=true patch_applied=true
- **optimized**: resolved **9/12** (75.0%)
  - `astropy__astropy-12907`: resolved=true patch_applied=true
  - `django__django-16429`: resolved=true patch_applied=true
  - `matplotlib__matplotlib-23476`: resolved=true patch_applied=true
  - `mwaskom__seaborn-3069`: resolved=true patch_applied=true
  - `pallets__flask-5014`: resolved=true patch_applied=true
  - `psf__requests-1921`: resolved=false patch_applied=true
  - `pydata__xarray-3677`: resolved=true patch_applied=true
  - `pylint-dev__pylint-4970`: resolved=false patch_applied=true
  - `pytest-dev__pytest-6202`: resolved=true patch_applied=true
  - `scikit-learn__scikit-learn-14141`: resolved=true patch_applied=true
  - `sphinx-doc__sphinx-8621`: resolved=false patch_applied=true
  - `sympy__sympy-22914`: resolved=true patch_applied=true

## Findings from trajectory analysis

- **baseline** (`astropy__astropy-12907`) invalid exploration: no edit was produced
- **baseline** (`astropy__astropy-12907`) verification defect: step budget exhausted before completion
- **baseline** (`astropy__astropy-12907`): reads 3 (duplicate 0), searches 3 (empty 2), listings 0, tests 0 (failed 0), first edit step 0
- **baseline** (`django__django-16429`): reads 2 (duplicate 0), searches 0 (empty 0), listings 0, tests 1 (failed 0), first edit step 3
- **baseline** (`matplotlib__matplotlib-23476`) invalid exploration: 4 searches returned no matches
- **baseline** (`matplotlib__matplotlib-23476`) invalid exploration: no edit was produced
- **baseline** (`matplotlib__matplotlib-23476`) verification defect: step budget exhausted before completion
- **baseline** (`matplotlib__matplotlib-23476`): reads 6 (duplicate 0), searches 7 (empty 4), listings 0, tests 0 (failed 0), first edit step 0
- **baseline** (`mwaskom__seaborn-3069`) invalid exploration: 3 searches returned no matches
- **baseline** (`mwaskom__seaborn-3069`) invalid exploration: no edit was produced
- **baseline** (`mwaskom__seaborn-3069`) verification defect: step budget exhausted before completion
- **baseline** (`mwaskom__seaborn-3069`): reads 8 (duplicate 0), searches 5 (empty 3), listings 2, tests 0 (failed 0), first edit step 0
- **baseline** (`pallets__flask-5014`): reads 1 (duplicate 0), searches 2 (empty 1), listings 0, tests 1 (failed 0), first edit step 3
- **baseline** (`psf__requests-1921`) invalid exploration: 4 searches returned no matches
- **baseline** (`psf__requests-1921`): reads 7 (duplicate 0), searches 6 (empty 4), listings 1, tests 3 (failed 0), first edit step 7
- **baseline** (`pydata__xarray-3677`) invalid exploration: first edit only at step 10 (prolonged exploration)
- **baseline** (`pydata__xarray-3677`): reads 4 (duplicate 0), searches 2 (empty 2), listings 0, tests 4 (failed 0), first edit step 10
- **baseline** (`pylint-dev__pylint-4970`) invalid exploration: first edit only at step 10 (prolonged exploration)
- **baseline** (`pylint-dev__pylint-4970`): reads 6 (duplicate 0), searches 3 (empty 2), listings 0, tests 3 (failed 1), first edit step 10
- **baseline** (`pytest-dev__pytest-6202`): reads 2 (duplicate 0), searches 3 (empty 1), listings 0, tests 9 (failed 0), first edit step 5
- **baseline** (`scikit-learn__scikit-learn-14141`): reads 2 (duplicate 0), searches 0 (empty 0), listings 0, tests 1 (failed 0), first edit step 2
- **baseline** (`sphinx-doc__sphinx-8621`) invalid exploration: repeated 1 identical code search(es)
- **baseline** (`sphinx-doc__sphinx-8621`) verification defect: no test run after the final edit
- **baseline** (`sphinx-doc__sphinx-8621`) verification defect: step budget exhausted before completion
- **baseline** (`sphinx-doc__sphinx-8621`): reads 3 (duplicate 0), searches 4 (empty 2), listings 0, tests 2 (failed 0), first edit step 7
- **baseline** (`sympy__sympy-22914`) invalid exploration: 3 searches returned no matches
- **baseline** (`sympy__sympy-22914`): reads 3 (duplicate 0), searches 3 (empty 3), listings 0, tests 1 (failed 0), first edit step 8
- **optimized** (`astropy__astropy-12907`): reads 2 (duplicate 0), searches 0 (empty 0), listings 0, tests 1 (failed 0), first edit step 3
- **optimized** (`django__django-16429`): reads 1 (duplicate 0), searches 0 (empty 0), listings 0, tests 1 (failed 0), first edit step 2
- **optimized** (`matplotlib__matplotlib-23476`) invalid exploration: first edit only at step 12 (prolonged exploration)
- **optimized** (`matplotlib__matplotlib-23476`): reads 1 (duplicate 0), searches 0 (empty 0), listings 0, tests 1 (failed 0), first edit step 12
- **optimized** (`mwaskom__seaborn-3069`): reads 5 (duplicate 0), searches 0 (empty 0), listings 0, tests 1 (failed 0), first edit step 6
- **optimized** (`pallets__flask-5014`): reads 1 (duplicate 0), searches 0 (empty 0), listings 0, tests 1 (failed 0), first edit step 2
- **optimized** (`psf__requests-1921`): reads 1 (duplicate 0), searches 0 (empty 0), listings 0, tests 1 (failed 0), first edit step 3
- **optimized** (`pydata__xarray-3677`): reads 5 (duplicate 0), searches 2 (empty 2), listings 0, tests 1 (failed 0), first edit step 8
- **optimized** (`pylint-dev__pylint-4970`) invalid exploration: first edit only at step 12 (prolonged exploration)
- **optimized** (`pylint-dev__pylint-4970`): reads 6 (duplicate 0), searches 0 (empty 0), listings 0, tests 1 (failed 0), first edit step 12
- **optimized** (`pytest-dev__pytest-6202`): reads 1 (duplicate 0), searches 0 (empty 0), listings 0, tests 1 (failed 0), first edit step 3
- **optimized** (`scikit-learn__scikit-learn-14141`): reads 2 (duplicate 0), searches 0 (empty 0), listings 0, tests 1 (failed 0), first edit step 2
- **optimized** (`sphinx-doc__sphinx-8621`): reads 2 (duplicate 0), searches 0 (empty 0), listings 0, tests 1 (failed 0), first edit step 7
- **optimized** (`sympy__sympy-22914`): reads 0 (duplicate 0), searches 0 (empty 0), listings 0, tests 1 (failed 0), first edit step 2

## Artifacts

- baseline predictions: `.gocode/experiments/verified-12/baseline/predictions.jsonl`
- baseline traces: `.gocode/experiments/verified-12/baseline/traces`
- optimized predictions: `.gocode/experiments/verified-12/optimized/predictions.jsonl`
- optimized traces: `.gocode/experiments/verified-12/optimized/traces`
- Experiment directory: `.gocode/experiments/verified-12`

## Reproduce

```bash
goc experiment -config <config> -dataset <verified.jsonl> -instances astropy__astropy-12907,django__django-16429,matplotlib__matplotlib-23476,mwaskom__seaborn-3069,pallets__flask-5014,psf__requests-1921,pydata__xarray-3677,pylint-dev__pylint-4970,pytest-dev__pytest-6202,scikit-learn__scikit-learn-14141,sphinx-doc__sphinx-8621,sympy__sympy-22914 -eval
```
