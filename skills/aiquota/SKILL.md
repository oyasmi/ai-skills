---
name: aiquota
description: 通过 `aiquota` CLI 查看 AI 编程订阅的额度用量与重置时间（Claude / Codex 多账号 / Antigravity / Gemini / Cursor / z.ai / 自定义渠道），只读、支持 --json。用户询问「额度还剩多少」「什么时候刷新」「5小时/一周用了多少」，或需要在决策前判断额度是否够用时使用。
---

# aiquota

只读查额度，一条命令：

```bash
aiquota --json
```

## 速查

```bash
aiquota                          # 文本表格，人看
aiquota --json                   # 结构化输出，Agent 解析用这个（短参数 -j）
aiquota --provider claude        # 按品牌或实例 ID 筛选，逗号分隔（短参数 -p）；如 -p codex 查全部 Codex 账号，-p codex:work 只查单个
aiquota --config <path>          # 覆盖配置文件路径（一般不需要，短参数 -c）
aiquota --refresh                # 跳过 10 秒节流缓存，强制重查（仍遵守服务端 429 冷却，短参数 -r）
```

长参数都有对应短参数（`-c` `-j` `-n` `-p` `-r` `-t` `-v`），可组合，如 `aiquota -p claude,codex -j`。

不需要参数、不需要登录步骤——渠道是否可查完全由配置文件决定（见下）。

## 安装依赖

命令不存在时看[安装参考](references/install.md)：从 GitHub Release 下载对应平台（`darwin_arm64`/`linux_amd64`）的二进制，或从本仓库源码构建。命令存在但某个渠道读不到数据，先看返回里该渠道的 `state`/`error` 字段和下面的「配置」一节，不要怀疑 `aiquota` 本身有 bug。

## 读 `--json` 输出

```jsonc
{
  "providers": [
    {
      "id": "claude",              // claude | codex | codex:<id> | antigravity | gemini | cursor | zai | custom:<id>
      "brand_id": "claude",        // 品牌标识（多账号 Codex 均为 "codex"）
      "name": "Claude",
      "account": "user@example.com",
      "plan": "Claude Code",
      "state": "ok",               // ok | stale | no_data | error
      "windows": [
        {
          "label": "5小时",
          "used_percent": 13,
          "remaining_percent": 87,
          "reset_at": "2026-12-03T00:53:47+08:00",
          "reset_in_seconds": 16727,
          "duration_seconds": 18000
        }
      ],
      "detail_rows": [             // 非百分比明细，如 Cursor 额外按量费用、Antigravity 仅重置时间
        { "label": "额外用量", "value": "$3.20 / $10.00" }
      ],
      "valid_until": "2026-12-09T16:22:32+08:00",  // 订阅到期时间，若有
      "fetched_at": "2026-12-02T20:15:00+08:00"
    }
  ]
}
```

- 一个 provider 可能有多个 `windows`（如 Claude 的 5 小时 + 一周窗口、Gemini 的各模型配额、Antigravity 的多模型池、Cursor 的套餐/模型/Grok Bot 窗口）；判断"够不够用"时看关心的那个窗口的 `remaining_percent`，别只看第一个。
- `detail_rows` 是非百分比信息（例如 Cursor 的额外按量消费 `$3.20 / $10.00` 或无固定上限说明），不要把它们当百分比窗口解释。
- 所有时间字段都是本地时区（带 `+08:00` 这类偏移，不是 UTC 的 `Z`），直接按字面值理解就是本地时间，不用再换算。
- `fetched_at` 是数据实际取回的时间，不是本次调用时刻——同一渠道 10 秒内的重复调用会复用缓存（除非已跨过 `reset_at`）；遇 `429` 时会遵守服务端 `Retry-After` 冷却，即使加 `--refresh` 也不会提前重击上游。
- `state: stale` = 数值可用但非实时（如 Codex API 失败回退本地 session 文件），转述给用户时应顺带提醒 `error` 里的说明。
- `state: no_data` = 未登录/未配置，或该渠道选了仅桌面端钥匙链支持的来源（如 Web Cookie），不是故障，不用重试。
- `state: error` 附带的说明文字已经是给人看的中文，直接引用即可，不用二次解释。
- 拿不到某个渠道的数据不代表命令失败——`aiquota` 退出码只反映命令本身有没有跑起来，渠道级别的状态要看每条 `state`。

## 配置

渠道开关（Claude / Codex 多账号 `codexProfiles` / Antigravity / Gemini / Cursor / z.ai / 自定义渠道）全部来自配置文件，`aiquota` 只读不写，也不访问系统钥匙链：

```
~/.config/quota-list/config.json
```

这份配置和桌面应用 QuotaList 共用——用户已经在 QuotaList 里配置过的渠道，`aiquota` 直接可用，不用重复配置；如果用户还没装过 QuotaList，Claude/Codex 默认开启并走各自 CLI 的本地登录信息即可。注意：

- **Antigravity** 默认只探测本机运行中的桌面端/IDE 服务，不会自动启动 `agy` CLI（仅当用户配置显式开启 `antigravityAllowCLIExecution: true` 时才执行）。
- **Cursor** 本机登录态依赖系统已安装 `sqlite3` CLI 以只读模式读取 `state.vscdb`；若启用了 Safe Storage 加密或设为手动钥匙链 Cookie，CLI 不碰钥匙链，会直接提示原因。
- **不要**编写代码或建议用户手动改这份配置文件去"新增渠道"，除非用户明确要求配置自定义渠道（此时可编辑 `customProviders[]`，字段和 QuotaList 一致，支持 `enabled` 开关）。
