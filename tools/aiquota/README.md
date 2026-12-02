# aiquota

只读命令行工具：查看 AI 编程订阅的额度用量与重置时间（Claude / Codex 多账号 / Antigravity / Gemini / Cursor / z.ai / 自定义渠道）。

是 [QuotaList](../../../quota-list)（macOS 菜单栏应用）的 CLI 对应物，面向 Agent/脚本场景：同一份配置文件，同一套渠道，输出改成文本表格或 `--json`。全程只读，不写入任何凭据或配置文件，也不访问系统钥匙链。

目标平台：Linux、macOS（纯 Go 零外部依赖，`CGO_ENABLED=0`）。

## 安装

```bash
scripts/install.sh
```

默认装到 `~/.local/bin/aiquota`，用 `BIN_DIR=<path>` 覆盖。

## 用法

```bash
aiquota                          # 文本表格：所有已启用渠道
aiquota --json                   # 结构化输出，供 Agent 解析（短参数 -j）
aiquota --provider claude,codex  # 只查询指定渠道：支持品牌 ID（如 codex 查全部 Codex 账号）或实例 ID（如 codex:work）（短参数 -p）
aiquota --config <path>          # 覆盖配置文件路径（短参数 -c）
aiquota --refresh                # 跳过本地 10 秒节流缓存，强制重查（仍遵守服务端 429 冷却）（短参数 -r）
aiquota --timeout 30s            # 所有渠道并发请求共用的总体超时上限（默认 15s）（短参数 -t）
```

每个长参数都有对应的单字母短参数（`-c` `-j` `-n` `-p` `-r` `-t` `-v`），可以组合使用，如 `aiquota -p codex -j`。运行 `aiquota -h` 查看完整列表。

```
$ aiquota
Claude  Claude Code  (user@example.com)
  5小时   13.0%    ↻ 4小时38分钟（08-02 12:53:45）
  一周    63.0%    ↻ 1天17小时（08-04 01:15:45）

Codex  Plus  (user@example.com)
  5小时    1.0%    ↻ 4小时38分钟（08-02 12:53:45）
  到期 2026-08-10 · 剩 8 天
```

所有时间（含 JSON 里的 `reset_at` / `valid_until` / `fetched_at` / `now`）都换算成本地时区显示，精确到秒；文本表格里每个额度窗口在倒计时后面额外带上重置的绝对时间。

## 配置与渠道说明

**和 QuotaList 共用同一份配置文件**：`~/.config/quota-list/config.json`（可用 `AIQUOTA_CONFIG` 或 `--config` 覆盖）。`aiquota` 只读该文件，从不写入——两边都读同一份配置，改一处即可。

尚未装过 QuotaList、配置文件不存在时，`aiquota` 使用与 QuotaList 相同的出厂默认值（Claude、Codex 默认开启，其余内置渠道默认关闭）。展示顺序与 QuotaList 一致：`Claude → Codex → Antigravity → Gemini → Cursor → z.ai → 自定义渠道`。

- **Claude**（默认开启）：读取 `~/.claude/.credentials.json` 调用 Claude Code OAuth usage API。Web Cookie 模式依赖桌面端钥匙链，CLI 不读取系统钥匙链。
- **Codex**（默认开启，支持多账号）：读取 `codexProfiles[]`；默认账号跟随 `$CODEX_HOME`（未设则 `~/.codex`），额外账号读取各自 `homePath`。优先调用 ChatGPT 用量 API，不可用时回退本地 `sessions/**/*.jsonl`（状态标为 `stale`）。窗口按真实时长动态命名（周套餐不误标为 5 小时）。
- **Antigravity**（默认关闭）：优先直连运行中的桌面端（`Gemini.app` / `Antigravity.app`）或 IDE 本地回环 Connect-RPC（支持 `~/.gemini/<app_data_dir>/daemon/*.json` 与本机进程端口发现），保留各模型池 5 小时/周窗口与仅重置时间明细。实验性 `agy` CLI 回退仅在配置显式开启 `antigravityAllowCLIExecution: true`（且 `antigravitySource != "app"`）时才会执行。
- **Gemini**（默认关闭）：支持 `cli` 来源（默认），严格只读 `~/.gemini/settings.json` 与 `~/.gemini/oauth_creds.json`，过期令牌仅在内存中静默刷新（绝不回写磁盘），保留精确 `modelId · tokenType` 配额维度。`web` 来源依赖桌面端钥匙链 Cookie，CLI 不支持。
- **Cursor**（默认关闭）：支持 `app` 来源（默认），通过系统 `sqlite3` CLI 以严格只读 URI（`mode=ro`）读取本机 `state.vscdb`（macOS `~/Library/Application Support/Cursor/...`，Linux `~/.config/Cursor/...`，可用 `CURSOR_STATE_DB` 覆盖），兼容旧版月额度/请求额度、新版共享周额度、独立 Grok Bot 与额外按量明细（`detail_rows`）。若本机 token 启用了 Safe Storage 加密或配置为 `manual` 钥匙链 Cookie，CLI 不碰钥匙链并给出明确提示。
- **z.ai**（默认关闭）：需启用并填入 `zaiToken`，仅支持中国大陆端点 `open.bigmodel.cn`。
- **自定义渠道**：`customProviders[]`，遵守每条记录的 `enabled` 开关（缺省 `true`），字段与 QuotaList 一致（`url` / `headers` / `windows[]` keypath 映射 / `autoDetect`）。

## 查询节流与限流保护

每个渠道的查询结果和最近一次查询时间缓存在本地（默认 `~/.cache/aiquota/`，可用 `AIQUOTA_CACHE_DIR` 覆盖），同一渠道两次真正的上游请求之间至少间隔 10 秒，多进程并发通过文件锁共享同一节流窗口。

- 若缓存快照中任一窗口已跨过 `reset_at`，会自动失效并重查。
- 一次性网络/5xx 失败不缓存，下次立刻重试；遇到服务端 `429`（含 `Retry-After`）会记录冷却截止时间，即使传 `--refresh` 也会遵守服务端冷却，避免触发风控。

## 输出字段（`--json`）

```jsonc
{
  "ok": true,
  "now": "2026-12-02T20:15:00+08:00",
  "providers": [
    {
      "id": "claude",              // claude | codex | codex:<id> | antigravity | gemini | cursor | zai | custom:<id>
      "brand_id": "claude",        // 品牌标识（多账号 Codex 共享 "codex"）
      "name": "Claude",
      "account": "user@example.com",
      "plan": "Claude Code",
      "state": "ok",               // ok | stale | no_data | error
      "source": "oauth_usage_api",
      "windows": [
        {
          "key": "5h",
          "label": "5小时",
          "used_percent": 13,
          "remaining_percent": 87,
          "reset_in_seconds": 16727,
          "reset_at": "2026-12-03T00:53:47+08:00",
          "duration_seconds": 18000
        }
      ],
      "detail_rows": [             // 可选：非百分比明细（如 Cursor 额外按量金额、Antigravity 仅重置时间）
        { "label": "额外用量", "value": "$3.20 / $10.00" }
      ],
      "valid_until": "2026-12-09T16:22:32+08:00",
      "fetched_at": "2026-12-02T20:15:00+08:00"
    }
  ]
}
```

- `state: stale` 表示数据可用但非最新实时值（例如 Codex API 不可用时回退本地 session 文件），`error` 字段会说明原因。
- `state: no_data` 表示未登录/未配置或当前来源不适用于 CLI（不是故障）；`state: error` 附带 `error` 说明原因。

## 退出码

`0` 表示命令本身成功执行并生成了报告——单个渠道 `stale`/`no_data`/`error` 不影响退出码，需查看 `--json` 中每个 provider 的 `state`。`2` 是参数错误（如 `--provider` 未匹配到任何渠道），`1` 是配置文件读取/解析失败。
