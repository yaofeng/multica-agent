# Multica runtime（Ubuntu + GPU + Claude Code / Codex / DSH）

用 `ubuntu:24.04` 作为基础镜像，把 Multica CLI 和三个 AI 编码工具
（Claude Code、Codex、DSH）预先放进去，用 Docker Compose 在本机启动一个
Multica runtime。首次启动时完成 Multica 登录。

构建阶段**不联网**：所有需要下载的内容由 `scripts/prepare.sh` 先在宿主机上
下载好，Dockerfile 只做 `COPY` 和本地安装（apt 使用 `--network=none` 和本地
`.deb`）。

## 目录

```
.
├── Dockerfile              # 离线构建：本机 deb + node + npm CLIs + multica 二进制
├── docker-compose.yml      # GPU、/workspace 挂载、宿主 CLI 配置挂载
├── .env.example            # 复制为 .env 后填 token
├── start.sh                # 构建 -> 首次登录 -> 启动 -> 跟随日志
├── scripts/
│   ├── prepare.sh          # 在宿主机下载全部离线素材
│   ├── packages.txt        # 需要安装的 Ubuntu 包
│   └── entrypoint.sh       # 登录 / workspace 选择 / 前台 daemon
├── offline/                # prepare.sh 下载的素材（已在 .gitignore 中）
└── data/multica/           # 容器内 ~/.multica 的持久化目录
```

## 前置条件

- Linux（本机为 Ubuntu 24.04, x86_64）
- Docker + Docker Compose v2/v5
- NVIDIA 驱动 + `nvidia-container-toolkit`（`docker run --gpus all ... nvidia-smi` 能跑通）
- 宿主 `~/workspace`（本机为 `/data/yaofeng/workspace`）
- 宿主机上已有 `~/.claude`、`~/.codex`、`~/.dsh`（镜像运行时会挂载进去）
- 首次执行 `prepare.sh` 需要外网，以及宿主机的 `git`、`node`/`npm`
  （本机 node v26；`prepare.sh` 用 npm 下载 CLI、用 pnpm 构建 DSH bundle）
- 之后构建可完全断网

## 快速开始

### 1. 宿主上下载离线素材（只做一次，联网）

```bash
./scripts/prepare.sh          # 已有素材会跳过；--force 强制重新下载
```

下载内容：

| 内容 | 位置 | 说明 |
| --- | --- | --- |
| Ubuntu `.deb` | `offline/debs/` | 在临时 `ubuntu:24.04` 容器里按基础镜像解析依赖，走 USTC 镜像 |
| Node.js 24.24.0 | `offline/node-v24.24.0-linux-x64.tar.xz` | DSH 要求 Node >= 24.9 |
| claude / codex / dsh / pnpm | `offline/npm-global/` | `npm install -g --prefix`，含原生二进制 |
| Multica CLI | `offline/bin/multica` | GitHub Release `linux-amd64` |
| DSH runtime bundle | `offline/dsh-bundle/dsh-runtime.tgz` | 从 `multica-ai/dsh-multica-runtime` 源码在本机 `pnpm build && pnpm pack` |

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
`ubuntu` 用户（UID/GID 1000，和宿主用户一致，`/workspace` 可写）。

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
| `~/workspace`（`/data/yaofeng/workspace`） | `/workspace` | 工作区，agent 的 run 目录在 `/workspace/.multica-runs` |
| `./data/multica` | `/home/ubuntu/.multica` | Multica profile：token、daemon id、run 元数据；**丢失需重新登录** |
| `~/.claude` | `/home/ubuntu/.claude` | Claude Code 配置与凭据（读写） |
| `~/.codex` | `/home/ubuntu/.codex` | Codex 配置与凭据（读写） |
| `~/.dsh` | `/home/ubuntu/.dsh` | DSH 配置与凭据（读写） |

三个 CLI 直接复用宿主机上的登录/配置，镜像本身不含任何密钥。若希望容器完全
独立，把 compose 里这三个挂载改成 `./data/claude` 等空目录再重新登录即可。

需要 git 身份或 SSH key 时，取消 compose 里 `~/.gitconfig`、`~/.ssh` 两行注释。

## 容器内包含的工具

| 工具 | 版本来源 |
| --- | --- |
| `multica` | GitHub Release（prepare 时确定，默认最新） |
| `node` / `npm` | Node 24.24.0 |
| `claude` | `@anthropic-ai/claude-code`（含原生二进制） |
| `codex` | `@openai/codex`（含 linux-x64 原生二进制） |
| `dsh` | `@deepseek-ai/dsh` |
| `pnpm` | 供 DSH 安装 Multica runtime profile 使用 |
| 常用工具 | git/git-lfs、curl、jq、ripgrep、python3、build-essential、tmux、bubblewrap 等 |

检查：

```bash
docker compose exec runtime bash -lc \
  'multica version; claude --version; codex --version; dsh --version'
```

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

## 常用命令

```bash
docker compose ps
docker compose logs -f
docker compose exec runtime bash          # 进容器（直接 exec，不经过 entrypoint）
docker compose run --rm runtime login     # 重新登录
docker compose run --rm runtime shell     # 不启动 daemon，直接进 shell
docker compose down                       # 停止（保留 ./data 与挂载）
```

## 排错

- **容器里连不上 multica.ai / registry**：宿主用了 tailscale/fake-ip DNS
  （`198.18.x.x`），Docker bridge 网络路由不到。compose 已固定
  `dns: 223.5.5.5`（只留一个，多个 resolver 会回退到 fake-ip）；如果环境
  不同，改成可用的 DNS 或使用 `network_mode: host`。
- **登录失败**：确认 token 未过期、`MULTICA_SERVER_URL` 与 token 所属实例一致。
  可用 `docker compose exec runtime multica workspace list` 检查（`auth status`
  只打印状态、退出码始终是 0）。
- **daemon 没有 runtime**：`docker compose exec runtime multica daemon status`
  查看每个工具被跳过的原因；确认 `claude`/`codex`/`dsh` 在容器里能直接运行。
- **Claude 的 hooks 报宿主路径不存在**：`~/.claude/settings.json` 是直接从宿主
  挂进来的，里面的 hook/plugin 路径都是宿主路径。如需干净环境，改为挂载
  `./data/claude` 并在容器内重新配置。
- **改了 prepare 的包列表**：`./scripts/prepare.sh --force && docker compose build`。

## 更新

```bash
# 更新 CLI 版本（默认取 npm/ GitHub 最新）
MULTICA_VERSION=0.14.3 ./scripts/prepare.sh --force
docker compose build
docker compose up -d
```