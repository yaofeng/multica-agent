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
├── .github/workflows/
│   └── docker-publish.yml  # 打 vX.Y.Z tag 后自动构建并推送 Docker Hub
├── Dockerfile              # 两阶段离线构建：Go 工具链编译 runtime-manager，运行镜像只带二进制
├── docker-compose.yml      # GPU、/workspace 挂载、宿主 CLI 配置挂载（经典模式，不变）
├── docker-compose.web.yml  # 可选 Web 管理台覆盖层：回环端口、secrets/web 与 secrets/web-tls 只读目录、独立 web-init 服务
├── .env.example            # 复制为 .env 后填 token
├── start.sh                # 构建 -> 首次登录/Web 初始化 -> 启动 -> 跟随日志
├── cmd/
│   ├── runtime-manager/    # 单一二进制：render-config、web-init、serve 子命令
│   └── magpie-verify/      # 镜像验证辅助程序，仅由测试导出，不进入运行镜像
├── internal/
│   ├── render/             # Magpie 模型/MCP 渲染与配置合并逻辑（Go）
│   └── web/                # 管理入口：HTTPS、会话/CSRF、状态存储、概览
├── scripts/
│   ├── prepare.sh          # 在宿主机下载全部离线素材并生成 Go vendor
│   ├── packages.txt        # 需要安装的 Ubuntu 包
│   └── entrypoint.sh       # 经典模式（登录/workspace/daemon）或 Web 模式（tini + serve）
├── tests/                  # 固定夹具、Go 单测与 Shell/Compose/镜像验证脚本
├── THIRD_PARTY_NOTICES.md  # 界面内联 SVG 图标来源与 Lucide 许可全文
├── offline/                # prepare.sh 下载的素材（已在 .gitignore 中）
├── data/multica/           # 容器内 ~/.multica 的持久化目录
├── data/web/               # Web 状态目录（仅 Web 模式，0700；state.json + 锁文件，0600）
├── data/web-host/          # 宿主保管的管理口令原值 admin-password.txt（仅 Web 模式，0700/0600，不挂载）
└── secrets/                # secrets/web（web_admin_digest、web_master）与 secrets/web-tls（admin.crt、admin.key），0700/0600
```

## 前置条件

- x86_64 Linux 主机
- Docker + Docker Compose v2/v5
- NVIDIA 驱动 + `nvidia-container-toolkit`（`docker run --gpus all ... nvidia-smi` 能跑通）
- 宿主机上的工作区目录（默认 `$HOME/workspace`，可用 `WORKSPACE_DIR` 指定）
- 宿主机上已有 `~/.claude`、`~/.codex`、`~/.dsh`（镜像运行时会挂载进去）
- 首次执行 `prepare.sh` 需要外网，以及宿主机的 `git`、`node`/`npm`
  （`prepare.sh` 用 npm 下载 CLI、用 pnpm 构建 DSH bundle）
- 之后构建可完全断网

## 快速开始

### 1. 宿主上下载离线素材（只做一次，联网）

```bash
./scripts/prepare.sh          # 已有且版本匹配的素材会跳过；--force 强制重新下载
```

下载内容：

| 内容 | 位置 | 说明 |
| --- | --- | --- |
| Ubuntu `.deb` | `offline/debs/` | 在临时 `ubuntu:24.04` 容器里按基础镜像解析依赖，走 USTC 镜像 |
| Node.js 24.24.0 | `offline/node-v24.24.0-linux-x64.tar.xz` | DSH 要求 Node >= 24.9；版本、架构和 SHA-256 锁定在 `scripts/versions.env`，缓存命中只做本地校验 |
| claude / codex / dsh / pnpm | `offline/npm-global/` | `npm install -g --prefix`，含原生二进制 |
| Multica CLI | `offline/bin/multica` | GitHub Release `linux-amd64`；默认固定 0.17.1（版本锁定在 `scripts/versions.env`），显式设置 `MULTICA_VERSION=<版本>` 可覆盖；暂存二进制仅在报出的版本与本次请求一致时复用；仅当本机无法执行暂存二进制（没有执行位，或探测退出码为 126/127）时才比较同目录 `multica.version` 版本戳（首行版本、次行二进制 SHA-256），版本或摘要不一致时重新下载。能执行但读不出版本不会回退到版本戳；下载解压后会先在当前宿主机探测新二进制，探测退出码 126/127 是否视为错误由 `MULTICA_EXEC_CHECK` 控制：默认 `auto` 仅在 Linux x86_64 上要求可执行（失败即报错并保留原有二进制和版本戳），`require` 在任何宿主机都要求可执行，`skip` 只告警并接受；取值区分大小写，只接受小写的 `auto`、`require`、`skip`，其他值（包括大写）会直接报错退出，不会下载或接受二进制；`--force` 不绕过该检查，报错会列出常见原因（noexec 挂载、缺少动态加载器或 glibc 过旧、受限沙箱）。允许接受不可执行的下载时告警并写入请求版本及二进制 SHA-256；非 126/127 的探测失败，或能执行但版本不一致、读不出版本时同样报错并保留原有二进制和版本戳。安装成功后写入两行版本戳；经版本戳复用时日志会注明本机未执行该二进制 |
| GitHub CLI | `offline/gh/gh_*.deb` | 官方 release Debian 包，构建时由 apt 本地安装；默认 2.107.0 的版本、架构和 SHA-256 锁定在 `scripts/versions.env`。自定义 `GH_VERSION` 需提供可信的 `GH_SHA256`，或首次联网取得官方校验清单并在验证成功后按版本和架构原子保存摘要 |
| DSH runtime bundle | `offline/dsh-bundle/dsh-runtime.tgz` | 从 `multica-ai/dsh-multica-runtime` 源码在宿主机 `pnpm build && pnpm pack` |
| Go 工具链 1.27.5 | `offline/go/go1.27.5.linux-amd64.tar.gz` | 官方 linux-amd64 tarball，版本、架构与 SHA-256 锁定在 `scripts/versions.env`（复用缓存也校验） |
| Go vendor | `offline/vendor/` | 在临时 `ubuntu:24.04` 容器里按 go.mod/go.sum 执行 `go mod download && go mod verify && go mod vendor`；依赖或 `cmd/`、`internal/` 下 Go 源码变化会自动重建 |

Go、Node 与默认 gh 的版本、架构和 SHA-256 统一锁定在 `scripts/versions.env`，由
`scripts/prepare.sh`、`Dockerfile`、`start.sh` 和 `tests/verify-image.sh` 共用；不能用
环境变量覆盖（否则 Dockerfile `COPY` 的固定 tarball 路径会与实际下载文件不一致）。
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

## Web 管理台（可选，显式开启）

不开 Web 时行为与之前完全一致，`docker-compose.yml`、`entrypoint.sh` 的旧模式、
首次登录和多配置流程都不需要任何额外设置。Web 模式必须显式开启：

```bash
cp .env.example .env
# 编辑 .env，设置：
# MULTICA_WEB_MODE=1
# MULTICA_WEB_PORT=18443   （可选，宿主机回环端口，默认 18443）
./start.sh
```

开启后 `start.sh` 会：

1. 传入 `-f docker-compose.yml -f docker-compose.web.yml` 叠加 Web 覆盖层（基础
   `docker-compose.yml` 不变，不开 Web 的用户不会发布端口或挂载 Web 路径）；
2. 创建宿主目录（共享父目录 `secrets` 缺失时仅创建，不初始化其属主/模式；本次
   新建的 Web 专用叶目录 `data/web-host`、`secrets/web`、`secrets/web-tls`、
   `data/web` 一律 `chmod 700`，在 root 下还 `chown 1000:1000`，在宿主 UID 1000
   下只设 0700；若由既非 root 也非 UID 1000 的用户新建，则保留当前用户属主、
   将模式设为 0700，并立即告警属主为当前用户、Linux 容器内 UID 1000 可能无法
   写入并指向管理员准备命令，不拒绝启动也不 `chown`。**任何已存在目录都只核对
   和按规则告警，不 `chmod`/`chown`，root 运行也一样**，见下文 UID 规则），并判断
   是否首次初始化：**仅当 `data/web-host`、`secrets/web`、`secrets/web-tls`、
   `data/web` 四个 Web 目录都能检查且均为空**时，才通过覆盖层里的独立 `web-init`
   Compose 服务执行初始化；普通文件（非符号链接）`secrets/web/multica_pat` 是
   可选注入文件，`start.sh` 不要求也不创建、只在首次判定时忽略它；普通文件
   `data/web-host/.web-init.lock` 是 `web-init` 与口令轮换创建并保留的部署锁
   （0600、永不删除），`start.sh` 既不要求也不创建它，只在首次判定时忽略它；
   它们都不算 Web 初始化产物。已有任何 Web 初始化文件或目录内容的部署都按已知
   部署处理：缺失口令、摘要或主密钥时只告警并提示恢复/显式轮换，绝不自动重发
   口令、重建摘要或重新生成 state 主密钥；常规启动也从不写口令或摘要；
3. 跳过强制 `multica login`，`docker compose up -d` 启动服务并跟随日志。入口在
   Web 模式下只清理空环境变量、初始化 gh，然后由 `tini` 托管
   `runtime-manager serve`；Web 管理台提供概览、Multica 连接/登录/工作区/daemon
   与运行锁/接管标记。管理台采用左侧固定导航（概览、Multica、Magpie、工具同步）与
   底部运行状态；宽度不超过 1100px 时多栏卡片与多栏区改为单栏、侧栏保留。界面内联 SVG
   图标来自 Lucide，使用的 symbol id、对应图标名与许可全文见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。
   状态圆点为 8×8 圆形 `.dot`、状态灯为 9×9 `.led`，不加内边距或边框；黄/红/通知的
   盒模型样式只作用于容器，不套在圆点或状态灯上。
   概览页头下方只显示状态存储与 Multica 通知，概览的「运行正常」不显示通知条；
   「已停用」用信息色 `.hero.info` 和信息图标，其余警示用黄色 `.hero`。三块摘要为
   daemon、最近登录、最近同步（按运行/成功、异常/失败、停止/无记录/尚未同步分别显示
   绿、黄、灰状态圆点），下方为 Multica、Magpie、容器、命令行工具四张主卡片（只读
   状态存储卡片按需保留）。管理台自身展示的时间（概览标题行、概览最近登录、Multica
   最近登录）统一按服务进程时区显示：当年为 `MM-DD HH:MM`，跨年为
   `YYYY-MM-DD HH:MM`，完整精确时间放在 `title` 属性，无法解析的原始时间按原样显示；
   Magpie 网关返回的查询/刷新时间和 API 原始时间字段保持不变。
   Multica 与 Magpie 的「修改连接」都在各自页面的连接卡片内，以右侧抽屉面板打开，焦点
   进入面板，抽屉打开期间页面其余部分设为 `inert`、不可聚焦或点击；Tab / Shift+Tab
   在抽屉内可聚焦元素间首尾循环（焦点在抽屉外或 `document.body` 时进入首项/末项，只有
   一个可聚焦元素时停在原处），确认框或未保存对话框打开时不处理抽屉 Tab 循环。Esc
   只关闭最顶层：确认框打开时先关闭确认框而不连带关闭抽屉；关闭抽屉会取消它打开的
   确认框。Esc、遮罩或取消关闭抽屉；有未保存修改时先确认「放弃修改 / 继续编辑」，关闭时
   先恢复页面再把焦点交还打开按钮，关闭后不保留草稿；两页在抽屉有未保存修改时离开
   页面都会弹出浏览器提示（无修改不提示）。抽屉预览拒绝/失败使用警告色 `.warn`（不再
   用蓝色 `.notice`），点击「保存连接」先清除预览，只在仍有错误时显示红色错误；保存
   确认后若抽屉已关闭或草稿已变化则不再提交保存。Magpie 模型目录支持在页面前端搜索
   过滤表格，不发送额外请求；破坏性操作确认框默认焦点在取消。
   登录页只显示管理凭据表单，不显示容器或服务信息。管理监听完成
   绑定后，启动流程按 Magpie 模式决定是否自动
   渲染工具配置：继承模式且设置了 `MAGPIE_BASE_URL` 时复用旧入口的同一渲染器
   自动配置 DSH、Codex：环境变量与地址处理保持不变，HTTP 客户端仍使用渲染器
   默认客户端（遵循标准 `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY`、10 秒超时、
   TLS ≥ 1.2、不跟随重定向），仅跳过 Claude 的两个文件（`~/.claude/settings.json`
   与 `~/.claude.json`，避免明文写入密钥）并让请求随管理服务退出而取消；无效的
   `MAGPIE_BASE_URL` 不会被 Web 目标校验预拒绝，由渲染器告警并归为地址无效的启动失败。
   启动自动配置的每个工具步骤分三种结果：配置完成、已写入配置但有内容没有完成（例如
   Codex 缺内置模板时回退、Codex 凭据冲突，或 DSH 跳过不安全 profile 但仍写入了其他配置）、
   没有配置完成（例如 DSH 只跳过不安全 profile 且没有写入任何文件）；页面按实际工具名
   显示，例如「Codex 已写入配置，但有内容没有完成」。整体结果
   分三种状态：全部工具配置完成且模型列表取到归成功（沿用原有页面文案）；
   至少一个工具可用（配置完成或已写入但有内容没完成）但模型列表没取到或还有内容没完成归
   「部分完成」，页面先列可用工具再列未完成项（例如「DSH、Codex 已配置；模型列表没有取到，
   可用模型清单没有更新。」「DSH 已配置；Codex 已写入配置，但有内容没有完成。」
   「DSH 已配置；Codex 没有配置完成。」），并保留「重试」；重试时已一致的文件不会重写，
   显示与第一次相同。部分完成在页面上使用警告色（`warn`，`role="status"`），失败仍为
   红色错误（`error`，`role="alert"`）。没有任何工具可用（包括地址无效）归失败。失败和
   部分完成的原因使用中文分类（地址无效、模型列表没有取到、某个工具写入失败、某个工具
   配置不完整、内部错误），渲染器原始告警清洗后作为第二行「详情：」附在分类原因后，不再
   单独充当原因。只有模型列表没取到时，部分完成的下一步为「工具已可使用。请检查 Magpie
   网关的地址、密钥与模型列表接口后重试，重试不会重复写入。」；有工具没完成时（写入失败
   或已写入但不完整），下一步为「已写入的工具可以使用。请按「详情」检查没有完成的工具的
   配置目录；模型列表也没有取到时，再检查 Magpie 网关的地址、密钥与模型列表接口。处理后
   重试，重试不会重复写入。」。接管、停用或需人工恢复时不拉取模型、不写任何工具文件；
   渲染失败不阻塞管理页、登录或 daemon。渲染器调用外层有 recover 保护：发生 panic 时记录
   归为内部错误，堆栈只写 stderr，管理服务保持存活、渲染锁释放且可重试。启动被阻止的情况
   （运行锁被占用、人工恢复、状态存储只读等）同样记录为可在页面看到的失败状态（分类、原因
   和下一步）。从接管/停用恢复继承配置时，锁释放并提交恢复结果后会立即自动执行一次启动
   自动配置（与启动同一路径，不阻塞恢复响应；释放锁使用 defer，过程中发生 panic 也不会
   遗留写锁或渲染锁）；管理服务退出不等待自动配置完成，下次启动会补做。Web 的严格 HTTPS/
   目标核准校验只用于页面「查询密钥」和「刷新模型」。

**Magpie 启动与概览卡片**：Web 启动自动渲染只写 DSH 与 Codex；Claude Code 的
`~/.claude/settings.json` 与 `~/.claude.json` 保持原样，页面上说明「启动时的自动配置
没有写入 Claude 的密钥，因为它会以明文保存。需要时请在工具同步中单独确认。」其中仅
「工具同步」四个字作为链接内嵌在句中（指向 `/sync`），不另在句尾追加链接。接管模式不
拉取模型也不写工具文件，页面显示「已接管 Magpie。目前还没有已确认的同步范围，工具配置
不会被改动。」；停用模式不做任何事；标记损坏或状态损坏时进入人工恢复且零写入。概览页
只在卡片区展示 Magpie（不加入顶部通知条），按状态显示「未配置 Magpie」与「配置」、
「使用环境配置」与启动自动渲染结果（成功显示一行结果；部分完成显示「部分完成」、原因、
下一步与「重试」；失败显示分类原因、详情与「重试」；等待重试也提供「重试」，仅成功、
运行中（「配置中」）和运行锁占用时不显示「重试」）、「已接管」、密钥已配置/未配置及「目前还没有已确认的
同步范围」说明、「已停用」与「恢复继承配置」、「需人工恢复」与恢复入口（需人工恢复时概览卡只保留恢复做法行，不渲染启动失败、部分完成、等待面板及「重试」）。恢复继承配置
确认文案为「改回使用容器环境变量里的 Magpie 地址和密钥。恢复后会立即按环境变量自动配置
工具，Claude 的密钥除外。」概览卡片和 Magpie 页在状态为运行中（「配置中」）时每 2 秒
轮询 `GET /api/magpie/startup-render` 刷新该区块，离开运行中即停止；每次请求 10 秒超时
并计为一次失败，刷新失败不弹错误；从开始轮询起满 300 秒或满 150 次（先到为准）时，
若仍在配置中则停止自动刷新并显示「仍在配置中，页面已停止自动刷新，请稍后刷新页面。」；
连续 3 次请求失败（网络错误、超时、401 以外的非 2xx）时停止轮询并显示「无法连接管理
服务，请重试。」和「重试」按钮，中间成功一次即重新计数；任一次请求返回 401 时立即
停止轮询并显示「登录已失效，已停止自动刷新；请重新登录后查看结果。」；页面从 BFCache
恢复（`pageshow` 且 `persisted`）时若状态仍为运行中则重新开始轮询。Magpie 页「重试」
开始即把状态标记为运行中；轮询停止后，「查询密钥」或「刷新模型」的响应若显示仍在运行中，
也会重新开始轮询。
两个轮询端点不再查询 daemon 状态，概览卡片直接由当前 Magpie 页面视图渲染。除成功、
运行中（「配置中」）、运行锁占用和需人工恢复外，其他状态都提供「重试」；运行锁占用时
概览保留失败红色结果框但不显示「重试」，需人工恢复时概览不渲染启动失败、部分完成、
等待面板和「重试」。`POST /api/magpie/startup-render/retry`
（需会话与 CSRF）在继承模式且配置了环境变量地址时重试启动自动渲染；另一个写操作正在
进行时返回 409「另一个操作正在进行，请稍后重试。」，页面不按失败提示、也不提示需人工
恢复，保持「运行中」/「配置中」并立即开始轮询，由首次轮询取得服务端实际状态（概览与
Magpie 两页一致）；只有写操作都已结束而 `mode.pending` 仍在时才按需人工恢复处理。
重试请求自身超时（20 秒）时不显示超时失败，而是转为轮询并采信服务端实际状态；非超时
的连接错误仍提示「无法连接管理服务，请重试。」。Magpie 确认
对话框标题为「确认 Magpie 操作」，默认焦点在「取消」，取消令牌使用
`POST /api/magpie/confirm/cancel`（需会话与 CSRF）。继承模式启动自动渲染沿用旧入口的
地址处理与渲染器默认客户端；只有页面「查询密钥」和「刷新模型」才重新解析并严格校验
目标：继承模式的 `MAGPIE_BASE_URL` 视为已核准，不要求列入
`MULTICA_WEB_ALLOWED_TARGETS`，但仍必须是 HTTPS 非回环根地址。

**Magpie 页面结构**：标题行有查询结果时显示 `● 密钥「<名称>」 · <时间> <状态>`，
无查询结果时显示状态灯与状态标签；只读标记只出现在状态区的「只读」标签和只读用量说明
「只读密钥只能查看信息和用量，不能用于同步」中，不在标题行重复；查询成功后前端同步
标题、网关版本和「近 30 天常用」侧栏。连接卡片列出服务根地址、密钥（未配置时只写
「未配置」）、网关版本（从未查询写「尚未查询」，查询失败写「查询失败」，查询成功写
网关版本）；「当前地址」移到「技术详情」内（保留
`#magpie-normalized-target`）。原「当前状态」卡片合并进连接卡片的状态区
（`#magpie-status-body`，保留 `data-status-state` 和 `data-startup-render-status`，
位于事实行之后、技术详情之前，无内容时隐藏）。状态区每句只出现一次：最多一个
`.hero` 操作提示，人工恢复标题为「需人工恢复」、正文为「<原因>。<恢复做法>」，锁占用
标题为「另一个入口持有运行锁」、正文为「当前页面只读，不会修改 Magpie 连接。请等待另一个入口结束后重启服务。」；
启动结果失败/部分完成沿用红色/黄色样式与文案（人工恢复/锁占用提示存在时不再重复显示
启动结果面板）：启动失败红框已显示原因和带「下一步：」的提示，其下状态区不再重复
`Status.Reason`，只把 `Status.NextStep` 作为一行灰色文字且不加「下一步：」前缀；启动
部分完成黄框保留唯一一处「下一步：」，状态区把 `Status.Reason` 与 `Status.NextStep`
合并为一行灰色文字且不加「下一步：」前缀；没有启动结果框或启动通知仅为灰色行时，
`Status.Reason` 与「下一步：…」仍按原样显示为两行灰色文字；成功或运行中显示一行灰色
说明；其余说明按 `Status.Reason`、`NoSyncScopeText`、`Status.NextStep` 顺序显示为
灰色行，提示已包含的句子不重复；未配置密钥时查询卡片只说明「配置密钥后才能查询用量与
额度。」、模型目录卡片只说明「配置密钥后才能显示模型目录。」，操作引导仅在状态区保留
一次；失败卡片内的「重试」按钮按内容宽度左对齐，不撑满卡片；等待状态带「重试」时灰色
说明在左、按钮在右同一行，没有「重试」时只显示灰色说明；Claude 黄色提示与只读标记
保留（需人工恢复或运行锁占用时不再显示 Claude 黄色提示）；原状态卡片标题/徽标、
`.status-line` 和「当前地址：…」行删除。网关用量的主表按
今天/近 7 天/近 30 天三行显示，行保留 `data-magpie-period`；「用量构成」表改为列为
今天/近 7 天/近 30 天（表头 `data-magpie-period`）、行为输入/输出/缓存读取/缓存写入/
错误（行首 `th scope="row"`，行带 `data-magpie-metric`），保留类名
`magpie-usage-breakdown`，数字右对齐；数字按千位加逗号（金额保留网关返回的小数位、
不补零）；两张用量表都包在 `.table-wrap` 内：主表使用 13px 字号与 6px 左右内边距
（首末列贴边），周期和数字不折行，宽度不足时只有 `次`、`tokens` 等单位折到数字下一行；
1440px 宽的窗口里（卡片内容宽约 333px），常见数值和九位数值不出现横向滚动，十位及
以上数值在卡片内横向滚动；1280px 宽时（约 279px），常见数值仍不出现横向滚动，九位及
以上数值会在卡片内横向滚动；「用量构成」表整表不换行，行首标签与「Claude 档位」表同为
13px、颜色 `var(--tx2)`，两张表的末行行首标签不再保留底部边线。额度行标签与数值保持单行（`.nowrap`）。「近 30 天常用」侧栏
仅在存在查询结果时显示，模型表格占满宽度，保留 `#magpie-top-models` 与
`#magpie-top-models-content`，无查询结果时 `#magpie-top-models` 带 `hidden`，查询成功后
移除；模型目录和密钥模型列表中标签为「未知」时不显示标签；「密钥模型与档位」去掉副
标题句，无档位时只显示「网关未返回 Claude 档位配置。」。

**Multica 页面结构**：删除重复的 `.status-line`；需人工恢复与运行锁占用改用概览风格
的 `.hero`（图标、加粗标题「需人工恢复」/「另一个入口持有运行锁」）。人工恢复正文由
原因与恢复做法按句拼接（原因缺少句末句号时先补「。」再追加恢复做法，不出现「。。」），
人工恢复卡片不再重复原因和下一步；运行锁占用正文为「当前不会登录、不会启动 daemon、
不会修改凭据。请等待另一个入口结束后重启服务。」。daemon 详情只在有内容时显示，列出非空的
工作区、版本、设备，移除「状态：…」和原始「摘要：…」，保留上次退出与 daemon 影响，
整块无内容时隐藏。

**运行锁、状态与入口门禁**：Web 启动时先以非阻塞内核 flock 获取
`~/.multica/web-runtime/runtime.lock`，拿到锁后才执行 pending/标记/状态预检与启动恢复，
并持有锁直到退出。锁不可用时页面仍读取既有状态快照等只读信息用于展示，但跳过启动预检、
不登记本次启动、不登录也不启动 daemon；所有写入（保存、清除、恢复、登录、工作区
查询/切换、daemon 启停/重启）都以 409 拒绝并说明原因；运行锁占用导致的查询/刷新
拒绝和启动计划失败，下一步统一为「请等待另一个入口结束后重启服务。」。旧入口
`daemon`/`login`/`shell`/无参数 `bash` 通过 `tini -- runtime-manager runtime-gate ...`
运行：gate 同样先抢同一把锁，再在锁内读取 `mode.pending`、`takeover.json` 与 profile
后决定；被拦截时 `daemon` 以 0 退出、`login`/`shell`/无参数 `bash` 以 1 退出，并说明
「已接管」或「已停用」。旧入口收到 `MULTICA_RUNTIME_GATED_FD` 后先无条件清除该环境
变量，仅当数字描述符仍打开且指向 `runtime.lock` 时才关闭该描述符并按持锁重入处理；
无效标记不会传给自定义命令或后续子进程。`--service multica` 的 gate 在渲染之后读取
`~/.multica/web-runtime/profile.recovery`，记录存在或损坏都阻止旧入口命令并提示人工
核对 profile 后删除 `profile.recovery`；render-only 在渲染完成后直接返回 0，不检查
该记录；Magpie 的 gate 不读取也不受该记录影响。
Magpie 渲染在锁内且只在 Magpie 模式为继承时、先于 Multica 判定执行（Multica 接管或停用
且锁空闲时仍先渲染 Magpie 再阻止 Multica）；接管、停用、运行标记损坏或锁被占用
时不渲染并在 stderr 写明原因；重入入口不会重复渲染。所有运行写操作共享同一写互斥锁，
一次只允许一个，Magpie 模式切换事务在整次持锁期间完成并继续使用同一个
`mode.pending` 文件。

- 七种入口状态：`待登录`、`运行中`、`已停止`（管理员在页面手动停止 daemon：
  概览不显示顶部通知条，daemon 卡片显示「已停止」、说明「daemon 已由管理员手动停止。」
  并提供「启动 daemon」链接到 `/multica`；启动失败或异常退出仍归`daemon 异常`，不显示为
  `未启动`；`已停止` 只在本次管理服务运行期间有效，服务重启后会按启动流程自动拉起
  daemon）、`待重启`
  （登录已更新而 daemon 仍在使用旧登录运行）、`daemon 异常`（登录与生效记录相符
  或外部登录可用，但 daemon 未运行/启动失败/异常退出，列出失败分类并可单独重试）、
  `已停用`、`需人工恢复`（标记损坏、pending 无法收敛、锁不可用或状态只读）。接管态先比较已保存记录（凭据版本 + 目标）
  与当前实际生效记录：不一致时状态固定为`待登录`（即使旧登录仍生效或 daemon 仍在
  运行旧登录），reason 说明旧登录是否仍生效、daemon 是否仍在跑旧登录；只有一致才
  继续判定`待重启`/`运行中`/`daemon 异常`。锁定被占用时页面顶部用 `.hero` 提示「另一个
  入口持有运行锁」；概览通知跟随该状态与既有优先级：需人工恢复 → 已停用 → 登录或
  daemon 异常 → 待登录 → 待重启 → 运行正常（`运行正常`与`已停止`不显示顶部通知；
  `已停用`用信息色，其余警示用黄色）。
- 模式切换与凭据事务使用严格校验的 `mode.pending`（版本 2）：记录服务、基线修订号、
  目标修订号、完整目标连接快照（只引用已先密封保存的凭据版本，不含明文）以及可选
  cleanup 摘要。写入顺序为 pending → 标记（仅基线前向补齐需要写标记时；保留另一服务
  模式）→ `state.json`（带绝对修订号守卫）→ 删除 pending。基线前向补齐要求当前标记
  模式等于基线状态快照中该服务的模式（空值按继承；此时写成目标模式），或已等于目标
  模式（不重写标记）；第三种模式零写入并进入需人工恢复。事务自带 cleanup 时先写
  `profile.cleanup` 记录再删 pending，随后尝试执行清理；没有自带 cleanup 的 Multica
  事务在提交后的收尾里、删 pending 之前删除残留 `profile.cleanup`（事务自带 cleanup
  时不删），Magpie 事务永不改写或删除 Multica 的 `profile.cleanup` 记录。保存连接与
  恢复外部配置两条路径都如此。
  在线提交前分两类校验：候选自身的问题（形状、profile 字段、凭据引用、修订号与当前
  状态对不上）以及读取状态时的 I/O 错误直接失败、零写入，实例保持可写；盘上已有状态
  校验不过（标记损坏或模式非法、接管或停用态下标记归属其他 profile、在线已存在或损坏的
  `mode.pending` 或 `profile.recovery`）则零写入并进入需人工恢复，不改写或删除已有记录，
  不推进修订号，也不做前向补齐；保存连接在密封 PAT 之前先核对已有状态和可校验的请求
  约束，失败时不封装新 PAT、不删除清理记录。
  在线前向补齐与启动恢复共用同一决策函数，先核对事务与当前状态（修订号等于基线或
  目标、快照引用的凭据存在、pending 形状与 profile 归属校验通过），核对通过后才写入：
  等于基线视为未提交，前向补齐目标标记（仅当前标记模式为基线模式且与目标不同时）与
  状态并完成清理；等于目标视为已提交，只校验标记并完成清理，绝不重写标记；修订号
  两者都不是时零写入并进入需人工恢复。日志已落盘的恢复与续提路径上任何验证失败都
  进入需人工恢复。pending 中 `saved`/`effective` 记录的非空 profile 必须等于当前运行
  profile，否则启动恢复与在线前向路径都零写入并进入需人工恢复；普通启动仍只在
  Multica 接管/停用时校验标记 profile，继承态忽略标记 profile。启动时在锁内、在
  `Store.Start` 记录启动时间之前先比较当前修订号恢复；标记与目标不符、修订号不匹配、
  解析/校验失败、只读或损坏一律进入需人工恢复，绝不自动回滚。启动前发现缺少状态快照
  或 pending 属于其他服务时，不推进修订号直接进入需人工恢复。在线提交前先验证再写
  pending；写入 pending 后只有前向应用步骤失败时，才在当前写锁内幂等重试一次；再次
  失败则保留 pending 并将当前进程切为只读（原因「模式切换尚未完成」），后续任何写入
  都被拒绝且不会覆盖已有 pending，重启后按上述基线/目标规则继续收敛。前向提交发生在
  pending 已落盘之后：此时 `verifyPendingLocked` 校验本事务的形状与 profile 归属、标记
  模式与 profile、修订号以及快照引用的凭据，失败时（例如修订号不符、标记模式既非基线
  也非目标、快照引用的凭据不可用）不重试，保留 pending 且不覆盖其他路径并进入需人工
  恢复；已有 `profile.recovery` 与已有 `mode.pending` 由 `verifyPendingWriteStateLocked`
  在接纳新事务（写 pending 之前）处理。该路径不能承诺零写入（pending 已经写入），与下文
  “接纳新写入时”的零写入检查分开。接纳新写入时（写 pending
  之前，包括所有写入口共用的 `beginWrite` 与在线提交前校验）在取得写互斥锁前后都检查
  只读、停机状态，并在持锁后检查人工恢复、盘上已有 `mode.pending` 与 `profile.recovery`：
  存在或损坏即零写入拒绝（409）并进入需人工恢复（已有 pending 沿用「模式切换尚未完成」），
  记录、标记、状态与凭据字节保持不变；若写互斥锁正被本进程另一写操作占用（例如正在
  提交自己的 pending），并发请求只返回 409 冲突且不会把实例切为人工恢复。存在
  pending、recovery 或不可写时保存连接为零写入，不封装新 PAT、不删除清理记录。pending 严格
  校验拒绝重复键、大小写别名、未知字段与不可能组合（如接管态删除凭据、清理其他
  profile、Magpie 删除凭据/清理）；Multica 接管事务必须包含 `saved` 记录，停用/恢复
  继承事务不得包含连接记录；清理只允许已停用且带凭据删除的 Multica 事务。标记归属只在
  Multica 为接管或停用态校验固定 profile；Multica 继承态忽略标记中的 profile 并使用
  当前请求 profile，更新标记保留 Magpie 模式。同模式保存（改地址/PAT）不改标记；清除先提交已停用状态，再按
  `profile.cleanup` 记录（只保存单个 PAT 与目标组合的摘要 `profileCleanupDigest`，不含
  明文或分开的 PAT/目标摘要）幂等地删除 profile
  登录字段：仅当当前 profile 登录匹配当前生效版本，或在没有 `profile.recovery` 记录时
  匹配已保存版本，才执行，摘要取自匹配版本，
  且只删除 `token` 与 `server_url`、保留用户字段与文件权限，写入临时文件在重命名前
  设定最终权限；重命名前重新读取真实 profile 并与摘要核对过的原始字节比较，若被其他
  进程修改则不写入、保留现场并归「写入核对未通过」，失败时页面如实显示未完成并可重试，
  profile 已变化则拒绝删除并保留记录。恢复外部配置后页面提示：旧入口要等 Web 管理
  服务停止并释放运行锁后才恢复可用；当 daemon 仍在运行且继承凭据无法识别时，页面
  补充提示 `现有 daemon 未切换到继承配置`。
- 继承模式展示 profile 登录、`MULTICA_TOKEN`、第三来源（设置了 `MULTICA_TOKEN_FILE`
  时使用该实际文件，否则 `/run/secrets/multica_pat`）的已配置/未配置与真实文件路径；
  token 值只用于启动自动登录和状态展示，绝不复制到 `state.json`。Web 启动自动登录
  （继承模式按旧入口顺序：profile → `MULTICA_TOKEN` → token 文件；接管模式仅当实际
  profile 的 token 与 server_url 和已存不可变版本匹配时才视为生效并自动启动
  daemon，否则待登录；停用模式不登录不启动）以及工作区选择、daemon 启动，都由独立
  于管理监听的运行时内核完成：缺少证书或管理摘要时监听关闭（进程保持存活）但运行时
  仍启动并按模式运行。这类未登记启动在确实没有运行写活动时不改写既有状态快照（不推进
  修订号、不更新启动时间）；缺少快照时仍会创建，已有 pending 仍按规则恢复。锁占用/
  标记损坏/状态只读时不登录不启动并保留管理页供重试；管理监听端口绑定失败时服务以
  退出码 1 结束，并关闭运行时、取消启动自动流程并释放运行锁。
- 服务地址（Multica 连接与 Magpie 页面连接共用同一套目标核准规则）只接受 HTTPS
  根地址；主机是回环或未指定字面量（`127.0.0.1`、`::1`、`0.0.0.0`、`::`）或正好
  `localhost` 的目标一律拒绝（即使列入 `MULTICA_WEB_ALLOWED_TARGETS`，继承配置也
  拒绝），因为 Web 出口代理无法约束直连回环或未指定地址；其余默认只允许公网目标，
  部署者可用 `MULTICA_WEB_ALLOWED_TARGETS` 逐字（规范化后完全相等）列出非公网目标。
  `MULTICA_WEB_ALLOWED_TARGETS` 的条目按 Multica 的解析器比较，会保留 `/v1`；给
  Magpie 用时请写不带 `/v1` 的服务根地址。接管模式按该规则校验；继承模式中部署者
  配置的 `MULTICA_SERVER_URL` / `MAGPIE_BASE_URL` 视为已核准，不要求列入名单，但
  Web 页面查询与模型刷新仍要求 HTTPS 非回环、非未指定根地址并在每次请求重新解析
  校验；连接保存与预览遇到回环或未指定地址（字面量）时提示「回环或未指定地址
  （`127.0.0.1`、`::1`、`0.0.0.0`、`::`、`localhost`）无法由 Web 登录出口代理约束，
  已拒绝；请部署者改用可经代理访问的地址。」。继承态环境变量地址被回环/未指定规则拒绝时，Magpie 页面
  显示「MAGPIE_BASE_URL 是回环或未指定地址，页面不能代为查询密钥和刷新模型，工具配置
  不受影响。」，下一步为「需要页面查询时，请部署者修改 MAGPIE_BASE_URL，改用可经代理
  访问的地址。」，不再提核准名单；启动自动配置仍沿用旧入口渲染器的地址处理。
  预览/保存归一化并显示前后地址，解析失败允许保存/预览；Multica 地址变化必须重新
  输入 PAT，Magpie 地址变化必须重新输入密钥（空白或仅空白的密钥在弹出确认框前就被
  拒绝），旧凭据不会发往新目标；保存即接管但不登录、不启动 daemon，也不写宿主
  `.env`。清除凭据进入已停用且不自动停止运行中的 daemon；可选同时删除 profile 登录，
  仅当当前 profile 登录匹配当前生效或已保存版本时允许（提交后清理幂等可重试）。
- Magpie 页面「查询密钥」/「刷新模型」使用独立严格客户端：忽略环境代理、不跟随
  重定向、TLS ≥ 1.2、响应上限 8 MiB，并按共享目标规则映射本地失败（分类
  「目标未获核准」、原因「目标未经核准或连接到了非核准地址，已拒绝。」、下一步
  「请核对目标地址或部署者核准名单后重试。」）；TLS 失败原因使用
  「无法建立安全连接：证书或 TLS 版本不符合要求。」。Magpie 网关返回的查询/刷新
  时间保持完整日期（`YYYY-MM-DD HH:MM zone`），不套用管理台时间格式。额度行仅在
  条目带真实模型名时显示模型，没有模型时
  不显示，任何条目都不把「未知」当模型名；总额条目同样适用，总额条目没有周期或
  周期无法识别时标题用「总额」。`MULTICA_WEB_MAGPIE_CA_FILE` 指向的 PEM 私有 CA
  从系统根证书起步追加（不是只信任该文件），且不得放在 `secrets/web` 或
  `secrets/web-tls`，见下文「Magpie 私有 CA」。
- 登录固定执行 `multica --profile <p> login --token`（PAT 仅 stdin，隔离 HOME；环境
  清理继承凭据变量、`MULTICA_SERVER_URL`、`MULTICA_WORKSPACE_ID` 与全部代理/
  `NO_PROXY` 变量，去掉继承的 `MULTICA_DEBUG` 后为登录子进程显式设置
  `MULTICA_DEBUG=1`，设置规范 `MULTICA_SERVER_URL`，有界超时）。登录子进程的
  HTTP(S) 出口只经过一个仅存在于登录期间的 `127.0.0.1` 回环 CONNECT 代理：只接受
  规范目标的精确主机+端口、自行解析并校验地址后按解析地址拨号；其他目标、其他端口、
  明文 HTTP、回环或未指定结果（字面量或解析到回环/未指定）以及接管态未列入核准名单的
  非公网结果都归本地分类「目标未获核准」。主机名解析失败（解析器报错或无结果）、代理解析失败以及
  已解析地址的拨号失败归「网络不可达或证书错误」。继承态中部署者写死的
  `MULTICA_SERVER_URL` 视为已核准，不必列入 `MULTICA_WEB_ALLOWED_TARGETS`，但仍必须
  是 HTTPS、非回环、非未指定，并同样经过该出口代理；接管态仍只允许公网或逐字核准名单中的非公网
  目标。启动前的目标检查失败时不把 PAT 交给 CLI；CLI 成功但没有经该代理建到规范目标
  的隧道不提交并归「CLI 缺失或版本未验证」。代理注释记录了已知残余：CLI 可能在同一
  主机跟随重定向并携带 token，因此代理要求主机+端口完全相等并拒绝明文；重定向到回环
  可绕过代理但不携带 token，且回环目标在登录前即被拒绝。
  失败分类只从捕获的 stderr 提取两种 CLI debug marker（`[debug] http: <METHOD> <path>
  status=<code>` 与 `[debug] network: … kind=<network_tls|network_refused|
  network_offline>`），其余原文（可能含服务端响应体）只在内存中匹配后丢弃，绝不进入
  页面、日志、state 或步骤详情。判定顺序固定：Go 定时器超时优先，其次 CLI 缺失；
  扫描全部 `[debug] http:` 状态标记并取最后一个非 2xx 状态码，若它是 401 归「凭据被
  拒」、403 归「无权限」、5xx 归「服务端错误」（下一步「请稍后重试。」），不看更早的
  标记或 network 标记；否则若出现 `[debug] network:` 的三种 kind 之一，归「网络不可达
  或证书错误」；该最后一个非 2xx 状态码若是 401、403 以外的 4xx（例如 429），登录与
  查询命令同样归「服务端错误」（下一步「请稍后重试。」），该规则位于 network 标记之后，
  因此 429 之后又出现 network 标记仍归「网络不可达或证书错误」；仅当退出码 2 且
  stderr 带实测 TLS/连接句子时仍按网络归类；3xx 不按 4xx 规则归类；仅当完全没有非 2xx
  状态标记且出现过 2xx 时，2xx 非法 JSON 才归「服务端错误」（存在 3xx 等非 2xx 标记时
  停用该兜底，继续看 network 标记和退出码）；出口代理记录的拒绝
  按分类落地（不允许的目标/重定向/明文归「目标未获核准」，解析/拨号失败归「网络不可达
  或证书错误」），Go 定时器杀掉归「超时」。无 marker 时按文本与退出码回退：`not
  authenticated: run 'multica login' first` 先归「凭据被拒」；登录保持实测回退：退出
  码 3 → 凭据被拒、1 → 服务端错误、2 且 TLS 句子 → 网络不可达或证书错误、其余两句
  连接/网络句子 → 网络不可达；工作区查询的无 marker 退出 1 仅在 stderr 中存在带命令名
  前缀的 Go JSON 解码诊断行（例如 `list workspaces: json: cannot unmarshal number|object
  into Go value of type []main.workspaceSummary`，可带 `[debug] ` 前缀；真实 CLI 0.17.1
  对返回数字或不含数组对象的 200 响应即如此）时归「服务端错误」（下一步「请稍后重试。」），
  其余无 marker 退出 1 不归
  「服务端错误」：命中固定句 `No server configured` 归「未识别」，原因「CLI 未配置服务
  地址。」、下一步「请检查服务地址与 profile 配置。」，其余归「未识别」、原因「命令未完
  成，未获得可识别的服务端响应。」；O1 实测结论（真实 CLI）：登录请求返回 200 后
  `/api/workspaces` 返回 401 不致命，CLI 仍以退出码 0 结束并写出 profile；登录
  `/api/me` 返回 200 后 `/api/workspaces` 返回 429 同样不致命，CLI 仍以退出码 0
  结束并写出 profile，第 1 步判为成功、不归「服务端错误」；产品行为
  保持不变：第 1 步成功还要求 CLI 确实经出口代理建到规范目标且 profile 回读校验
  通过；实测场景中 CLI 在登录请求返回 200 后因 `/api/workspaces` 401 仍以退出码 0
  结束并写出 profile，在同时满足上述出口代理与回读校验条件时，退出码 0 计为第 1 步
  成功，随后工作区查询的 401 归「凭据被拒」，场景矩阵 `200_then_401` 的预期为
  「第 1 步成功 → 工作区查询凭据被拒」；工作区列表只
  接受顶层 JSON 数组（实测 0.17.1 的形状）或
  直接包裹一个数组的对象（现有夹具形状），数组元素必须是带非空字符串 `id` 或 `slug`
  的对象，空数组仍是零工作区；CLI 退出 0 后仍无法解析的列表（`null`、非工作区元素及
  退出 0 但无法解析的输出）归「服务端错误」、原因「服务端返回了无效的工作区列表。」；
  真实 CLI 对 200 `null` 退出 0、输出 `null`，因此保持该文案；真实 CLI 对返回数字或不
  含数组的对象退出 1 并报 Go 解码失败，按上述查询退出 1 的 Go 解码失败规则归「服务端
  错误」（原因「目标服务返回了服务端错误或无效响应。」）；工作区查询遇到 429 时
  `[debug] http: GET /api/workspaces status=429` 按 4xx 规则归「服务端错误」。工作区
  list/switch 与 daemon status 查询同样显式带 `MULTICA_DEBUG=1`，长期运行的 daemon
  start 子进程则去掉 debug。只合并
  封闭清单中的登录字段（`token`、`server_url`）；经实测的 0.17.1 成功 profile 恰好
  只有 `server_url`、`workspace_id`、`token` 三个顶层键，已知不合并清单只保留
  `workspace_id`，其余未知顶层键、服务地址不匹配或回读不符归「写入核对未通过」且原
  profile 逐字节/权限不变。合并时删除真实 profile 中原有的 `workspace_id` 且不复制
  隔离登录自动选中的 `workspace_id`。工作区选择区分继承配置、Web 确认值和自动选择：
  继承态以 `MULTICA_WORKSPACE` 作为已指定配置，接管态只认 Web 确认过的值、绝不回落到
  `MULTICA_WORKSPACE`；步骤 2 在指定值可用或唯一工作区时调用 `workspace switch`，
  唯一自动选中的值不记为“已指定”、不写入绑定选择，多个未指定或零个工作区不写回；
  仅手动切换保存 Web 确认值，并绑定模式、规范目标、profile 与凭据版本，任一变化或
  换账号（保存新 PAT/地址变化、清除、恢复外部配置）后自动失效且不会被当成旧指定值
  写回；判断连接
  是否使已确认工作区失效时按模式、目标、profile、凭据字段与版本比较并忽略
  `RecordedAt`，因此同地址且 PAT 留空再次保存不会清掉已确认值（目标修订分支仍要求
  pending 快照整份相等，包括 `RecordedAt`）。停用态
  拒绝查询和切换工作区，接口返回 409 并说明原因且不调用 CLI、不写 profile/状态。
  工作区按指定值优先、唯一自动选中、多个可留空、零个显示「已登录，暂无可访问工作区」，
  指定值不可用时提示并重新选择；手动切换先预览旧/新并确认，预览返回一次性确认令牌，
  切换接口必须携带同一令牌与工作区值。登录结果三步独立报告
  （登录写 profile、查询工作区、启动 daemon），每步提交前再次核对修订号/模式，变化则
  标记「连接已变更，需重新确认」、不写回 profile、不启动 daemon；前一步成功会保留。
  确认令牌一次性、绑定会话/动作/载荷/服务端解析模式/当前状态修订号（daemon 操作还绑定
  当前 daemon 实例），过期/取消/登出/重启失效；预览与令牌用同一次状态快照和同一个
  daemon 实例生成，执行时在写互斥锁内复核并消费。会话、动作或载荷不匹配（例如会话 B
  直接提交会话 A 的令牌）返回 403「确认已失效，请重新发起并确认。」且不消费该令牌，
  原会话仍可使用；同一会话/动作/载荷但服务端解析模式、修订号或 daemon 实例变化返回
  409「连接或 daemon 状态已变化，请重新确认。」并消费令牌，要求重新确认。前端在展示
  确认框时取得令牌，执行时复用同一令牌；重新申请令牌（例如勾选“中断 daemon”或
  “同时删除 profile 登录”后）会先重新展示最新预览并再次确认。
  接管态工作区与 daemon 命令环境去掉继承凭据变量、
  `MULTICA_SERVER_URL` 与 `MULTICA_WORKSPACE_ID`，并强制 `MULTICA_SERVER_URL` 为
  生效目标；生效记录从实际 profile 的 token 与 server_url 对照已存版本推导（优先
  Effective，崩溃后匹配 Saved 也识别为生效；存在 profile 恢复记录时禁止把 Saved 回落
  识别为生效，人工核对 profile 并删除记录后才恢复该回落识别）。登录写回真实 profile
  前先保存状态快照与原始 profile 字节/权限/时间：
  合并候选基于开始时读到的原始字节生成，发布（重命名）前再次读取真实 profile 与开始时
  字节比较，不一致则不写入、保留其他进程的修改并归「写入核对未通过」、原因说明 profile
  在操作期间被其他进程修改；清理发布同样在重命名前与摘要核对过的字节比较，回滚前则先
  与本次写入的候选字节比较，不一致则不回滚并保留现场。POSIX 没有原子的比较并重命名，
  比较到重命名的残余窗口已在发布辅助函数注释中说明并尽量缩小。写入后真实回读同时核对
  `server_url` 等于规范目标且文件内容与本次候选逐字节一致。读回或准备阶段失败保证原
  profile 未写入；profile 已写入但状态提交失败时按上述候选比较恢复原 profile（含权限
  与修改时间），并明确区分「未写入」与「已写入但状态未提交」。
  发布 profile 之前先写 `~/.multica/web-runtime/profile.recovery` 不含明文的恢复记录
  （固定字段：profile、固定原因代码与时间，绝不包含 PAT、token、服务地址或 profile
  内容），原因代码为 `profile_publish`；记录写不出来就不发布，profile 零写入。已有
  `profile.recovery`（无论有效还是损坏）时，登录请求在接纳阶段（`beginWrite`）就直接
  返回 409「profile 需要人工核对」，不会创建登录操作，也没有步骤 1；登录进程在写这条
  记录之前也会再检查，若记录是在登录获准之后才出现（或出现在发布前），则不覆盖、不发布
  profile、进入人工恢复，并在步骤 1 给出原因和下一步；因此本次登录自己刚写下的记录不会
  被当作在线既有记录拒绝。`profile.recovery` 的程序写者只有 Web 管理服务的登录写回/回滚路径
  （`loginExec`，手动登录与启动自动登录）：它们由本进程单一写互斥锁 `opMu` 串行化
  （`beginWrite` 取得，登录操作在消费确认令牌后持有到操作结束），`runtime.lock` 又保证
  Web 与旧入口不同时运行；旧入口 gate 只读检查该路径是否存在或损坏，不创建、不修改、
  不删除它；人工核对后手动删除属于外部操作，必须在 Web 管理服务停止并确认释放
  `runtime.lock` 之后进行。状态提交成功或回滚成功后仅在确认路径仍是
  普通文件、不是符号链接且字节与本轮创建的内容逐字节一致时才删除该记录；缺失、被替换、
  内容变化或读不出来都不删除并立即进入需人工恢复（保留现场供人工核对），提示
  「核对 profile；若恢复记录仍在，核对后删除，再重启」，启动自动流程不再继续查询
  工作区或启动 daemon。回滚失败（含候选比较不一致或恢复写入失败）时只对本
  轮字节一致的记录改写原因 `rollback_failed` 或 `profile_modified`，失败文案区分「记录被
  换过」与「读写失败」，且不覆盖被替换的记录；改写失败后原记录仍在并进入需人工恢复。
  启动、写入前在线检查与登录写记录前检查都对任何原因代码的记录一视同仁（记录损坏同样
  如此），不推进修订号、不改写既有记录，直接进入需人工恢复；崩溃落在「发布到提交或
  回滚」之间时重启也进入需人工恢复。人工核对 profile 后删除该文件（若仍在）再重启；
  Web 运行期间不手动改删该记录或 profile，外部人工处理一律在 Web 停止并确认释放
  `runtime.lock` 之后进行。
  登录失败文案按回滚结果区分，回滚失败时不得声称「已保留原有 profile 配置」。
  概览的最近登录失败提示仅适用于当前已保存凭据版本，旧版本失败不会遮蔽新保存后的
  `待登录`。daemon 状态查询不经过 CLI 错误分类器，只读取白名单字段（`status`/`state`、
  `version`、`device_name`/`device` 与 `workspaces`/`workspace_count`，容忍未知键且不
  输出）并归一化状态/版本/设备名：退出码 0 须带可识别状态词，退出码 1 仅当状态词为
  `unknown_profile` 才接受；其他退出码、超时、非 JSON 或词表外状态均不发布状态详情并
  显示「daemon 状态查询暂不可用」，运行中的主状态仍由当前管理服务持有的子进程是否存活
  决定（状态快照在锁内复制、出锁后再判断）。任意
  自由文本不回显；daemon 内存中的启动时登录指纹只用于服务端比较，绝不出现在页面、
  日志或 JSON。daemon 仅由 Go 持有
  `daemon start --foreground --no-auto-update --workspaces-root ... --device-name ...`
  子进程，绝不调用 CLI 自带的 `daemon stop`/`daemon restart`；输出直通容器流，状态
  来自子进程存活与对 `daemon status --output json` 白名单字段（`status`/`state`、
  `version`、设备名、工作区计数等，容忍未知键且不输出）的严格解析；主进程提前退出时先清理整个
  子进程组再记录退出/允许重启；主进程回收后的进程组清理不再凭一次扫描对 `-pid` 发信号，
  Linux 上先给每个成员取内核保持的身份（pidfd），核对 `/proc/<pid>/fd/<n>` 指向的打开
  对象确属本轮标记文件后再逐个经该身份发信号；列举时跳过僵尸进程，打开身份时跳过已消失
  成员，成员在列举/证明/发信号时消失而组仍存在则继续等到截止时间（期间探针发现组消失即算
  完成），只有仍在运行却取不到身份或证明不了的成员，以及取不到身份的平台，才提前按未确认
  返回且不发任何信号。启动主进程后、任何人调用 `Wait` 之前，Linux 上为这一代主进程打开
  并一直持有 pidfd，直到进程组清理结束（清理未确认而被保留等待重试的那一代也一并保留，
  确认清理完成才释放）。停止路径的 TERM、升级 KILL 与截止时间直接 KILL 都只在固定身份仍被
  持有、主进程既未观察到退出也未被回收、且这一代的数字组信号权限未关闭时发送数字进程组
  信号，并且必须以归属证明成功为前提：归属证明在生命周期锁外完成，取锁后再次确认主进程
  未观察到退出、未回收、固定身份仍持有、数字组信号未被关闭并确认已退出通道未关闭，才在
  同一把锁内发出数字组信号；固定身份可用本身不等于归属证明成功，证明失败时到期分支也
  只会回退为只对主进程发 SIGKILL。回收侧在生命周期锁内分别记录观察到退出（Linux 上借助
  主进程 pidfd 在 `Wait` 回收前观察到退出，随即关闭这一代的数字组信号权限）、`Wait` 返回
  后的已回收，以及最终释放固定身份。若等待不可用或等待出错（例如描述符超出等待集合上限
  或等待调用返回错误），则在调用 `Wait` 之前先在同一把锁内降级：关闭这一代数字组信号
  权限，保留 pidfd 到清理确认，期间 TERM 和 KILL 只经主进程句柄发送；
  `signalOwnedGroup` 在入口和归属证明后的复核两处都据此拒绝发送数字组信号。若拿不到
  固定身份（例如无 pidfd 的平台或打开失败）、固定身份已释放或数字组信号权限已关闭，则不
  发送数字进程组信号，只对主进程自身发 TERM 或 KILL，其余成员留给主进程回收后的逐成员
  清理；因此停止路径不会在已回收的主进程之后按数字组号补发信号。进程组清理失败时保留
  该代进程组与错误，不当作已处理，主动停止后的清理失败在 daemon 状态中如实显示；再次
  启动先在有界等待内重试清理，进程组仍在则拒绝启动新一代并返回明确原因。停止/重启需
  一次性确认令牌；停止截止时间已到且主进程尚未回收时立即发 SIGKILL（只有固定身份仍被
  持有、数字组信号权限未关闭且归属证明成功时对整个进程组，否则只对主进程）、不再等待并
  返回未确认，用可区分的哨兵错误区分「主进程未在截止内退出」与「主进程已退出但进程组
  未确认清理完成」。管理服务
  停止/容器退出先关闭写准入、取消在途 CLI 与登录代理，并始终为 daemon 收尾预留
  min(2 秒, 总预算三分之一) 的预算；在途写操作最多等到预留点，随后在剩余统一 7 秒
  预算内停止 daemon 并清理进程组。只有写操作均已结束且 daemon 停止已确认时才释放
  运行锁；仍有写在途或 daemon 停止未确认时不主动放锁、留给进程退出，并向 stderr
  输出一行不含敏感信息的说明（总退出小于 10 秒）；确认中断 daemon 失败时放弃本次
  登录且不修改 profile；界面停止/重启的宽限仍为 10 秒。版本门禁取
  `--version` 第一行第二个字段，
  `tests/verify-image.sh` 报告并核对镜像 CLI 版本列表（当前 `0.17.1`，待远程验证锁定）。
- 最近登录记录保存在 `state.json` 的 `last_login` 并保留最近 20 条 `login_history`
  （仅脱敏摘要），重建后保留；保存新地址或新 PAT 不会清掉最近一次已完成的登录记录，
  只清空内存中的步骤结果和工作区列表；清除凭据或恢复外部配置也不清除登录历史。凭证
  版本使用持久化单调递增的 `credential_version_counter` 分配，清除/恢复继承不重置；
  旧快照缺少该字段时从现有凭据、`last_login`、登录历史、连接记录、工作区选择与最近
  同步记录中的最高版本初始化，因此清除或恢复后再次保存不会复用旧版本号。概览的失败
  提示仍只匹配当前已保存版本。

`web-init` 负责**检查已有文件**并对管理口令与摘要执行**单向恢复**，对已有证书、
主密钥和状态只读不覆盖，只在首次初始化或下列允许的补齐范围内生成缺失产物。它
仅在“只有口令、缺少摘要”的补齐分支校验口令原值是否为生成器产出的 32 字节
base64url（占位/损坏的非空内容不会用来推导摘要）；口令与摘要成对存在时不做生成
格式校验，而是校验摘要格式并用摘要验证口令是否匹配。此外它还检查已有证书合法性、
证书/私钥成对性、主密钥格式，以及 `state.json` 是否存在；**`web-init` 不读取也不解析
`state.json` 内容，不校验快照版本、完整性或主密钥是否与快照匹配**，这些问题由
`serve` 的只读降级处理（见下文）。具体行为：

- 真正首次初始化（四个 Web 目录均为空，忽略普通文件的
  `secrets/web/multica_pat` 与 `data/web-host/.web-init.lock`）：生成
  `data/web-host/admin-password.txt`、`secrets/web/web_admin_digest`、
  `secrets/web/web_master`、`secrets/web-tls/admin.crt` 与
  `secrets/web-tls/admin.key`；先持久化口令原值，再生成摘要，若在两步之间
  中断，后续显式 `web-init` 会走“只有口令”分支补出摘要；
- 只有有效口令、缺少摘要：保留口令原文件的字节与 mtime，由它推导摘要；非空但
  不是生成器格式的口令视为损坏，保留原文件、拒绝生成摘要，并提示从备份恢复或
  显式轮换；
- 只有有效摘要、缺少口令：保留摘要并提示从备份恢复原口令（现有运行中的服务
  仍可用该原口令验证），或用显式轮换；绝不凭摘要反推或重发原口令；
- 口令与摘要不匹配、摘要损坏、已知部署同时缺少口令和摘要、证书/私钥只缺一半
  或不成对、主密钥缺失但 `state.json` 已存在、主密钥格式损坏等：报错退出且不
  覆盖任何文件，提示从备份恢复或显式轮换；
- 允许的补齐范围：已有部署同时缺少证书和私钥时，显式 `web-init` 会生成一对新
  的自签名证书/私钥（不覆盖、不修改任何其他文件，属于文档化的证书丢失恢复
  路径）；只缺证书或只缺私钥时仍拒绝半对。没有 `state.json` 快照时，显式
  `web-init` 可生成缺失的主密钥；存在快照而缺主密钥时拒绝生成；
- 再次运行普通 `web-init` 是幂等的：不修改已有口令、摘要、证书、主密钥、状态或
  可选 `multica_pat`；`web-init` 只打印路径与恢复提示，不打印口令、摘要或密钥
  内容。

**`serve` 的只读降级**：摘要或证书/私钥缺失、无效时，`serve` 关闭管理监听并记录
`admin listener disabled`，进程保持存活且不会自动修复或覆盖文件；摘要与证书可用
但状态存储失败时（主密钥缺失或与快照不匹配、`state.json` 损坏、版本高于当前
程序等），管理台仍可登录，概览与 API 显示「需人工恢复 · 状态只读待恢复」及脱敏
原因/恢复步骤，当前实例 uptime 等信息仍可读，期间不改写状态快照或自动生成
主密钥；恢复正确文件并重启后回到正常状态。`web-init` 不校验也不修复快照内容；
`serve` 会校验快照并按只读降级处理，但同样不修复或覆盖快照，二者职责边界按上文
区分。

显式维护命令（服务默认命令就是 `web-init`）：

```bash
# 恢复缺失文件（按上述单向规则；不会覆盖已有文件）
docker compose -f docker-compose.yml -f docker-compose.web.yml --profile web-init run --rm --no-deps web-init
# 显式轮换管理口令与摘要（仅替换这两个文件，保留证书、私钥、主密钥、状态和可选 multica_pat）
docker compose -f docker-compose.yml -f docker-compose.web.yml --profile web-init run --rm --no-deps web-init web-init --rotate-admin-password
```

普通 `web-init` 与 `--rotate-admin-password` 共用部署本地锁
`data/web-host/.web-init.lock`（`1000:1000`、0600 普通文件，永不删除；目录
洁净判断仅在它是普通文件时忽略它）：锁覆盖初始化/轮换的判定、读取和两次写入，
并发调用会等待（有界，默认数秒），超时则明确失败并提示重试，不会并发写出
不一致的口令/摘要对。

显式轮换只替换口令原值与摘要，先写口令再写摘要；如果在两次写入之间被打断，
两个文件可能不匹配，需要再执行一次 `--rotate-admin-password`。它只准备口令所在
的 `data/web-host` 与摘要所在的 `secrets/web` 目录，不创建、不 `chmod`/`chown`
也不改写 `secrets/web-tls` 与 `data/web` 的目录元数据；证书、私钥、主密钥、状态
快照和可选 `multica_pat` 均保持字节与 mtime 不变。`serve` 只在启动时读取摘要，
所以**轮换后、重启管理服务前**：旧口令仍能登录，新口令还不能用，既有会话也仍然
有效。轮换输出会说明这一生效时间并打印具体重启命令；管理员执行
下面的命令重启管理服务后，新口令才生效、既有会话失效：

```bash
docker compose -f docker-compose.yml -f docker-compose.web.yml up -d --force-recreate runtime
```

| 路径（宿主机，均 0700/0600、属主 1000:1000） | 容器内 | 说明 |
| --- | --- | --- |
| `data/web/` | `/var/lib/multica-web`（读写） | 仅保存 `state.json` 和 `state.json.lock`；状态快照与锁文件 0600 |
| `data/web-host/admin-password.txt` | 不挂载 | 管理口令原值（独立随机 32 字节），仅宿主机保管，0600 |
| `secrets/web/` | `/run/secrets`（整目录只读） | `web_admin_digest`（PBKDF2-HMAC-SHA256 摘要）、`web_master`（`state.json` 凭据加密用的 32 字节主密钥）以及可选的业务 PAT `multica_pat`（`/run/secrets/multica_pat`） |
| `secrets/web-tls/` | `/run/web-tls`（整目录只读） | `admin.crt`（自签名 ECDSA P-256，SAN 含 `localhost`、`127.0.0.1`、`::1`）与 `admin.key` |
| `data/multica/`、宿主 `~/.claude` 等 | 原有挂载 | 与经典模式相同 |

**Linux UID 规则**：镜像以基础镜像的 `ubuntu` 用户（UID/GID 1000）运行，生成的
Web 文件属主为 `1000:1000`，与经典模式 `./data/multica` 的要求相同。`start.sh`
只初始化本次运行新建的 Web 专用叶目录：所有新建叶目录一律 `chmod 700`（失败即
报错退出）；以 root 运行时还把新目录 `chown 1000:1000`；以宿主 UID 1000 运行时
只设 0700；以既不是 root 也不是 UID 1000 的用户运行时保留当前用户属主、将模式
设为 0700，并立即告警属主为当前用户、Linux 容器内 UID 1000 可能无法写入，并指向
下面的管理员准备命令（Docker Desktop 支持这种属主，启动不会因此被拒绝）。共享父
目录 `secrets` 缺失时只创建，不改其属主或模式。

任何已存在的目录（包括共享父目录和四个 Web 叶目录），无论属主是不是当前用户、也
无论 `start.sh` 是否以 root 运行，都只核对并告警、不执行 `chmod`/`chown`，其属主
和模式保持原样；`start.sh` 也不做 UID 映射或提权。已存在目录的告警是两件相互独立
的检查：模式不符时提示模式（该告警只谈模式），属主不符时按下面四条提示属主（该
告警只谈属主）；两项都不符时两条告警都会给出。其余情况不告警：

- 模式不是 0700：提示模式；
- 属主检查按以下四条判断：
  - 属主是 `1000:1000`：不提示属主；
  - 以 root 运行且属主不是 `1000:1000`（包括 root 自己）：提示属主；
  - 非 root，属主既不是 `1000:1000` 也不是当前用户：提示属主，需管理员处理；
  - 非 root，属主是当前用户且 UID 不是 1000：只在 Linux 宿主（`uname -s` 为
    `Linux`）提示容器内 UID 1000 可能无法写入，并指向下面的
    `install -d -o 1000 -g 1000 -m 0700 …` 准备命令；macOS/Windows 不提示。

`1000:1000`、0700 但当前用户无法读取或进入的目录，是 Linux 上准备好的正常状态，
由后面的“cannot inspect”提示覆盖，这里不重复告警。已有目录不符合上述要求，或新建
目录在 Linux 上无法被容器 UID 1000 写入时，需由宿主管理员把 `secrets`（父目录）和
四个 Web 目录准备为 `1000:1000`、0700，例如由管理员/root 执行：

```bash
install -d -o 1000 -g 1000 -m 0700 \
  secrets data/web-host secrets/web secrets/web-tls data/web
```

三种宿主身份的首次初始化行为：

- 宿主用户是 UID 1000：可直接 `mkdir -p` 这些目录并 `chmod 700`，属主自然为
  `1000:1000`；`start.sh` 能检查目录，空目录会自动运行首次 `web-init`。
- `start.sh` 以 root 运行：新建的 Web 叶目录由 `start.sh` 初始化为 `1000:1000`、
  0700，空目录会自动运行首次 `web-init`；任何已存在目录仍只按上面的规则告警、
  不 `chmod`/`chown`，属主或模式不符合时需管理员先准备好。
- 宿主用户既不是 root 也不是 UID 1000：按目录是否已存在分两种情况。
  - **目录尚不存在，首次由当前用户创建**：`start.sh` 仍会创建四个 Web 叶目录并
    继续启动；每个新建叶目录都会被 `chmod 700`，并立即告警属主是当前用户、
    Linux 容器内 UID 1000 可能无法写入，以及指向上面的
    `install -d -o 1000 -g 1000 -m 0700` 准备命令。`start.sh` 不拒绝启动，也不
    对它们执行 `chown`；Docker Desktop 支持这种属主，在 macOS/Windows 上通常可
    直接用空目录自动执行首次 `web-init`。在 Linux 上若容器内 UID 1000 无法写入，
    请先由宿主管理员执行上面的准备命令，再按提示显式执行首次初始化或重新运行
    `./start.sh`。
  - **目录已存在，当前用户可读且可进入**：是否自动初始化只取决于四个 Web 目录能否
    检查且均为空（普通 `secrets/web/multica_pat` 与 `data/web-host/.web-init.lock`
    不阻止首次判定），与目录属主无关；即使属主是其他用户，空目录也会自动执行首次
    `web-init`。`start.sh` 不会先修改已有目录的属主或模式；若属主或模式不符合上述
    规则，仍会先按规则告警。自动初始化的容器以 UID 1000 运行；若它没有写权限而
    失败，`start.sh` 会报错并追加 Linux 权限排查与管理员准备命令（见上面的
    `install -d ...`）；成功时由 `web-init` 在该目录中生成 `1000:1000`、0600 的
    初始化文件。
  - **目录已存在，但当前用户不可读或不可进入（例如 `1000:1000`/0700 且当前用户
    不是 UID 1000）**：`start.sh` 无法检查目录是否为空，因此不会自动执行
    `web-init`，也不对已有目录做任何 `chmod`/`chown`；它会告警 cannot inspect 并
    直接打印显式首次初始化命令
    `docker compose -f docker-compose.yml -f docker-compose.web.yml --profile web-init run --rm --no-deps web-init`
    （以及口令轮换命令）。这正是 Linux 上管理员准备好目录后的正常状态；按提示显式
    执行首次初始化（或由管理员准备好
    权限）后重新启动容器即可。

准备后重新运行 `./start.sh`。

**读取管理口令（无需 sudo，不放宽权限）**：`data/web-host/admin-password.txt`
是 0600、属主 `1000:1000` 的文件。在宿主用户不是 UID 1000 的机器（例如测试机
UID 1001）上不要直接读取或修改它的权限；用同镜像的一次性容器以 UID 1000 只读
挂载口令目录，并用 `--log-driver none` 避免读取容器在 Docker 日志中留下输出：

```bash
docker run --rm --log-driver none --user 1000:1000 --entrypoint /bin/cat \
  -v "$PWD/data/web-host:/host-web:ro" \
  multica-runtime:latest /host-web/admin-password.txt
```

这条命令只应在受控会话中使用：把结果直接填入登录框或经管道交给登录客户端，
不要把口令放进 shell 变量、命令参数、日志、截图或附件。浏览器启动脚本
`tests/web-browser-start.sh` 会打印同样的受控读取命令
`WEB_BROWSER_PASSWORD_READ_CMD`；`tests/e2e-web-a.sh` 用同镜像 UID 1000 的一次性
辅助容器只读挂载当前部署的口令目录（或备份场景的该部署备份目录），把 stdout
直接经 stdin 交给 `curl --data-urlencode "password@-"` 完成真实登录，口令不进入
命令参数、宿主变量、日志或附件。文件内容/摘要比较也在同镜像辅助容器内完成，
读取失败明确标为 FAIL；宿主只比较容器返回的标量/元数据和测试树内的 `stat`，
清理仅限测试临时树。

**运行时接管标记与业务 PAT 注入点**：`~/.multica/web-runtime/takeover.json`
采用版本 2 的分服务格式（`version`/`owner`/`profile`/`services`）：

```json
{"version":2,"owner":"multica-web","profile":"main","services":{"multica":{"mode":"inherited"},"magpie":{"mode":"takeover"}}}
```

`multica` 与 `magpie` 各自独立取 `inherited`、`takeover` 或 `disabled`。标记
缺失时两者均为 `inherited`；`takeover`/`disabled` 只约束对应服务，且在
`runtime.lock` 释放后仍持久保持、不会自动回退。标记保留单个 `profile` 对象，
其语义为：

1. `multica` 为 `inherited` 时，旧入口按自己的 `MULTICA_PROFILE`（空视为
   `main`）走原启动路径，标记里的 `profile` 不参与凭据选择；此时标记 profile
   与入口 profile 不同不算冲突，`magpie` 已接管且锁空闲时这条 Multica 路径
   仍然保留；
2. `multica` 为 `takeover` 或 `disabled` 时，换 profile 或锁空闲都不会恢复旧
   入口的登录和 daemon；只有这两种模式下，标记 profile 与入口请求 profile
   不一致才报告冲突，语义结果同时给出记录值、请求值和恢复操作，供 Web 显示
   「需人工恢复」。恢复方式只有两种：用标记里的 profile 重启旧入口
   （设置对应的 `MULTICA_PROFILE`），或在 Web 中重新校验管理员后显式切换
   profile；不通过手改 `takeover.json` 恢复，单独切换 `MULTICA_PROFILE` 也不会
   在 `takeover`/`disabled` 模式下恢复旧入口登录或 daemon；
3. `magpie` 的模式约束共享工具挂载的渲染，与 profile 无关，任何 profile 都不
   产生 Magpie profile 冲突；活跃 `runtime.lock` 内核 flock 仍是全局互斥，
   **任何 profile** 、两个服务在锁被持有期间都不得并行持有或启动旧路径。

标记损坏、缺服务、未知模式/字段或版本不支持时 fail closed，错误提示人工修复
或恢复 `takeover.json`，不会当作首次运行。A 段固定该格式、校验、上述语义辅助
函数和单测；标记的写入、锁获取及入口层的三个 profile 用例留给 B/C 段接入。

Web 覆盖层把 `./secrets/web` 整目录只读挂载到 `/run/secrets`，因此可选的业务
PAT 文件放在宿主 `./secrets/web/multica_pat` 即暴露为
`/run/secrets/multica_pat`，与旁边的摘要、主密钥共存（整个目录挂载会覆盖镜像
内原路径，见 Docker bind mount 文档）。`web-init`、首次初始化判定和常规 Web
启动都不要求、不创建、不改写该 PAT，Web 管理台没有业务 PAT 也能启动；继承模式下
Web 会读取该文件用于展示已配置/未配置并执行启动自动登录，但不会把 PAT 复制进
`state.json`。
只有普通文件（非符号链接）的 `multica_pat` 才按可选文件忽略；同名目录、符号链接
或其他特殊文件会被当作已有部署内容，不会触发自动 `web-init`，拒绝时点名该条目
且不删除或改写它。

**证书信任**：浏览器首次访问 `https://127.0.0.1:18443/` 会提示自签名证书；可先
查看 SHA-256 指纹，再导入系统或浏览器信任库：

```bash
docker run --rm --entrypoint /bin/cat \
  -v "$PWD/secrets/web-tls:/run/web-tls:ro" \
  multica-runtime:latest /run/web-tls/admin.crt | openssl x509 -noout -fingerprint -sha256
```

**Magpie 私有 CA**：设置 `MULTICA_WEB_MAGPIE_CA_FILE` 后，Web 页面「查询密钥」与
「刷新模型」的严格客户端会从系统根证书池（或测试注入的根证书池）起步，把该 PEM
文件中的 CA 追加进去，而不是只信任该文件，因此公网网关仍可与私有 CA 网关共存。
不要把 CA 文件放到 `secrets/web` 或 `secrets/web-tls`（这些目录由 `web-init` 和
`start.sh` 的首次初始化 pristine 检查管理，并已整目录挂载）；请使用独立路径，
例如宿主 `data/magpie-ca/ca.crt` 通过自定义 Compose 覆盖只读挂载到
`/run/magpie-ca/ca.crt`，再设置
`MULTICA_WEB_MAGPIE_CA_FILE=/run/magpie-ca/ca.crt`。`docker-compose.web.yml` 会
把该环境变量传入容器，但不会默认添加挂载，避免影响既有部署。挂载的 CA 文件要对
容器内的 `1000:1000` 可读（证书不是密钥，`0644` 即可）。继承模式启动自动渲染
沿用渲染器默认客户端与系统/环境信任（例如 `SSL_CERT_FILE`），不使用该变量；
`SSL_CERT_FILE` 会替换而不是追加整个管理服务进程的系统根证书，并随环境传给
daemon 子进程，`docker-compose.web.yml` 也不透传它。

管理台只监听容器内 `8443`，Compose 只把宿主机端口发布到 `127.0.0.1`，并允许
宿主机端口与容器端口不同：产品覆盖层固定 `MULTICA_WEB_LISTEN` 为 `:8443`，
只把 `MULTICA_WEB_PORT` 作为宿主发布端口配置项。管理台只回应回环 Host（`localhost`、`127.0.0.1`、
`[::1]` 及其端口形式），其他 Host（包括局域网 IP）一律返回 421；证书也只含
回环 SAN。`WEB_BIND_ADDR` 只是测试脚本（`tests/e2e-web-a.sh`、
`tests/web-browser-start.sh`）通过临时 Compose override 使用的测试配置，不是产品
配置项：产品 `docker-compose.web.yml` 和 `start.sh` 始终只发布到 `127.0.0.1`。
测试脚本用 `WEB_BIND_ADDR` 把端口发布到其他地址时，客户端仍必须发送回环
Host/SNI，例如就绪探测/curl 可连接实际发布地址：
`curl -sk --resolve 127.0.0.1:18443:192.168.1.10 https://127.0.0.1:18443/`。
端口发布到非回环地址时，本机浏览器仍打开 `https://127.0.0.1:18443/`；如果该
回环端口没有监听，可先在部署主机把回环端口转发到实际发布地址（示例地址按实际
替换）：

```bash
socat TCP-LISTEN:18443,bind=127.0.0.1,reuseaddr,fork TCP:192.168.1.10:18443
```

从另一台机器访问时，再用 SSH 本地端口转发接到部署主机的回环端口，例如
`ssh -L 18443:127.0.0.1:18443 <user>@<host>`，然后在本机浏览器打开
`https://127.0.0.1:18443/`（最后一段也可写在本机 shell 中执行；只需一条转发
示例，避免把管理台暴露给非回环 Host）。

**首次启动、口令恢复/轮换、三个真实 Compose 迁移场景与只读保护**（测试脚本按
真实文件移动/恢复执行，并断言 `state.json` 字节和 mtime 不被改动；文件内容比较
在同镜像一次性容器内完成，读取失败明确 FAIL，宿主只比较容器返回的标量/元数据）：

1. **首次启动**：空目录经 `web-init` 服务生成上述五个文件（归属 1000:1000，
   文件 0600、目录 0700），随后 `serve` 创建 `state.json`（v1，两个服务均为
   `inherited` 连接模式，无凭据）。
2. **移走摘要来源** `secrets/web/web_admin_digest`：管理监听关闭、日志记录
   `admin listener disabled`，`serve` 保持运行，`state.json` 字节和 mtime 不变；
   显式运行 `web-init` 会只用现有口令补齐摘要，不改动口令、证书、私钥、主密钥
   或状态；恢复后即可登录。
3. **移走证书来源** `secrets/web-tls/admin.crt`：管理监听关闭、`serve` 保持运行，
   状态不变；只剩私钥时显式 `web-init` 拒绝半对证书/私钥且不覆盖私钥、不新建
   证书；移回证书后恢复。
4. **移走主密钥来源** `secrets/web/web_master`：管理页面仍可登录访问，概览显示
   `需人工恢复 · 状态只读待恢复` 及首要动作 `查看恢复步骤`，当前实例 uptime 仍
   显示；显式 `web-init` 报错要求从备份恢复主密钥，不生成新密钥也不覆盖任何
   文件；移回主密钥并重启后恢复。
5. 错主密钥、损坏的 `state.json`、版本高于当前程序的 `state.json` 同样只读显示
   脱敏原因与恢复指引（不显示为未配置/继承），且不会改写快照。
6. **仅摘要保留、口令缺失**：现有运行中的服务仍可用该部署备份目录里的原口令
   验证；显式普通 `web-init` 拒绝重发并保持摘要字节与 mtime 不变；显式
   `--rotate-admin-password` 生成新的匹配对，保留证书、私钥、主密钥和状态；
   重启前旧口令/既有会话仍有效、新口令未生效，重启后旧会话与旧口令失效、新
   口令可登录。
7. **口令与摘要不匹配**：显式普通 `web-init` 报错且不修改任一文件；显式轮换
   恢复匹配对并重启后新口令生效。
8. **已知部署口令与摘要都缺**（其他产物仍在）：普通 `web-init` 不按首次初始化
   生成文件，提示恢复或显式轮换；显式轮换恢复新匹配对且保留证书、主密钥和状态。

安全行为：口令原值和摘要不会进入日志或页面，验证通过前不返回容器、服务地址或
配置信息；服务端内存会话使用随机 256 位 ID，登录轮换，空闲 30 分钟或最长 8 小时
失效，Cookie 为 `__Host-` 前缀、Secure、HttpOnly、SameSite=Strict、Path=/；
写请求只接受同源 POST，严格核对 Origin/CSRF，响应禁跨域、禁嵌帧、禁缓存
（CSP `default-src 'self'`、`form-action 'self'`，无内联脚本/样式）。缺摘要或
证书时管理监听关闭并记录日志，`serve` 保持运行，B 段 daemon 接入后不会被阻断；
缺主密钥、错密钥、损坏快照或更高版本快照时状态只读报错、禁止覆盖，也不回退到
继承凭据。`state.json` 使用内核文件锁、同目录临时文件同步后原子替换。
凭据存储 v1 只定义信封与 AAD 绑定契约（服务、规范化目标、不可变凭据版本），
不绑定整个快照 `revision`；A 段不提供凭据写入界面，写路径与恢复行为属于 B–D 段。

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
| `secrets/web-tls` | `/run/web-tls`（整目录只读） | 仅 Web 模式；`admin.crt` 与 `admin.key` |

三个 CLI 直接复用宿主机上的登录/配置，镜像本身不含任何密钥。若希望容器完全
独立，把 compose 里这三个挂载改成 `./data/claude` 等空目录再重新登录即可。

需要 git 身份或 SSH key 时，取消 compose 里 `~/.gitconfig`、`~/.ssh` 两行注释。

## 容器内包含的工具

| 工具 | 版本来源 |
| --- | --- |
| `multica` | GitHub Release（prepare 时下载；默认固定 0.17.1，显式设置 `MULTICA_VERSION` 可覆盖） |
| `node` / `npm` | Node 24.24.0 |
| `claude` | `@anthropic-ai/claude-code`（含原生二进制） |
| `codex` | `@openai/codex`（含 linux-x64 原生二进制） |
| `dsh` | `@deepseek-ai/dsh` |
| `pnpm` | 供 DSH 安装 Multica runtime profile 使用 |
| `gh` | GitHub CLI（prepare 时下载的官方 .deb，构建时本地安装） |
| `runtime-manager` | Go 二进制（`render-config`、`web-init`、`serve`）；兼容入口 `/usr/local/bin/render-config` |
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
MAGPIE_DEFAULT_MODEL=group/deepseek-v4.1-flash
```

`MAGPIE_DEFAULT_MODEL` 是渲染器希望三个工具默认选中的模型：会写进 DSH 的
`agent-default-model`（仅当该项缺失或原本指向 `magpie`；其他 provider 的默认项
保留原值）、Codex 的 `model`/`model_provider`，以及 Claude Code 的 `ANTHROPIC_*`
别名。

### 写入位置与语义

| 工具 | 模型 | MCP |
| --- | --- | --- |
| DSH | `~/.dsh/profiles/<profile>/cordis.patch.yml` 里 `llm-pi-ai` 的 `magpie` provider；以及 `agent-default-model` | 已有匹配条目在 profile / 全局 `cordis.patch.yml` 原位更新；缺失的四个条目追加到 `~/.dsh/cordis.patch.yml` 的 `insert` |
| Codex | `~/.codex/config.toml` 的 `[model_providers.magpie]` + `model_catalog_json` 指向的 `models.json` | `[mcp_servers.magpie-web-search]`、`[mcp_servers.magpie-image-gen]`、`[mcp_servers.magpie-vision]`、`[mcp_servers.magpie-hub]` |
| Claude Code | `~/.claude/settings.json` 的 `env.ANTHROPIC_*` | `~/.claude.json` 的 `mcpServers` |

- **只增改 Magpie 自己的条目**：同名 provider / MCP 条目会被更新；用户自己的
  provider、模型、MCP server、其他 settings 字段以及文件里的注释都保留。
  DSH 中其他 provider 及其默认项保持不变；DSH 已存在的 Magpie MCP 条目（包括
  profile 的 `cordis.patch.yml` 里的条目）原位更新，四个 MCP 条目中缺失的那些
  才追加到全局 `~/.dsh/cordis.patch.yml`。局部块解析失败时跳过对应阶段并告警
  （DSH MCP 任意条目解析失败会中止整个 DSH MCP 阶段，不写全局补充），不会按空
  对象覆盖。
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
| `models` | 缺失、`[]` 或一维序列；项为字符串或含直接字符串 `id` 的映射且可混排；保留字符串原引号和自定义字段；模型映射的 `contextWindow`/`maxTokens` 为非负整数，`input` 为字符串序列，三者可缺（允许 0 和空列表）；按解码后 ID 把字符串模型与映射 `id` 合并查重 |
| 默认项自身 | 已有默认项的 `config` 为映射，直接 `provider` 为字符串；指向 `magpie` 时 `model` 为字符串或缺失；整个默认项缺失可按需创建 |
| MCP `config` 与字段 | 按上述归属规则，`config` 为映射，或仅 ID 命中时缺失（`{}` 可补）；`config.url`/`config.transport` 为字符串，`config.failOnStartupError` 为布尔，均可缺；`config.apiKeyEnv` 为环境变量名字符串或缺失 |
| MCP 头表 | `config.headers` 为映射或缺失；普通头值（含 `Authorization`）允许字符串或标量 `!!js`；未命中且没有 `config` 的普通项保持原样 |
| 整行边界与无损保留 | 受管字段支持块式、单行流式及混合写法；保留块内注释、自定义字段和请求头、API 未返回模型、字符串模型原引号、标量 `!!js` 标签与表达式；`retryPolicy`、自定义头、超时等清单外可保留扩展不因未列名而拒写 |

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

- 模型列表来自 `$MAGPIE_BASE_URL/v1/models`，按 id 合并：同名模型更新
  context window、max tokens、输入模态；新模型追加；**不删除**已有模型，
  所以用户手工加在 `magpie` provider 下的模型也会保留。
- 连续启动结果一致；内容没有变化时不重写文件（mtime 也不变）。
- `MAGPIE_DEFAULT_MODEL` 不在模型列表里时仍会写入配置（只告警），但渲染器不会
  校验网关是否实际提供该模型，**不保证默认模型可用**。
- 拉取模型列表失败时只告警；provider / MCP / Claude 别名仍按 env 渲染，
  `MAGPIE_DEFAULT_MODEL` 仍会写入但未经校验，同样不保证可用。旧 `render-config`
  入口保持原样（只告警）；Web 启动自动配置会因此把结果归为「部分完成」（至少一个
  工具可用，即已配置完成或已写入配置但有内容没有完成时），或失败（没有任何工具可用时）。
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
  完整接口路径，地址无效时由渲染器告警并在页面归为「地址无效」的启动失败；Web 页面
  「查询密钥」/「刷新模型」会拒绝完整接口地址）；拒绝 userinfo、query、fragment、
  重复 `/`、`.`/`..` 等歧义路径。Codex 的 `model_catalog_json` 必须位于
  `CODEX_HOME` 内，并拒绝符号链接。
- 旧 `render-config` 与 Web 继承模式启动自动渲染拉取 `/v1/models` 时遵循标准环境
  代理（`HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY`），10 秒超时，强制 TLS ≥ 1.2，不跟随
  HTTP 重定向（3xx 按拉取失败告警）；响应不完整或 JSON 后有多余数据会被拒绝并
  告警。旧入口与继承启动自动渲染不强制 8 MiB 响应上限（可选配置），Web 页面
  「查询密钥」/「刷新模型」强制 8 MiB。
- **无 `MAGPIE_API_KEY` 时**：DSH/Claude 仍渲染 MCP 条目，但省略或移除受管的
  `Authorization` 头（用户自定义头保留）；Codex 保留同地址的手写 `http_headers`
  和 provider 明文 `experimental_bearer_token`，只移除受管环境变量引用
  （`env_key`、`bearer_token_env_var`）。若地址变化会携带已有凭据（Codex provider
  明文 token、MCP 凭据头、Claude 已有 token），对应项跳过更新并告警。旧
  `render-config` 不主动清理同址用户手写凭据；显式清理只由后续 Web 在确认仍是
  受管副本且地址匹配时执行。

### Claude Code 与另外两个工具的差异

Claude Code 没有独立的模型清单文件，只认 `ANTHROPIC_*` 环境变量（本项目写在
`~/.claude/settings.json` 的 `env` 里）。因此这里的“模型列表”不是一份可选清单，
而是把 `ANTHROPIC_MODEL`、`ANTHROPIC_DEFAULT_{OPUS,SONNET,HAIKU,FABLE}_MODEL`
全部指向 `MAGPIE_DEFAULT_MODEL`；换默认模型时改 `.env` 即可。Codex 和 DSH 则各自
维护一份真正的模型目录，可以逐项选择。

Claude 的 token 以字面量写进 `settings.json`（Claude Code 的 `env` 不支持引用
其他环境变量）；Codex 使用 `env_key` / `bearer_token_env_var`，DSH 使用
`apiKeyEnv` 与 `!!js process.env.MAGPIE_API_KEY`，后两者不会把 key 落到配置文件里。

Claude Code 的 user-scope MCP 配置在 `~/.claude.json`，这个文件目前**没有**从宿主
挂载（compose 只挂载了 `~/.claude` 目录），所以它是容器内的文件：同一容器重启会
保留，容器重建后需要重新添加用户自己的 MCP 条目；Magpie 的四个条目每次启动都会
重新渲染。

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

### 测试

```bash
go test ./...   # 需要 Go 1.27.5

# 构建脚本/版本锁静态检查（不需要 Docker 或离线素材）
tests/test-build-config.sh

# entrypoint 的 GH_TOKEN -> ~/.config/gh/hosts.yml：隔离 HOME + stub gh，无需网络
tests/test-entrypoint-gh-auth.sh

# 用真实 gh / GH_TOKEN 再验证 gh auth status 与 git ls-remote（需要网络）
tests/test-entrypoint-gh-auth.sh --live

# Web 模式入口分支：tini + runtime-manager serve、gh 初始化、旧模式不变
tests/test-entrypoint-web.sh

# B 段 Web 连接/登录/工作区/daemon/旧入口门禁（需要 Docker，临时目录挂载）
IMAGE=multica-runtime:ppy56-candidate tests/e2e-web-b.sh
```

Go 测试使用临时 `HOME`、`httptest` 模拟网关和固定夹具，不会读写宿主真实的
`~/.claude`、`~/.codex`、`~/.dsh`。缺少本地 `codex` CLI 时，依赖
`codex debug models` 的两个用例会跳过或只校验其余断言。

镜像级隔离验证（在**宿主机**上执行，容器不挂载任何宿主路径；已有镜像用
`--no-build`，镜像内 Codex 版本变化后用 `--refresh-models` 重生成夹具目录）：

```bash
tests/verify-image.sh
```

`verify-image.sh` 会从 Dockerfile 的 `verify-helper` 构建阶段导出 Go 验证辅助程序
并复制进隔离容器（不进入运行镜像）；`--refresh-models` 的裁剪逻辑也在该辅助程序
里实现，不再需要 Python。即使使用 `--no-build`，脚本仍需要 `offline/go/` 和
`offline/vendor/` 来通过 Dockerfile 构建阶段导出 helper（脚本会在启动容器前检查
并在缺失时提示先运行 `./scripts/prepare.sh`）；`--no-build` 只是复用已有的运行镜像。

> 修改 Go 依赖（`go.mod`/`go.sum`）或 Go 源码后，请重新执行
> `./scripts/prepare.sh` 以重建 `offline/vendor/`（脚本会自动检测变化）；
> `packages.txt` 变化会自动触发 `.deb` 重新下载。之后重新 `docker compose build`。

DSH 只读挂载端到端验证（需要可用的 Docker 守护进程与 Compose 插件；缺少 Docker
时输出 `SKIP` 并以非零退出）。使用已构建镜像，脚本不会构建：

```bash
IMAGE=multica-runtime:ppy56-candidate tests/e2e-dsh-readonly.sh
```

脚本复用产品 `docker-compose.yml`，只在临时目录生成一次性 override，不改产品
compose、不发布端口，项目名和容器名带唯一时间戳。所有 bind mount 都来自临时目录，
不接触宿主 `~/.claude`、`~/.codex`、`~/.dsh` 或 `~/workspace`。
`tests/fake-magpie-gateway` 只绑定 docker0 网关地址，提供 `tests/fixtures/models.json`
与 `tests/fixtures/magpie-me.json`，请求日志只记录方法和路径。

脚本先验证只读 profile 场景：DSH 候选组全部字节与 mtime 不变、全局补丁不新建、
Codex/Claude 仍写入，并按统一格式检查告警（文件:行、带索引键路径、系统错误原文、
改法）；随后运行可写对照，验证两份 profile 与全局补丁都更新且第二次运行零改动。
结束时只清理本次创建的项目容器（带超时）；可用 `E2E_TIMEOUT` 调整单次运行超时，
`E2E_KEEP_TMP=1` 保留临时目录排查。

工具目录/符号链接/只读 Claude/空 Codex 场景的端到端验证（同样要求显式 `IMAGE`，
只使用临时目录挂载，项目名唯一）：

```bash
IMAGE=multica-runtime:ppy56-candidate tests/e2e-dsh-tools.sh
```

Web 管理入口 A 段的端到端验证（空配置首次启动、口令与限速、登录/退出/验证状态、
Host 不符、跨站写请求、重建后会话失效；真实 Compose 文件和口令恢复场景：首次
启动、移走摘要来源（仅口令补齐摘要）、仅摘要保留时拒绝重发并显式轮换、口令/
摘要不匹配时拒绝并显式轮换、已知部署两者都缺时拒绝自动初始化并显式轮换，以及
轮换后重启前/重启后的生效时间和会话失效、移走证书来源、移走主密钥来源，错主
密钥、损坏快照、更高版本快照时状态只读且 `state.json` 字节和 mtime 不被覆盖；
容器日志与各次 `web-init` 日志无口令、摘要或密钥；非 Web `docker compose config`
不含 `ports`、`secrets` 或 `./data/web`）。脚本默认只发布到 `127.0.0.1`，可用
`WEB_BIND_ADDR` 覆盖发布地址并自动选空闲端口；所有请求都通过 `--resolve` 连接
实际发布地址，同时保持回环 Host/SNI，因此非回环 `WEB_BIND_ADDR` 也可运行且
不改 Host 白名单和证书。这里的 `WEB_BIND_ADDR` 只属于这两个测试脚本的临时
override，不是产品配置项：

```bash
IMAGE=multica-runtime:ppy56-candidate tests/e2e-web-a.sh
```

B 段场景使用 `tests/e2e-web-b.sh`（配合 `tests/fake-multica`；该假 CLI 只存在于测试
仓库，绝不复制进镜像）。假 CLI 对齐实测 0.17.1：登录写 `server_url`/`workspace_id`/
`token` 三键，`workspace switch` 写回 `workspace_id`，`workspace list` 输出数组（零个
为 `[]`，未登录退出 1 并打印 `not authenticated: run 'multica login' first`），并提供
401/403（退出 3）、500 与非法 JSON（退出 1）、证书错误（退出 2 且
`kind=network_tls`）、拒绝连接/离线（退出 2）、无 CLI 超时的挂起，以及真实 CONNECT
后跟随 302（其他主机、同主机其他端口、同主机 `http://`）等失败/重定向模式；所有
失败都不写 profile。脚本在隔离容器内用桩非回环地址目标运行连接预览/保存、经出口
代理 CONNECT 隧道的登录、profile 合并（并断言旧 `workspace_id` 不跨登录保留）、
工作区/daemon 步骤、运行中 daemon 下保存新 PAT 进入`待登录`、出口代理拒绝重定向且
profile 字节不变、改地址重输 PAT、清除不停止 daemon、恢复与旧入口被运行锁阻止；
首阶段先分别核对第三来源（挂载的合成 PAT 文件）已配置、CLI 确有登录调用且
profile 只含合成 `token`/`server_url`，再期望登录后的有效来源为 `profile`；
日志核对 login/workspace/status 带 `debug=yes`、daemon start 带 `debug=no`，且不含
响应体文本或任何合成 PAT。B 脚本的假 DOM 前端 harness 先把克隆中的
`internal/web/static/app.js` 与 `tests/frontend_confirm_harness.js` 拷入容器再由 Node
执行，验证的是仓库工作副本里的脚本行为而不是镜像实际下发的那份 `/static/app.js`；
镜像脚本字节与浏览器行为仍需终轮另行核对。

`e2e-web-a.sh` 的夹具说明：镜像以 UID 1000 运行，临时目录里的 Web 叶子目录和
口令备份目录由一次性 root 容器 `chown 1000:1000` 并设为 0700，因此“目录
0700、文件 0600、属主 1000:1000”的断言与生产一致。为保证在宿主测试用户不是
UID 1000（例如 rtx4090 的 UID 1001、无 sudo）时也能跑通：读取/比较容器生成文件
的内容（口令、摘要、主密钥、证书、`state.json`、哈希）一律在同镜像的一次性
UID 1000 容器里完成，读取失败会明确输出 FAIL 而不是跳过；宿主只比较容器返回
的标量和可见目录的 `stat` 元数据（属主、模式、mtime）；物理移动/备份/写回
文件、写入测试夹具和清理临时目录也用一次性容器完成。读取原口令时，同镜像
UID 1000 一次性辅助容器只读挂载当前部署的口令目录或该部署的备份目录，并把
stdout 直接经管道交给登录客户端；口令不进入命令参数、宿主变量、日志或附件。
全程不需要 sudo，也不放宽 0600/0700 权限，清理仅限测试临时树。

浏览器（ego-lite）验证用的常驻部署由一对脚本管理，启动后保持运行并打印回环
浏览器地址 `WEB_BROWSER_URL`、端口实际发布地址 `WEB_BROWSER_PUBLISH_URL` /
`WEB_BROWSER_PUBLISH_ADDR`、口令文件路径、无需 sudo 的口令读取命令
`WEB_BROWSER_PASSWORD_READ_CMD` 和证书路径。就绪探测连接 `WEB_BIND_ADDR` 上的
实际发布端口，但携带回环 Host/SNI；管理台只回应回环 Host（其他返回 421），
非回环发布时从另一台机器访问需先在本机把回环端口转发到发布地址再经 SSH 本地
端口转发访问（见上文 socat 示例）。项目名唯一，停止脚本只清理自己记录的项目和
临时目录，并使用一次性容器清理 UID 1000 属主的 0700 临时树：

```bash
IMAGE=multica-runtime:ppy56-candidate tests/web-browser-start.sh
tests/web-browser-stop.sh
```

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
# 重新准备离线素材并重建（npm CLI 取最新；Multica CLI 默认固定 0.17.1）
./scripts/prepare.sh --force
docker compose build
docker compose up -d
```

如需换成其他 Multica CLI 版本，在 `prepare.sh` 上显式设置 `MULTICA_VERSION`：

```bash
MULTICA_VERSION=0.14.3 ./scripts/prepare.sh --force
docker compose build
docker compose up -d
```

## 发布镜像（GitHub Actions）

`.github/workflows/docker-publish.yml` 在推送 `vX.Y.Z` 形式的版本 tag（例如
`v0.15.0`，三个部分都是数字）时自动运行：在 GitHub Actions runner 上执行
`./scripts/prepare.sh` 准备离线素材（这一步需要网络），再用离线 Dockerfile
构建镜像并推送到 Docker Hub。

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

### 打 tag 发布

```bash
git tag v0.15.0
git push origin v0.15.0
```

其他形式的 tag（如 `v0.15`、`v0.15.0-rc1`）和分支推送不会触发。构建成功后
Docker Hub 上会有三个 tag：

- `<image>:<version>`（如 `0.15.0`）
- `<image>:v<version>`（与 GitHub tag 一致）
- `<image>:latest`

使用发布好的镜像时：

```bash
docker pull <DOCKERHUB_USERNAME>/multica-runtime:<version>
```

镜像里的离线素材在发布时由 `prepare.sh` 确定：Multica CLI 默认固定下载 0.17.1，
不会请求 `releases/latest`；如需其他版本，可在 workflow 的 `Prepare offline build assets`
步骤里显式设置 `MULTICA_VERSION` 等环境变量。
