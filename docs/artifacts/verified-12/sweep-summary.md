# Experiment per-instance summary

Directory: `.gocode/experiments/verified-12`

| Instance | Arm | Steps | Input | Output | Total | Tools | Tests | Edits | Submitted | Verified | Official |
|---|---|---:|---:|---:|---:|---:|---:|---:|---|---|---|
| astropy__astropy-12907 | baseline | 30 | 380,163 | 2,046 | 382,209 | 31 | 0 | 0 | False | False | no (empty patch) |
| astropy__astropy-12907 | optimized | 4 | 22,196 | 324 | 22,520 | 4 | 1 | 1 | True | True | yes |
| django__django-16429 | baseline | 7 | 47,822 | 715 | 48,537 | 8 | 1 | 1 | True | True | yes |
| django__django-16429 | optimized | 3 | 13,101 | 201 | 13,302 | 3 | 1 | 1 | True | True | yes |
| matplotlib__matplotlib-23476 | baseline | 30 | 497,909 | 2,929 | 500,838 | 35 | 0 | 0 | False | False | no (empty patch) |
| matplotlib__matplotlib-23476 | optimized | 15 | 142,327 | 1,599 | 143,926 | 18 | 1 | 1 | True | True | yes |
| mwaskom__seaborn-3069 | baseline | 30 | 464,490 | 2,364 | 466,854 | 35 | 0 | 0 | False | False | no (empty patch) |
| mwaskom__seaborn-3069 | optimized | 12 | 118,801 | 3,009 | 121,810 | 17 | 1 | 4 | True | True | yes |
| pallets__flask-5014 | baseline | 6 | 20,130 | 599 | 20,729 | 7 | 1 | 1 | True | True | yes |
| pallets__flask-5014 | optimized | 3 | 9,747 | 267 | 10,014 | 3 | 1 | 1 | True | True | yes |
| psf__requests-1921 | baseline | 23 | 177,000 | 3,806 | 180,806 | 28 | 3 | 1 | True | True | no |
| psf__requests-1921 | optimized | 4 | 16,619 | 599 | 17,218 | 5 | 1 | 1 | True | True | no |
| pydata__xarray-3677 | baseline | 16 | 152,430 | 1,867 | 154,297 | 19 | 4 | 1 | True | True | yes |
| pydata__xarray-3677 | optimized | 10 | 56,194 | 978 | 57,172 | 11 | 1 | 1 | True | True | yes |
| pylint-dev__pylint-4970 | baseline | 17 | 143,074 | 2,244 | 145,318 | 22 | 3 | 2 | True | True | yes |
| pylint-dev__pylint-4970 | optimized | 14 | 111,708 | 1,134 | 112,842 | 14 | 1 | 1 | True | True | no |
| pytest-dev__pytest-6202 | baseline | 18 | 102,645 | 2,215 | 104,860 | 20 | 9 | 2 | True | True | yes |
| pytest-dev__pytest-6202 | optimized | 4 | 15,667 | 314 | 15,981 | 4 | 1 | 1 | True | True | yes |
| scikit-learn__scikit-learn-14141 | baseline | 5 | 15,812 | 425 | 16,237 | 6 | 1 | 1 | True | True | yes |
| scikit-learn__scikit-learn-14141 | optimized | 3 | 10,958 | 243 | 11,201 | 4 | 1 | 1 | True | True | yes |
| sphinx-doc__sphinx-8621 | baseline | 30 | 279,182 | 4,839 | 284,021 | 30 | 2 | 3 | False | False | no |
| sphinx-doc__sphinx-8621 | optimized | 8 | 40,137 | 967 | 41,104 | 8 | 1 | 1 | True | True | no |
| sympy__sympy-22914 | baseline | 13 | 56,237 | 1,250 | 57,487 | 15 | 1 | 1 | True | True | yes |
| sympy__sympy-22914 | optimized | 3 | 11,514 | 283 | 11,797 | 3 | 1 | 1 | True | True | yes |

## Aggregate

| Arm | Runs | Mean steps | Mean tokens | Sum steps | Sum tokens | Resolved |
|---|---:|---:|---:|---:|---:|---:|
| baseline | 12 | 18.8 | 196849 | 225 | 2362193 | 7/12 |
| optimized | 12 | 6.9 | 48241 | 83 | 578887 | 9/12 |

## Baseline vs optimized (instances present in both)

- Instances: 12
- Steps: 225 → 83 (63.1% reduction)
- Tokens: 2,362,193 → 578,887 (75.5% reduction)
- Official resolved: baseline 7/12, optimized 9/12
