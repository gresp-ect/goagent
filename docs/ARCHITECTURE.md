# Architecture

Go Code is organized around two interfaces and one loop. Everything else is
replaceable.

```
                 ┌───────────────────────────────┐
                 │            agent.Runner       │
                 │  phase machine + budgets      │
                 └──────┬───────────────┬────────┘
                        │               │
             llm.Provider          env.Environment
                        │               │
        ┌───────────────┼───────┐   ┌───┴──────────────┐
        │               │       │   │                  │
   Anthropic        OpenAI    Mock  Local            Docker
   Messages         chat      script host FS/process container exec
```

The agent package imports only `internal/llm` and `internal/env` (plus its
own packages `ctxengine`, `session`, `tools`, `trajectory`). It has no
knowledge of HTTP, Docker, Python or SWE-bench.

## Run lifecycle

```
run_start
  ├─ build repository map (depth 2, bounded)
  ├─ step 1..max_steps
  │    ├─ prepareContext (layers + compression)
  │    ├─ llm.Complete (step timeout, provider retries)
  │    ├─ append assistant turn
  │    ├─ execute tool calls sequentially
  │    │    ├─ schema validation → repair observation on failure
  │    │    ├─ verification gate (submit)
  │    │    ├─ dedupe repeated read/search calls
  │    │    ├─ tool retry for transient exec failures
  │    │    └─ phase transition
  │    ├─ append tool results
  │    ├─ nudges (no tools / exploration budget / repeated calls)
  │    └─ compression when over budget
  ├─ git diff (fresh context, so cancellation still yields a patch)
  └─ run_end
```

Stop reasons: `submitted`, `auto_submitted`, `max_steps`, `run_timeout`,
`llm_error`, `no_tool_calls`, `repeated_calls`.

### Phase machine

| Phase | Trigger | Instruction |
|---|---|---|
| `explore` | start | locate root cause; do not edit prematurely |
| `plan` | `update_plan` succeeds | turn findings into ordered steps |
| `edit` | plan complete | apply minimal change |
| `verify` | any successful edit | run tests; iterate on failures |
| `debug` | test command fails | read failure, focused fix |
| `submit` | test passes after last edit | call `submit` |

The phase is a prompt/behavior hint, not a hard restriction. The verification
gate is the hard invariant: with `policy.verification_gate=true`, `submit` is
rejected unless `LastTestStep > LastEditStep` and that test exited 0. This
directly prevents the "verification defect" class found by trajectory analysis.
With `policy.auto_submit_on_verify=true`, the loop ends as soon as that
invariant becomes true, instead of spending another model turn on `submit`
(stop reason `auto_submitted`).

### Issue-driven retrieval

Before the first model turn, `internal/retrieval` extracts identifiers from the
problem statement and target-test hint, searches source-like top-level
directories first (tests/docs are skipped), ranks files by distinct-term
coverage and path heuristics, and renders line-numbered snippets around
matches spread across the file. The text is a static prompt layer and is
recorded as a `retrieval` trace event.

When retrieval returns candidates and `policy.retrieval_first` is on, the agent
removes `list_dir`, `find_files`, `search_code` and `update_plan` from the tool
schema for the first `retrieval_grace_steps` steps, and rejects calls to them
with an explanation. This prevents the model from re-exploring code it was
already shown.

## Model abstraction

```go
type Provider interface {
    Name() string
    Complete(ctx context.Context, req Request) (*Response, error)
}
```

`Request` carries a system prompt, provider-neutral messages, tool specs,
max tokens, temperature and a prompt-cache flag. `Response` carries text, tool
calls (ID, name, raw JSON input), stop reason, usage and latency.

Implementations:

- **Anthropic** (`/v1/messages`): system blocks, `tool_use` / `tool_result`
  blocks, cache control on the system block and last tool, usage including
  cache read/write tokens.
- **OpenAI-compatible** (`/chat/completions`): role-based messages, function
  tools, tool messages keyed by call id, `prompt_tokens_details.cached_tokens`.
- **Scripted mock**: replays turns; used by `provider.type=mock` and tests.
- **Handler provider**: adapter used by the demo simulator.

`RetryProvider` retries 408/409/425/429/5xx/529 and network errors with
exponential backoff and jitter, honoring `Retry-After`.

## Tool layer

`tools.Tool` is a spec + validator + executor. The registry owns:

- schema validation (type, required, additionalProperties, enum, const,
  minimum/maximum, min/maxLength, pattern, min/maxItems, uniqueItems,
  anyOf/oneOf/allOf, nested objects/arrays),
- semantic validation supplied by each tool,
- retry of transient execution errors,
- result truncation,
- per-tool statistics and observation metadata used by the tracer.

Argument errors become normal tool results (`is_error=true`) rather than
aborting the run: the model sees the exact violation and can repair the call.
This is the tool-call retry loop requested by the design.

Path safety: local paths are resolved under the workspace root and rejected if
they escape it; container paths are resolved under the container workdir.
Patch application is two-phase: all hunks are validated against current files
before any write, so a bad hunk does not leave a half-applied tree.

## Environment abstraction

```go
type Environment interface {
    Kind() string
    WorkingDir() string
    ReadFile(ctx, path) ([]byte, error)
    WriteFile(ctx, path, data) error
    Remove(ctx, path) error
    ListDir(ctx, path, depth) ([]Entry, error)
    Grep(ctx, req) ([]Match, error)
    Glob(ctx, pattern, root, limit) ([]string, error)
    Exec(ctx, req) (*ExecResult, error)
    Diff(ctx) (string, error)
    Close() error
}
```

- **Local**: `os` operations, `filepath.Walk` search, `cmd.exe /C` on Windows
  or `/bin/sh -lc` elsewhere, process-group kill on timeout, `git diff` for
  the patch.
- **Docker**: long-lived container (`sleep infinity`), `docker cp` for the
  initial tree, `docker exec` for files/search/commands, container-side
  `timeout -k 5s` so grandchildren die even if the CLI is killed, `shell_init`
  prefixed to every command (conda/testbed activation), `docker rm -f` on
  close unless `keep_container`.

## Context engineering

`ctxengine.BuildSystemParts` returns two strings:

- **static prefix** — identity, operating rules, environment, phase
  instructions, repository map and tool guidance. It is stable across steps of
  the same phase and is sent as a separate system block so Anthropic prompt
  caching can reuse it (the last tool definition is also a cache breakpoint).
- **dynamic session knowledge** — files read/edited, searches, listings,
  commands with exit codes, last test result, plan and notes. It changes as the
  agent works.

`BuildSystem` joins the two for callers that need one string;
`ctxengine.Conversation` owns the verbatim history and the compressed memory.

Token estimates use a 4-bytes-per-token heuristic for budgeting. Real usage
from the provider is recorded and used for reports.

Compression (`Conversation.Compress`):

1. Walk backwards to the oldest of the last `keep_steps` assistant turns.
2. Cut at that assistant message (never at a tool result), preserving the
   tool-call/tool-result pairing required by both APIs.
3. Summarize dropped turns into deduplicated bullets: assistant intent, tool
   names/arguments, result first lines and error lines.
4. Merge into a bounded memory block (bullet cap + character cap), keeping
   newest facts.
5. The session-knowledge layer independently retains structured facts
   (`files read`, `files edited`, `commands + exit`, `last test`, `plan`), so
   compression cannot erase what the agent needs to avoid re-exploration.

`ForceFit` halves the recent window until the request fits or no further
messages can be dropped.

## Trajectory and analysis

Every event is one JSON line:

```
run_start, step_start, llm_response, tool_call, tool_result,
phase, compression, nudge, error, run_end
```

`llm_response` records token usage and estimated request size; `tool_result`
records tool name, error flag, output length, exit code, test flag and paths.
No raw prompt or file content is stored.

`trajectory.Analyze` derives steps, tokens, tool-call mix, duplicate reads,
empty/repeated searches, listings, command failures, first/last edit, test
runs and verification status. It produces two finding classes:

- **Invalid exploration**: duplicate reads without an edit, repeated identical
  searches, excessive listing before edits, late first edit, no edit, empty
  searches, repeated failing command.
- **Verification defects**: edits with no test, no test after last edit,
  ending on failing tests, submitting without verified edits, step-budget
  exhaustion.

`trajectory.Compare` computes relative deltas between policy aggregates; the
Markdown report groups by the `policy` recorded in `run_start`.

## Extension points

- New model: implement `llm.Provider` (or an OpenAI-compatible endpoint).
- New sandbox: implement `env.Environment` (e.g. SSH, Firecracker, Kubernetes).
- New tool: implement `tools.Tool` and register it; schemas are plain maps.
- New benchmark: load `bench.Instance`-shaped records; the runner only needs
  repo, base commit, problem statement and test hints.
- New experiment: add a policy preset or toggle existing levers; traces are
  self-describing.

## Trade-offs

- Tool calls execute sequentially. Parallel read-only calls would be faster
  but complicate edit ordering and trace determinism.
- Compression is extractive and local, not an extra LLM call. It is cheap and
  deterministic; a model-based summarizer could be added behind an interface.
- The SWE-bench runner is sequential by default; `max_workers` is reserved for
  parallel Docker isolation.
- Docker invocation assumes GNU `timeout` and a POSIX shell inside the image.
