# Go Code trajectory report

Generated: 2026-11-23T00:58:15+08:00

## Per-run metrics

| Run | Policy | Steps | Tokens (in/out) | Tools | Reads (dup) | Tests (fail) | Edits | Submitted | Verified | Invalid exploration | Verification defects |
|---|---|---:|---:|---:|---:|---:|---:|---|---|---|---|
| astropy__astropy-12907 | baseline | 30 | 380163/2046 | 31 | 3 (0) | 0 (0) | 0 | false | false | 1 | 1 |
| django__django-16429 | baseline | 7 | 47822/715 | 8 | 2 (0) | 1 (0) | 1 | true | true | 0 | 0 |
| matplotlib__matplotlib-23476 | baseline | 30 | 497909/2929 | 35 | 3 (0) | 0 (0) | 0 | false | false | 2 | 1 |
| mwaskom__seaborn-3069 | baseline | 30 | 464490/2364 | 35 | 4 (0) | 0 (0) | 0 | false | false | 2 | 1 |
| pallets__flask-5014 | baseline | 6 | 20130/599 | 7 | 1 (0) | 1 (0) | 1 | true | true | 0 | 0 |
| psf__requests-1921 | baseline | 23 | 177000/3806 | 28 | 4 (0) | 3 (0) | 1 | true | true | 1 | 0 |
| pydata__xarray-3677 | baseline | 16 | 152430/1867 | 19 | 2 (0) | 4 (0) | 1 | true | true | 1 | 0 |
| pylint-dev__pylint-4970 | baseline | 17 | 143074/2244 | 22 | 2 (0) | 3 (1) | 2 | true | true | 1 | 0 |
| pytest-dev__pytest-6202 | baseline | 18 | 102645/2215 | 20 | 2 (0) | 9 (0) | 2 | true | true | 0 | 0 |
| scikit-learn__scikit-learn-14141 | baseline | 5 | 15812/425 | 6 | 2 (0) | 1 (0) | 1 | true | true | 0 | 0 |
| sphinx-doc__sphinx-8621 | baseline | 30 | 279182/4839 | 30 | 2 (0) | 2 (0) | 3 | false | false | 1 | 2 |
| sympy__sympy-22914 | baseline | 13 | 56237/1250 | 15 | 1 (0) | 1 (0) | 1 | true | true | 1 | 0 |
| astropy__astropy-12907 | optimized | 4 | 22196/324 | 4 | 1 (0) | 1 (0) | 1 | true | true | 0 | 0 |
| django__django-16429 | optimized | 3 | 13101/201 | 3 | 1 (0) | 1 (0) | 1 | true | true | 0 | 0 |
| matplotlib__matplotlib-23476 | optimized | 15 | 142327/1599 | 18 | 1 (0) | 1 (0) | 1 | true | true | 1 | 0 |
| mwaskom__seaborn-3069 | optimized | 12 | 118801/3009 | 17 | 2 (0) | 1 (0) | 4 | true | true | 0 | 0 |
| pallets__flask-5014 | optimized | 3 | 9747/267 | 3 | 1 (0) | 1 (0) | 1 | true | true | 0 | 0 |
| psf__requests-1921 | optimized | 4 | 16619/599 | 5 | 1 (0) | 1 (0) | 1 | true | true | 0 | 0 |
| pydata__xarray-3677 | optimized | 10 | 56194/978 | 11 | 2 (0) | 1 (0) | 1 | true | true | 0 | 0 |
| pylint-dev__pylint-4970 | optimized | 14 | 111708/1134 | 14 | 2 (0) | 1 (0) | 1 | true | true | 1 | 0 |
| pytest-dev__pytest-6202 | optimized | 4 | 15667/314 | 4 | 1 (0) | 1 (0) | 1 | true | true | 0 | 0 |
| scikit-learn__scikit-learn-14141 | optimized | 3 | 10958/243 | 4 | 2 (0) | 1 (0) | 1 | true | true | 0 | 0 |
| sphinx-doc__sphinx-8621 | optimized | 8 | 40137/967 | 8 | 2 (0) | 1 (0) | 1 | true | true | 0 | 0 |
| sympy__sympy-22914 | optimized | 3 | 11514/283 | 3 | 0 (0) | 1 (0) | 1 | true | true | 0 | 0 |

## Aggregate by policy

| Policy | Runs | Mean steps | Mean tokens | Mean tool calls | Invalid exploration runs | Verification defect runs | Submitted | Verified |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| baseline | 12 | 18.8 | 196849 | 21.3 | 8 | 4 | 8 | 8 |
| optimized | 12 | 6.9 | 48241 | 7.8 | 2 | 0 | 12 | 12 |

## Baseline vs optimized

- Mean steps: 18.8 → 6.9 (63.1% reduction)
- Mean tokens: 196849 → 48241 (75.5% reduction)
- Mean input tokens: 194741 → 47414 (75.7% reduction)
- Mean tool calls: 21.3 → 7.8 (63.3% reduction)
- Mean duration: 67142 ms → 37189 ms (44.6% reduction)

## Findings

### astropy__astropy-12907 (baseline)

- **invalid exploration:** no edit was produced
- **verification defect:** step budget exhausted before completion

### matplotlib__matplotlib-23476 (baseline)

- **invalid exploration:** 4 searches returned no matches
- **invalid exploration:** no edit was produced
- **verification defect:** step budget exhausted before completion

### mwaskom__seaborn-3069 (baseline)

- **invalid exploration:** 3 searches returned no matches
- **invalid exploration:** no edit was produced
- **verification defect:** step budget exhausted before completion

### psf__requests-1921 (baseline)

- **invalid exploration:** 4 searches returned no matches

### pydata__xarray-3677 (baseline)

- **invalid exploration:** first edit only at step 10 (prolonged exploration)

### pylint-dev__pylint-4970 (baseline)

- **invalid exploration:** first edit only at step 10 (prolonged exploration)

### sphinx-doc__sphinx-8621 (baseline)

- **invalid exploration:** repeated 1 identical code search(es)
- **verification defect:** no test run after the final edit
- **verification defect:** step budget exhausted before completion

### sympy__sympy-22914 (baseline)

- **invalid exploration:** 3 searches returned no matches

### matplotlib__matplotlib-23476 (optimized)

- **invalid exploration:** first edit only at step 12 (prolonged exploration)

### pylint-dev__pylint-4970 (optimized)

- **invalid exploration:** first edit only at step 12 (prolonged exploration)

