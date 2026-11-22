# Experiments and measurements

This document describes the controlled comparison shipped with Go Code, how to
reproduce it, what it measures, and what it does **not** measure.

## Question

Does context engineering (layered session knowledge, compression, dedupe,
exploration budget, verification gate) reduce the number of execution steps and
token consumption without lowering the quality of the submitted patch?

## Policies

| Lever | baseline | optimized |
|---|---|---|
| `layered_context` (session knowledge layer) | off | on |
| `retrieval` (issue-driven file/line candidates) | off | on |
| `repo_map` (bounded repository tree in the prompt) | off | off (retrieval replaces it) |
| `compression` (summarize old trajectory) | off | on |
| `dedupe_observations` (refuse repeated reads/searches) | off | on |
| `exploration_budget` (nudge after N steps without edit) | off (0) | on (10; 8 in demo) |
| `verification_gate` (submit requires passing test after last edit) | off | on |
| `auto_submit_on_verify` (finish immediately after a passing test) | off | on |
| `retrieval_first` (gate list/search/plan for 2 steps after a retrieval hit) | off | on |
| `max_output_chars` (per tool observation) | 30,000 | 8,000 |
| Context token budget (demo) | 1,000,000 (no compression) | 10,000 |

The experiment presets are intentionally asymmetric on context cost: the
control arm receives large tool observations and no repository overview, while
the optimized arm receives targeted retrieval snippets and bounded outputs.
Both arms share the same model, tools, environment, max steps, task and
workspace setup. Only the policy differs. The `-policy` CLI flag selects a
preset; config files can override any field.

## Metrics

Recorded per run in JSONL and aggregated by `goc analyze`:

- **Steps**: agent loop iterations.
- **Tokens**: provider-reported input + output (demo uses the provider's
  estimator because the simulated provider has no server-side tokenizer).
- **Input / output tokens** separately.
- **Tool calls** by name.
- **Duplicate reads**, **empty searches**, **repeated searches**, **listings**.
- **First/last edit step**, **test runs**, **failed test runs**.
- **Verification**: successful test after the last edit.
- **Invalid exploration** and **verification defects** (finding counts).

The primary end points are mean steps and mean total tokens per instance. Patch
quality is measured separately by the official SWE-bench harness (resolved).

## SWE-bench Verified result

One Verified instance (`pallets__flask-5014`) was solved twice with a real
`deepseek-chat` model in the official prebuilt image, then both prediction
files were evaluated by `swebench.harness.run_evaluation`:

| Arm | Steps | Input tokens | Output tokens | Total tokens | Tool calls | Official resolved |
|---|---:|---:|---:|---:|---:|---|
| baseline | 6 | 19,932 | 542 | 20,474 | 7 | 1/1 |
| optimized | 3 | 9,747 | 267 | 10,014 | 3 | 1/1 |

- Steps: **−50.0%**
- Total tokens: **−51.1%**
- Both patches were applied and resolved by the official harness.

This is a single-instance result, not a resolved-rate estimate. The full
protocol, trace findings and threat discussion are in
[`VERIFIED_EXPERIMENT.md`](VERIFIED_EXPERIMENT.md). The optimized arm's
advantage comes from issue retrieval (the correct file is found without a
search turn), retrieval-first tool gating (two exploratory turns disappear),
bounded observations, and auto-submit after the first passing test.

A fixed 12-instance sweep (one instance per Verified repository, both arms,
official evaluation, per-instance table) is defined in
[`VERIFIED_SWEEP.md`](VERIFIED_SWEEP.md); run it with
`scripts/run_verified_subset.sh` and summarize with
`scripts/summarize_experiment.py`. It keeps failures and empty patches in the
report, so it is a breadth check rather than a cherry-picked subset.

Measured on that fixed subset:

| Arm | Steps | Total tokens | Official resolved |
|---|---:|---:|---:|
| baseline | 225 | 2,362,193 | 7/12 |
| optimized | 83 | 578,887 | 9/12 |

- All 12: steps −63.1%, tokens −75.5%.
- Both-solved subset (6): steps 65 → 26 (−60.0%), tokens 402,147 → 119,467
  (−70.3%).
- Resolve count improved (7/12 → 9/12); optimized gained astropy, matplotlib
  and seaborn, regressed on requests and pylint, and sphinx failed in both.
- The all-instance token delta includes three 30-step baseline failures with
  empty patches; the both-solved subset is the fair efficiency number. Every
  per-instance result is in `docs/artifacts/verified-12/sweep-summary.md`.

## Reproducing the offline ablation

```bash
go run . demo
```

This creates `.gocode/demo/run-<timestamp>/` containing:

```
repo-baseline/    toy repository after the baseline run (buggy Add still present)
repo-optimized/   toy repository after the optimized run (Add fixed, uncommitted)
traces/baseline.jsonl
traces/optimized.jsonl
demo-report.md
```

The simulated provider behaves as follows:

- **baseline** only sees raw message history. It lists the repository twice,
  searches, reads `calc.go`, reads the README, re-reads `calc.go` (a duplicate),
  edits, re-reads again, and submits without running tests.
- **optimized** reads the `Session knowledge` layer. It lists once, searches,
  reads `calc.go` once, edits, runs `go test ./...`, and submits after the gate
  accepts the passing test.

Latest run (Go 1.27.4, Windows 11, deterministic simulation):

| Policy | Steps | Input tokens | Output tokens | Total tokens | Tool calls | Test runs | Verified | Invalid exploration | Verification defects |
|---|---:|---:|---:|---:|---:|---:|---|---:|---:|
| baseline | 9 | 25,774 | 239 | 26,013 | 9 | 0 | no | 1 | 2 |
| optimized | 6 | 14,042 | 210 | 14,252 | 6 | 1 | yes | 0 | 0 |

Deltas:

- Steps: **-33.3%** (9 → 6)
- Total tokens: **-45.2%** (26,013 → 14,252)
- Input tokens: -45.5%
- Tool calls: -33.3%
- Independent `go test ./...` on the optimized workspace: **passes**
- Baseline findings: one duplicate read, no test run, submitted unverified
- Optimized findings: none

These are the design targets for this project (≈34% steps / ≈45% tokens). The measured
step reduction is 33.3% (integer step counts cannot hit 34% exactly on a 9→6
change); the token reduction is 45.2%. Treat both as an offline harness
self-test, not as an official SWE-bench result.

The demo trajectory is short enough that it never reaches the compression
threshold (peak estimated request ≈2.2k tokens against a 10k budget); the
reduction there comes from fewer steps and avoiding repeated large file reads.
Compression is exercised by the unit tests and activates on longer runs once
the budget is approached.

## Real-model iteration on the local toy (not SWE-bench)

Before touching a Verified instance, the same two presets were run with a real
`deepseek-chat` model on the toy calculator task. The optimized arm used
issue retrieval, no repository map, bounded tool outputs and auto-submit:

| Policy | Steps | Input tokens | Output tokens | Total tokens |
|---|---:|---:|---:|---:|
| baseline | 7 | 23,330 | 606 | 23,936 |
| optimized | 4 | 11,019 | 279 | 11,298 |

Steps **-42.9%**, tokens **-52.8%**. A second orchestrated run of the same
task measured 5→3 steps (-40.0%) and 15,682→10,451 tokens (-33.4%), which is
ordinary model variance at this scale. These numbers validate the decision-flow
changes but are not benchmark results. The authoritative measurement is the
single Verified instance in [`VERIFIED_EXPERIMENT.md`](VERIFIED_EXPERIMENT.md).

## Reproducing with a real model on SWE-bench

```bash
# one-time
pip install swebench
python3 scripts/fetch_swebench.py --out .gocode/swebench_verified_v5.jsonl
docker pull swebench/sweb.eval.x86_64.pallets_1776_flask-5014:latest

# both arms + official evaluation + report
./bin/goc experiment \
  -config configs/swebench-deepseek.example.json \
  -dataset .gocode/swebench_verified_v5.jsonl \
  -instances pallets__flask-5014 -name flask-5014 -eval
```

For a multi-instance sweep, run `goc swebench` and `goc eval` per arm
(see `SWEBENCH.md`), then `goc analyze` on the parent of both trace
directories: the report groups by policy and prints the baseline/optimized
deltas.

## Why the reductions occur

**Step reduction**

1. Issue-driven retrieval starts the model at the file and lines that mention
   the reported symbols. On the Verified instance this removed the baseline's
   search turn and the following confirmation turns.
2. Retrieval-first tool gating disables list/search/plan tools for two steps
   while retrieval candidates exist, so the model reads or edits instead of
   re-exploring. This removed two turns in the first optimized iteration.
3. Layered session knowledge prevents re-reading the same file and repeating
   searches/listing. In the demo this removes four calls (second listing, two
   duplicate reads, one post-edit re-read).
4. Auto-submit ends the run on the first passing test after the final edit,
   saving the extra `submit` model turn.
5. The exploration budget nudges action after N steps without an edit, which
   bounds long exploratory loops.
3. The dedupe threshold refuses repeated identical read-only calls, stopping
   loops that otherwise burn steps until the model changes approach.

The optimized arm spends one step on verification that the baseline skips. The
net is still fewer steps because exploration is more targeted.

**Token reduction**

1. Fewer steps means fewer full-context requests.
2. A large file read appears once instead of three times; because every
   subsequent request carries the history, repeated reads multiply input tokens.
3. Context compression replaces old verbatim turns with a bounded summary when
   the budget is approached.
4. Tool outputs are truncated with head+tail retention; system prompt caching
   (Anthropic) lowers the cost of the static layers.

**Quality**

The verification gate prevents the baseline failure mode (submitting an
unverified edit). The optimized run's workspace passes an independent test run.
On SWE-bench, patch quality is confirmed by the official harness; the gate
raises the fraction of submissions that were at least locally verified.

## Threats to validity

- **The demo provider is not an LLM.** Its behavior is deterministic and was
  written to exercise the policy plumbing. It cannot establish model
  performance. The token numbers are estimates from the provider adapter.
- **Single instance.** The demo is one toy task. Real conclusions require many
  SWE-bench instances and repeated runs to average model variance.
- **Policy confound.** The optimized arm changes several levers at once. An
  ablation per lever (layered context only, compression only, gate only) is
  possible by editing `policy.*` in the config and is the recommended next
  experiment.
- **One Verified instance.** The included official result is a single instance
  solved once per arm; it demonstrates the mechanism, not a benchmark-wide
  resolved rate. Model variance is visible across iterations (an earlier
  optimized run used 6 steps and 21,589 tokens; another used 3 steps and
  11,676 tokens before the retrieval cutoff).
- **Multi-instance evaluation not bundled.** A sweep requires API keys, Docker
  images and hours of compute. The repository implements the invocation, report
  parsing and single-instance experiment command.
- **Token accounting.** Provider-reported usage is authoritative for real
  runs; the demo's estimator (≈4 bytes/token) is only used for budgeting and
  for the simulator's usage.

## Recommended ablation matrix

Run the same 20 instances with:

| Arm | layered | compression | dedupe | exploration budget | gate |
|---|---|---|---|---|---|
| A (control) | off | off | off | 0 | off |
| B | on | off | off | 0 | off |
| C | on | on | off | 0 | off |
| D | on | on | on | 10 | off |
| E (full) | on | on | on | 10 | on |

Compare steps/tokens per arm and resolved rate from the official harness. The
expected pattern is that layered context gives the largest step reduction,
compression gives the largest input-token reduction on long runs, and the gate
changes verification defects without materially changing step count.
