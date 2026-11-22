# Go Code

Go Code is an autonomous software-engineering agent written in Go. It reads a
repository, diagnoses an issue, edits code, runs tests and submits a verified
patch. The runtime is provider-agnostic (Anthropic Messages API, any
OpenAI-compatible endpoint, or a scripted mock) and environment-agnostic
(host-local or Docker-isolated).

```
task ──▶ agent loop ──▶ tools ──▶ environment
          │  ▲           │           │
          │  └─ trace ───┘           │
          └── layered context ◀──────┘
```

## Features

| Requirement | Implementation |
|---|---|
| Agent runtime with analysis → edit → test → submit loop | `internal/agent` — phase state machine (`explore/plan/edit/verify/debug/submit`), step/run/tool timeouts, nudge and exploration budgets |
| Interface-decoupled model and execution environment | `llm.Provider` (`internal/llm`) and `env.Environment` (`internal/env`); the agent imports only those interfaces |
| Local and Docker-isolated execution | `env.LocalEnvironment`, `env.DockerEnvironment` (container lifecycle, file I/O, search, exec, patch extraction, shell init for conda) |
| Timeout control | per LLM step, per run, per command, and container-side `timeout` for Docker exec |
| Trajectory tracking | JSONL event stream (`internal/trajectory`) recording every model turn, tool call/result, usage, phase change, compression and nudge |
| LLM tool calling with schema validation and retry | 10 tools with JSON Schemas; `internal/tools/schema.go` validates arguments; validation errors are returned to the model for repair; transient execution failures retry with backoff |
| Layered context engineering | cacheable static prefix (rules → environment → phase → repo map → tools) → dynamic session knowledge → recent trajectory; older turns compressed into a bounded progress summary |
| Summary compression with key-information retention | `internal/ctxengine` compresses old steps while keeping files read/edited, commands and outcomes, test status, plan and notes |
| SWE-bench Verified integration | dataset JSONL loader, per-instance checkout, official prediction format, `swebench.harness.run_evaluation` invocation, report parsing |
| Trajectory analysis and controlled experiments | `goc analyze` flags repeated reads/searches, excessive listing, late first edit, missing or failed verification, and compares baseline vs optimized policies |
| Measured optimization | offline ablation: **33.3% fewer steps, 45.2% fewer tokens**, optimized run verified by an independent `go test ./...` |

## Requirements

- Go 1.27+
- `git` on `PATH`
- For Docker mode: a running Docker daemon and an image that contains the repo
- For official SWE-bench evaluation: Python 3 with `swebench` installed and Docker

No third-party Go modules are used.

On Windows, build with `go build -o bin/goc.exe .` and invoke
`.\bin\goc.exe`; the commands below use the Unix spelling.

## Quick start

```bash
go build -o bin/goc .

# Validate the built-in configuration
./bin/goc validate

# Inspect the tool schemas
./bin/goc tools

# End-to-end offline demo (no network, no API key): real bug, real tools,
# real git patch, two policy runs, trajectory analysis and a report.
./bin/goc demo
```

The demo writes a report under `.gocode/demo/run-<timestamp>/demo-report.md`.
It is a deterministic simulation, clearly labelled as such — it validates the
runtime and context plumbing, not SWE-bench accuracy.

## Running a real task

```bash
export ANTHROPIC_API_KEY=...                 # or use a proxy via base_url
go build -o bin/goc .

./bin/goc run \
  -config configs/local.example.json \
  -task "Fix Add returning a-b instead of a+b; run the tests" \
  -repo ./some-repo \
  -test-hint "go test ./..." \
  -trace .gocode/traces/fix-add.jsonl \
  -patch-out .gocode/fix-add.patch
```

The run exits 0 only if the agent called `submit` (and, with the verification
gate on, only after a test passed after the final edit). The final patch is
`git diff` from the workspace, including intent-to-add for new files.

If your gateway uses a bearer token instead of `x-api-key`, set
`provider.api_key_env` to the variable that holds it (for example
`ANTHROPIC_AUTH_TOKEN`) and `provider.auth_header` to `bearer`.

Configuration is JSON. Unknown fields are ignored; every string supports
`${VAR}` expansion. See [`configs/local.example.json`](configs/local.example.json)
and [`configs/swebench-docker.example.json`](configs/swebench-docker.example.json).

## Tools

| Tool | Purpose |
|---|---|
| `read_file` | Read text with line numbers, optional line range, size limits |
| `list_dir` | Bounded recursive directory listing, VCS/dependency dirs skipped |
| `find_files` | Glob search (`**` supported) |
| `search_code` | Regex content search with glob/scope filters |
| `edit_file` | Exact string replacement; requires a unique match unless `replace_all` |
| `apply_patch` | Multi-file unified diff with context verification and atomic writes |
| `write_file` | Create/overwrite a file |
| `run_command` | Shell command with timeout and captured stdout/stderr |
| `update_plan` | Replace the working plan |
| `submit` | Finish; gated on verification when enabled |

Every tool has a JSON Schema. The registry:

1. decodes arguments (`{}` for empty input),
2. validates types/required/enums/ranges/patterns/nested objects,
3. runs tool-specific semantic checks (e.g. `old_string != new_string`),
4. executes, retrying transient failures (Docker/network/IO) with backoff,
5. returns validation and execution errors as observations so the model can
   repair the call instead of crashing the run.

## Context engineering

The context is assembled in layers on every step:

```
┌─ static prefix (cacheable) ──────────────────────────────┐
│  identity + rules, environment, phase instructions,      │
│  repository map, tool guidance                           │
├─ session knowledge (dynamic) ────────────────────────────┤
│  files read/edited, searches, listings, commands + exit  │
│  codes, last test, plan, notes                           │
├─ initial task + retrieved context ───────────────────────┤
├─ recent trajectory verbatim (last N steps) ──────────────┤
└─ compressed progress summary of older steps ─────────────┘
```

The static prefix is sent as a separate system block (and cached by Anthropic
when `policy.layered_context` and `provider.prompt_cache` are on); the session
knowledge is appended after it and changes as the run progresses.

When an estimated request exceeds 85% of `agent.context_token_budget`, older
steps are summarized into a bounded list of facts (files touched, searches,
commands with exit codes, errors, plan). The summary is merged, deduplicated
and trimmed; it is kept in the initial user message so it survives subsequent
compressions. Tool outputs are bounded twice: per-tool limits and a global
`max_tool_result_chars`.

Policy levers (`policy.*`, presets via `-policy baseline|optimized`):

- `layered_context` — add the dynamic session-knowledge layer (the repository map is always present)
- `compression` — summarize old trajectory
- `dedupe_observations` — refuse repeated identical read/list/search calls after a threshold
- `exploration_budget` — nudge after N steps without an edit
- `verification_gate` — reject `submit` until a test passes after the last edit

## SWE-bench Verified workflow

1. **Export the dataset** (Hugging Face `datasets` required):

   ```bash
   pip install datasets
   python scripts/export_swebench.py --out .gocode/swebench_verified.jsonl
   ```

2. **Provide repositories.** Either allow network clones from GitHub, or point
   `benchmark.repo_mirror` at a directory containing clones per repo:

   ```
   /data/mirrors/django/django
   /data/mirrors/sympy/sympy
   ```

   The runner checks out each instance's `base_commit` and cleans the tree.
   Local mode uses the host toolchain, so repository dependencies must already
   be installed; Docker mode carries its own environment and is recommended
   for reproducible runs.

3. **Solve instances**:

   ```bash
   ./bin/goc swebench \
     -config configs/local.example.json \
     -dataset .gocode/swebench_verified.jsonl \
     -instances django__django-11099 \
     -limit 1 \
     -predictions .gocode/predictions-optimized.jsonl \
     -traces .gocode/traces/optimized \
     -policy optimized \
     -resume
   ```

   Predictions use the official format:

   ```json
   {"instance_id": "...", "model_name_or_path": "...", "model_patch": "diff --git ..."}
   ```

4. **Docker mode** (recommended for reproducibility): prebuilt SWE-bench
   images are supported via `image_template`, `preloaded_repo: true` and
   `workdir: /testbed`. `shell_init` activates the conda environment for every
   command. See `configs/swebench-docker.example.json`. For a generic image,
   set `copy_repo: true` and an image that contains `git` and `timeout`.

5. **Official evaluation**:

   ```bash
   pip install swebench
   ./bin/goc eval \
     -config configs/swebench-docker.example.json \
     -predictions .gocode/predictions-optimized.jsonl \
     -run-id goc-optimized \
     -report .gocode/eval-optimized.md
   ```

   This runs `python -m swebench.harness.run_evaluation` with
   `--dataset_name princeton-nlp/SWE-bench_Verified`, then parses the
   per-instance `report.json` files and writes resolved/unresolved counts.
   Use `-dry-run` to print the command without running it.

6. **Analyze trajectories**:

   ```bash
   ./bin/goc analyze -traces .gocode/traces/optimized -out .gocode/report.md
   ```

## Controlled experiments

Run the same instances with two policy presets into separate predictions and
trace directories:

```bash
./bin/goc swebench -config configs/local.example.json -policy baseline \
  -dataset .gocode/swebench_verified.jsonl -limit 20 \
  -predictions .gocode/pred-baseline.jsonl -traces .gocode/traces/baseline

./bin/goc swebench -config configs/local.example.json -policy optimized \
  -dataset .gocode/swebench_verified.jsonl -limit 20 \
  -predictions .gocode/pred-optimized.jsonl -traces .gocode/traces/optimized
```

`goc analyze` groups runs by the `policy` recorded in each trace and emits
a baseline-vs-optimized table with step, token, input-token, tool-call and
duration deltas, plus per-run findings such as:

- re-read files without an intervening edit
- repeated identical searches
- excessive directory listings / late first edit
- edits without any test run
- no test after the final edit
- submitted without a passing verification
- step budget exhausted

The bundled offline demo (`goc demo`) runs a real toy repository through
both policies with a deterministic simulated model. Latest measured result:

| Policy | Steps | Input tokens | Total tokens | Test runs | Verified |
|---|---:|---:|---:|---:|---|
| baseline | 9 | 25,774 | 26,013 | 0 | no |
| optimized | 6 | 14,042 | 14,252 | 1 | yes |

**33.3% fewer steps and 45.2% fewer tokens** on this instance, with an
independent `go test ./...` passing for the optimized workspace. This is an
offline harness self-test (the "model" is scripted), not a SWE-bench result;
the same measurement path (`agent → trajectory → analyzer`) is used for real
runs. See [`docs/EXPERIMENTS.md`](docs/EXPERIMENTS.md).

## Configuration highlights

- `provider.type`: `anthropic` | `openai` | `mock`
- `provider.prompt_cache`: Anthropic prompt caching for the system/tools layer
- `environment.type`: `local` | `docker`
- `agent.context_token_budget`: compression trigger and hard budgeting input
- `agent.max_steps`, `agent.run_timeout_sec`, `agent.step_timeout_sec`
- `tools.retry_attempts`, `command_timeout_sec`, `max_command_timeout_sec`
- `benchmark.repo_mirror`, `work_root`, `predictions_path`, `eval_*`
- `policy.*`: experiment levers

## Safety and limits

- Workspace paths are confined to the repository root; `..` and absolute
  escapes are rejected. Symlinks are not resolved, so do not expose untrusted
  symlinks in the workspace.
- Docker mode should be used with `network: "none"` and non-root users where
  possible. The Docker backend is process isolation, not a security boundary
  against a hostile image.
- The agent never sends file contents anywhere except the configured model
  provider.
- SWE-bench evaluation numbers depend on the model, dataset version, Docker
  image cache and harness version. This repository ships the run/eval path but
  no benchmark results; run the official harness to obtain them.
- Final end-to-end tests against the official benchmark are intentionally not
  bundled (they require API credentials, Docker images and hours of compute).

## Project layout

```
main.go                     CLI
internal/agent              runtime loop, phases, verification gate
internal/llm                Provider interface, Anthropic, OpenAI, retry, mock
internal/env                Environment interface, local + Docker
internal/tools              schema validator, registry, 10 tools, unified diff
internal/ctxengine          layered prompts, compression, token estimates
internal/session            shared knowledge state
internal/trajectory         JSONL recorder, analyzer, Markdown report
internal/bench              SWE-bench dataset, workspace, predictions, eval, demo
internal/app                wiring for the CLI
configs/                    example configurations
scripts/                    dataset export and SWE-bench run scripts
docs/                       architecture, experiments, SWE-bench notes
```

## Development

```bash
go build ./...
go vet ./...
go run . demo        # offline end-to-end check
```

The demo does not use the network. Real runs read the key named by
`provider.api_key_env`; the key is never written to traces or logs (request
bodies are not recorded — only token counts, tool names/arguments and results).
