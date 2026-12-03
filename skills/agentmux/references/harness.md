# Harness 内部差异参考

只在需要理解某个 harness 的具体行为差异时读这里。日常按角色选模板，不需要展开这一层。

## model 与 effort 落到各 harness 上的方式

模板里的 `model:`/`effort:`（以及 `summon`/`run --model --effort`）不是元数据：agentmux 把它们
翻译成目标 harness 自己的 flag，追加在模板 `command` 后面。

| harness | model | effort |
| --- | --- | --- |
| `claude-code`、`claude-code-ndjson` | `--model <值>` | `--effort <值>` |
| `codex-cli`、`codex-cli-execjson` | `--model <值>` | `-c model_reasoning_effort=<值>` |
| `antigravity-cli` | `--model <值>` | `--effort <值>` |
| `cursor-cli` | `--model <值>` | 给注入的模型 ID 加 `[effort=…]` |
| `pi-rpc` | `--model <值>` | `--thinking <值>` |
| `gemini-cli` | `--model <值>` | 不支持，设置即报 `invalid_arguments` |

档位取值由弱到强是 `off`、`minimal`、`low`、`medium`、`high`、`xhigh`、`max`，目标 CLI 词表更窄时向下夹取：

| agentmux | Claude / Antigravity / Cursor | pi | codex |
| --- | --- | --- | --- |
| `off` | `low` | `off` | `none` |
| `minimal` | `low` | `minimal` | `low` |
| `low` / `medium` / `high` / `xhigh` / `max` | 同名 | 同名 | 同名 |

`claude --effort` 没有比 `low` 更弱的档；`codex` 虽然有 `minimal`，但支持它的模型是逐个的，
不支持时直接返回 400，因此统一夹到 `low`。

不注入的三种情况：模板 `command` 里已经写了对应 flag；写了 `$MODEL`/`$EFFORT` 占位符
（按占位符位置展开，`$EFFORT` 展开为 harness 自己的写法）；`pi-rpc` 的 model 形如 `<id>:<thinking>`。

排查时：`inspect` 的 `command` 是实际启动的命令，`effort` 是角色声明的原始档位，两者不一致
即说明发生了夹取；`doctor` 会提前把发生夹取的模板标出来。model 值的合法性由目标 CLI 决定，
写错了通常表现为 harness 启动即失败或 `last_error` 里的 400。

## 结构化 harness

结构化 harness 都通过协议收发消息，无需补发 `Enter`。

| | `claude-code-ndjson` | `codex-cli-execjson`、`antigravity-cli`、`cursor-cli` | `pi-rpc` |
| --- | --- | --- | --- |
| 进程模型 | 1 实例 = 1 长驻进程 = N turns | 1 实例 = N 个短命进程，每 turn 一个 | 1 实例 = 1 长驻进程 = N turns |
| 多轮机制 | 同一进程内连续 turn | CLI 会话 ID 对应 `resume`、`--conversation` 或 `--resume` | 同一进程内连续 turn（JSONL 协议） |
| 实例存活 | 等同于进程存活 | 与进程无关；turn 之间没有进程 | 等同于进程存活 |
| 直接 `prompt`（不带 `--wait-if-busy`）撞上 busy | 入队，当前 turn 结束后作为 follow-up 交付 | 报错 `execjson_instance_busy`，任务指令没有发出 | 入队，当前 run 结束后交付 |
| 完成判定 | `result`、`session_state_changed=idle` 等协议事件 | turn 进程退出，并解析 Codex 的 turn 终局或 Antigravity/Cursor 的 `result` | `agent_settled` 协议事件，重试、compaction 和排队的 follow-up 都会先跑完 |
| `C-c` | 尝试中断进程 | 中断当前 turn 进程（进程直接结束），实例保持可复用 | 协议内 `abort`，保留长驻进程 |
| 成本字段 | `total_cost_usd` | 成本未知，数值字段为 `0` | 见 `usage` |

每轮启动进程的 harness 在两轮之间显示 `idle`，`inspect --json` 的 `process_id` 为空。`run` 和 `prompt --wait-if-busy` 会等当前工作收尾，再发送新任务。

### Antigravity 与 Cursor

- 默认调查模板是 `agy-scout` 和 `cursor-scout`；先用 `template list --json` 确认本机已配置。Cursor 的 `auto`、固定在命令里的模型和显式 `effort=` 保留原设置。需要自动注入 effort 时用模板或 `--model` 指定一个支持该档位的具体模型。
- 模板命令用普通 CLI 前缀。agentmux 设置 stream-json 和按 ID 续接。Antigravity 的 `-p/--print/--prompt` 会消费字符串，需省略；Cursor 的 `-p` 和 `--trust` 由 agentmux 补齐。Cursor 通过 CLI 登录或继承调用进程的认证变量（如 `CURSOR_API_KEY` 或 `CURSOR_AUTH_TOKEN`）。密钥与请求头须放在调用环境或 CLI 的本机登录配置里。
- 执行写入任务前核对角色的 CLI 权限。Cursor 的 print 模式可能只提出修改，授权的写入模板配置 `--force`（也可用 `-f` 或 `--yolo`）并选择允许写入的模式。Antigravity 的 headless 模式可能拒绝需要审查的操作，权限由 CLI 规则配置。`--mode plan` 提供规划指令，实际读写仍取决于权限规则。
- 对两个 harness，先读 `turn_state`、`last_error` 和 `resume_available`。如果会话校验失败或无法续接，创建新实例并补充必要上下文。

## TUI harness（`claude-code`、`codex-cli`、`gemini-cli`）

在 tmux 中运行交互式终端界面，只有需要人工 attach、或环境只提供 TUI 时才用。

- 允许启动耗时；检查升级、确认或权限提示；只有文本已粘贴但未提交时才补发 `Enter`。
- 发送文本后 `agentmux` 会先确认 harness 真的开始工作（默认最多 5 秒，`defaults.status.prompt_ack_ms` 可调），因此 `prompt` 本身可能多花几百毫秒；这是后续 `wait` 和 `inspect` 可信的前提。
- 对新建的 TUI harness，尤其是 Claude Code，优先分开执行 `summon -> capture/inspect -> prompt`，避免启动页或升级提示截获任务指令：

  ```bash
  agentmux summon --template claude-code-tui --name wiki审核-A --cwd /path/to/repo --json
  agentmux capture wiki审核-A --history 10
  agentmux prompt wiki审核-A --text "请阅读 /absolute/path/to/task.md 并按其中的范围和完成标准执行" --json
  ```

- 如果 TUI 输出显示 `A new version is available ... [Y/n]` 一类直接阻塞，先处理提示，再发送真实任务。
- 对较长的 TUI 指令，写入文件后让外部 Agent 读取。短到中等的多行文本可用 `prompt --stdin`。结构化 harness 更适合较大载荷，但非常长的任务仍应引用文件。

## 结构化 capture 的协议字段

`capture --json`（配合 `--trace`/`--raw`/`--history`/`--since`/`--new` 之一）额外返回：

人类需要查看完整 headless 对话时使用 `agentmux logs <名称>`；需要持续观察时加
`--follow`。它也能读取保留的 structured tombstone；活动实例的机器读取仍使用 `capture --json`。

- `claude-code-ndjson`：`messages`、`usage`、`claude_session_id`、`turns`、`last_error`。
- `codex-cli-execjson`：`messages`、`usage`、`thread_id`、`turns`、`turn_state`、`last_error`。
- `pi-rpc`：`messages`、`usage`、`pi_session_id`、`turns`、`last_error`。
- `antigravity-cli`、`cursor-cli`：`session_id`、`resume_available`、`turn_state`、`last_error`、`usage_known`；工具进度见 `progress` 与 `execution`。Antigravity 还支持 `structured_output`。Cursor 在 CLI 报告用量时提供 token 计数；检查 `usage_complete`，避免把部分调用的计数当作整轮或会话总数。

对于每轮启动进程的 harness，`wait` 表示已等到结束。用 `wait --collect --json` 或 `capture --json` 读取 `turn_state` 与 `last_error`。失败轮次也可能带回部分内容和工具证据。

精简 JSON 中的 `execution` 汇总所选范围内能观察到的模型轮次、工具调用、命令、目标路径和拒绝动作。无需读取逐事件 trace 就能查看这些证据。需要核实编辑结果时直接检查文件。

增量读取时省略 `--history` 或使用 `--history 0`。首次 `capture --new` 从当前实例会话的记录开头读取。新游标绑定实例会话，同名实例重建后从新会话重新读取。并发发送新 turn 使旧等待或收集返回 `instance_changed` 时，先用 `inspect` 确认当前实例，再决定是否收集或重试任务。
