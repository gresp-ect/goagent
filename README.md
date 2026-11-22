# Go Code

> 面向软件开发任务的自主编程 Coding Agent：读取仓库、定位问题、修改代码、运行测试、提交经过验证的补丁。

Go Code 用 Go 实现完整的自主编程执行闭环，通过 interface 抽象将模型调用与执行环境解耦：可接入 Anthropic Messages、任意 OpenAI 兼容端点或脚本化 Mock，也可在本地或 Docker 隔离环境中运行。围绕 **Agent Runtime、工具调用、上下文工程、基准评测** 四个核心模块构建，并以官方 SWE-bench Verified 评测驱动策略优化。

![Go](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)
![SWE-bench](https://img.shields.io/badge/SWE--bench-Verified-6E56CF)
![Docker](https://img.shields.io/badge/Docker-isolated-2496ED?logo=docker&logoColor=white)
![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)

## 核心架构

一个决策循环、两个接口、三层上下文：Agent Runtime 负责「分析 → 修改 → 测试 → 提交」的循环，`llm.Provider` 与 `env.Environment` 隔离模型和执行环境，上下文引擎按层装配每一步的输入，轨迹贯穿全程。

```mermaid
flowchart TB
    T["任务 / Issue<br/>问题描述 + 目标测试"] --> R["Agent Runtime<br/>阶段状态机 · 预算与超时"]
    R --> C["上下文工程<br/>静态前缀 + 动态知识 + 压缩摘要"]
    C --> P["llm.Provider<br/>Anthropic / OpenAI 兼容 / Mock"]
    P -->|tool_use| TL["工具层<br/>JSON Schema 校验 · 失败重试"]
    TL --> E["env.Environment<br/>Local / Docker"]
    E -->|observation| R
    R -.-> TR[("轨迹 JSONL")]
    TR -.-> A["轨迹分析 / 对照实验"]
    A -.->|优化策略| R
```

## 核心设计

### 1. Agent Runtime 设计

基于 Go 实现自主编程 Agent，构建代码分析、修改、测试与提交的执行闭环。`internal/agent` 只依赖 `llm.Provider` 与 `env.Environment` 两个接口，不感知 HTTP、Docker、Python 或 SWE-bench 细节，因此模型和执行环境可以独立替换。

- **阶段状态机**：`explore → plan → edit → verify → debug → submit`，阶段是提示与行为引导，硬约束由验证闸门保证。
- **超时控制**：LLM 步骤、单次运行、单条命令分别限时，Docker 侧再用容器内 `timeout` 兜底。
- **轨迹追踪**：JSONL 记录每次模型轮次、工具调用/结果、token 用量、阶段变化、压缩与 nudge。
- **失效保护**：`max_steps`、`run_timeout`、重复调用去重、探索预算 nudge、验证闸门（最后一次编辑之后必须有测试通过）。

```mermaid
stateDiagram-v2
    [*] --> explore
    explore --> plan: update_plan
    plan --> edit: 计划就绪
    edit --> verify: 编辑成功
    verify --> debug: 测试失败
    debug --> verify: 修复并重测
    verify --> submit: 最后一次编辑后测试通过
    submit --> [*]
    note right of verify
        验证闸门：LastTestStep > LastEditStep
        且测试退出码为 0，否则拒绝 submit
    end note
```

### 2. 工具调用

基于 LLM Tool Calling 封装 10 个工具：`read_file`、`list_dir`、`find_files`、`search_code`、`edit_file`、`apply_patch`、`write_file`、`run_command`、`update_plan`、`submit`。每个工具都有 JSON Schema，注册表负责参数解码、类型/必填/枚举/范围/正则/嵌套对象校验、工具语义校验、执行与失败重试，保证 Agent 与执行环境之间的稳定交互。

- **校验错误不终止运行**：错误作为 observation 返回模型，由模型修复调用，而不是让整次运行崩溃。
- **瞬时失败重试**：Docker / 网络 / IO 类错误指数退避重试，最终失败同样以 observation 返回。
- **结果双重截断**：单工具上限 + 全局 `max_tool_result_chars`。
- **路径与补丁安全**：路径限制在仓库根目录内；补丁两阶段应用，先校验全部 hunk，再原子写入。

```mermaid
flowchart LR
    M["模型 tool_use"] --> DEC["参数解码"]
    DEC --> V{"JSON Schema 校验"}
    V -- 不通过 --> ERR["校验错误作为 observation 返回"]
    ERR --> M
    V -- 通过 --> SEM["工具语义校验"]
    SEM --> RUN["执行工具"]
    RUN -- 瞬时失败 --> RETRY["指数退避重试"]
    RETRY --> RUN
    RUN -- 成功 / 最终失败 --> OUT["结果截断 + 轨迹记录"]
    OUT --> M
```

### 3. 上下文工程

按任务阶段分层组装系统提示、代码检索结果与执行轨迹，并在超出预算时压缩，减少无效上下文带来的 Token 开销。

- **静态前缀（可缓存）**：身份与规则、环境信息、阶段指令、仓库地图、Issue 检索片段、工具说明；同一阶段内稳定，作为独立 system block 交给 Anthropic prompt cache 复用。
- **动态会话知识**：已读/已改文件、搜索、列目录、命令与退出码、最近测试结果、计划与笔记。
- **轨迹层**：最近 N 步原文 + 旧步骤的压缩摘要。
- **压缩策略**：请求超过上下文预算 85% 时，从最旧的助手轮次开始摘要，保留文件、命令结果、错误、测试状态与计划，且不切断 `tool_call` / `tool_result` 配对。
- **Issue 驱动检索**：从问题描述与目标测试名提取标识符 → grep 工作区 → 按覆盖度排序（源码优先于测试/文档）→ 注入带行号的代码片段。

```mermaid
flowchart TB
    subgraph S1["① 静态前缀 · 跨步骤稳定 · 可缓存"]
        A1["身份 / 规则"] --- A2["环境与阶段指令"] --- A3["仓库地图 / Issue 检索片段"] --- A4["工具说明"]
    end
    subgraph S2["② 动态会话知识"]
        B1["已读 / 已改文件"] --- B2["命令 + 退出码"] --- B3["最近测试结果"] --- B4["计划 / 笔记"]
    end
    subgraph S3["③ 轨迹"]
        C1["最近 N 步原文"] --- C2["旧步骤压缩摘要"]
    end
    S1 --> Q["每次 LLM 请求的上下文"]
    S2 --> Q
    S3 --> Q
```

### 4. 基准评测与执行优化

接入官方 SWE-bench Verified 评测体系，基于执行轨迹定位无效探索与验证缺陷，再通过对照实验验证策略改动。

- **评测链路**：数据集加载 → 按实例 checkout → 官方 prediction 格式 → `swebench.harness.run_evaluation` → 解析 `report.json`。
- **轨迹分析**：`goc analyze` 标记重复读取、空搜索、过度列目录、首个编辑过晚、编辑后无测试、提交前未验证、步数耗尽等问题。
- **对照实验**：`goc experiment` 在同一实例上运行 baseline / optimized 两套策略，模型、工具、镜像与任务文本完全相同，只有策略不同。
- **策略优化**：Issue 检索优先、检索后工具门控、重复调用去重、探索预算 nudge、验证闸门、验证通过后自动提交、输出截断与上下文压缩。

```mermaid
flowchart LR
    D["SWE-bench Verified<br/>固定 12 实例"] --> A["双策略 A/B<br/>baseline / optimized"]
    A --> T[("执行轨迹")]
    T --> AN["轨迹分析<br/>无效探索 · 验证缺陷"]
    AN --> P["策略优化<br/>检索优先 · 验证闸门 · 自动提交 · 去重"]
    P --> A
    A --> E["官方 harness<br/>run_evaluation"]
    E --> M["步数 / Token / Resolved"]
```

## 实测结果（最新）

官方 SWE-bench Verified 固定 12 实例子集（每个仓库 1 个实例，运行前固定），双策略 A/B；模型 `deepseek-chat`，Docker 环境，两臂仅策略不同，结果由官方 harness 判定。运行日期 2026-11-23。

| 策略 | 实例 | 总步数 | 总 Token | 官方 Resolved | 无效探索 | 验证缺陷 |
|---|---:|---:|---:|---:|---:|---:|
| baseline | 12 | 225 | 2,362,193 | 7/12 | 8 | 4 |
| optimized | 12 | 83 | 578,887 | 9/12 | 2 | 0 |

**关键结论**

- 全部 12 个实例：步数 225 → 83（**−63.1%**），Token 2,362,193 → 578,887（**−75.5%**），Resolved 7/12 → 9/12。
- 两臂都解出的 6 个实例：步数 65 → 26（**−60.0%**），Token 402,147 → 119,467（**−70.3%**）。
- 单实例 `pallets__flask-5014`：6 → 3 步（**−50.0%**），20,474 → 10,014 Token（**−51.1%**），两臂均由官方 harness 判定通过。
- 质量指标：出现无效探索的运行 8 → 2，出现验证缺陷的运行 4 → 0。
- 对照实验设定目标为步数 −34%、Token −45%，实测 −63.1% / −75.5%，均超出目标。

> 说明：baseline 有 3 个空补丁（30 步上限）会放大全量 Token 差值，按任务成本看「两臂都解出」子集更公平；12 实例子集用于宽度检查，不代表 500 例整体 resolved rate。

详细数据：[`docs/VERIFIED_SWEEP.md`](docs/VERIFIED_SWEEP.md) · [`docs/VERIFIED_EXPERIMENT.md`](docs/VERIFIED_EXPERIMENT.md) · [`docs/EXPERIMENTS.md`](docs/EXPERIMENTS.md)

---

以下为实现细节与使用文档（English）。

## Features

| Requirement | Implementation |
|---|---|
| Agent runtime with analysis → edit → test → submit loop | `internal/agent` — phase state machine (`explore/plan/edit/verify/debug/submit`), step/run/tool timeouts, nudge and exploration budgets |
| Interface-decoupled model and execution environment | `llm.Provider` (`internal/llm`) and `env.Environment` (`internal/env`); the agent imports only those interfaces |
| Local and Docker-isolated execution | `env.LocalEnvironment`, `env.DockerEnvironment` (container lifecycle, file I/O, search, exec, patch extraction, shell init for conda) |
| Timeout control | per LLM step, per run, per command, and container-side `timeout` for Docker exec |
| Trajectory tracking | JSONL event stream (`internal/trajectory`) recording every model turn, tool call/result, usage, phase change, compression and nudge |
| LLM tool calling with schema validation and retry | 10 tools with JSON Schemas; `internal/tools/schema.go` validates arguments; validation errors are returned to the model for repair; transient execution failures retry with backoff |
| Layered context engineering | cacheable static prefix (rules → environment → phase → repo map → issue-retrieved code → tools) → dynamic session knowledge → recent trajectory; older turns compressed into a bounded progress summary |
| Issue-driven code retrieval | `internal/retrieval` extracts identifiers from the problem statement and target test names, greps the workspace, ranks files (source over tests/docs) and injects line-numbered snippets into the static prefix |
| Summary compression with key-information retention | `internal/ctxengine` compresses old steps while keeping files read/edited, commands and outcomes, test status, plan and notes |
| SWE-bench Verified integration | dataset JSONL loader (current `SWE-bench/SWE-bench_Verified` `image` field), per-instance checkout, official prediction format, `swebench.harness.run_evaluation` invocation, report parsing |
| Trajectory analysis and controlled experiments | `goc analyze` flags repeated reads/searches, excessive listing, late first edit, missing or failed verification; `goc experiment` runs both policies on one instance, optionally invokes the official harness per arm, and writes a comparison report |
| Measured optimization | SWE-bench Verified `pallets__flask-5014`: **6 → 3 steps (−50.0%), 20,474 → 10,014 tokens (−51.1%)**, both arms resolved by the official harness; offline demo self-test: 33.3% / 45.2%. Details: [`docs/VERIFIED_EXPERIMENT.md`](docs/VERIFIED_EXPERIMENT.md) |
| Multi-instance sweep | fixed 12-instance Verified subset (one per repo), both arms, official evaluation: **7/12 → 9/12 resolved**, steps −63.1%, tokens −75.5% (both-solved subset: −60.0% / −70.3%). Details: [`docs/VERIFIED_SWEEP.md`](docs/VERIFIED_SWEEP.md); scripts `run_verified_subset.sh`, `summarize_experiment.py` |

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

# One-command SWE-bench Verified A/B: both arms, official harness, report.
./bin/goc experiment \
  -config configs/swebench-deepseek.example.json \
  -dataset .gocode/swebench_verified_v5.jsonl \
  -instances pallets__flask-5014 -eval
```

The demo writes a report under `.gocode/demo/run-<timestamp>/demo-report.md`.
It is a deterministic simulation, clearly labelled as such — it validates the
runtime and context plumbing, not SWE-bench accuracy.

## Running a real task

Any Anthropic-compatible endpoint works; `configs/deepseek.example.json`
shows a DeepSeek setup (`base_url: ${ANTHROPIC_BASE_URL}`,
`api_key_env: ANTHROPIC_AUTH_TOKEN`, `prompt_cache: false`).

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

- `layered_context` — add the dynamic session-knowledge layer
- `retrieval` — inject issue-driven code candidates (identifiers from the statement and target tests → grep → ranked snippets)
- `repo_map` — include the bounded repository tree; both experiment presets leave it off (the optimized arm uses retrieval instead, which is more targeted)
- `compression` — summarize old trajectory
- `dedupe_observations` — refuse repeated identical read/list/search calls after a threshold
- `exploration_budget` — nudge after N steps without an edit
- `verification_gate` — reject `submit` until a test passes after the last edit
- `auto_submit_on_verify` — end the run as soon as a test passes after the final edit (saves the extra submit turn)
- `retrieval_first` — when retrieval found candidates, disable list/search/plan tools for the first N steps so the model reads or edits instead of re-exploring
- `max_output_chars` — per-observation cap; the control arm keeps large outputs, the optimized arm bounds them

## SWE-bench Verified workflow

1. **Export the dataset** (no third-party packages required):

   ```bash
   python3 scripts/fetch_swebench.py --out .gocode/swebench_verified_v5.jsonl
   # or: pip install datasets && python scripts/export_swebench.py --out .gocode/swebench_verified_v5.jsonl
   ```

   Use `SWE-bench/SWE-bench_Verified` (the current dataset). Its records carry
   the `image` field used by harness 5.x; older `princeton-nlp` exports do not.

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
     -dataset .gocode/swebench_verified_v5.jsonl \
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
   `--dataset_name SWE-bench/SWE-bench_Verified`, then parses the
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
./bin/goc experiment -config configs/swebench-docker.example.json \
  -dataset .gocode/swebench_verified_v5.jsonl -limit 20 -eval

# Or run the arms by hand:
./bin/goc swebench -config configs/local.example.json -policy baseline \
  -dataset .gocode/swebench_verified_v5.jsonl -limit 20 \
  -predictions .gocode/pred-baseline.jsonl -traces .gocode/traces/baseline

./bin/goc swebench -config configs/local.example.json -policy optimized \
  -dataset .gocode/swebench_verified_v5.jsonl -limit 20 \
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

### Verified single-instance result

The real-model, official-harness run on `pallets__flask-5014` (DeepSeek
`deepseek-chat`, same Docker image, identical task text; only the policy
differs):

| Arm | Steps | Input tokens | Output tokens | Total tokens | Official resolved |
|---|---:|---:|---:|---:|---|
| baseline | 6 | 19,932 | 542 | 20,474 | 1/1 |
| optimized | 3 | 9,747 | 267 | 10,014 | 1/1 |

**50.0% fewer steps and 51.1% fewer tokens**, with the optimized patch resolved
by `swebench.harness.run_evaluation`. Reproduce with `goc experiment ...
-eval`; artifacts and the trace analysis are in
[`docs/VERIFIED_EXPERIMENT.md`](docs/VERIFIED_EXPERIMENT.md).

### Multi-instance sweep

For a broader, pre-registered sample, `scripts/verified_subset_12.txt` fixes
one instance per Verified repository (12 total). Result on that fixed subset:

| Arm | Steps | Total tokens | Official resolved |
|---|---:|---:|---:|
| baseline | 225 | 2,362,193 | 7/12 |
| optimized | 83 | 578,887 | 9/12 |

All 12: steps −63.1%, tokens −75.5%. On the 6 instances solved by both arms:
steps 65 → 26 (−60.0%), tokens 402,147 → 119,467 (−70.3%). Baseline's three
empty patches (30-step cap) inflate the all-instance token delta; the
both-solved subset is the fair per-solved-task comparison.

Pull the images, then:

```bash
scripts/run_verified_subset.sh          # both arms + official eval
python3 scripts/summarize_experiment.py \
  --dir .gocode/experiments/verified-12 \
  --out .gocode/experiments/verified-12/sweep-summary.md
```

The sweep report keeps every instance, including failures and empty patches,
and reports per-instance steps/tokens and official resolved status. Protocol
and the fixed list: [`docs/VERIFIED_SWEEP.md`](docs/VERIFIED_SWEEP.md).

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
  image cache and harness version. The included results are one deep-dive
  instance and a fixed 12-instance sweep; they are not a resolved-rate claim
  for all 500. Run the official harness on more instances for that.
- The sweep artifacts are included, but re-running it requires API credentials,
  the 12 Docker images and a few hours of compute.

## Project layout

```
main.go                     CLI
internal/agent              runtime loop, phases, verification gate
internal/llm                Provider interface, Anthropic, OpenAI, retry, mock
internal/env                Environment interface, local + Docker
internal/tools              schema validator, registry, 10 tools, unified diff
internal/ctxengine          layered prompts, compression, token estimates
internal/retrieval          issue-driven code retrieval and snippet rendering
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

## License

MIT — see [`LICENSE`](LICENSE).
