# SWE-bench Verified integration

Go Code produces patches in the official SWE-bench prediction format and calls
the official evaluation harness. This document covers dataset preparation,
repository provisioning, both execution modes, evaluation and troubleshooting.

## 1. Dataset

Go Code consumes JSONL: one problem instance per line. Export the official
dataset with the provided script:

```bash
# No third-party Python packages required.
python3 scripts/fetch_swebench.py \
  --dataset SWE-bench/SWE-bench_Verified \
  --split test \
  --out .gocode/swebench_verified_v5.jsonl

# Alternative, using the Hugging Face `datasets` package.
pip install datasets
python scripts/export_swebench.py \
  --dataset SWE-bench/SWE-bench_Verified \
  --split test \
  --out .gocode/swebench_verified_v5.jsonl
```

Use the current `SWE-bench/SWE-bench_Verified` dataset. The older
`princeton-nlp/SWE-bench_Verified` export does not contain the `image` field
that the 5.x harness uses to locate the prebuilt evaluation image.

Required fields per record: `instance_id`, `repo`, `base_commit`,
`problem_statement`, and `image` for harness 5.x. Optional but used:
`hints_text`, `version`, `FAIL_TO_PASS`, `PASS_TO_PASS`, `test_patch`
(the runner turns the first few target test names into a prompt hint; the
hidden test patch is applied only by the official harness).

`FAIL_TO_PASS` / `PASS_TO_PASS` are accepted either as JSON arrays or as
JSON-encoded strings, matching the shapes found in exported datasets.

## 2. Repositories

The runner needs a checkout at each instance's `base_commit`.

### Network mode

Leave `benchmark.repo_mirror` empty. The runner clones
`https://github.com/<repo>.git`, checks out the base commit, resets hard and
cleans untracked files.

### Offline mirror

Set `benchmark.repo_mirror` to a directory laid out per repo:

```
/data/mirrors/
  django/django/
  sympy/sympy/
  scikit-learn/scikit-learn/
```

The runner uses `<mirror>/<repo>` when it exists. A single-repo mirror is also
accepted, as is a `{repo}` placeholder:

```json
{"benchmark": {"repo_mirror": "/data/mirrors/{repo}"}}
```

Clones are full (not shallow) so any base commit is reachable. Git prompts are
disabled; LFS smudging is skipped.

## 3. Solving

```bash
go build -o bin/goc .

./bin/goc swebench \
  -config configs/local.example.json \
  -dataset .gocode/swebench_verified_v5.jsonl \
  -instances django__django-11099,sympy__sympy-20590 \
  -predictions .gocode/predictions.jsonl \
  -traces .gocode/traces \
  -policy optimized \
  -resume
```

Output prediction record:

```json
{"instance_id": "django__django-11099", "model_name_or_path": "goc-sonnet",
 "model_patch": "diff --git a/... b/...\n--- a/...\n+++ b/...\n@@ ..."}
```

The patch is produced with `git add -A -N` followed by `git diff --no-color
--patch`, so new files are included. Runs that make no change still emit a
record with an empty patch (the harness counts it unresolved).

`-resume` skips instance ids already present in the predictions file. Traces
are written per instance and policy; `goc analyze` reads them later.

### Timeouts and limits

- `agent.run_timeout_sec` bounds one instance.
- `agent.step_timeout_sec` bounds one model call.
- `tools.command_timeout_sec` / `max_command_timeout_sec` bound shell commands.
- Docker exec additionally uses container-side `timeout -k 5s`.

A killed run still attempts `git diff` with a fresh context so partial work is
recorded, but it is unlikely to be a valid submission.

## 4. Docker mode

### Option A: official SWE-bench images

The harness publishes prebuilt images named like
`swebench/sweb.eval.x86_64.<instance_id>`. Configure:

```json
{
  "environment": {
    "type": "docker",
    "docker": {
      "image_template": "swebench/sweb.eval.x86_64.{image_id}",
      "workdir": "/testbed",
      "shell": "bash",
      "shell_init": "source /opt/miniconda3/bin/activate testbed",
      "network": "none",
      "preloaded_repo": true,
      "copy_repo": false
    }
  }
}
```

The runner starts the container, resets `/testbed` to the instance base commit,
and every command runs with the testbed conda environment activated. Images
must already be present locally (`docker pull` them first); Go Code does not
pull automatically.

`{instance_id}`, `{image_id}`, `{repo}`, `{repo_slug}`, `{base_commit}` and
`{version}` are expanded in `image_template`. `{image_id}` replaces `__` with
`_1776_`, matching the Docker Hub names used by SWE-bench
(`django__django-11099` → `django_1776_django-11099`). When the dataset record
has an `image` field (current datasets do), the runner uses it directly and
the template is only a fallback.

Pull the image before the run; Go Code does not pull automatically:

```bash
docker pull swebench/sweb.eval.x86_64.pallets_1776_flask-5014:latest
```

### Option B: generic image + copied workspace

Prepare the checkout on the host, then copy it in:

```json
{
  "environment": {
    "type": "docker",
    "docker": {
      "image": "golang:1.27-bookworm",
      "workdir": "/workspace",
      "copy_repo": true,
      "preloaded_repo": false,
      "network": "none"
    }
  }
}
```

The image needs `git`, a POSIX shell, `timeout`, `find`, `grep` and `cat`.
`setup_command` runs once after the copy (for example dependency installation).

## 5. Official evaluation

```bash
pip install swebench
./bin/goc eval \
  -config configs/swebench-docker.example.json \
  -predictions .gocode/predictions.jsonl \
  -run-id goc-run1 \
  -max-workers 4 \
  -report .gocode/eval-report.md
```

This executes:

```
python -m swebench.harness.run_evaluation \
  --dataset_name SWE-bench/SWE-bench_Verified \
  --predictions_path .gocode/predictions.jsonl \
  --max_workers 4 \
  --run_id goc-run1
```

`-dry-run` prints the argv without running. Extra harness flags can be passed
with `-extra-args "--timeout 1800 --report_dir .gocode/eval-reports"` or
`benchmark.extra_eval_args`. Harness 5.x no longer accepts
`--namespace`/`--cache_level`; leave those unset. The harness pulls missing
instance images itself, but pre-pulling avoids a silent stall behind a broken
Docker proxy.

After the harness finishes, Go Code scans `logs/run_evaluation` (override with
`-log-dir`) for per-instance `report.json` files and writes a Markdown report
with resolved/unresolved counts and a per-instance table. The official harness
still prints its own summary; both should agree.

## 6. Comparing arms

The `experiment` command runs both presets on the same instance(s), keeps
predictions and traces separate, optionally invokes the official harness for
each arm, and writes one comparison report:

```bash
./bin/goc experiment \
  -config configs/swebench-deepseek.example.json \
  -dataset .gocode/swebench_verified_v5.jsonl \
  -instances pallets__flask-5014 \
  -name flask-5014 \
  -eval
```

Artifacts:

```
.gocode/experiments/flask-5014/
  baseline/predictions.jsonl
  baseline/traces/*.jsonl
  optimized/predictions.jsonl
  optimized/traces/*.jsonl
  baseline/eval-reports/
  optimized/eval-reports/
  experiment-report.md
```

The report contains the step/token/tool deltas, design-target checks (≥34%
steps, ≥45% tokens), per-arm invalid-exploration and verification-defect
findings, and the official resolved status for each arm. The shell wrapper
`scripts/run_verified_experiment.sh [instance]` performs the image check,
build, experiment and official evaluation in one step.

### Measured single-instance result

`pallets__flask-5014`, real `deepseek-chat`, same official image and task text:

| Arm | Steps | Input tokens | Output tokens | Total tokens | Official resolved |
|---|---:|---:|---:|---:|---|
| baseline | 6 | 19,932 | 542 | 20,474 | 1/1 |
| optimized | 3 | 9,747 | 267 | 10,014 | 1/1 |

Steps −50.0%, tokens −51.1%, and both arms resolved. See
[`VERIFIED_EXPERIMENT.md`](VERIFIED_EXPERIMENT.md) for the protocol, trace
findings and artifacts.

To keep the arms separate by hand instead:

```bash
for p in baseline optimized; do
  ./bin/goc swebench -policy "$p" \
    -predictions ".gocode/pred-$p.jsonl" \
    -traces ".gocode/traces/$p" ...
  ./bin/goc eval -predictions ".gocode/pred-$p.jsonl" \
    -run-id "goc-$p" -report ".gocode/eval-$p.md"
done
./bin/goc analyze -traces .gocode/traces -out .gocode/report.md
```

## 7. Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `repository not found` / clone timeout | Set `benchmark.repo_mirror` to a local mirror; check network access |
| `checkout <sha>: reference is not a tree` | Mirror is shallow or incomplete; re-clone without `--depth` |
| `docker image ... not found locally` | `docker pull <image>`; Go Code does not pull. Behind a broken daemon proxy, pull with `crane pull <image> image.tar && docker load -i image.tar` (client-side, bypasses the daemon proxy) |
| Docker pull fails with `proxyconnect ... 127.0.0.1:7897` | The daemon inherits `/etc/docker/daemon.json` proxies; remove the `proxies` block or point it at a reachable address, then restart Docker |
| `timeout: command not found` in container | Image lacks coreutils; install `timeout` or use a richer base image |
| Test command fails with missing deps | Set `environment.docker.setup_command` and/or `shell_init` |
| Empty patches | Workspace not a git repo, or edits were reverted; check trace `run_end.diff_error` |
| Harness cannot find predictions | Path must be absolute or relative to the harness working directory |
| `no report.json files found` | Wrong `-log-dir`; official logs live under `logs/run_evaluation/<run_id>/...` |
| Long runs hit max steps | Raise `agent.max_steps` or narrow the test hint; inspect invalid-exploration findings |

## 8. Notes on reproducibility

- Record the dataset revision, harness version, Docker image digests and model
  id with each run. Traces already record model, provider, policy, limits and
  per-step usage.
- SWE-bench evaluation is stochastic only through the model; set
  `provider.temperature` to 0 for the closest comparison.
- Prompt caching changes cost, not content. Keep it consistent across arms.
