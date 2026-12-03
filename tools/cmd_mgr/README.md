# CmdMgr (Command Manager)

CmdMgr 是一个跨平台 GUI 命令管理工具，允许用户保存、管理并执行常用的 Shell 命令。支持服务型（Long-running）和一次性（One-shot）任务。

## 平台实现

本项目提供两个独立实现，共享相同的 SQLite 数据库 Schema：

| 目录 | 技术栈 | 目标平台 | 分发包体积 |
|---|---|---|---|
| `macos/` | Swift + SwiftUI + SQLite3 C API | macOS 13+ | ~2MB (.app) |
| `windows/` | C# + WPF + Microsoft.Data.Sqlite (.NET 8) | Windows 10+ | ~20MB (self-contained .exe) |

## 功能特性

*   **任务类型**:
    *   **Long-running**: Web 服务、后台进程等。支持启动/停止控制和实时日志查看。
    *   **One-shot**: 脚本、工具命令等。支持查看历史执行记录和输出。
*   **持久化存储**: SQLite 数据库保存命令配置和执行历史。
    *   macOS: `~/Library/Application Support/CmdMgr/cmd_mgr.db`
    *   Windows: `%APPDATA%\CmdMgr\cmd_mgr.db`

## 构建

### macOS (Swift)

```bash
cd macos && bash build.sh
```
产物: `macos/dist/CmdMgr.app`

### Windows (C#/WPF)

需要 .NET 8 SDK。

```bat
cd windows
build.bat
```
产物: `windows\dist\CmdMgr.exe`

### 测试

模型与数据库测试使用 .NET 8 SDK，可独立于 WPF 解决方案运行。在仓库根目录执行：

```bash
dotnet test tools/cmd_mgr/windows/CmdMgr.Tests/CmdMgr.Tests.csproj
```

单独运行纯模型测试时，为同一命令追加 `--filter FullyQualifiedName~CommandModelTests`。
`DatabaseTests` 在 Windows 设置 `APPDATA`，在 Unix 设置 `XDG_CONFIG_HOME`。只有运行时将 `ApplicationData` 解析为本次测试的临时目录时，才会打开数据库。其他情况下会报告跳过。
如果对应变量原先为空字符串，数据库测试也会跳过，因为 .NET 8 的环境变量 API 无法恢复这个值。

## 数据库兼容性

两个实现共享相同的 SQLite 数据库 Schema，数据文件可以在不同实现间互通。
