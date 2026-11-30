# 安装与启动

从 [Releases](https://github.com/yyZe0122/YunmengZe-Agent/releases) 下载对应平台的包，核对同版本 `checksums.txt`，解压并把程序目录加入 `PATH`。入口只有 `ymz`（Windows 为 `ymz.exe`）。

| 平台 | 架构 | 包名（VERSION 不含 v） |
| --- | --- | --- |
| Linux / macOS | amd64、arm64 | `ymz_VERSION_linux_ARCH.tar.gz` / `ymz_VERSION_darwin_ARCH.tar.gz` |
| Windows | amd64、arm64 | `ymz_VERSION_windows_ARCH.zip` |

包内附带 README、许可证、配置示例、schema 和安装脚本。发布包应配合对应标签的文档使用；本 Wiki 跟随当前分支代码。[发布配置](../../.goreleaser.yaml)

## 包管理器

Windows 安装 [Scoop](https://scoop.sh) 后添加本项目的 bucket：

```powershell
scoop bucket add ymz https://github.com/yyZe0122/scoop-bucket
scoop install ymz/ymz
ymz version
```

后续更新执行 `scoop update`，再执行 `scoop update ymz`；卸载程序执行 `scoop uninstall ymz`。

macOS 安装 [Homebrew](https://brew.sh) 后执行：

```sh
brew install --cask yyZe0122/tap/ymz
ymz version
```

后续更新执行 `brew update`，再执行 `brew upgrade --cask yyZe0122/tap/ymz`；卸载程序执行 `brew uninstall --cask yyZe0122/tap/ymz`。Linux 可使用下方用户安装器或直接下载发布包。

两个包管理器均安装发布的 `ymz`，不需要本地 Go；配置目录为 `$YMZ_HOME` 或 `~/.yunmengze`，会话保存在其 `sessions/` 子目录。清单：[Scoop](https://github.com/yyZe0122/scoop-bucket/blob/main/ymz.json)、[Homebrew](https://github.com/yyZe0122/homebrew-tap/blob/main/Casks/ymz.rb)。

## 从源码构建

需要 Go 1.26+，构建使用 `CGO_ENABLED=0`。在仓库根目录执行：

| 操作 | Linux / macOS（需要 make） | Windows PowerShell |
| --- | --- | --- |
| 构建 | `make build` | `./scripts/dev.ps1 -Action build` |
| 运行 | `./bin/ymz` | `./bin/ymz.exe` |
| 构建并安装 | `make install` | `./scripts/dev.ps1 -Action install` |
| 卸载程序 | `make uninstall` | `./scripts/dev.ps1 -Action uninstall` |

源码安装只提示 PATH。Unix 默认安装到 `~/.local/bin`，支持 `PREFIX` / `BINDIR`；Windows 支持 `-InstallDir` / `YMZ_INSTALL_DIR`，默认目录见下表。卸载保留配置和 `sessions/`。

源码：[Makefile](../../Makefile)、[dev.ps1](../../scripts/dev.ps1)。

## 下载发布包的安装器

无需克隆仓库即可安装最新正式版。

Linux / macOS：

```sh
curl -fsSL https://raw.githubusercontent.com/yyZe0122/YunmengZe-Agent/main/packaging/scripts/install-user.sh | sh
```

Windows PowerShell：

```powershell
irm https://raw.githubusercontent.com/yyZe0122/YunmengZe-Agent/main/packaging/scripts/install.ps1 | iex
```

若已克隆仓库，也可在仓库根目录运行 `sh packaging/scripts/install-user.sh` 或 `./packaging/scripts/install.ps1`。安装器下载并校验 SHA-256，创建缺失的配置和 env，保留已有文件。再次运行会安装当前选定版本，可用于更新。

新版将新会话保存到 `sessions/`。升级前请备份整个配置目录。旧 `core.db` 可用对应旧版程序读取。

升级前，从生效的 `agent.local.json` 或 `agent.json` 中删除旧版 `chat.vision`、`models.vision` 和 `provider.<id>.models.<key>.supportsImages`。更新后运行 `ymz config validate` 检查配置，并按报错处理其他已移除的字段或角色。见[配置示例](../../configs/agent.json.example)。

| 设置 | Unix | Windows |
| --- | --- | --- |
| 安装目录 | `YMZ_INSTALL_DIR`；默认 `~/.local/bin` | `-InstallDir` / `YMZ_INSTALL_DIR`；默认 `%LOCALAPPDATA%\Programs\YunmengZe\bin`，无 LOCALAPPDATA 时为 `%USERPROFILE%\YunmengZe\bin` |
| 版本 | `YMZ_VERSION` | `-Version` / `YMZ_VERSION` |
| 下载仓库 | `YMZ_REPOSITORY` | `-Repository` / `YMZ_REPOSITORY` |
| 配置目录 | `YMZ_CONFIG_DIR` → `YMZ_HOME` → `~/.yunmengze` | `-ConfigDir` / `YMZ_CONFIG_DIR` → `YMZ_HOME` → `%USERPROFILE%\.yunmengze` |

版本默认 `latest`，无正式版时回退到发布列表。Unix 安装器更新 shell rc 的 PATH；Windows 更新用户 PATH，可用 `YMZ_NO_PATH_UPDATE=1` 禁用。修改后重新打开终端。

需要指定版本时，在运行安装器前设置 `YMZ_VERSION`，例如 Unix 的 `export YMZ_VERSION=v1.0.1` 或 PowerShell 的 `$env:YMZ_VERSION = 'v1.0.1'`。不再固定版本时，分别执行 `unset YMZ_VERSION` 或 `Remove-Item Env:YMZ_VERSION`。

`YMZ_CONFIG_DIR` / `-ConfigDir` 只用于安装器；程序运行时只识别 `YMZ_HOME`，自定义配置目录时应同时设置它。

源码：[Unix 安装器](../../packaging/scripts/install-user.sh)、[Windows 安装器](../../packaging/scripts/install.ps1)、[Unix 卸载器](../../packaging/scripts/uninstall.sh)（只删除程序，支持 `YMZ_INSTALL_DIR`）。

## 首次启动

1. 在交互式终端的工作目录运行 `ymz`。没有交互式终端时，用 `ymz config validate` 初始化。程序会在 `$YMZ_HOME` 或 `~/.yunmengze` 创建缺失的 `agent.json`、`env`、`AGENTS.md`。
2. 默认模型为 `deepseek1/deepseek-chat`。在生成的 env 中填写 `DEEPSEEK1_API_KEY`，或按[配置说明](configuration.md)更换 provider。缺少密钥时首次启动会报错，模板已生成。
3. 执行 `ymz config validate` 检查本地配置与已启用功能的依赖，再运行 `ymz --mode plan`。配置检查只在本地进行。脚本使用 `ymz run "任务"`，TUI 要求 stdin 和 stdout 都连接到终端。

已有配置时，可用 `ymz tui --ephemeral` 或 `ymz run --ephemeral "任务"` 将会话保留在内存中，适用于只读配置目录。此模式要求已有 `agent.local.json` 或 `agent.json`，跳过模板和日志写入。见[命令用法](usage.md)。

技能、子任务、网页和 MCP 默认开启，关闭对应开关会保留已有会话。启动时检查主模型及已启用功能所需的凭证。修改配置或密钥后需重启。MCP stdio 在启用并调用时需要对应服务程序。见[配置说明](configuration.md)。

源码：[CLI](../../cmd/ymz/main.go)、[配置初始化](../../internal/providerconfig/ensure.go)。
