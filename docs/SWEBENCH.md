# SWE-bench Verified integration

Go Code produces patches in the official SWE-bench prediction format and calls
the official evaluation harness. This document covers dataset preparation,
repository provisioning, both execution modes, evaluation and troubleshooting.

## 1. Dataset

Go Code consumes JSONL: one problem instance per line. Export the official
dataset with the provided script:

```bash
pip install datasets
python scripts/export_swebench.py \
  --dataset princeton-nlp/SWE-bench_Verified \
  --split test \
  --out .gocode/swebench_verified.jsonl
```

Required fields per record: `instance_id`, `repo`, `base_commit`,
`problem_statement`. Optional but used: `hints_text`, `version`,
`FAIL_TO_PASS`, `PASS_TO_PASS` (the runner turns the first few target test
names into a prompt hint; the hidden test patch is applied only by the
official harness).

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
  -dataset .gocode/swebench_verified.jsonl \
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
      "image_template": "swebench/sweb.eval.x86_64.{instance_id}",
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

`{instance_id}`, `{repo}`, `{repo_slug}`, `{base_commit}` and `{version}` are
expanded in `image_template`.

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
  -namespace "" \
  -max-workers 4 \
  -report .gocode/eval-report.md
```

This executes:

```
python -m swebench.harness.run_evaluation \
  --dataset_name princeton-nlp/SWE-bench_Verified \
  --predictions_path .gocode/predictions.jsonl \
  --max_workers 4 \
  --run_id goc-run1
```

`-dry-run` prints the argv without running. Extra harness flags can be passed
with `-extra-args "--cache_level env --clean true"` or
`benchmark.extra_eval_args`.

After the harness finishes, Go Code scans `logs/run_evaluation` (override with
`-log-dir`) for per-instance `report.json` files and writes a Markdown report
with resolved/unresolved counts and a per-instance table. The official harness
still prints its own summary; both should agree.

## 6. Comparing arms

Use separate prediction and trace directories per policy:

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

The analyze report groups by policy and prints step/token/tool deltas plus
invalid-exploration and verification-defect findings. Combine it with the
official resolved rates to check that lower cost did not lower quality.

## 7. Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `repository not found` / clone timeout | Set `benchmark.repo_mirror` to a local mirror; check network access |
| `checkout <sha>: reference is not a tree` | Mirror is shallow or incomplete; re-clone without `--depth` |
| `docker image ... not found locally` | `docker pull <image>`; Go Code does not pull |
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
