# Multica runtime（Ubuntu + GPU + Claude Code / Codex / DSH）

用 `ubuntu:24.04` 构建的离线 Multica runtime 镜像：预装 Multica CLI 与 Claude Code、Codex、DSH 等工具，通过 Docker Compose 在本机启动。构建所需素材由 `scripts/prepare.sh` 先在宿主机下载，Dockerfile 只做本地挂载、复制与安装；首次启动时完成 Multica 登录，也可选开启 Web 管理台。

## 1. 项目定位

- **是什么**：面向 Linux x86_64 + NVIDIA GPU 的 Multica runtime 镜像，默认运行经典 daemon 模式，可选 Web 管理台。
- **离线构建**：`scripts/prepare.sh` 在宿主机联网准备 `.deb`、Node.js、npm CLI、Multica CLI、Go、DSH runtime bundle 和 Go vendor；构建阶段不联网，apt 使用 `--network=none` 和本地 `.deb`。
- **适合谁**：希望复用宿主机 `~/.claude`、`~/.codex`、`~/.dsh` 配置的开发者；需要离线/内网重复构建 runtime 镜像的运维；需要在浏览器管理 Multica、Magpie、Harness 与三个编码工具配置同步的团队。

## 2. 功能特性

| 模式 | 主要能力 |
| --- | --- |
| 经典模式（默认） | 离线构建；预装 Multica CLI、Claude Code、Codex、DSH；挂载工作区与宿主 CLI 配置；首次启动登录；可选 `gh` 认证、DSH profile 安装、Magpie 模型/MCP 渲染 |
| Web 管理台（可选） | HTTPS 管理入口（可选内网 Host 白名单 / 明文 HTTP）；概览、Multica、Magpie、Harness、配置同步、重启自动核对与 Claude MCP 丢失提示、Web 版本与升级 |

- **概览**：查看运行状态、daemon、最近登录、最近同步、容器、命令行工具与状态存储状态。
- **Multica**：单卡片展示后台服务状态与连接摘要，修改连接、登录/重新登录、选择工作区、启动/停止/重启 daemon。
- **Magpie**：保存连接、自动查询密钥与刷新模型目录、查看网关用量与额度。
- **Harness**：统一管理 DSH、Codex、Claude Code 三个编码 CLI 的版本、可执行状态和配置摘要；展示受管配置、默认模型、网关、任务密钥/文件凭据、任务发现与配置文件路径。
- **配置同步**：按「选择范围 → 预览差异 → 确认写入 → 同步结果」把 Magpie 模型与 MCP 工具写入 DSH、Codex、Claude Code。
- **重启自动核对**：容器重启后在后台核对已确认的同步范围（仅 Magpie 接管模式，只处理 DSH/Codex）。
- **Claude MCP 丢失提示**：容器重建导致 `~/.claude.json` 丢失或条目不一致时，在配置同步页提示重新勾选并确认写入。
- **Web 版本与升级**：侧栏显示当前 Web 版本，每小时检查 GitHub 最新正式 Release；独立部署可在页面内确认升级并自动重启验证。
- **安全保护**：仅回环监听、会话与 CSRF/同源校验、运行锁；Claude 明文写入与其它工具共用配置同步页的一次确认。

## 3. 快速开始

### 前置条件

- x86_64 Linux 主机，Docker + Docker Compose v2/v5。
- NVIDIA 驱动与 `nvidia-container-toolkit`（`docker run --gpus all ... nvidia-smi` 可用）。
- 宿主机有 Git、Node.js/npm；首次 `scripts/prepare.sh` 需要外网。
- 宿主机工作区目录（默认 `$HOME/workspace`，可用 `WORKSPACE_DIR` 指定），以及 `~/.claude`、`~/.codex`、`~/.dsh`。

### 1. 准备离线素材（联网，只需一次）

```bash
./scripts/prepare.sh
# 需要重新下载或更新素材时：
./scripts/prepare.sh --force
```

下载内容放在 `offline/`；版本、缓存校验与恢复策略见 [运维、配置与部署](docs/operations.md)。

### 2. 配置 `.env`

```bash
cp .env.example .env
```

按需编辑 `.env`：

- 在 <https://multica.ai/settings?tab=tokens> 创建 Personal Access Token，填入 `MULTICA_TOKEN`；留空则首次启动时在终端粘贴。
- 可选：`MULTICA_WORKSPACE` 指定工作区 slug；`GH_TOKEN` 启用 `gh` 与 HTTPS Git；`MAGPIE_BASE_URL`、`MAGPIE_API_KEY` 配置 Magpie；`DEEPSEEK_API_KEY` 为 DSH 内置 provider 提供模型。

### 3. 启动经典模式

```bash
./start.sh
```

`start.sh` 会依次执行 `docker compose build`、首次登录并选择 workspace（已登录时跳过）、`docker compose up -d`、跟随日志。

也可以手动分步：

```bash
docker compose build
docker compose run --rm runtime login
docker compose up -d
docker compose logs -f
```

### 4. 可选：开启 Web 管理台

在 `.env` 中设置：

```bash
MULTICA_WEB_MODE=1
MULTICA_WEB_PORT=18443
```

然后运行 `./start.sh`，在浏览器打开 `https://127.0.0.1:18443/`。首次启动会自动初始化管理口令并保存在宿主机 `data/web-host/admin-password.txt`；读取与恢复方法见第 4、6 节。内网直接访问 `https://<IP或域名>:18443/` 需设置 `MULTICA_WEB_ALLOWED_HOSTS` 并确保证书 SAN 覆盖；仅内网需要明文时可设 `MULTICA_WEB_SCHEME=http`。

## 4. Web 管理台使用说明

以下截图均来自当前版本 Web 管理台的真实运行界面（1440px 宽），示例数据已脱敏。首次登录口令可用同镜像的一次性容器读取（不要把口令放进 shell 变量、命令参数、日志或截图）：

```bash
docker run --rm --log-driver none --user 1000:1000 --entrypoint /bin/cat \
  -v "$PWD/data/web-host:/host-web:ro" \
  multica-runtime:latest /host-web/admin-password.txt
```

### 登录

![Web 登录页](docs/images/web-login.png)

默认访问 `https://127.0.0.1:18443/`（内网白名单 Host 用 `https://<IP或域名>:18443/`，HTTP 模式用 `http://`）进入登录页，输入管理员口令即可。登录成功后进入运行概览；会话空闲 30 分钟或最长 8 小时失效。

### 概览

![运行概览](docs/images/web-overview.png)

展示运行状态、daemon、最近登录和最近同步，并列出 Multica、Magpie、容器、命令行工具与状态存储。只读或需人工恢复时，概览会给出原因和恢复步骤。侧栏底部显示当前 `Web vX.Y.Z`（本地构建为 `Web dev`）；发现更高的 GitHub 正式 Release 时会出现「升级至 vX.Y.Z」按钮。

### Multica

![Multica 连接](docs/images/web-multica.png)

查看当前生效连接与 daemon 状态，修改/清除连接、执行登录、切换工作区、启动/停止/重启 daemon。修改连接会先在右侧抽屉预览，再确认保存；「更多」菜单提供清除连接、恢复继承配置等操作。

### Magpie

![Magpie](docs/images/web-magpie.png)

查看连接、密钥状态、网关版本与模型目录；页面进入时自动查询密钥并刷新模型目录（需要时也可手动「查询密钥」）。用量与额度来自查询结果；未配置密钥时不会请求网关。

### Harness

![Harness](docs/images/web-harness.png)

统一管理 DSH、Codex、Claude Code 三个工具：

- 展示当前版本、最新版本、安装来源与可执行状态；「全部刷新」重新读取本地状态与版本信息。
- 配置摘要展示受管模型数、MCP 数、默认模型、网关、任务密钥/文件凭据状态和最近恢复时间。
- 运行与配置路径展示 CLI、任务入口（wrapper 或直接执行）、daemon 实际发现的任务入口与配置文件。
- 每张卡片支持「管理版本」（切换/回滚到已发布版本）与「详情」抽屉；顶部「同步配置」进入同步流程。
- 页面底部「启动记录」汇总启动时的自动核对/恢复结果。

### 配置同步

按「选择范围 → 预览差异 → 确认写入 → 同步结果」完成配置同步；需要 Magpie 处于接管或继承连接、密钥已配置且可写。

#### 选择范围

![配置同步 · 调整范围](docs/images/web-sync-scope.png)

在「调整范围」抽屉中选择工具（DSH、Codex、Claude Code）、内容（模型 / MCP）和默认模型。首次进入不预选；选择 Claude Code 会提示将明文写入 Key，核对写入范围并确认后直接写入。

#### 预览差异

![配置同步 · 差异预览](docs/images/web-sync-preview.png)

按文件列出新增、更新与保留项，预览不会写入文件。无法解析、不可写或凭据冲突的文件标为「暂不能写入」并给出原因，不影响其他工具。

#### 确认写入

![配置同步 · 确认写入](docs/images/web-sync-confirm.png)

核对写入范围后确认；本次写入明文 Key 的文件会逐一列出。涉及 Claude Code 或 `~/.claude.json` 时有额外提示；来源或文件变化会要求重新预览。

#### 同步结果

![配置同步 · 同步结果](docs/images/web-sync-result.png)

结果区分「已写入」「已是最新」「已跳过」「暂不能写入」「未写入」「已恢复原文件」「结果待核实」等，并给出原因与下一步。失败时会恢复原文件，可重新预览或重试。结果页与同步页顶部还会分别显示「配置已写入」和 DSH/Codex 的「任务密钥可用性」：只有同步成功且回读地址与当前网关一致的工具才可用；地址不匹配、同步失败或状态异常会阻断该工具的 Magpie 调用并提示重新同步。

Web 接管模式下，受管 daemon 通过镜像内 wrapper 在每次任务启动时向受限本地 socket 获取当前 Magpie 密钥并注入 `MAGPIE_API_KEY`，不依赖容器环境变量；daemon 强制 `MULTICA_WARM_POOL=0`。Multica 启动任务时会裁剪 `MULTICA_*` 变量，wrapper 因此会回退到用户主目录下的默认运行目录 `~/.multica/web-runtime/magpie-key.sock` 定位 broker。同目标换钥无需重新同步，旧密钥立即失效；网关变化后需重新同步工具配置。禁用、解密失败或状态存储只读时不会回退 Compose 环境变量。

### 重启自动核对与 Claude MCP 丢失提示

容器重启后，Magpie 接管模式会在后台核对已确认范围中的 DSH/Codex 配置，结果与时间显示在 Harness 页「启动记录」与同步页「来源」卡片。若容器重建导致 Claude Code 的 `~/.claude.json` 丢失或 MCP 条目不一致，同步页会显示黄色提示，勾选 Claude Code 并重新预览确认即可恢复。

### Web 版本与升级

侧栏显示当前 Web 版本；Web 就绪后异步检查一次 GitHub 最新正式 Release，此后每小时检查一轮。仅当最新正式版本严格高于当前版本时，侧栏才显示「升级至 vX.Y.Z」：

- 容器部署点击后提示「当前为容器环境，请更新容器」，不执行页内升级。
- 独立部署（见 4.1）点击后先弹出确认框，确认后下载并校验升级包，原子切换版本并仅重启管理服务；升级后重新登录并通过一次性提示展示成功或失败结果，启动验证失败会自动回滚到旧版本。

## 4.1 独立部署（宿主机原生 + systemd --user）

除容器形态外，也支持在宿主机以普通用户直接运行 `runtime-manager`，复用宿主已有 Claude Code / Codex / DSH 配置与 `multica` CLI，daemon 由 `systemd --user`（`multica-daemon@<profile>.service`）独立托管，Web 重启不影响 daemon。原生模式通过 `MULTICA_NATIVE_MODE=1` 或 `MULTICA_DEPLOY_MODE=native` 显式启用，默认容器模式行为保持不变。

构建离线发布包：`scripts/build-standalone.sh --version <ver>`；安装：解压后执行 `./install-standalone.sh --version <ver> --offline`。也可以从 GitHub Release 直接下载 `multica-web-standalone-linux-amd64-<version>.tar.gz` 及 `.sha256` 校验后安装。详细目录布局、升级/回滚/卸载、CLI 离线安装、符号链接拒绝口径与安全边界见 [docs/standalone.md](docs/standalone.md)。

## 5. 配置与常用命令

### 常用环境变量

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `MULTICA_SERVER_URL` | `https://multica.ai` | Multica 服务地址 |
| `MULTICA_TOKEN` | 空 | Personal Access Token；留空时首次登录交互输入 |
| `MULTICA_WORKSPACE` | 空 | 指定工作区 slug；只有一个 workspace 时自动选择 |
| `MULTICA_PROFILE` | `main` | 容器内 Multica profile 名 |
| `WORKSPACE_DIR` | `$HOME/workspace` | 挂载到 `/workspace` 的宿主目录 |
| `MULTICA_WEB_MODE` | `0` | 设为 `1` 开启 Web 管理台 |
| `MULTICA_WEB_PORT` | `18443` | Web 管理台宿主回环端口 |
| `MULTICA_WEB_SCHEME` | `https` | 监听协议；设为 `http` 显式开启明文 HTTP（不加载证书） |
| `MULTICA_WEB_ALLOWED_HOSTS` | 空 | 允许访问管理台的额外 Host（逗号分隔 IP/域名，需匹配证书 SAN） |
| `MULTICA_WEB_ALLOWED_TARGETS` | 空 | 允许的非公网 HTTPS 目标及明文 HTTP 目标（逗号分隔；明文 HTTP 即使公网也须列入） |
| `MULTICA_WEB_MAGPIE_CA_FILE` | 空 | 追加信任的 Magpie 私有 CA PEM 路径（容器内） |
| `MULTICA_WEB_LISTEN` | `:8443` | Web 管理台容器内监听地址（原生模式默认 `127.0.0.1:18443`） |
| `MULTICA_NATIVE_MODE` / `MULTICA_DEPLOY_MODE` | 空 | 启用宿主机原生部署默认值（`MULTICA_NATIVE_MODE=1` 或 `MULTICA_DEPLOY_MODE=native`） |
| `MAGPIE_BASE_URL` | 空 | Magpie 网关根地址；设置后渲染模型与 MCP（Web 接管模式以页面保存值为准） |
| `MAGPIE_API_KEY` | 空 | Magpie 密钥（Web 接管模式由任务 wrapper 按任务注入，不依赖此变量） |
| `MAGPIE_DEFAULT_MODEL` | 空 | 希望三个工具默认选中的模型（须与 `/v1/models` 的 `id` 完全一致） |
| `DEEPSEEK_API_KEY` | 空 | DSH 内置 `deepseek-official` provider 密钥 |
| `GH_TOKEN` | 空 | GitHub token，写入容器 `gh` 配置并用于 HTTPS Git |
| `MULTICA_DSH_PROFILE_BUNDLE` | `/opt/dsh-bundle/dsh-runtime.tgz` | DSH runtime bundle 路径；设为空禁用自动安装 |
| `MULTICA_HARNESS_DIR` | 镜像内用户目录 | Harness 版本与配置状态目录 |
| `MULTICA_HARNESS_IMAGE_DIR` | `/opt/multica-harness/initial` | 镜像预装工具版本目录（离线恢复来源） |
| `MULTICA_VERSION` | `0.17.1` | 仅 `prepare.sh` 使用的 Multica CLI 版本覆盖 |

完整说明见 [运维、配置与部署](docs/operations.md) 与 [`.env.example`](.env.example)。

### 常用命令

```bash
docker compose ps
docker compose logs -f
docker compose exec runtime bash
docker compose run --rm runtime login
docker compose run --rm runtime shell
docker compose down
```

## 6. 常见问题（FAQ）

### 首次登录与多个 workspace 怎么处理？

- 在 `.env` 填 `MULTICA_TOKEN`，或运行 `./start.sh`、`docker compose run --rm runtime login` 按提示粘贴 token。
- 只有一个 workspace 时自动选择；有多个时用 `MULTICA_WORKSPACE` 指定 slug，或在 Web 管理台「Multica」页预览并切换。

### 忘记 Web 管理口令或口令/摘要损坏怎么办？

- 首次生成的管理口令保存在宿主机 `data/web-host/admin-password.txt`（0600，不挂载进容器）；可按第 4 节的 `docker run --log-driver none --user 1000:1000` 命令读取。
- 缺少摘要或需要检查已有文件时，运行显式 `web-init`（不会覆盖已有文件）：

```bash
docker compose -f docker-compose.yml -f docker-compose.web.yml --profile web-init run --rm --no-deps web-init
```

- 需要更换管理员口令时显式轮换并重启管理服务：

```bash
docker compose -f docker-compose.yml -f docker-compose.web.yml --profile web-init run --rm --no-deps web-init web-init --rotate-admin-password
docker compose -f docker-compose.yml -f docker-compose.web.yml up -d --force-recreate runtime
```

轮换后需重启才生效；重启前旧口令和既有会话仍可用。`state.json` 不会被 `web-init` 改写，完整恢复规则见 [Web 安全、状态与恢复](docs/web-security.md#web-init-与恢复轮换)。

### 为什么 Web 管理台打不开或显示 421？

- 管理台默认只监听容器内 `8443`，Compose 发布到 `127.0.0.1:${MULTICA_WEB_PORT:-18443}`，且只接受回环 Host（`localhost`、`127.0.0.1`、`[::1]`）；内网 IP/域名需列入 `MULTICA_WEB_ALLOWED_HOSTS`，未列出的 Host 返回 421。默认 HTTPS；内网需要明文时显式设置 `MULTICA_WEB_SCHEME=http`（不加载证书，Cookie 去掉 Secure 与 `__Host-` 前缀，Host/Origin 校验仍生效）。
- 已有部署新增内网 Host 后，先把 `MULTICA_WEB_ALLOWED_HOSTS` 写入 `.env`（或从当前 shell 导出），普通 `web-init` 不会覆盖旧证书：请显式运行 `docker compose -f docker-compose.yml -f docker-compose.web.yml --profile web-init run --rm --no-deps web-init web-init --rotate-certificate`，再执行 `docker compose -f docker-compose.yml -f docker-compose.web.yml up -d --force-recreate runtime` 生效（口令、摘要、主密钥与状态不变）。
- 从另一台机器访问时使用 SSH 本地端口转发（`ssh -L 18443:127.0.0.1:18443 <user>@<host>`）；若管理台发布到了非回环地址，可在部署主机用 `socat` 转发回环端口：

```bash
socat TCP-LISTEN:18443,bind=127.0.0.1,reuseaddr,fork TCP:192.168.1.10:18443
```

证书默认含回环及 `MULTICA_WEB_ALLOWED_HOSTS` 对应 SAN，浏览器首次访问需信任自签名证书；详见 [监听地址与端口访问](docs/web-security.md#监听地址与端口访问)。

### Magpie 地址、密钥或模型不生效？

- 确认 `MAGPIE_BASE_URL` 是 HTTP 或 HTTPS 根地址（支持 HTTP / HTTPS，带 `/v1` 也可以）且 `MAGPIE_API_KEY` 已配置；回环或未指定地址（如 `127.0.0.1`、`localhost`）会被拒绝。接管模式下明文 HTTP 目标即使解析到公网地址也必须逐字列入 `MULTICA_WEB_ALLOWED_TARGETS`（会明文传输 PAT 或 Magpie 密钥），非公网 HTTPS 目标也需列入；继承模式中已有的环境变量地址视为已核准。
- Web 接管模式下，任务密钥由受管 daemon 的 wrapper 按任务注入；若同步页显示「需重新同步」或「不可用」，请检查 DSH/Codex 配置回读地址是否与当前网关一致，并重新同步工具配置。同目标换钥无需重新同步；网关变化、同步失败、禁用或解密失败会阻断受影响工具且不会回退 Compose 环境变量。
- 只读密钥只能查看信息和用量，不能在配置同步写入；在 Web「Magpie」页刷新页面或在配置同步页来源卡片点击「重试」，并检查私有 CA（`MULTICA_WEB_MAGPIE_CA_FILE`）。
- 失败时页面会显示原因与下一步；渲染与失败分类细节见 [Web 管理台](docs/web-console.md) 和 [运维、配置与部署](docs/operations.md#magpie-模型与-mcp-集成)。

### 配置同步显示「暂不能写入」或「部分完成」？

- 「暂不能写入」表示文件无法解析、无法安全修改、路径越界、目录不可写或存在凭据冲突；单个工具受阻不影响其他工具，按原因修正后重新预览即可。
- 「部分完成」表示至少一个工具可用，但模型列表没取到或部分内容未写入；页面会列出未完成项和下一步。写入前会回读校验，失败时恢复原文件并如实显示。

### Harness 页面显示版本不可用或任务发现不一致？

- Harness 页面展示的当前版本来自镜像预装版本目录或用户安装版本；如果某工具不可执行，先确认对应文件存在且有执行权限，或在「管理版本」中切换到其他已发布版本。
- 「任务发现」显示 daemon 实际注册/发现的运行时：daemon 未运行或尚未注册时页面会给出重启提示；重启 daemon 后重新探测即可。DSH 还会校验与当前 Multica DSH 插件的版本兼容性，不兼容时按页面提示切换兼容版本后重启 daemon。

### 容器重建后 Claude Code 的 MCP 配置丢失？

- Claude Code 的 user-scope MCP 配置在容器内 `~/.claude.json`，不在宿主挂载中，容器重建后会丢失；同步页检测到已同步标记但文件缺失或条目不一致时会显示黄色提示。
- 在「配置同步」勾选 Claude Code 的 MCP，重新预览并确认写入（每次写入都需单独勾选授权）；写入并回读成功后提示自动消失。

### 如何升级镜像或更换 Multica CLI 版本？

```bash
./scripts/prepare.sh --force
docker compose build
docker compose up -d
```

需要覆盖 Multica CLI 版本（默认 `0.17.1`）时：

```bash
MULTICA_VERSION=<version> ./scripts/prepare.sh --force
docker compose build
docker compose up -d
```

镜像发布到 Docker Hub 的步骤见 [运维、配置与部署](docs/operations.md#发布镜像github-actions)。

### 离线构建失败或缺少素材？

- 首次执行 `./scripts/prepare.sh` 需要联网；之后 `docker compose build` 只读 `offline/` 本地素材，apt 使用 `--network=none` 和本地 `.deb`。
- 版本与 SHA-256 锁定在 `scripts/versions.env`；Go vendor 缓存会按依赖和 import 变化自动重建。失败时会保留旧缓存并输出备份路径，先查看日志中的原因再重试。

### Linux 上目录权限或 UID 1000 不匹配怎么办？

- 容器以 `UID 1000` 运行。Web 模式的 `secrets` 父目录及 `data/web-host`、`secrets/web`、`secrets/web-tls`、`data/web` 应为 `1000:1000`、0700；`start.sh` 不会改动已存在目录，只按规则告警。
- 需要管理员准备目录时执行：

```bash
install -d -o 1000 -g 1000 -m 0700 \
  secrets data/web-host secrets/web secrets/web-tls data/web
```

准备后重新运行 `./start.sh`；完整规则见 [Linux UID 规则](docs/web-security.md#linux-uid-规则)。

## 7. 更多文档

| 文档 | 内容 |
| --- | --- |
| [Web 管理台：页面与交互](docs/web-console.md) | 页面结构、启动自动渲染、配置同步、重启自动核对、Claude MCP 丢失提示 |
| [Web 管理台：安全、状态与恢复](docs/web-security.md) | 运行锁、状态与接管标记、`web-init`/口令轮换、UID 规则、TLS/私有 CA、端口访问与安全行为 |
| [运维、配置与部署](docs/operations.md) | 离线素材与版本锁、镜像内容与挂载、GPU、`gh`、DSH profile、Magpie 配置、更新与镜像发布 |
| [独立部署](docs/standalone.md) | 宿主机原生独立部署、systemd --user 托管、Web 页内升级与离线发布包 |
| [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) | 界面内联 SVG 图标来源与 Lucide 许可 |
