# 运维、配置与部署

本文记录离线素材准备、镜像内容、挂载、GPU、GitHub CLI、DSH profile、Magpie 配置、更新与镜像发布。环境变量速查见 [README](../README.md)；Web 模式目录、口令和恢复见 [Web 安全、状态与恢复](web-security.md)。

## 安装前置条件

- x86_64 Linux 主机
- Docker + Docker Compose v2/v5
- NVIDIA 驱动 + `nvidia-container-toolkit`（`docker run --gpus all ... nvidia-smi` 能跑通）
- 宿主机上的工作区目录（默认 `$HOME/workspace`，可用 `WORKSPACE_DIR` 指定）
- 宿主机上已有 `~/.claude`、`~/.codex`、`~/.dsh`（镜像运行时会挂载进去）
- 首次执行 `prepare.sh` 需要外网，以及宿主机的 `git`、`node`/`npm`
  （`prepare.sh` 用 npm 下载 CLI、用 pnpm 构建 DSH bundle）
- 之后构建可完全断网

## 离线素材与经典模式启动

### 1. 宿主上下载离线素材（只做一次，联网）

```bash
./scripts/prepare.sh          # 已有且版本匹配的素材会跳过；--force 强制重新下载
```

下载内容：

| 内容 | 位置 | 说明 |
| --- | --- | --- |
| Ubuntu `.deb` | `offline/debs/` | 在临时 `ubuntu:24.04` 容器里按基础镜像解析依赖，走 USTC 镜像 |
| Node.js 24.24.0 | `offline/node/node-v24.24.0-linux-x64.tar.xz` | DSH 要求 Node >= 24.9；版本、架构和 SHA-256 锁定在 `scripts/versions.env`，缓存命中只做本地校验；旧版放在 `offline/` 根目录的已验证 tarball 会在下次 `prepare.sh` 时移入 `offline/node/` |
| claude / codex / dsh / pnpm | `offline/npm-global/` | `npm install -g --prefix`，含原生二进制；Claude Code 固定 `CLAUDE_CODE_VERSION=2.1.358`，dsh 固定 `DSH_VERSION=0.3.0-rc.5`（registry 的 `latest` 为预发布版，裸包会 ETARGET） |
| Multica CLI | `offline/bin/multica` | GitHub Release `linux-amd64`；默认固定 0.17.1（版本锁定在 `scripts/versions.env`），显式设置 `MULTICA_VERSION=<版本>` 可覆盖；暂存二进制仅在报出的版本与本次请求一致时复用；仅当本机无法执行暂存二进制（没有执行位，或探测退出码为 126/127）时才比较同目录 `multica.version` 版本戳（首行版本、次行二进制 SHA-256），版本或摘要不一致时重新下载。能执行但读不出版本不会回退到版本戳；下载解压后会先在当前宿主机探测新二进制，探测退出码 126/127 是否视为错误由 `MULTICA_EXEC_CHECK` 控制：默认 `auto` 仅在 Linux x86_64 上要求可执行（失败即报错并保留原有二进制和版本戳），`require` 在任何宿主机都要求可执行，`skip` 只告警并接受；取值区分大小写，只接受小写的 `auto`、`require`、`skip`，其他值（包括大写）会直接报错退出，不会下载或接受二进制；`--force` 不绕过该检查，报错会列出常见原因（noexec 挂载、缺少动态加载器或 glibc 过旧、受限沙箱）。允许接受不可执行的下载时告警并写入请求版本及二进制 SHA-256；非 126/127 的探测失败，或能执行但版本不一致、读不出版本时同样报错并保留原有二进制和版本戳。安装成功后写入两行版本戳；经版本戳复用时日志会注明本机未执行该二进制 |
| GitHub CLI | `offline/gh/gh_*.deb` | 官方 release Debian 包，构建时由 apt 本地安装；默认 2.107.0 的版本、架构和 SHA-256 锁定在 `scripts/versions.env`。自定义 `GH_VERSION` 需提供可信的 `GH_SHA256`，或首次联网取得官方校验清单并在验证成功后按版本和架构原子保存摘要 |
| DSH runtime bundle | `offline/dsh-bundle/dsh-runtime.tgz` | 从 `multica-ai/dsh-multica-runtime` 源码在宿主机 `pnpm build && pnpm pack` |
| Go 工具链 1.27.5 | `offline/go/go1.27.5.linux-amd64.tar.gz` | 官方 linux-amd64 tarball，版本、架构与 SHA-256 锁定在 `scripts/versions.env`（复用缓存也校验） |
| 构建版本输入 | `offline/build-inputs/go.env`、`offline/build-inputs/node.env` | 由 `scripts/prepare.sh` 从 `scripts/versions.env` 生成，只包含对应工具的版本、架构和本次精确 tarball 文件名；Dockerfile 分阶段 COPY 并通过 BuildKit 只读 bind mount 读取 `offline/go/`、`offline/node/`，升级其他工具版本不会触发对应阶段缓存失效 |
| Go vendor | `offline/vendor/` | 在临时 `ubuntu:24.04` 容器里按 go.mod/go.sum 执行 `go mod download && go mod verify && go mod vendor`；缓存键由 Go 版本、`go.mod`/`go.sum` 与 `cmd/`、`internal/` 下所有 `.go` 文件（含 `_test.go`）的静态 import 路径集合决定，函数体或测试内容变化不重建，依赖或 import 变化自动重建 |

Go、Node 与默认 gh 的版本、架构和 SHA-256 统一锁定在 `scripts/versions.env`，由
`scripts/prepare.sh`、`start.sh` 和 `tests/verify-image.sh` 共用；`Dockerfile` 通过
`scripts/prepare.sh` 生成的 `offline/build-inputs/go.env` 与 `offline/build-inputs/node.env`
精确引用本次准备的 tarball，并用 BuildKit 只读 bind mount 在安装/解包的 `RUN` 中直接读取
本地安装包，避免大文件残留到镜像层；Go 编译使用本地 BuildKit cache mount
（`GOCACHE=/tmp/go-cache`）。不能用环境变量覆盖版本（否则生成的 tarball 文件名会与实际
下载文件不一致）。`prepare.sh` 验证新工具链后会清理 `offline/go/`、`offline/node/` 中
旧版本的 tarball。
Multica CLI 的默认版本同样锁定在 `scripts/versions.env`（当前 0.17.1，与
`internal/web/multica_types.go` 的 `VerifiedMulticaCLIVersions` 和 `tests/verify-image.sh`
的已验证清单保持一致），但可在执行 `prepare.sh` 时显式设置 `MULTICA_VERSION=<版本>` 覆盖。
升级工具链时修改该文件后执行 `./scripts/prepare.sh --force`。

`prepare.sh` 的所有下载和替换都先落在 `offline/` 下的独占暂存目录，并拒绝符号链接形式的
缓存根、缓存文件/目录以及仓库父路径中的符号链接；仅豁免 macOS 上直接位于根目录的 `/var`、
`/tmp` 平台链接（其它根级或用户目录符号链接都拒绝）。若仓库路径或当前目录经过符号链接，先在真实
仓库目录执行 `cd -P .` 后重跑 `./scripts/prepare.sh`；
下载后的新二进制若无法执行（探测退出码 126/127），由 `MULTICA_EXEC_CHECK=auto|require|skip` 决定是否报错：`auto`（默认）只在 Linux x86_64 上要求可执行，`require` 在所有宿主机都要求可执行，`skip` 只告警并接受；取值区分大小写，只接受小写值，其他值（包括大写）会直接报错退出脚本，不会继续下载或接受二进制；`--force` 不绕过该检查，报错时保留原有二进制和版本戳。
缓存命中只做本地校验，不访问网络（暂存的 Multica CLI 版本与本次请求不一致、能执行但读不出版本，或无法执行且没有版本与二进制 SHA-256 匹配的 `offline/bin/multica.version` 版本戳时会重新下载；
自定义 `GH_VERSION` 且本地还没有可信摘要时才会联网读取官方校验清单）。curl 设置了连接超时和低速中断；npm 使用内置重试参数
安装到独立前缀，要求戳是普通文件（不跟随符号链接读取），同时保留 npm 自身生成的 `bin/*`
相对符号链接，确认 `claude`、`codex`、`dsh`、`pnpm` 都在后再连同戳替换；apt 在容器内
配置 `Acquire::Retries` 与 `APT::Update::Error-Mode "any"`，每次下载尝试都从清空后的新目录
开始；容器在每条退出路径上清理 `/debs/partial` 与 apt 的 `/debs/lock`，把 `/debs` 下其余条目
的属主恢复为挂载目录属主并校验。宿主机在容器成功后复核暂存目录没有 `partial`/`lock` 残留，
分别拒绝遍历失败和属主不是当前用户的条目，并核对包集完整后连同戳替换；每次刷新成功后的
`offline/debs` 包目录里没有 `lock` 和 `partial`，任一校验失败（包括遍历失败）都保留旧包目录和戳。每个缓存各自生成或交换失败时保留
旧的 npm 前缀、`.deb` 目录和戳；每次目录交换
只保证该次交换失败时清理失败目标并回移、校验旧目录，回移失败则把备份保留在 `offline/` 并输出路径，
成功完成的交换会删除自己的备份（因此后续步骤失败不会回滚已完成的交换）。gh 的旧 `.deb` 和旧摘要备份同样
放在 `offline/` 而不是会被自动清理的暂存目录，只有回移校验成功或新包安装成功后才删除；需要
人工恢复时日志会保留并报告备份路径。

### 2. 配置 token

在 <https://multica.ai/settings?tab=tokens> 创建 Personal Access Token，然后：

```bash
cp .env.example .env
# 编辑 .env，填 MULTICA_TOKEN=mul_xxx
```

也可以不填，首次启动时在终端里粘贴（`multica login --token` 会提示输入）。

### 3. 构建并启动

```bash
./start.sh
```

`start.sh` 会依次执行：

1. `docker compose build`（离线构建）
2. `docker compose run --rm runtime login` —— 首次登录 + 选择 workspace
3. `docker compose up -d`
4. `docker compose logs -f`

已经登录过时第 2 步会直接跳过。

也可以手动分步执行：

```bash
docker compose build
docker compose run --rm runtime login     # 首次
docker compose up -d
docker compose logs -f
```

## 首次启动做了什么

`scripts/entrypoint.sh` 的 `login` 流程（由 `start.sh` 在首次启动时调用）：

1. 检查 profile 配置里是否已有 token；
2. 没有时依次尝试 `MULTICA_TOKEN` → `/run/secrets/multica_pat` → 交互粘贴；
3. `multica workspace switch`：设置了 `MULTICA_WORKSPACE` 就用它，否则只有
   一个 workspace 时自动选择，多个时交互/提示。

`daemon`（默认）流程：

1. 用同一套 token 来源检查登录状态，**不会**在 `up -d` 里弹交互（否则会卡住）；
2. 已登录则直接前台启动
   `multica daemon start --foreground --no-auto-update`；
3. 未登录则打印提示并以 0 退出，避免 `restart` 策略死循环——先跑
   `docker compose run --rm runtime login` 再 `up -d`。

Multica 文档建议容器里用非 root 用户运行，镜像使用基础镜像自带的
`ubuntu` 用户（UID/GID 1000，多数 Linux 发行版上首个用户即为此值，
`/workspace` 通常可直接写入）。

## GPU

`docker-compose.yml` 使用 `gpus: all`，并设置 `NVIDIA_VISIBLE_DEVICES=all`、
`NVIDIA_DRIVER_CAPABILITIES=compute,utility`。镜像里没有装 CUDA toolkit，
GPU 驱动库由 NVIDIA Container Toolkit 在运行时注入。

验证：

```bash
docker compose exec runtime nvidia-smi
```

## 挂载

| 宿主 | 容器 | 说明 |
| --- | --- | --- |
| `${WORKSPACE_DIR:-$HOME/workspace}` | `/workspace` | 工作区，agent 的 run 目录在 `/workspace/.multica-runs` |
| `./data/multica` | `/home/ubuntu/.multica` | Multica profile：token、daemon id、run 元数据；**丢失需重新登录** |
| `~/.claude` | `/home/ubuntu/.claude` | Claude Code 配置与凭据（读写） |
| `~/.codex` | `/home/ubuntu/.codex` | Codex 配置与凭据（读写） |
| `~/.dsh` | `/home/ubuntu/.dsh` | DSH 配置与凭据（读写） |
| `data/web` | `/var/lib/multica-web` | 仅 Web 模式；状态目录（`state.json` 与锁文件，`docker-compose.web.yml`） |
| `secrets/web` | `/run/secrets`（整目录只读） | 仅 Web 模式；`web_admin_digest` 与 `web_master` |
| `secrets/web-tls` | `/run/web-tls`（整目录只读） | 仅 Web HTTPS 模式；`admin.crt`（SAN 含回环与 `MULTICA_WEB_ALLOWED_HOSTS`）与 `admin.key`；`MULTICA_WEB_SCHEME=http` 时不加载 |

三个 CLI 直接复用宿主机上的登录/配置，镜像本身不含任何密钥。若希望容器完全
独立，把 compose 里这三个挂载改成 `./data/claude` 等空目录再重新登录即可。

需要 git 身份或 SSH key 时，取消 compose 里 `~/.gitconfig`、`~/.ssh` 两行注释。

## 容器内包含的工具

| 工具 | 版本来源 |
| --- | --- |
| `multica` | GitHub Release（prepare 时下载；默认固定 0.17.1，显式设置 `MULTICA_VERSION` 可覆盖） |
| `node` / `npm` | Node 24.24.0 |
| `claude` | `@anthropic-ai/claude-code`（含原生二进制；固定 `scripts/versions.env` 的 `CLAUDE_CODE_VERSION=2.1.358`，`tests/verify-image.sh` 校验 `claude --version`） |
| `codex` | `@openai/codex`（含 linux-x64 原生二进制） |
| `dsh` | `@deepseek-ai/dsh`（固定 `scripts/versions.env` 的 `DSH_VERSION=0.3.0-rc.5`；npm registry 当前仅预发布版，裸包安装会 ETARGET） |
| `pnpm` | 供 DSH 安装 Multica runtime profile 使用 |
| `gh` | GitHub CLI（prepare 时下载的官方 .deb，构建时本地安装） |
| `runtime-manager` | Go 二进制（`render-config`、`web-init`、`serve`）；兼容入口 `/usr/local/bin/render-config`；Web 任务密钥 wrapper 入口 `/usr/local/bin/multica-codex-wrapper`、`/usr/local/bin/multica-dsh-wrapper` |
| 常用工具 | git/git-lfs、curl、jq、ripgrep、python3、build-essential、tmux、bubblewrap 等 |

检查：

```bash
docker compose exec runtime bash -lc \
  'multica --version; gh --version; claude --version; codex --version; dsh --version'
```

## GitHub CLI（gh）

镜像自带 `gh`，但容器不会自动登录，push 需要凭据。两种方式：

- 在 `.env` 里设置 `GH_TOKEN`（或在宿主机 shell 里 `export GH_TOKEN=...`
  后再启动 compose）：compose 会把它传进容器，容器启动时
  `scripts/entrypoint.sh` 会执行 `gh auth login --with-token`，把 token 写入
  容器内的 `~/.config/gh/hosts.yml`（权限 600，含账号名）。这样**不依赖进程
  环境变量**：Multica daemon 启动的 agent 任务只带自己的精简环境（没有
  `GH_TOKEN`），也能直接用 `gh`；同时执行的 `gh auth setup-git` 让 HTTPS 的
  `git clone/push` 复用同一个 token，无需交互登录。

  `~/.config/gh` 在容器内（不在挂载里）。设置了 `GH_TOKEN` 时，每次容器启动
  都会重新写入 `hosts.yml`，重建容器后依然可用；启动期 token 失效或网络不可用
  时只打印警告，不会阻塞 daemon。

  验证（宿主机执行）：

  ```bash
  docker compose exec runtime gh auth status
  docker compose exec runtime git ls-remote https://github.com/yaofeng/multica-agent.git HEAD
  ```

  也可以进入任一 claude / codex / dsh agent 任务执行 `gh auth status`，
  应显示已登录及账号名。

- 或进容器登录一次：

  ```bash
  docker compose exec runtime gh auth login
  ```

  按提示在浏览器完成设备码授权。凭据保存在容器内的 `~/.config/gh`，
  容器重建后需要重新登录（在 `.env` 里设置 `GH_TOKEN` 则不受影响）。

## DSH 的 Multica profile

Multica 把 DSH 作为 runtime 时需要 `dsh --profile multica` 这个 profile。
这个 bundle 不是 npm 上的公开包，所以 `prepare.sh` 在宿主机上从
`multica-ai/dsh-multica-runtime` 源码构建好并打进镜像
（`/opt/dsh-bundle/dsh-runtime.tgz`），镜像通过
`MULTICA_DSH_PROFILE_BUNDLE` 告诉 daemon 用哪个 bundle。

首次启动 daemon 检测到 DSH 后会自动执行等价于下面的安装，写入挂载的
`~/.dsh/profiles/multica`；日志里出现 `installed the DSH runtime profile`
即成功，之后 DSH 会注册为 runtime：

```bash
dsh plugin --profile multica add /opt/dsh-bundle/dsh-runtime.tgz
```

安装过程用 pnpm 拉取 bundle 的 peer 依赖，所以首次运行需要能访问 npm
registry（默认 `registry.npmmirror.com`，可用 `NPM_CONFIG_REGISTRY` 覆盖）。
pnpm store 和 `node-linker=hoisted` 都指向挂载的 `~/.dsh`，这样容器重建后
profile 不会因为软链接指向旧容器而失效。

DSH 的模型来自内置的 `deepseek-official` provider，需要 `DEEPSEEK_API_KEY`：
把它填进 `.env` 后重启容器，`dsh --profile multica --list-models` 才会返回
模型列表（否则 DSH runtime 没有可选模型）。自定义网关可加
`DEEPSEEK_BASE_URL`。

配置了 `MAGPIE_*`（见下一节）时不需要这段：启动脚本会把 `magpie` provider
和默认模型写进 profile；`agent-default-model` 缺失或原本指向 `magpie` 时会更新，
用户为其他 provider 设置的默认值保持不变。

```bash
docker compose run --rm runtime dsh --profile multica --list-models
```

想跳过自动安装或改用别的 bundle：

```bash
# .env
MULTICA_DSH_PROFILE_BUNDLE=/path/to/bundle.tgz   # 或留空 "" 禁用
```

Claude Code 与 Codex 不依赖这个 profile，即使 DSH 暂未装好，它们也会正常
注册为 runtime。

## Magpie 模型与 MCP 集成

设置 `MAGPIE_BASE_URL` 后，每次容器启动都会由 `/usr/local/bin/runtime-manager render-config`
（兼容入口 `/usr/local/bin/render-config`）把 Magpie 的模型目录和四个 MCP
工具渲染进三个工具。渲染发生在 daemon 启动之前，幂等且非致命：没有设置
`MAGPIE_BASE_URL` 时完全跳过；模型列表拉取失败只打印警告，不会阻止启动。

### 配置

```bash
# .env
MAGPIE_BASE_URL=https://magpie.example.com      # 网关根地址；带 /v1 也可以
MAGPIE_API_KEY=sk-magpie-...
MAGPIE_DEFAULT_MODEL=magpie-home/group/deepseek-v4.1-flash
```

`MAGPIE_DEFAULT_MODEL` 必须与网关 `/v1/models` 返回的 `id` 完全一致（包含 provider
前缀，例如 `magpie-home/`；不要只写短模型名，也不要追加 `[1m]`）。它是渲染器希望
三个工具默认选中的模型：会写进 DSH 的 `agent-default-model`（仅当该项缺失或原本
指向 `magpie`；其他 provider 的默认项保留原值）、Codex 的 `model`，以及 Claude Code
的 `ANTHROPIC_*` 别名；Web 配置同步页的默认模型下拉也只接受当前模型清单里的 ID。
Codex 只要写入或更新了 `[model_providers.magpie]`（同步模型/MCP 中的模型内容，或
单独选择 Codex provider）就会自动补顶层 `model_provider = "magpie"`，不需要勾选
「切换默认模型」；`model` 仍只在用户明确选择默认模型或设置 `MAGPIE_DEFAULT_MODEL`
时写入。未设置 `MAGPIE_DEFAULT_MODEL` 时不会改写 Claude Code 已有的
`ANTHROPIC_*` 别名。若 `MAGPIE_DEFAULT_MODEL` 不在网关
返回的模型列表中，渲染器不再把它注入任何模型目录（DSH `models`、Codex
`models.json`、Claude `modelPicker.options`），只打印非致命告警（默认选择/别名仍按
上述规则写入，但不保证网关实际提供该模型）；Web 启动自动配置也不会仅因此把结果
判为失败。

容器默认以 bridge 网络运行：容器内的 `MAGPIE_BASE_URL=http://127.0.0.1:3425`
指向容器自身而不是宿主机。要访问宿主机上的 Magpie，请使用容器可达的地址，例如
`http://host.docker.internal:3425`（Linux 需为 compose 的 runtime 服务添加
`extra_hosts: ["host.docker.internal:host-gateway"]`）或宿主机局域网地址；
`docker-compose.yml` 的 `network_mode: bridge` 保持不变。

### 写入位置与语义

| 工具 | 模型 | MCP |
| --- | --- | --- |
| DSH | `~/.dsh/profiles/<profile>/cordis.patch.yml` 里 `llm-pi-ai` 的 `magpie` provider；以及 `agent-default-model` | 已有匹配条目在 profile / 全局 `cordis.patch.yml` 原位更新；缺失的四个条目追加到 `~/.dsh/cordis.patch.yml` 的 `insert` |
| Codex | `~/.codex/config.toml` 的 `[model_providers.magpie]`、顶层 `model_provider = "magpie"` + `model_catalog_json` 指向的 `models.json`（单独选择 provider 时只写 provider 与 `model_provider`） | `[mcp_servers.magpie-web-search]`、`[mcp_servers.magpie-image-gen]`、`[mcp_servers.magpie-vision]`、`[mcp_servers.magpie-hub]` |
| Claude Code | `~/.claude/settings.json` 的 `modelPicker`（替换/清理 Magpie 受管选项并保留非 Magpie 自定义选项，`replaceBuiltInOptions: true`）与 `env.ANTHROPIC_*` 别名 | `~/.claude.json` 的 `mcpServers` |

- **只增改 Magpie 自己的条目**：同名 provider / MCP 条目会被更新；用户自己的
  provider、模型、MCP server、其他 settings 字段以及文件里的注释都保留。
  DSH 中其他 provider 及其默认项保持不变，`providers.magpie` 下除 `models` 外的
  配置（如 `retryPolicy`）也保持不变；DSH 已存在的 Magpie MCP 条目（包括 profile
  的 `cordis.patch.yml` 里的条目）原位更新，四个 MCP 条目中缺失的那些才追加到
  全局 `~/.dsh/cordis.patch.yml`。局部块解析失败时跳过对应阶段并告警（DSH MCP
  任意条目解析失败会中止整个 DSH MCP 阶段，不写全局补充），不会按空对象覆盖。
#### DSH YAML 布局支持边界

DSH 的 provider、默认模型和 MCP 校验/合并共用一条路径：先在完整 YAML 语法树上按
直接父子路径定位，再统一校验受管归属唯一（重复的直接 `id: llm-pi-ai` /
`id: agent-default-model`、同一文件中重复的受管 MCP 条目和重复模型 ID）、重复键、
受管路径与布局边界、锚点/别名/合并键及结构歧义，之后才做凭据冲突判断和无变化
判断。字符串模型与映射 `id` 使用同一重复规则；MCP 的流式边界与内嵌注释在凭据冲突
和语义相等返回之前检查，拒写告警同样给出行号、键路径和改法。只有内容确实变化时
才改写受管条目；流式受管条目会改写为规范块式 YAML，改写按受管行区间拼接回原文，
边界之外的字节（含 CRLF/LF、文件尾空行和有无终止换行）保持不变。候选文件写前整
文档回读校验（包括 `magpie` 子树、非受管字段和注释文字，不会把整个 `magpie` 子树
排除在比较之外）；语义未变化时不写，第二次渲染不产生新的写入。任一受管文件出现
重复键、重复受管归属/ID、结构歧义或无法安全改写时，首轮即拒写整个 DSH 候选组
（provider、默认模型、MCP 与全局补充一并停止，所有 DSH 文件保持原样），其他工具
继续渲染；警告包含文件、行号、键路径、原因和修复建议。

| 支持的形式 | 说明 |
| --- | --- |
| patch 文件形态 | 文件缺失、空文、仅注释、`[]` 或单文档映射项序列；空文按空列表处理；顶层 `id` 为字符串或缺失，直接 `insert` 为映射项序列或缺失（`insert: []` 可补） |
| 受管顶层条目 | 直接 `id: llm-pi-ai` 或直接 `id: agent-default-model` 的块式顶层条目；只读取直接路径 `config.providers.magpie` 与默认项直接 `config` |
| 默认模型归属 | 仅 `config.provider: magpie` 时更新默认模型；明确指向其他 provider 时原样保留；整个默认项缺失且需要时可创建 |
| MCP 归属 | `insert[]` 中直接 `id: mcp-S` 与直接 `config.serverName: S` 一致时原位更新；恰有一个命中且另一键不存在时补缺失标识（仅 ID 命中且 `config` 缺失时可补 `config`）；`S` 仅 `magpie-web-search`、`magpie-image-gen`、`magpie-vision`、`magpie-hub`，按解码后字符串精确匹配、区分大小写 |
| 无关项与同名数据 | 直接标识都缺失或已提供的标识均不命中，或只在描述、注释、`providers.other.magpie`、`config.custom.model` 等普通数据出现同名值时保持原样；未命中且无 `config` 的普通 `insert` 项保持原样；不按 URL、插件名或前缀猜归属 |
| 受管插件名 | `name` 缺失，或分别为 `@deepseek-ai/dsh-llm-pi-ai`、`@deepseek-ai/dsh-agent-default-model`、`@deepseek-ai/dsh-mcp-client` |
| llm 父层与 provider 字段 | `config`/`providers`/`magpie` 为映射、缺失或独占行的空值、`null`、`{}`（可补或展开，不把字符串、布尔、数值、序列当空对象）；块式 provider、独占行的单行流式 provider，以及块式 provider 下的块式或同一行流式 `models` 支持，内容变化时改写为规范块式；`baseURL`/`api`/`apiKeyEnv` 为字符串或缺失，`apiKey` 为字符串或标量 `!!js` 或缺失 |
| provider 两处头表 | `headers` 与 `env_http_headers` 为映射或缺失；普通头值（含 `Authorization`）允许字符串或标量 `!!js`；`env_http_headers` 值只收环境变量名字符串 |
| `models` | 输入兼容缺失、`[]` 或一维序列；项为字符串或含直接字符串 `id` 的映射且可混排；模型映射的 `contextWindow`/`maxTokens` 为非负整数，`input` 为字符串序列，三者可缺（允许 0 和空列表）；兼容旧文件中的字符串原引号和自定义字段（校验仍接受），但渲染时 `providers.magpie.models` 严格重建为最新网关列表，旧模型及旧自定义字段会被移除，被删模型行内注释提升为独立注释保留 |
| 默认项自身 | 已有默认项的 `config` 为映射，直接 `provider` 为字符串；指向 `magpie` 时 `model` 为字符串或缺失；整个默认项缺失可按需创建 |
| MCP `config` 与字段 | 按上述归属规则，`config` 为映射，或仅 ID 命中时缺失（`{}` 可补）；`config.url`/`config.transport` 为字符串，`config.failOnStartupError` 为布尔，均可缺；`config.apiKeyEnv` 为环境变量名字符串或缺失 |
| MCP 头表 | `config.headers` 为映射或缺失；普通头值（含 `Authorization`）允许字符串或标量 `!!js`；未命中且没有 `config` 的普通项保持原样 |
| 整行边界与无损保留 | 受管字段支持块式、单行流式及混合写法；保留块内注释（包括被删除模型项内的注释，提升为独立注释行）、provider 自定义字段和请求头、标量 `!!js` 标签与表达式；`retryPolicy`、自定义头、超时等清单外可保留扩展不因未列名而拒写；`providers.magpie.models` 以外的非受管内容不受严格模型同步影响 |

| 拒写的形式 | 处理方式 |
| --- | --- |
| 重复归属/重复键 | 同文件直接受管顶层 ID 出现两次、重复映射键、同一文件多个 `insert` 项指向同一 `S`（含不同 insert 列表或不同标识写法）、合并查重后模型 ID 重复；指出两处位置或下标，保留一个定义 |
| 冲突归属 | `id` 与 `config.serverName` 同时存在且至少一个命中、另一个指向不同服务（含用户自定义值）时，指出两个路径，要求对应同一 `S`；禁止按遍历顺序选取 |
| 归属键异常 | 归属键存在但为动态表达式、非字符串、空白值，或容器形状使直接路径无法判明；不可退回另一个标识或跳过该项 |
| 引用与合并 | 顶层整项、`insert` 整项或列表、归属路径任一级键或值使用别名、锚点、YAML 合并键（在筛选 ID 前检查）；受管替换范围内任意深度（模型项、头值、自定义子树、链式引用、合并列表或块内外互引）出现上述构造；要求改为独立直接声明，普通自定义嵌套数据可保留 |
| 插件名冲突 | 受管 ID 或服务名与显式插件名冲突，或受管 `name` 非字符串/空白；先核对插件，禁止覆盖其他插件名 |
| patch 结构 | 多文档、非序列根、`insert` 为单对象/空值/标量、`insert` 序列项为标量或子列表；要求改成一个文档且根与 `insert` 都为映射项列表 |
| 非空流式父容器与边界 | `providers: {magpie: ..., other: ...}`、`config: {...}` 与其它字段同行等非空流式父容器；块式 provider 下跨行的流式 `models` 序列；默认模型 `config` 使用非空流式映射；无法可靠界定范围、受管条目与其它内容同行；无法无损保留注释（如内联受管值内部嵌套注释） |
| llm 父层类型错误 | `config`/`providers`/`magpie` 为字符串、布尔、数值、序列等非映射类型；未在允许集合中的类型均拒写 |
| provider 字段类型错误 | `baseURL`/`api`/`apiKeyEnv` 非字符串、空白或动态表达式（`apiKeyEnv` 还须是环境变量名）；`apiKey` 非字符串且非标量 `!!js`；`headers`/`env_http_headers` 非映射、值非允许标量、环境变量头非变量名、同一头表内头名忽略大小写重复或值为集合 |
| `models` 类型错误 | `models` 为映射（含 `{}`、`{local: {label: keep}}`）、`null` 或任意标量；模型项为空映射、缺直接字符串 `id`、仅嵌套 ID、非字符串/空白 ID、子列表或其他标量；`contextWindow`/`maxTokens` 非非负整数（负数、引号数字、浮点、布尔、`null`、序列/映射、`!!js`），`input` 非字符串序列或项为空/非字符串/动态等 |
| 默认项类型错误 | 已有默认项缺 `config`，或 `config` 为空/`null`/标量/列表；`config.provider` 缺失、空或非字符串/动态；指向 `magpie` 时 `config.model` 非字符串/空白/`null`/容器/动态；不静默切换或推断归属 |
| MCP `config` 类型错误 | `insert` 项的 `config` 显式为 `null`、其他标量或列表（无法检查 `serverName` 时也不判为缺失）；受管 MCP `config` 非映射；`config.url`/`config.transport` 非字符串/空白/容器/动态；`config.failOnStartupError` 非布尔（字符串 `"false"` 和数字 `0` 均不属于布尔）；`config.apiKeyEnv` 非环境变量名字符串 |
| MCP 头表类型错误 | `config.headers` 非映射；头值非字符串且非标量 `!!js`（集合、`null`、数字、布尔等）；同一头表内头名忽略大小写重复；头名为非字符串或空白 |
| 标签与无法无损保留的扩展 | 未知 YAML 标签、非标量 `!!js`、其他无法无损保留的扩展；告警报告期望形状和实际类型，涉及凭据时不打印值；可保留扩展（`retryPolicy`、自定义头、超时等）不因未列名而拒写 |
| 统一拒写断言 | 任一受管文件拒绝时首轮即拒写整个 DSH 候选组（provider、默认模型、MCP 与全局补充一并停止，所有 DSH 文件路径、字节和 mtime 保持不变），全局不补不新建，Codex 与 Claude 继续渲染；告警包含文件、使用行、带下标的键路径、原因和改法；在凭据冲突和目标已相同条件下同样先执行上述拒写检查，回读校验不一致也整组拒写 |

- 模型列表来自 `$MAGPIE_BASE_URL/v1/models`，是三个工具模型目录的唯一权威来源：
  - **DSH（strict_magpie）**：`providers.magpie.models` 严格等于最新网关列表（保持
    网关顺序；若配置了默认模型且它在列表中，则移到首位），upstream 不再返回的旧模型、
    标量/自定义条目都会被移除；合法空列表会清空 `magpie.models`（可移除该键或写入
    空列表）。其他 provider、`providers.magpie` 下非 `models` 配置、默认模型条目和
    注释保持不变。
  - **Codex（snapshot_and_marker_safe）**：`models.json` 中受管条目 = 上次同步保存的
    `sync.models_snapshot` ID ∪ `description` 为 `"Magpie gateway model <id>"` 的条目；
    首次同步没有快照时只认受管标记。受管条目按网关列表更新元数据并持久化该
    `description` 标记（不破坏 Codex 目录 schema），不再出现在列表中的受管条目被删除；
    未识别归属的条目默认原样保留，同名冲突条目不会被上游覆盖，也不进入下次同步的
    快照。用户确认「完全覆盖（清理未识别归属的模型）」后才清理这些条目并按网关列表
    重建。
  - **Claude Code（preserve_non_magpie）**：仅替换 `description` 为 `"via Magpie"`
    或属于上次同步快照的选项，非 Magpie 自定义选项保留；未识别归属的同名选项默认
    不覆盖；完全覆盖确认后按网关列表重建 `options`。
- 连续启动结果一致；内容没有变化时不重写文件（mtime 也不变）。
- `MAGPIE_DEFAULT_MODEL` 不在模型列表里时不再注入任何模型目录，只打印非致命告警
  （见上文）；Claude 的 `modelPicker.options` 只来自 `/v1/models`，不会凭空发明该
  默认模型；渲染器不会校验网关是否实际提供该模型，**不保证默认模型可用**。
- 合法空列表（响应是数组、`{"data":[]}` 或 `{"models":[]}` 等受支持的列表结构且
  为空）视为一次成功的权威拉取，只清理已确认归属的模型（DSH 清空 `magpie.models`；
  Codex/Claude 删除受管/快照归属项并保留未识别归属项）。网关请求失败、非 JSON、
  非法响应结构或非空列表中没有有效模型时绝不删除/覆盖已有模型：DSH `models`、
  Codex 目录和 Claude `modelPicker` 都保持原样，只告警；旧 `render-config` 入口
  保持原样（只告警），Web 启动自动配置会因此归为「部分完成」（至少一个工具可用时）
  或失败（没有任何工具可用时）。Web 配置同步页生成包含模型的预览时会重新拉取
  `/v1/models`，拉取失败或响应非法不会生成模型差异或确认令牌。
- 所有写文件都先检查路径和类型（拒绝符号链接、目录等非普通文件目标和父目录链接），
  在同目录用独占临时文件写入后原子替换；写入失败与内容未变化分别返回，未变化时
  不重写（mtime 也不变）。DSH 整组写入前预检每个待新建/改写目标的文件与目录可写性
  （不改变内容或 mtime）；任一处不可写即整组拒写，并按统一格式告警。
  DSH 扫描时跳过容器内可见的符号链接。单个 profile 目录是符号链接时，渲染器不跟随该链接，其余安全补丁照常更新，但本轮暂停向全局补丁新增 MCP 缺项。可改用真实目录或移除链接后重试。
  受控路径（`~/.codex`、`~/.claude`、`~/.dsh` 等）不能包含
  符号链接；若为了兼容把 `~/.codex` 或 `~/.claude` 做成软链接，请改为直接挂载
  真实目录，否则渲染器会跳过相关路径并告警。任一工具渲染失败只会打印警告，容器
  继续启动。
- Codex 写入前先校验 `config.toml` 与 `models.json` 候选；已有 `models.json`
  损坏、不是对象或合并不合法时只跳过 Codex（其他工具继续）并告警；目录文件缺失
  且无法取得内置模板时降级为只写 TOML 并告警。TOML 按解析后的键路径/值区间修改，
  保留注释、点式键和子表，并回读确认非受管字段未变。
- `MAGPIE_BASE_URL` 必须是绝对 `http`/`https` URL，允许带路径前缀（末尾 `/v1`
  会自动去掉；旧 `render-config` 与 Web 继承模式启动自动渲染不额外拒绝 `/me` 或
  完整接口路径，地址无效时由渲染器告警并在页面归为「地址无效」的启动失败；Web 页面的密钥查询/模型刷新请求会拒绝完整接口地址）；拒绝 userinfo、query、fragment、
  重复 `/`、`.`/`..` 等歧义路径。Web 连接保存、预览及 Magpie 页面操作支持 HTTP 与
  HTTPS 服务根地址（默认端口 80/443）：接管模式明文 HTTP 目标即使解析到公网地址也
  必须列入 `MULTICA_WEB_ALLOWED_TARGETS`；HTTP 目标使用普通 HTTP 客户端（不做 TLS、
  不加载私有 CA），HTTPS 目标保持严格 TLS ≥ 1.2 与私有 CA 追加。Codex 的
  `model_catalog_json` 必须位于 `CODEX_HOME` 内，并拒绝符号链接。
- 旧 `render-config` 与 Web 继承模式启动自动渲染拉取 `/v1/models` 时遵循标准环境
  代理（`HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY`），10 秒超时，强制 TLS ≥ 1.2，不跟随
  HTTP 重定向（3xx 按拉取失败告警）；响应不完整或 JSON 后有多余数据会被拒绝并
  告警。旧入口与继承启动自动渲染不强制 8 MiB 响应上限（可选配置），Web 页面的密钥查询/模型刷新请求强制 8 MiB。
- **无 `MAGPIE_API_KEY` 时**（旧 `render-config` 或继承模式未配置密钥）：DSH/Claude 仍渲染 MCP 条目，但省略或移除受管的
  `Authorization` 头（用户自定义头保留）；Codex 保留同地址的手写 `http_headers`
  和 provider 明文 `experimental_bearer_token`，只移除受管环境变量引用
  （`env_key`、`bearer_token_env_var`）。若地址变化会携带已有凭据（Codex provider
  明文 token、MCP 凭据头、Claude 已有 token），对应项跳过更新并告警。旧
  `render-config` 不主动清理同址用户手写凭据；显式清理只由后续 Web 在确认仍是
  受管副本且地址匹配时执行。Web 接管模式保存的密钥只用于生成上述环境变量引用，
  不会写入 DSH/Codex 配置文件；任务启动时由 wrapper 注入当前密钥。

### Claude Code 与另外两个工具的差异

Claude Code 的模型列表通过用户级 `~/.claude/settings.json` 的 `modelPicker`
写入（官方字段，需要 Claude Code ≥ 2.1.242；镜像固定 2.1.358）：每次启动渲染或
配置同步写入时，把 Magpie `/v1/models` 的清单按原顺序合并到 `options`。`model`
保持网关返回的 ID 原文（保留 `magpie-home/` 等 provider 前缀，不追加 `[1m]`），
`label` 优先取去掉首尾空白的 `display_name`、为空时回退到 ID，`description` 固定
为 `"via Magpie"`；保留非 Magpie 自定义选项和 `modelPicker` 的其他自定义字段；
只有 `description` 为 `"via Magpie"` 或属于上次同步快照的旧选项被视为 Magpie
受管项并替换/删除，未识别归属项默认原样保留（同名冲突不覆盖），在预览中提示并在
用户勾选完全覆盖后才清理；设置 `replaceBuiltInOptions: true` 隐藏 Claude Code
内置选项。这样 `/model` 会显示全部 Magpie 模型（包括
`magpie-home/openrouter/anthropic/claude-sonnet-5.5` 这类带点号的 ID），不会只
显示 5 个默认别名，也不会残留旧的受管 ID。`CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY`
不能代替它：Claude Code 的网关模型发现默认关闭，而且只接受 ID 含 `claude` 或
`anthropic` 的模型（Magpie 清单中只有少数模型符合）。

`MAGPIE_DEFAULT_MODEL` 仍会把 `ANTHROPIC_MODEL` 与
`ANTHROPIC_DEFAULT_{OPUS,SONNET,HAIKU,FABLE}_MODEL` 全部指向默认模型（写在同文件
的 `env` 里），仅作为默认别名；换默认模型时改 `.env` 或使用配置同步页的默认模型
选择。未设置 `MAGPIE_DEFAULT_MODEL` 时不会覆盖用户已有的这些别名。Codex 和 DSH
则各自维护一份真正的模型目录。

`/v1/models` 拉取失败或响应非法时，渲染器只告警并保留已有的 `modelPicker`
原样，`env` 与默认别名逻辑照常继续；合法空列表则只清理 Magpie 受管选项并保留
非 Magpie 自定义选项（若没有任何受管项和自定义项则保持原样，不会凭空创建空
`modelPicker`）。渲染器不写 `behavesAs`。

`modelPicker` 只负责列出与选择模型，不会自动告诉 Claude Code 非内置模型的上下文
窗口。对非内置清单模型，需要大上下文时可在所选模型 ID 后手动追加 `[1m]`（例如
`magpie-home/group/deepseek-v4.1-flash[1m]`），或设置
`CLAUDE_CODE_MAX_CONTEXT_TOKENS`；Claude Code ≥ 2.1.257 还支持在 `modelPicker`
选项里手动配置 `behavesAs` 以复用内置模型行为（本项目不自动写入）。具体字段以
所用 Claude Code 版本的 settings 文档为准。

`docker-compose.yml` 把宿主 `${HOME}/.claude` 读写挂载到容器
`/home/ubuntu/.claude`，因此容器写入的 `modelPicker` 与宿主机共用同一份
`settings.json`：如果宿主机上另有 Magpie 渲染流程重新生成该文件，可能覆盖容器写入
的 `modelPicker`；请以容器渲染结果为准，或在宿主机渲染后重新同步/重启容器渲染。

Claude 的 token 以字面量写进 `settings.json`（Claude Code 的 `env` 不支持引用
其他环境变量）；Codex 使用 `env_key` / `bearer_token_env_var`，DSH 使用
`apiKeyEnv` 与 `!!js process.env.MAGPIE_API_KEY`，后两者不会把 key 落到配置文件里。

### Web 任务密钥注入

Web 接管模式下，runtime-manager 启动受管 daemon 时设置 `MULTICA_CODEX_PATH`、
`MULTICA_DSH_PATH` 指向镜像内的 `/usr/local/bin/multica-codex-wrapper` 与
`/usr/local/bin/multica-dsh-wrapper`（均指向 `runtime-manager`），并设置
`MULTICA_MAGPIE_KEY_SOCKET` 指向运行目录下的 `magpie-key.sock`；同时强制
`MULTICA_WARM_POOL=0`，保证每次任务启动都重新获取当前密钥。daemon 环境会移除继承的
`MAGPIE_API_KEY`、`MAGPIE_BASE_URL`、`MULTICA_DEBUG` 以及旧的 wrapper/socket/warm-pool
变量，任务不会从容器环境变量或旧 Compose 值取得密钥。由于 Multica 启动任务子进程时会
裁剪 `MULTICA_*` 环境变量，wrapper 在 `MULTICA_MAGPIE_KEY_SOCKET` 缺失时按用户主目录
（`HOME`、`os.UserHomeDir`、`/etc/passwd` 回退）定位默认运行目录下的
`~/.multica/web-runtime/magpie-key.sock`；显式变量仍优先用于测试或自定义部署。wrapper
在 exec 真实工具前通过受限本地 socket 请求当前密钥，broker 校验调用进程 UID、PID 及其
与受管 daemon 的父子关系，并复用 Magpie 绑定解析；版本查询与插件安装不依赖密钥，模型
发现和 DSH probe 仍可运行。被拒绝或 broker 不可用时 wrapper 仍 exec 原工具，但不注入
密钥，也不回退 Compose。

任务密钥按工具绑定发放：首次接管或网关变化后，只有同步成功且回读模型与 MCP 地址均匹配
当前网关的工具才可用；旧地址、同步不完整残留的旧 MCP 地址、写入失败或状态错误会阻断
受影响工具并提示重新同步，绝不把新密钥发往旧地址。已写入的 `sync.connection` 不能单独
信任。同目标换钥保留已验证的地址绑定并更新凭据版本，任务启动时动态取得新密钥，无需
重新同步；旧密钥立即失效。升级已有部署时先核验当前配置，匹配则采纳。恢复继承模式时
按原 Compose 配置重新核验地址后再使用；禁用、解密失败或状态存储只读时均不回退 Compose。
非 Web 启动流程（旧 `render-config` 与继承模式启动自动渲染）保持不变。

Claude Code 的 user-scope MCP 配置在 `~/.claude.json`，这个文件目前**没有**从宿主
挂载（compose 只挂载了 `~/.claude` 目录），所以它是容器内的文件：同一容器重启会
保留，容器重建后需要重新添加用户自己的 MCP 条目。Magpie 的四个条目只在配置同步页
确认写入时更新；启动自动配置与重启自动核对都不写 Claude。若此前已确认写入过 Claude
的 MCP，容器重建导致该文件丢失或条目 URL 与保存的地址不一致时，配置同步页会显示
黄色提示并引导重新预览确认（需再次勾选 Claude 的 MCP 并确认写入），不会自动写入。

### MCP 端点

四个 MCP 工具使用 Magpie 的 streamable HTTP 端点：

- `magpie-web-search` → `${MAGPIE_BASE_URL}/mcp/magpie/web-search`
- `magpie-image-gen` → `${MAGPIE_BASE_URL}/mcp/magpie/image`
- `magpie-vision` → `${MAGPIE_BASE_URL}/mcp/magpie/vision`
- `magpie-hub` → `${MAGPIE_BASE_URL}/mcp/magpie/hub`

### 首次启动与 DSH profile

首次启动时 `~/.dsh/profiles/multica` 还不存在，渲染器会先写入
`cordis.patch.yml`；随后 daemon 自动执行 `dsh plugin --profile multica add ...`
时，DSH 只初始化 `package.json` 等文件，不会覆盖已有的 patch。已在临时
`DSH_HOME` 中验证：安装后用 `dsh --profile multica --dump-config` 能看到渲染
后的 provider、模型和四个 MCP 工具。其他已存在、且基于 `@deepseek-ai/dsh-base`
的 profile（例如 `dsh-tui`）也会同步更新。

### 技能

技能**不**经过 Magpie，也不在渲染范围内：继续用 Multica 的 workspace skill
library（`multica skill ...` / 按 agent 绑定）管理，容器启动不会改动技能。

## 常用命令

```bash
docker compose ps
docker compose logs -f
docker compose exec runtime bash          # 进容器（直接 exec，不经过 entrypoint）
docker compose run --rm runtime login     # 重新登录
docker compose run --rm runtime shell     # 不启动 daemon，直接进 shell
docker compose down                       # 停止（保留 ./data 与挂载）
```

## 更新

```bash
# 重新准备离线素材并重建（Claude Code 固定 scripts/versions.env 的
# CLAUDE_CODE_VERSION=2.1.358，dsh 固定 DSH_VERSION=0.3.0-rc.5；
# codex 与 pnpm 取当前 registry 最新；
# Multica CLI 默认固定 0.17.1）
./scripts/prepare.sh --force
docker compose build
docker compose up -d
```

如需换成其他 Multica CLI 版本，在 `prepare.sh` 上显式设置 `MULTICA_VERSION`（将 `<version>` 替换为目标版本）：

```bash
MULTICA_VERSION=<version> ./scripts/prepare.sh --force
docker compose build
docker compose up -d
```

## 发布镜像（GitHub Actions）

`.github/workflows/docker-publish.yml` 在 GitHub 上发布 Release 时自动运行。
Release 的 tag 必须是 `vX.Y.Z` 形式（例如 `v0.16.0`，三个部分都是数字）：
在 GitHub Actions runner 上执行 `./scripts/prepare.sh` 准备离线素材（这一步
需要网络），再用离线 Dockerfile 构建镜像并推送到 Docker Hub。草稿 Release
和直接推送 tag 都不会触发。当前最新发布为 `v0.16.0`（镜像 tag 为
`<image>:0.16.0`、`<image>:v0.16.0` 与 `<image>:latest`）。

### 一次性配置

在 GitHub 仓库 **Settings → Secrets and variables → Actions** 中设置：

| 类型 | 名称 | 值 |
| --- | --- | --- |
| Secret | `DOCKERHUB_USERNAME` | Docker Hub 用户名 |
| Secret | `DOCKERHUB_TOKEN` | Docker Hub Access Token（权限选 Read & Write） |
| Variable（可选） | `DOCKERHUB_REPO` | Docker Hub 仓库名，默认 `multica-runtime` |

未配置前两个 Secret 时 workflow 会直接失败并提示缺少哪一项。镜像默认推到
`<DOCKERHUB_USERNAME>/<DOCKERHUB_REPO>`，平台为 `linux/amd64`。Docker Hub 上
无需提前建仓库，首次推送会自动创建。

### 创建 Release 发布

在 GitHub 仓库 **Releases → Draft a new release** 中选择或新建 `vX.Y.Z` 形式的
tag，填写说明后点击 **Publish release**。也可以先推送 tag，再用 `gh` 创建并
发布 Release：

```bash
git tag v0.16.0
git push origin v0.16.0
gh release create v0.16.0 --generate-notes
```

其他形式的 tag（如 `v0.16`、`v0.16.0-rc1`）不会触发。普通 Release 构建成功后
Docker Hub 上会有三个 tag：

- `<image>:<version>`（如 `0.16.0`）
- `<image>:v<version>`（与 GitHub tag 一致）
- `<image>:latest`

如果发布时勾选了 **Set as a pre-release**，只推送前两个 tag，不会移动
`<image>:latest`。

使用发布好的镜像时：

```bash
docker pull <DOCKERHUB_USERNAME>/multica-runtime:<version>
```

镜像里的离线素材在发布时由 `prepare.sh` 确定：Multica CLI 默认固定下载 0.17.1，
不会请求 `releases/latest`；如需其他版本，可在 workflow 的 `Prepare offline build assets`
步骤里显式设置 `MULTICA_VERSION` 等环境变量。

### 发布 Release 自动产出 standalone 安装包

发布 `vX.Y.Z` 形式的 GitHub Release 时，同工作流内的 `standalone` job 会与
Docker 镜像 `publish` job 并行运行：它使用 `go mod vendor -o offline/vendor`
准备 Go 依赖，按 `scripts/versions.env` 下载并校验包内附带的 Multica CLI，
调用 `scripts/build-dsh-bundle.sh` 构建与镜像同源的 `@multica-ai/dsh-runtime`
bundle（`dsh-bundle/dsh-runtime.tgz`），调用 `scripts/build-dependency-bundles.sh`
打包离线 `deps/{npm,pnpm}.tgz`，再调用 `scripts/build-standalone.sh
--with-dsh-bundle --with-deps` 生成 linux/amd64 安装包，上传前校验压缩包
的 `.sha256`、解包后的 `VERSION`、包内 `SHA256SUMS`、内置 DSH bundle 与离线 npm/pnpm 依赖包，最后把
以下资产上传到触发的 Release Assets（该 job 不依赖 `publish`，失败不会阻塞镜像推送）：

- `multica-web-standalone-linux-amd64-<version>.tar.gz`
- `multica-web-standalone-linux-amd64-<version>.tar.gz.sha256`

可在目标服务器用 `curl -fLO` 从 Release 下载，运行 `sha256sum -c` 校验后解压，
再执行 `install-standalone.sh --version <version> --offline` 安装；完整命令见
[standalone.md](standalone.md)。

## 宿主机原生独立部署（systemd --user）

除 Docker Compose 容器模式外，可使用 `scripts/build-standalone.sh` 生成的离线包在宿主机以普通用户安装 `runtime-manager` 与 `systemd --user` 服务（`multica-web.service`、`multica-daemon@.service`），复用宿主 Harness 配置与 `multica` CLI，Web 重启不影响 daemon。安装、升级、回滚、卸载与安全边界见 [standalone.md](standalone.md)。
