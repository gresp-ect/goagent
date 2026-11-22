# Go Code trajectory report

Generated: 2026-11-22T22:52:13+08:00

## Per-run metrics

| Run | Policy | Steps | Tokens (in/out) | Tools | Reads (dup) | Tests (fail) | Edits | Submitted | Verified | Invalid exploration | Verification defects |
|---|---|---:|---:|---:|---:|---:|---:|---|---|---|---|
| pallets__flask-5014 | baseline | 6 | 19932/542 | 7 | 1 (0) | 1 (0) | 1 | true | true | 0 | 0 |
| pallets__flask-5014 | optimized | 3 | 9747/267 | 3 | 1 (0) | 1 (0) | 1 | true | true | 0 | 0 |

## Aggregate by policy

| Policy | Runs | Mean steps | Mean tokens | Mean tool calls | Invalid exploration runs | Verification defect runs | Submitted | Verified |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| baseline | 1 | 6.0 | 20474 | 7.0 | 0 | 0 | 1 | 1 |
| optimized | 1 | 3.0 | 10014 | 3.0 | 0 | 0 | 1 | 1 |

## Baseline vs optimized

- Mean steps: 6.0 → 3.0 (50.0% reduction)
- Mean tokens: 20474 → 10014 (51.1% reduction)
- Mean input tokens: 19932 → 9747 (51.1% reduction)
- Mean tool calls: 7.0 → 3.0 (57.1% reduction)
- Mean duration: 11750 ms → 10322 ms (12.2% reduction)

## Findings

