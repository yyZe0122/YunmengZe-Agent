# 安装与启动

从 [Releases](https://github.com/yyZe0122/StarsCode/releases) 下载对应平台的包，核对同版本 `checksums.txt`，解压并把程序目录加入 `PATH`。入口只有 `starscode`（Windows 为 `starscode.exe`）。

| 平台 | 架构 | 包名（VERSION 不含 v） |
| --- | --- | --- |
| Linux / macOS | amd64、arm64 | `starscode_VERSION_linux_ARCH.tar.gz` / `starscode_VERSION_darwin_ARCH.tar.gz` |
| Windows | amd64、arm64 | `starscode_VERSION_windows_ARCH.zip` |

包内附带 README、许可证、配置示例、schema 和安装脚本。发布包应配合对应标签的文档使用；本 Wiki 跟随当前分支代码。[发布配置](../../.goreleaser.yaml)

## 包管理器

Windows 安装 [Scoop](https://scoop.sh) 后添加本项目的 bucket：

```powershell
scoop bucket add starscode https://github.com/yyZe0122/scoop-bucket
scoop install starscode/starscode
starscode version
```

后续更新执行 `scoop update`，再执行 `scoop update starscode`；卸载程序执行 `scoop uninstall starscode`。

macOS 安装 [Homebrew](https://brew.sh) 后执行：

```sh
brew install --cask yyZe0122/tap/starscode
starscode version
```

后续更新执行 `brew update`，再执行 `brew upgrade --cask yyZe0122/tap/starscode`；卸载程序执行 `brew uninstall --cask yyZe0122/tap/starscode`。Linux 可使用下方用户安装器或直接下载发布包。

两个包管理器均安装发布的 `starscode`，无需本地 Go。运行配置目录由 `STARSCODE_HOME` 指定，默认为 `~/.starscode`。持久 Core 将会话树写入配置目录下的 `platform/v2/trees/`。[Scoop 清单](https://github.com/yyZe0122/scoop-bucket/blob/main/starscode.json) · [Homebrew 清单](https://github.com/yyZe0122/homebrew-tap/blob/main/Casks/starscode.rb) · [会话存储](database.md)

## 从源码构建

需要 Go 1.26+，构建使用 `CGO_ENABLED=0`。在仓库根目录执行：

| 操作 | Linux / macOS（需要 make） | Windows PowerShell |
| --- | --- | --- |
| 构建 | `make build` | `./scripts/dev.ps1 -Action build` |
| 运行 | `./bin/starscode` | `./bin/starscode.exe` |
| 构建并安装 | `make install` | `./scripts/dev.ps1 -Action install` |
| 卸载程序 | `make uninstall` | `./scripts/dev.ps1 -Action uninstall` |

源码安装只提示 PATH。Unix 默认安装到 `~/.local/bin`，支持 `PREFIX` / `BINDIR`。Windows 支持 `-InstallDir` / `STARSCODE_INSTALL_DIR`，默认目录见下表。卸载保留配置目录及其中的会话数据。

源码：[Makefile](../../Makefile)、[dev.ps1](../../scripts/dev.ps1)。

## 下载发布包的安装器

无需克隆仓库即可安装发布包。

Linux / macOS：

```sh
curl -fsSL https://raw.githubusercontent.com/yyZe0122/StarsCode/main/packaging/scripts/install-user.sh | sh
```

Windows PowerShell：

```powershell
irm https://raw.githubusercontent.com/yyZe0122/StarsCode/main/packaging/scripts/install.ps1 | iex
```

若已克隆仓库，也可在仓库根目录运行 `sh packaging/scripts/install-user.sh` 或 `./packaging/scripts/install.ps1`。安装器下载并校验 SHA-256，创建缺失的配置和 env，保留已有文件。再次运行会安装当前选定版本，可用于更新。

| 设置 | Unix | Windows |
| --- | --- | --- |
| 安装目录 | `STARSCODE_INSTALL_DIR`；默认 `~/.local/bin` | `-InstallDir` / `STARSCODE_INSTALL_DIR`；默认 `%LOCALAPPDATA%\Programs\StarsCode\bin`，无 LOCALAPPDATA 时为 `%USERPROFILE%\StarsCode\bin` |
| 版本 | `STARSCODE_VERSION` | `-Version` / `STARSCODE_VERSION` |
| 下载仓库 | `STARSCODE_REPOSITORY` | `-Repository` / `STARSCODE_REPOSITORY` |
| 配置目录 | `STARSCODE_CONFIG_DIR` → `STARSCODE_HOME` → `~/.starscode` | `-ConfigDir` / `STARSCODE_CONFIG_DIR` → `STARSCODE_HOME` → `%USERPROFILE%\.starscode` |

下载仓库默认 `yyZe0122/StarsCode`。版本默认 `latest`，找不到正式版标签时查询发布列表。Unix 安装器更新 shell rc 中的 PATH。Windows 安装器更新用户 PATH，设置 `STARSCODE_NO_PATH_UPDATE=1` 可跳过该步骤。修改后重新打开终端。

需要固定版本时，在运行安装器前将下例的 `vX.Y.Z` 换成已发布的 StarsCode 标签。Unix 用 `export STARSCODE_VERSION=vX.Y.Z`，PowerShell 用 `$env:STARSCODE_VERSION = 'vX.Y.Z'`。恢复默认时，分别执行 `unset STARSCODE_VERSION` 或 `Remove-Item Env:STARSCODE_VERSION`。

`STARSCODE_CONFIG_DIR` / `-ConfigDir` 只用于安装器。使用自定义配置目录时，将运行环境的 `STARSCODE_HOME` 也设为同一路径。

源码：[Unix 安装器](../../packaging/scripts/install-user.sh)、[Windows 安装器](../../packaging/scripts/install.ps1)、[Unix 卸载器](../../packaging/scripts/uninstall.sh)（只删除程序，支持 `STARSCODE_INSTALL_DIR`）。

## 从旧版迁移

StarsCode 默认使用 `~/.starscode`，可用 `STARSCODE_HOME` 指定配置目录。项目规则和技能从 `<workspace>/.starscode/` 加载。旧版 `YunmengZe-Agent`（`ymz`）的 `~/.yunmengze` 仅在显式指定时使用。

升级前，先退出所有使用旧配置目录或目标目录的客户端，等待活动轮结束和持久 Core 空闲退出，再备份整个旧配置目录，包括已有的 `platform/v2/` 数据和历史数据。Core TUI 与轮次 CLI 查询和续接当前工作区的 v2 根树。[会话备份](database.md#备份)

- **沿用旧目录**。安装和运行前将 `STARSCODE_HOME` 指向旧配置目录。Linux / macOS 用 `export STARSCODE_HOME="$HOME/.yunmengze"`，Windows PowerShell 用 `$env:STARSCODE_HOME = Join-Path $env:USERPROFILE '.yunmengze'`。
- **迁移到默认目录**。将整个旧配置目录迁到 `~/.starscode`。如果安装器或新版已创建该目录，先备份并移开现有目标目录。

`{file:...}` 的相对路径以生效的配置目录为基准。迁移后检查这些引用能否找到文件，并将指向已搬迁文件的绝对路径更新为新路径。把项目中的旧 `.yunmengze/` 迁到 `<workspace>/.starscode/`，继续加载项目规则和技能。

续接按树记录的工作区身份匹配。工作区搬迁或在原址重建后，Core 将新目录识别为不同的工作区。[工作区匹配](database.md#最近树查询)

旧 `core.db` 可用对应旧版程序读取。若生效的 `agent.local.json` 或 `agent.json` 仍含旧版 `chat.vision`、`models.vision` 或 `provider.<id>.models.<key>.supportsImages`，升级前先删除这些字段。更新后运行 `starscode config validate` 检查配置，并按报错处理其他已移除的字段或角色。见[配置示例](../../configs/agent.json.example)。

## 首次启动

1. 用 `starscode config validate` 在 `STARSCODE_HOME`（默认 `~/.starscode`）创建缺失的 `agent.json`、`env` 和运行规则模板。
2. 在生成的 `env` 中填写默认模型 `deepseek1/deepseek-chat` 需要的 `DEEPSEEK1_API_KEY`，或按配置说明更换 provider。模板生成后，配置检查会报告缺少的密钥。[配置说明](configuration.md)
3. 再次执行 `starscode config validate`，通过本地检查后在工作目录运行 `starscode`、`starscode --mode plan` 或 `starscode tui --mode plan`，三种方式均进入 Core TUI。stdin 和 stdout 都须连接到终端。脚本使用 `starscode run "任务"`。

持久 TUI 和轮次 CLI 连接同一 `STARSCODE_HOME` 对应的 Core，首次启动 Core 时只读检查已有配置。缺少配置时会提示执行 `starscode config validate`。`--config-dir` 是内部 `core serve` 的专用参数。[配置加载](configuration.md#加载与密钥)

已有 `agent.local.json` 或 `agent.json` 时，可用 `starscode tui --ephemeral` 或 `starscode run --ephemeral "任务"` 启动仅保留内存会话的 Native Core。临时模式读取现有配置，跳过运行数据和日志写入。退出时释放内存会话，且无接管提示。临时 TUI 启用 Native `ask_user`，临时 CLI 默认关闭。[命令用法](usage.md)

技能、子任务、网页和 MCP 默认开启，关闭对应开关会保留已有会话。Core 在首次需要解析轮次选择的操作（包括发起轮次或交接预览）时加载并缓存快照，同时检查主模型及已启用功能所需的凭证。修改已加载的配置或密钥后需让 Core 退出并重新启动。MCP stdio 在启用并调用时需要对应服务程序。[配置说明](configuration.md)

[CLI 入口](../../cmd/starscode/main.go) · [Core TUI 装配](../../cmd/starscode/tui.go) · [配置初始化](../../internal/providerconfig/ensure.go)
