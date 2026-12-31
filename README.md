# Go Code

> 轻量级 Go 终端 Coding Agent —— 纯标准库 SSE 流式 TUI、无头与 `-goal` 多轮自主模式、五档安全审批、4 断点 Prompt Cache 上下文压缩、Git Worktree 子 Agent、按需 Skills 与延迟 MCP。

*A lightweight, single-binary terminal coding agent written in Go.*

![Go](https://img.shields.io/badge/Go-1.27%2B-00ADD8?logo=go&logoColor=white)
![Bubble Tea](https://img.shields.io/badge/Bubble%20Tea-v2-FF6AC1)
![Dependencies](https://img.shields.io/badge/core%20deps-stdlib%20%2B%20TUI-brightgreen)
![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)

Go Code 是一个单二进制、低依赖、聚焦工程实用性的终端 Coding Agent。它以精简的核心工具集和按需加载机制取代臃肿的上下文注入，支持 Anthropic Messages（含 `prompt_cache`）与 OpenAI 兼容接口（默认适配 DeepSeek），并在终端内提供可审批、可恢复、可中断的完整闭环。

- **单二进制**：除 TUI 渲染外全部基于 Go 标准库（含 SSE 流式解析、MCP 客户端、Diff 生成、Git Worktree 管理）
- **纯文本高效编码**：专注文本代码工程，无冗余多模态载荷，支持 `thinking` / 正文 / 大工具参数字节进度实时流式透出
- **两种运行形态**：内联交互 TUI 与无头 `-p` / `-goal` 批处理
- **安全可控**：五档权限模式 + 按 argv 审查命令 + 敏感文件保护 + Diff 审批
- **上下文友好**：4 断点前缀缓存、70% 防破缓存微压缩、迟滞裁剪、结构化折叠、大输出自动落盘
- **可扩展**：隔离 Git Worktree 子 Agent、持久项目记忆（`.gocode/MEMORY.md`）、按需 `SKILL.md` 与延迟 MCP

---

## 界面预览

![Go Code 内联 TUI](assets/tui-preview.png)

> 顶部固定 GO 欢迎栏与底部固定输入栏，中间对话区从上到下填充并支持 `PgUp`/`PgDn`/滚轮回看历史。

## 示例 Demo

![鹈鹕骑自行车 SVG 2D 动画](assets/demo/pelican-bicycle.gif)

- [鹈鹕骑自行车 · SVG 2D 动画](assets/demo/pelican-bicycle.html)：由 Go Code 生成的纯前端 SVG 动画。上方 GIF 为 README 内嵌循环预览；下载 HTML 后用浏览器打开即可实时播放。

---

## 架构总览

**一次对话回合的流转：**

```mermaid
sequenceDiagram
    participant U as 用户（TUI / -p）
    participant A as agent.RunTurn
    participant C as contextctl
    participant L as llm.Provider
    participant T as tools.Registry
    participant S as security.Policy

    U->>A: 输入任务
    A->>C: 组装上下文（稳定系统前缀 + 分层记忆 + 历史 + 尾注）
    A->>L: SSE 流式请求（可选 4 断点 prompt_cache）
    L-->>U: 实时透出 thinking 尾行 / 正文 / 工具参数字节进度
    L-->>A: 完整响应 / 工具调用
    loop 存在工具调用
        A->>T: 执行工具（只读与纯只读命令可并发）
        T->>S: 路径 / 命令 / 敏感文件审查
        S-->>T: 允许 / 需审批 / 拒绝
        T-->>A: 结果（单条超 12KB / 单步超 32KB 自动落盘）
        A->>C: 记录用量，超阈值触发 Microcompact / 裁剪 / 折叠
        A->>L: 回传结果，继续下一轮
    end
    A-->>U: `<final>` 文本与会话统计
```

---

## 目录结构

```text
go-code/
├── main.go                     # CLI 入口：参数解析、配置加载、Provider / Policy / Session 装配
├── main_test.go                # 参数解析与入口行为测试
├── Makefile                    # build / install / vet / test / clean
├── go.mod / go.sum             # 模块定义（仅 TUI 与剪贴板等少量直接依赖）
├── configs/
│   └── deepseek.example.json   # DeepSeek Anthropic 兼容端点配置示例
├── assets/
│   ├── tui-preview.png         # 内联 TUI 界面预览截图
│   └── demo/
│       ├── pelican-bicycle.html # 示例：鹈鹕骑自行车 SVG 2D 交互动画
│       └── pelican-bicycle.gif  # README 内嵌循环预览动图
└── internal/
    ├── agent/                  # 核心执行引擎
    │   ├── agent.go            # RunTurn 主循环、流式事件节流、并发只读、循环检测、校验门禁、批量卸载
    │   ├── goal.go             # GoalController：规划 → 执行 → 校验 → 自省的多轮自主闭环
    │   ├── subagent.go         # 子 Agent 执行器（readonly 最小只读集 / worktree 隔离分支）与心跳上报
    │   ├── prompt.go           # 简洁中立的系统提示词、缓存稳定前缀、<progress>/<final> 协议与尾注状态
    │   ├── eval_test.go        # 离线最小 Harness 回归集
    │   └── *_test.go           # 主循环与 harness 测试
    ├── config/                 # 配置与运行环境
    │   ├── config.go           # JSON 解析、默认值、校验、${ENV_VAR} 展开、Provider 构建
    │   ├── env_windows.go      # Windows 注册表环境变量回退
    │   └── env_other.go        # 其他平台环境变量读取
    ├── contextctl/             # 上下文预算控制
    │   ├── context.go          # token 统计、70% Microcompact、82%→48% 迟滞裁剪、88% 折叠、输出卸载
    │   ├── project_docs.go     # 分层加载：全局/项目 AGENTS/CLAUDE/GOCODE.md、rules、MEMORY.md、@path 去重
    │   └── context_test.go
    ├── llm/                    # 模型访问层
    │   ├── provider.go         # Provider 接口、重试（首包前重试）、超时与通用逻辑
    │   ├── stream.go           # 纯标准库 SSE 解析（DoSSE，非 SSE 自动回退 JSON）
    │   ├── anthropic.go        # Anthropic Messages（4 断点 prompt_cache + CompleteStream）
    │   ├── openai.go           # OpenAI 兼容 Chat Completions（CompleteStream）
    │   ├── types.go            # 纯文本消息 / 工具调用 / 用量类型
    │   ├── mock.go             # 测试用 Mock Provider
    │   └── *_test.go
    ├── mcp/                    # 零依赖 MCP 客户端
    │   └── client.go           # stdio JSON-RPC 2.0：initialize、tools/resources/prompts、Manager
    ├── security/               # 安全与审批
    │   ├── policy.go           # 五档权限模式、路径边界、按 argv 命令审查、纯只读判定、敏感文件保护
    │   └── diff.go             # Unified Diff 生成与展示
    ├── session/                # 会话持久化
    │   └── store.go            # 工作区隔离的 JSONL 存储、恢复、分支、Thinking 截断
    ├── skills/                 # 技能系统
    │   ├── skills.go           # SKILL.md 扫描、frontmatter 解析、按需加载
    │   └── builtin.go          # 内置技能槽位（默认零占用）
    ├── tools/                  # 工具实现
    │   ├── tools.go            # Registry、Schema 缓存、AllowedTools 白名单、审批回调、MCP 挂载
    │   ├── fs.go               # list / grep / read / write / edit / delete / move
    │   ├── bash.go             # run_command：超时、进程树清理、Windows cmd 转义防护、环境净化
    │   ├── web.go              # web_fetch / web_search
    │   ├── ext.go              # ask_user、todo_write、load_skill、mcp_helper
    │   ├── subagent.go         # spawn_subagent、worktree 工具
    │   ├── memory.go           # 条件工具 memory（仅限 .gocode/MEMORY.md）
    │   ├── proc_windows.go     # Windows 进程树管理
    │   └── proc_unix.go        # Unix 进程组管理
    ├── worktree/               # Git Worktree 管理
    │   └── manager.go          # 子 Agent 隔离分支创建、检查、合并与清理（含 ignored 产物回拷）
    └── tui/                    # 终端界面
        ├── tui.go              # 内联 Bubble Tea v2 模型：流式透出、输入栏、任务抽屉、状态栏、审批/提问视图
        ├── render.go           # Markdown / 代码块 / 表格 / 流式思考尾行预览 / 工具调用渲染
        └── tui_test.go
```

---

## 核心设计

- **内联终端体验（Inline TUI）**：采用 Bubble Tea v2 非全屏模式（`!AltScreen`），顶部 Gopher 欢迎栏与底部输入栏固定不动，中间对话区从上到下填充；写满后保留最新输出，可用 `PgUp`/`PgDn` 或鼠标滚轮回看全部历史消息，不丢消息。底部常驻多行输入栏、任务抽屉与 Powerline 状态栏。
- **极简核心工具集**：仅保留 12 个高频核心工具 + 5 个条件工具（`load_skill` / `mcp_helper` / `spawn_subagent` / `worktree` / `memory`），`Specs()` 按权限模式缓存；纯文本编码模型交互，无多余多模态载荷。
- **纯标准库 SSE 流式输出**：Anthropic 与 OpenAI 兼容端点均支持 `stream: true` 实时解析（`bufio.Scanner` 零新增依赖，遇非 SSE 代理自动回退 JSON）。折叠态下对话区实时滚动最近 4 行 `thinking` 预览（`Ctrl+T` 展开全文），正文逐段渲染，生成大工具参数时实时显示字节进度（如 `Generating write_file · 14.2 KB`）。
- **前缀缓存友好的上下文控制**：系统前缀与权限头保持缓存稳定，动态状态（Todo、变更文件、预算告警）后置到消息尾注；Anthropic 开启 `prompt_cache` 时打满 4 个断点（`system` + `tools` + 最近 2 条 `user` 消息边界）；结合 `70%` / `>= 8KB` 防破缓存 `Microcompact`、`82% → 48%` 迟滞裁剪（Hysteresis）与 `88%` 结构化折叠，实测长任务缓存命中率可达 `95% ~ 98.9%`。
- **隔离式子 Agent 与 Git Worktree**：`readonly` 子 Agent 通过 `AllowedTools` 白名单仅暴露 4 个只读工具并降成本；`worktree` 子 Agent 运行在独立分支并把步数/当前工具心跳实时透出到 TUI 状态栏。
- **按需工作流技能（Skills）**：仅在系统提示注入 1 行摘要目录，命中需求时通过 `load_skill` 加载对应 `SKILL.md`（内置技能目录默认零占用，支持 `.gocode/skills/`、`~/.gocode/skills/` 等外部按需工作流）。

---

## 快速开始

### 1. 编译与安装

```bash
# 构建精简版二进制到项目内 bin/goc（约 10.6 MB）
make build

# 安装到全局 PATH，任意目录可直接运行 goc（默认 ~/.local/bin，可用 INSTALL_DIR 覆盖）
make install

# 或直接使用 go build
go build -trimpath -ldflags="-s -w" -o bin/goc .
```

> Windows PowerShell 下产物路径示例：`.\bin\goc.exe`；`make install` 默认安装到 `%USERPROFILE%\.local\bin\goc.exe`（若该目录不在 `PATH` 中，请将其加入环境变量或通过 `INSTALL_DIR` 指定）。

### 2. 配置 API Key

```powershell
# Windows PowerShell
$env:DEEPSEEK_API_KEY = "sk-..."
```

```bash
# Linux / macOS
export DEEPSEEK_API_KEY="sk-..."
```

### 3. 运行

```bash
# 执行 make install 后，可在任意目录直接启动内联 TUI（工作区默认为当前目录）
# 配置按 ./gocode.json -> ~/.gocode/gocode.json -> ~/.gocode/config.json -> 内置默认值 查找
goc

# 或直接运行项目内构建产物
./bin/goc

# 指定配置文件与目标仓库
goc -config configs/deepseek.example.json -repo ./my-project

# 无头单次任务（自动接受文件编辑）
goc -p "修复 Add 返回值错误并补充单元测试" --auto-edit

# 无头多轮 Goal 模式（规划 -> 执行 -> 校验 -> 自省收尾）
goc -p "重构 contextctl 并确保全部测试通过" -goal --auto

# 恢复最近会话（或按前缀指定会话 ID）
goc --resume
```

---

## 命令行参数

| 参数 | 说明 |
|---|---|
| `-config <path>` | 指定 JSON 配置文件（默认依次查找 `./gocode.json`、`~/.gocode/gocode.json`、`~/.gocode/config.json`） |
| `-repo <dir>` | 覆盖工作区根目录 `environment.workdir` |
| `-p "<prompt>"` | 无头（Headless）单次运行并退出 |
| `-goal` | 配合 `-p` 启用 `GoalController` 多轮自主闭环（`<goal_complete>` 收尾） |
| `-resume[=latest\|id]` | 恢复最近会话或唯一前缀匹配的会话 |
| `-max-steps <N>` | 覆盖每轮最大步数（TUI 默认 `0` 不限；`-p` 默认 `120`） |
| `-mode <mode>` | 设置权限模式：`plan` / `ask` / `auto-edit` / `auto` / `yolo` |
| `-plan` / `-auto-edit` / `-auto` / `-yolo` | 对应权限模式的简写参数 |
| `-y` | 无头模式下自动批准修改与安全命令 |

---

## 权限与安全模型

通过 `Shift+Tab`、`/mode` 或启动参数切换，核心审查逻辑位于 `internal/security`：

| 模式 | 文件读取 | 文件修改 | Shell 命令 | 适用场景 |
|---|---|---|---|---|
| `plan` | 工作区内 | 禁止（隐藏写工具） | 仅只读命令 | 只读调研与方案制定 |
| `ask`（默认） | 工作区内 | 展示 Diff 审批 | 只读自动，其余审批 | 保守交互开发 |
| `auto-edit` | 工作区内 | 工作区内自动（敏感文件审批） | 只读自动，其余审批 | 快速改代码、命令手动确认 |
| `auto` | 工作区内 | 工作区内自动（敏感文件审批） | 只读 + 常见开发链式命令自动；高危/解释器/重定向需审批 | 日常全自动开发 |
| `yolo` | 任意路径 | 任意路径 | 任意命令 | 仅限隔离沙箱/测试环境 |

安全护栏细节：
- **路径边界**：非 `yolo` 模式下禁止 `..` 逃逸、符号链接越界与修改 `.git` 内部文件。
- **敏感文件保护**：`.env`、`id_rsa`、`credentials`、`secrets`、`.netrc` 等触发人工审批（包括命令参数中的敏感路径）。
- **按 argv 审查命令**：细粒度区分安全只读与危险参数（如 `find -delete`、`git branch -D`、`git restore`、`sed -i`、`go env -w` 及 `node`/`python`/`bash`/`powershell` 等解释器均会拦截审批）。
- **拒绝即反馈**：审批时按 `f` 可输入文字意见直接回传给模型调整方案；按 `a` 可按「工具 + 目标」粒度授予当前会话永久许可。

---

## 内置工具（12 核心 + 5 条件）

| 工具 | 能力说明 |
|---|---|
| `list_files` | 列出目录/文件，支持 `glob`、`type`、`depth`（上限 `8KB` / 200 项；自动跳过 `.git`/`.gocode`/`reference`/`run_evaluation` 等） |
| `grep_files` | 文本/正则搜索，支持 `glob`、`ignore_case`、`context_lines`、`output_mode`（`matches`/`files`/`count`，兼容 `content` 别名；上限 `8KB`） |
| `read_file` | 读取带行号文本切片（默认 400 行 / 上限 1000 行 / `48KB`） |
| `write_file` | 新建/覆盖文件，审批时展示 Unified Diff，返回单行紧凑摘要，原子写入 |
| `edit_file` | 精确局部替换，支持 `edits` 原子批量修改、`replace_all`、CRLF 回退与大 Diff 自动折叠 |
| `delete_file` | 删除文件，展示 Diff 预览 |
| `move_file` | 移动/重命名文件（支持 `overwrite`） |
| `run_command` | 执行命令，支持结构化 `command`+`args`、超时控制（默认 120s）、进程树清理、Windows `cmd /c` 转义防护、环境变量净化 |
| `web_fetch` | 抓取 HTTP/HTTPS 文本内容并剥离 HTML 标签 |
| `web_search` | DuckDuckGo HTML 检索（标题/链接/摘要） |
| `ask_user` | 暂停执行并发起结构化澄清提问（单选/多选/推荐项/自定义回答） |
| `todo_write` | 维护任务列表（`pending` / `in_progress` / `completed` / `cancelled`）并渲染为 TUI 任务抽屉 |
| `load_skill` | *条件暴露*：读取 `SKILL.md` 完整工作流（`.gocode/skills`、`.claude/skills`、`skills`、`~/.gocode/skills`） |
| `mcp_helper` | *条件暴露*：按需调用 MCP 服务工具（`list_tools`/`call_tool`）与读取 resources/templates/prompts |
| `spawn_subagent` | *条件暴露*：派生子 Agent（`readonly` 仅暴露 `list_files`/`grep_files`/`read_file`/`load_skill`；`worktree` 运行于隔离 Git 工作树） |
| `worktree` | *条件暴露*：管理子 Agent Git 工作树（`list`/`diff`/`merge`/`discard`） |
| `memory` | *条件暴露*：读写持久项目记忆 `.gocode/MEMORY.md`（`read`/`append`/`set`，限 6KB，`plan` 模式禁写） |

---

## 上下文、校验与会话管理

- **上下文控制（`internal/contextctl`）**
  - **预算统计**：优先采用服务端 `usage.input_tokens` + 尾部新增消息估算。
  - **微压缩 + 迟滞裁剪 & 折叠**：达到 `70%` 且可省 `>= 8KB` 时才触发 `Microcompact`（清理被覆盖的旧读结果，避免打爆前缀缓存）；达到 `82%`（`prune_ratio: 0.82`）触发裁剪至 `48%`；达到 `88%`（`fold_ratio: 0.88`）触发结构化折叠（保留最近 `20` 条完整消息，置顶目标/变更文件/报错；`auto` 模式折叠跨度 `<12` 条时不额外请求 LLM）。
  - **输出卸载与批量保护**：单条工具输出超 `tools.max_output_bytes`（默认 `12KB`）或单步并发总输出超 `32KB` 时自动将完整内容落盘至 `.gocode/tool-outputs/` 并附上路径索引，避免静默丢行；自动注入全局/项目 `AGENTS.md` / `CLAUDE.md` / `GOCODE.md`、`.gocode/rules/*.md` 与 `.gocode/MEMORY.md`（支持 `@path` 安全包含与内容去重，单文件 `8KB`，总计 `16KB`）。
- **执行协议与质量门禁（`internal/agent`）**
  - 显式 `<progress>` 续跑（普通纯文本自然结束）；跨轮自动记忆未修改文件的 `read_file`（纯只读 `run_command` 不清缓存）；周期性工具循环熔断（有真实进展/校验时清零重复读计数）与同文件高频编辑批处理提醒（12 次）。
  - `verify_after_edit`（默认开启，源码白名单驱动）：仅在修改代码/构建文件/网页产物（或删除代码/构建文件）后要求通过真实校验命令（纯 `echo` 不算校验）；删除静态资产或编辑文档不会误触发。
- **会话持久化（`internal/session`）**
  - 按工作区路径哈希隔离保存在 `<workdir>/.gocode/sessions/<hash>/<session-id>.jsonl`，支持 `--resume`、`/resume` 过滤选择器与 `/fork` 分支。
  - 落盘时自动将 `Thinking` 截断在 `4KB` 以内，防止会话文件膨胀。

---

## TUI 快捷键与斜杠命令

| 按键 | 功能 |
|---|---|
| `Enter` | 发送消息 / 确认选择 |
| `Shift+Enter` / `Alt+Enter` / `Ctrl+J` | 输入框换行 |
| `Shift+Tab` | 循环切换权限模式 |
| `Ctrl+T` | 展开 / 折叠思考块 |
| `Ctrl+L` | 清屏重绘：恢复初始布局（顶部欢迎框 + 底部输入栏），保留已输出的全部对话内容 |
| `PgUp` / `PgDn` / 鼠标滚轮 | 在中间对话区上下翻阅历史消息（新输出到来时自动回到底部） |
| `Ctrl+C` | 生成中取消本轮（连按退出）；空闲时清空输入或退出 |
| `Ctrl+D` | 空输入时退出 |
| `↑` / `↓` / `Tab` / `Esc` | 导航历史或斜杠菜单补全 |

**斜杠命令**：`/mode`、`/plan`、`/ask`、`/auto-edit`、`/auto`、`/yolo`、`/session`、`/resume`、`/rename`、`/fork`、`/clear`、`/compact`、`/memory`、`/copy`、`/status`、`/tasks`、`/think`、`/skills`、`/mcp`、`/maxsteps`、`/help`、`/exit`

**审批操作**：`y` 允许 · `a` 本会话同类目标永久允许 · `o` 切换到 `auto` 并允许 · `n` 拒绝 · `f` 拒绝并附修改意见

---

## 配置参考

`gocode.json` 置于当前目录即可作为项目级配置自动加载；未找到时回退到全局 `~/.gocode/gocode.json`（或 `~/.gocode/config.json`），均不存在则使用 `internal/config` 内置默认值（支持 `${ENV_VAR}` 展开）：

```json
{
  "provider": {
    "type": "anthropic",
    "model": "deepseek-flash",
    "base_url": "https://api.deepseek.com/anthropic",
    "api_key_env": "DEEPSEEK_API_KEY",
    "auth_header": "x-api-key",
    "max_tokens": 32768,
    "temperature": 0,
    "timeout_sec": 240,
    "max_retries": 3,
    "retry_base_sec": 2,
    "prompt_cache": false
  },
  "agent": {
    "max_steps": 0,
    "context_token_budget": 256000,
    "keep_recent_messages": 20,
    "prune_ratio": 0.82,
    "fold_ratio": 0.88,
    "compaction_mode": "auto",
    "verify_after_edit": true,
    "critique_rounds": 0
  },
  "tools": {
    "command_timeout_sec": 120,
    "max_output_bytes": 12288
  },
  "security": {
    "mode": "ask"
  },
  "session": {
    "max_age_days": 30
  },
  "mcp_servers": {}
}
```

- **OpenAI 兼容端点**：将 `provider.type` 设为 `"openai"`，如 `"model": "gpt-4o"`、`"base_url": "https://api.openai.com/v1"`、`"auth_header": "bearer"`。
- **提示词缓存（`provider.prompt_cache`）**：Anthropic 兼容端点设为 `true` 可自动打满 4 个 `cache_control: ephemeral` 断点（`system` + `tools` + 最近 2 条 `user` 消息边界）。
- **思考强度（`provider.thinking_effort`）**：DeepSeek 端点可选 `"low"` / `"medium"` / `"high"`（不填则沿用服务端默认强度）。
- **MCP 服务配置示例**：

```json
{
  "mcp_servers": {
    "fs": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "."],
      "env": { "TOKEN": "${MY_TOKEN}" }
    }
  }
}
```

---

## 开发与测试

```bash
go vet ./...
go test -count=1 ./...
make build
make install
```

---

## License

[MIT](LICENSE)
