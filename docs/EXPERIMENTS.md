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
| `layered_context` (session knowledge / repo map layers) | off | on |
| `compression` (summarize old trajectory) | off | on |
| `dedupe_observations` (refuse repeated reads/searches) | off | on |
| `exploration_budget` (nudge after N steps without edit) | off (0) | on (10; 8 in demo) |
| `verification_gate` (submit requires passing test after last edit) | off | on |
| Context token budget (demo) | 1,000,000 (no compression) | 10,000 |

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

## Reproducing with a real model on SWE-bench

```bash
# one-time
pip install datasets swebench
python scripts/export_swebench.py --out .gocode/swebench_verified.jsonl

# two arms, same instances
./bin/goc swebench -config configs/swebench-docker.example.json \
  -policy baseline -dataset .gocode/swebench_verified.jsonl -limit 20 \
  -predictions .gocode/pred-baseline.jsonl -traces .gocode/traces/baseline

./bin/goc swebench -config configs/swebench-docker.example.json \
  -policy optimized -dataset .gocode/swebench_verified.jsonl -limit 20 \
  -predictions .gocode/pred-optimized.jsonl -traces .gocode/traces/optimized

# trajectory comparison
./bin/goc analyze -traces .gocode/traces/baseline -out .gocode/report-baseline.md
./bin/goc analyze -traces .gocode/traces/optimized -out .gocode/report-optimized.md

# official resolved rate per arm
./bin/goc eval -predictions .gocode/pred-baseline.jsonl -run-id goc-baseline \
  -report .gocode/eval-baseline.md
./bin/goc eval -predictions .gocode/pred-optimized.jsonl -run-id goc-optimized \
  -report .gocode/eval-optimized.md
```

Because steps and tokens are recorded per run, the two reports can also be
analyzed together by placing both trace directories under one parent and
running `goc analyze` on it: the report groups by policy and prints the
baseline/optimized deltas.

## Why the reductions occur

**Step reduction**

1. Layered session knowledge prevents re-reading the same file and repeating
   searches/listing. In the demo this removes four calls (second listing, two
   duplicate reads, one post-edit re-read).
2. The exploration budget nudges action after N steps without an edit, which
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
- **Official evaluation not bundled.** SWE-bench evaluation requires API keys,
  Docker images and hours of compute. The repository implements the invocation
  and report parsing but does not include benchmark results.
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
