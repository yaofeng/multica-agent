# 独立部署（宿主机原生 + systemd --user）

本模式以普通用户身份在宿主机直接运行 `runtime-manager`，管理宿主已有的 Claude Code、Codex、DSH 配置与 Multica CLI / daemon，不启动独立容器，也不需要 root。现有容器 Web 模式（`child` 后端、默认路径与文案）保持不变；原生模式通过 `MULTICA_NATIVE_MODE=1` 或 `MULTICA_DEPLOY_MODE=native` 显式启用。

## 目录布局

| 用途 | 路径 |
|---|---|
| 程序版本目录 | `~/.local/lib/multica-web/<version>/`（`current` 软链指向当前版本） |
| 命令入口 | `~/.local/bin/runtime-manager`、`render-config`、`multica-codex-wrapper`、`multica-dsh-wrapper` |
| 配置与机密 | `~/.config/multica-web/`、`secrets/`（0700 / 0600）、`admin-password.txt`、`env` |
| 状态目录 | `~/.local/share/multica-web/state.json` 与锁文件（0700） |
| systemd unit | `~/.config/systemd/user/multica-web.service`、`multica-daemon@.service` |
| Multica CLI | 优先复用宿主 `PATH` 中的 `multica` 或 `MULTICA_CLI_PATH`；可安装到 `~/.local/bin/multica` |
| 运行工作区 | `~/.multica-runs` |

## 宿主工具前置条件

独立部署复用宿主机已有的 Claude Code、Codex 与 DSH；三者都可独立启用，未安装的工具在概览与 Harness 页面显示「未安装」，不影响其他工具和 Multica daemon。

使用 DSH 时，除宿主 `dsh` 可执行文件外，还必须有一个合法的 `multica` profile（默认 `~/.dsh/profiles/multica/`，可用 `DSH_HOME` 覆盖）：

- `package.json` 中存在 `dsh.profile.bundles`，且包含 `@multica-ai/dsh-runtime`：
  ```json
  {
    "name": "dsh-profile-multica",
    "private": true,
    "dsh": { "profile": { "bundles": ["@multica-ai/dsh-runtime"] } }
  }
  ```
- 该 bundle 已实际安装到 profile（`node_modules/@multica-ai/dsh-runtime/package.json` 存在）。
- 只有配置同步生成的 `cordis.patch.yml`、或只在 `dependencies` 里写 `@multica-ai/dsh-runtime` 都不算有效 profile：DSH 不会从 `dependencies` 加载运行时，安装/切换版本前的 `dsh --profile multica --probe` 校验会报 `profile "multica" does not exist`。
- 旧版 `dsh-profile-multica` bundle 不会自动迁移，需要手动备份并改到 `@multica-ai/dsh-runtime`。

`@multica-ai/dsh-runtime` 不在公共 npm 上，需要从 https://github.com/multica-ai/dsh-multica-runtime 按仓库说明构建本地 bundle（`.tgz`，包名为 `@multica-ai/dsh-runtime`；与 `scripts/prepare.sh` 相同，需要宿主已有 Node.js/pnpm）：

```bash
git clone --depth 1 https://github.com/multica-ai/dsh-multica-runtime.git
cd dsh-multica-runtime
pnpm install --frozen-lockfile --config.strict-dep-builds=false
pnpm build
mkdir -p /tmp/dsh-bundle && pnpm pack --pack-destination /tmp/dsh-bundle
# 产物：/tmp/dsh-bundle/multica-ai-dsh-runtime-<version>.tgz
```

然后二选一：

```bash
# 方式一：手动安装到 profile（dsh plugin 会处理 pnpm 依赖）
dsh plugin --profile multica add /path/to/multica-ai-dsh-runtime-<version>.tgz

# 方式二：交给 Web 在切换/安装 DSH 版本前自动安装
install -d ~/.config/multica-web
echo 'MULTICA_DSH_PROFILE_BUNDLE=/path/to/multica-ai-dsh-runtime-<version>.tgz' >> ~/.config/multica-web/env
systemctl --user restart multica-web.service
```

- 自动安装使用本地 `.tgz`，不会访问 GitHub；但 `dsh plugin` 若需解析 pnpm peer 依赖，可能访问 npm registry 或需要本机已有的 pnpm store。完全离线的主机请先按方式一在可联网环境/预置 pnpm store 后安装好 profile，再启动 Web。
- 未设置 `MULTICA_DSH_PROFILE_BUNDLE` 且 profile 缺失或不合法时，安装/切换会在 verify 阶段失败，清理暂存目录并保留当前版本软链与选择，页面给出上述修复指引；npm 下载/安装失败会单独显示为安装失败，与 profile 问题区分。
- `MULTICA_DSH_PROFILE_BUNDLE` 由 `~/.config/multica-web/env` 提供给 Web 服务进程；daemon 侧只读取宿主 profile，不需要重复设置。

## 从 GitHub Release 安装（推荐）

发布 `vX.Y.Z` 形式的 GitHub Release 时，`.github/workflows/docker-publish.yml`
中的 `standalone` job 会自动构建 linux/amd64 安装包，并把以下两个文件上传到该
Release 的 Assets（与 Docker 镜像发布 job 并行运行、互不阻塞）：

- `multica-web-standalone-linux-amd64-<version>.tar.gz`
- `multica-web-standalone-linux-amd64-<version>.tar.gz.sha256`

目标服务器无需本地编译，直接下载、校验并安装即可（`--offline` 使用包内由
`scripts/versions.env` 指定版本的 Multica CLI）：

```bash
VERSION=1.0.5
base="https://github.com/yaofeng/multica-agent/releases/download/v${VERSION}"
curl -fLO "${base}/multica-web-standalone-linux-amd64-${VERSION}.tar.gz"
curl -fLO "${base}/multica-web-standalone-linux-amd64-${VERSION}.tar.gz.sha256"
sha256sum -c "multica-web-standalone-linux-amd64-${VERSION}.tar.gz.sha256"
tar -xzf "multica-web-standalone-linux-amd64-${VERSION}.tar.gz"
cd "multica-web-standalone-linux-amd64-${VERSION}"
./install-standalone.sh --version "${VERSION}" --offline
```

## 构建离线发布包

构建阶段不联网：先执行 `scripts/prepare.sh` 生成 `offline/vendor` 与 `offline/bin/multica`（含版本戳），再运行：

```bash
scripts/build-standalone.sh --version 0.1.0 --arch amd64
```

产物：`dist/multica-web-standalone-linux-amd64-0.1.0.tar.gz` 与 `.sha256`。包内包含：

- `runtime-manager`（`CGO_ENABLED=0` 静态交叉编译）
- 可选离线 `multica`（来自 `offline/bin/multica`，含 `multica.version`）
- `install-standalone.sh`
- `systemd/multica-web.service`、`systemd/multica-daemon@.service` 模板
- `SHA256SUMS`、`VERSION`、`README.md`

`--arch arm64` 可构建其他架构；`--no-multica`/`--with-multica` 控制是否附带 CLI。

## 安装、升级与回滚

```bash
tar -xzf multica-web-standalone-linux-amd64-0.1.0.tar.gz
cd multica-web-standalone-linux-amd64-0.1.0
./install-standalone.sh --version 0.1.0 --offline
```

`install-standalone.sh` 会：

1. 将程序安装到 `~/.local/lib/multica-web/<version>` 并切换 `current` 软链；
2. 创建 `~/.local/bin` 下四个命令软链（`argv[0]` 分发保持兼容）；
3. 调用 `web-init` 初始化管理员口令、摘要、主密钥与 TLS 素材（**只补缺，不覆盖**已有机密）；
4. 若包内附带 `multica`，调用 `runtime-manager install-cli --offline-dir` 校验 SHA-256 后安装到 `~/.local/bin/multica`（已有非托管二进制会先备份为 `multica.bak.<时间戳>`）；
5. 渲染 systemd user unit 并尝试 `systemctl --user enable --now multica-web.service`。

常用参数：`--offline`（纯离线，要求包内附 CLI）、`--skip-cli`（不动宿主 CLI）、`--no-start`（只安装不启动）、`--profile <p>`（默认 `main`）、`--source-dir <dir>`。

无头服务器首次部署后执行一次：

```bash
sudo loginctl enable-linger "$USER"
```

确保退出登录后 `systemd --user` 服务与 daemon 常驻。Web 仅监听 `127.0.0.1:18443` 明文 HTTP，本机访问 `http://127.0.0.1:18443`；远程使用：

```bash
ssh -L 18443:127.0.0.1:18443 user@host
```

管理员口令位于 `~/.config/multica-web/admin-password.txt`（0600）。

**升级**：解压新版本目录，运行新版 `install-standalone.sh --version <new>`（同一套 `web-init` 只补缺），或手动原子切换 `~/.local/lib/multica-web/current` 后执行：

```bash
systemctl --user daemon-reload
systemctl --user restart multica-web.service
```

`multica-daemon@<profile>.service` 独立运行，升级或重启 Web 不会停止正在执行任务的 daemon。

**Web 页面内升级**：左侧栏同一行显示当前版本 `Web vX.Y.Z` 与升级入口（未注入版本号的本地构建显示 `Web dev` 并禁用自动升级）。Web 就绪后异步检查一次 GitHub 最新正式 Release，此后每小时一轮；请求失败后每隔 1 分钟重试，首次失败最多重试 3 次（共 4 次尝试），全部失败则静默保留上次成功结果。仅接受非草稿、非预发布的 `vX.Y.Z` 标签，按数字逐段比较且严格更高时才显示「升级至 vX.Y.Z」按钮。容器部署点击后弹出「当前为容器环境，请更新容器」提示弹窗且服务端拒绝执行；独立部署点击先弹出确认框，确认「立即升级」后才由服务端复核目标版本，下载并校验 `multica-web-standalone-linux-<arch>-<version>.tar.gz` 与 `.sha256`，仅提取 `runtime-manager` 并核对包内 `VERSION`，然后由独立的 `systemd --user` 临时任务原子切换 `current`、仅重启 `multica-web.service` 并验证新进程版本与可用性；启动验证失败会自动切回旧版本并重启。升级提交后提示服务将短暂重启；重新登录后通过一次性接口弹出一次实际升级结果（成功显示新版本号，失败显示原因并说明已回滚到原版本），展示后清除不再重复弹出；目录、密钥、状态和独立 daemon 保持不变。发布后资产尚未上传、架构不匹配、校验失败或无法确认受管安装时会说明原因并保持原版本。

**回滚**：把 `current` 软链指回上一版本目录并重启 `multica-web.service`；`state.json` 与 secrets 外置不受影响。

**卸载**：

```bash
systemctl --user disable --now multica-web.service
# 按需：systemctl --user disable --now multica-daemon@main.service
rm -f ~/.config/systemd/user/multica-web.service ~/.config/systemd/user/multica-daemon@.service
rm -f ~/.local/bin/runtime-manager ~/.local/bin/render-config ~/.local/bin/multica-codex-wrapper ~/.local/bin/multica-dsh-wrapper
```

默认保留宿主 `~/.claude`、`~/.codex`、`~/.dsh`、`~/.multica` 与 Web 配置/状态目录，不自动删除用户数据。

## 环境变量

| 变量 | 说明 | 原生模式默认 |
|---|---|---|
| `MULTICA_NATIVE_MODE` / `MULTICA_DEPLOY_MODE=native` | 启用原生宿主默认值 | 关闭 |
| `MULTICA_WEB_LISTEN` | 监听地址 | `127.0.0.1:18443` |
| `MULTICA_WEB_SCHEME` | `http` 或 `https` | `http` |
| `MULTICA_WEB_ALLOWED_HOSTS` | 额外 Host 白名单 | 仅回环名 |
| `MULTICA_DAEMON_BACKEND` | `systemd` 或 `child` | `systemd` |
| `MULTICA_DAEMON_UNIT` | daemon unit | `multica-daemon@<profile>.service` |
| `MULTICA_SYSTEMCTL` | systemctl 路径（可指向包装脚本） | `systemctl` |
| `MULTICA_DAEMON_ENV_FILE` | daemon 环境文件（0600，不含明文 PAT） | `~/.config/multica-web/daemon.env` |
| `MULTICA_CLI_PATH` | 指定宿主 `multica` 绝对路径 | `PATH` 探测 |
| `MULTICA_CLI_INSTALL_DIR` | CLI 安装目录 | `~/.local/bin` |
| `MULTICA_CLI_OFFLINE_DIR` | 离线 CLI 目录（`multica` + `SHA256SUMS`） | 未设置 |
| `MULTICA_CLI_DOWNLOAD_BASE_URL` | 在线下载基础 URL | GitHub release 地址 |
| `MULTICA_CODEX_WRAPPER_PATH` / `MULTICA_DSH_WRAPPER_PATH` | wrapper 路径 | `~/.local/bin/...` |
| `MULTICA_DSH_PROFILE_BUNDLE` | 本地 `@multica-ai/dsh-runtime` bundle `.tgz` 路径；设置后在 DSH 安装/切换前自动修复 `multica` profile | 未设置（仅给出手动指引） |

`~/.config/multica-web/env` 会被 `multica-web.service` 作为 `EnvironmentFile` 读取，可用于追加 `PATH`、`CODEX_HOME`、`DSH_HOME` 等宿主工具路径配置。

## Multica CLI 安装与版本门禁

```bash
runtime-manager install-cli --version 0.17.1                 # 在线下载已验证版本到 ~/.local/bin
runtime-manager install-cli --version 0.17.1 --offline-dir DIR  # 离线目录含 multica 与 SHA256SUMS
```

- 只允许安装 `VerifiedMulticaCLIVersions` 白名单中的版本；未知版本直接拒绝且不访问网络。
- 在线下载地址为 `<base>/v<ver>/multica-cli-<ver>-linux-amd64.tar.gz`，校验 `--version` 后原子安装，并写入两行 `multica.version`（版本 + SHA-256）。
- 离线安装校验 `SHA256SUMS`（若存在 `multica.version` 还校验版本与哈希一致），全程不联网。
- 宿主 CLI 不在白名单时，Web 只读状态/同步仍可用，登录前给出拦截原因与安装提示。

## daemon 托管与外部 daemon

- `multica-daemon@<profile>.service` 运行 `multica --profile %i daemon start --foreground --no-auto-update`。
- Web 的 `DaemonRunner` 在原生模式使用 `systemctl --user show/start/stop`，以 unit 的 `MainPID` 作为受管 daemon 身份；Magpie Key Broker 校验 wrapper 调用者是否为该 `MainPID` 的后代。
- 停止/重启 Web 服务不会 stop daemon unit；升级 Web 不中断任务。
- 若 `multica daemon status` 显示有外部 daemon 在运行（unit 未激活），页面标记“运行中（外部）”，停止/重启按钮不会误停外部进程；需先在原终端停止外部 daemon 再由本页托管启动。
- 设备名称默认取启动配置 `MULTICA_DAEMON_DEVICE_NAME`（旧版 unit 为 `--device-name`），Web 页面保存的修改写入 `state.json`：systemd 后端写入 `daemon.env` 的 `MULTICA_DAEMON_DEVICE_NAME`（遇到旧版带 `--device-name` 的 unit 会同时改写该参数并 `daemon-reload`），child 后端通过启动参数 `--device-name` 传入。

## Harness 配置与权限

- 复用现有 `render.Plan`、confirm token、`render.Apply`（暂存/原子 rename/回读/失败回滚）与接管对账逻辑。
- 已有目录（如 `~/.claude`、`~/.codex`、`~/.dsh`、`~/.multica/profiles/<profile>`）保留原权限，Web 只对新建目录设 0700；Web 自有 secrets/TLS/状态目录仍收紧为 0700。
- 目标文件或受控链路上的目录为符号链接时，以 `RefusalPath` 拒绝，页面在预览与同步前提示“检测到符号链接路径，为避免越界写入已拒绝同步”，不跟随、不替换链接，链接与目标文件的内容、mtime、权限保持不变。
- 原生模式下概览卡片展示配置目录可写状态，移除/改写“容器重建后配置丢失”等容器文案。

## 安全边界

- 仅回环监听；HTTP 模式下仍启用管理员口令 + digest、登录限流、会话超时、CSRF、Origin 同源校验、一次性 confirm token 与 Host 白名单。
- 路径白名单只覆盖 `~/.claude/settings.json`、`~/.claude.json`、`$CODEX_HOME`、`$DSH_HOME`、`~/.multica/profiles`、`WorkspacesRoot` 与 Web 数据目录；拒绝符号链接与非普通文件。
- 不修改 `/usr/local/bin`；不 root 运行；`systemd` unit 启用 `NoNewPrivileges=true` 与 `PrivateTmp=true`，不使用 `ProtectHome`/`ProtectSystem=strict` 以免阻断宿主 Harness 配置。
- 已知边界：宿主终端直接执行 `multica` 不经过 `runtime.lock` 与 `runtime-gate`；避免与 Web 同步/登录写事务并发手工修改同一 profile。
