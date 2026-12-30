# 开发与测试

本文记录仓库结构、测试入口和各端到端验证脚本的覆盖范围。

## 仓库结构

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
├── docs/                   # 用户/运维/安全/开发文档（首页 README 只保留入口）
├── tests/                  # 固定夹具、Go 单测与 Shell/Compose/镜像验证脚本
├── THIRD_PARTY_NOTICES.md  # 界面内联 SVG 图标来源与 Lucide 许可全文
├── offline/                # prepare.sh 下载的素材（已在 .gitignore 中）
├── data/multica/           # 容器内 ~/.multica 的持久化目录
├── data/web/               # Web 状态目录（仅 Web 模式，0700；state.json + 锁文件，0600）
├── data/web-host/          # 宿主保管的管理口令原值 admin-password.txt（仅 Web 模式，0700/0600，不挂载）
└── secrets/                # secrets/web（web_admin_digest、web_master）与 secrets/web-tls（admin.crt、admin.key），0700/0600
```

## 测试与验证

```bash
go test ./...   # 需要 Go 1.27.5

# 构建脚本/版本锁静态检查（不需要 Docker 或离线素材）
tests/test-build-config.sh

# 前端确认/同步页面 fake-DOM harness（优先 Node，缺失时回退 JSC；--self-test 验证失败场景返回非零）
tests/test-frontend-harness.sh

# entrypoint 的 GH_TOKEN -> ~/.config/gh/hosts.yml：隔离 HOME + stub gh，无需网络
tests/test-entrypoint-gh-auth.sh

# 用真实 gh / GH_TOKEN 再验证 gh auth status 与 git ls-remote（需要网络）
tests/test-entrypoint-gh-auth.sh --live

# Web 模式入口分支：tini + runtime-manager serve、gh 初始化、旧模式不变
tests/test-entrypoint-web.sh

# B 段 Web 连接/登录/工作区/daemon/旧入口门禁（需要 Docker，临时目录挂载）
IMAGE=multica-runtime:ppy56-candidate tests/e2e-web-b.sh

# D 段 Web 配置同步：范围选择、预览/写入/结果、只读密钥与运行锁（需要 Docker，临时目录挂载）
IMAGE=multica-runtime:ppy56-candidate tests/e2e-web-sync.sh

# D-2 重启恢复：重启自动核对修复、容器重建 Claude MCP 丢失提示与重新同步、绑定变化跳过（需要 Docker）
IMAGE=multica-runtime:ppy56-candidate tests/e2e-web-sync-restart.sh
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
里实现，不再需要 Python。即使使用 `--no-build`，脚本仍需要 `offline/go/`、
`offline/build-inputs/go.env` 和 `offline/vendor/` 来通过 Dockerfile 构建阶段导出
helper（脚本会在启动容器前检查并在缺失时提示先运行 `./scripts/prepare.sh`）；
`--no-build` 只是复用已有的运行镜像。

> vendor 缓存键只由 Go 版本、`go.mod`/`go.sum` 以及 `cmd/`、`internal/` 下所有
> `.go` 文件（含 `_test.go`）的静态 import 路径集合决定：`go mod vendor` 的输出
> 不依赖函数体、测试内容或复制顺序，所以这些改动会命中缓存而不重建；修改依赖、
> Go 版本或 import 集合时，`./scripts/prepare.sh` 会自动重建 `offline/vendor/`。
> 若遗漏了必需的 vendored 包，构建阶段会在 `--network=none` 下执行
> `go build -mod=vendor` 时明确失败，不会静默联网。`packages.txt` 变化仍会自动
> 触发 `.deb` 重新下载；之后重新 `docker compose build`。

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

D 段配置同步场景使用 `tests/e2e-web-sync.sh`（同样默认
`IMAGE=multica-runtime:ppy56-candidate`，复用 `tests/fake-multica` 与
`tests/fake-magpie-gateway`，只使用临时目录挂载与合成密钥）。脚本覆盖空配置/未查询/
保存接管连接后的入口与「去同步」显示、首次同步范围选择与预览（含未写入前文件与状态
零改动、确认令牌轮换（新令牌重新计时、旧令牌作废）与变更后重新预览、默认模型校验与不泄露原文件）、确认写入与
DSH/Codex/Claude 文件及 0600 权限/用户条目保留/结果页（含服务端生成的 `MM-DD HH:MM`
时间、逐行 `description`/`next_step` 与 Claude 明文结果说明）、只改 MCP 与不改默认模型、
损坏 Codex 配置的「暂不能写入」、只读密钥的入口/待同步/409 拒绝、运行锁占用期间的
只读页面与 409 拒绝，以及页面、日志、状态文件中不含明文密钥与外部资源请求；结束时
检查容器内日志、状态与渲染文件并核对捕获页面。脚本内的前端确认流程 harness 在镜像内
用 Node 执行工作副本 `app.js` 与夹具场景，覆盖格式唯一变化、差异行截断、Claude 动态文案、
拒绝原因与下一步分列、服务端时间、刷新恢复运行中操作等新增状态。`tests/e2e-web-sync.sh --self-test` 不需要
Docker，只用桩命令验证清理、外部资源检查与错误退出路径。

重启恢复场景使用 `tests/e2e-web-sync-restart.sh`（同样默认
`IMAGE=multica-runtime:ppy56-candidate`，隔离的项目名/容器名与临时目录，不接触宿主
真实目录或口令；口令只在容器内读取，日志只记录方法与路径）。脚本先保存接管连接并
确认写入 DSH/Codex/Claude，核对状态中的 `models_snapshot` 不含密钥；随后破坏 Codex
受管配置与 `models.json` 并重启容器，验证启动自动核对把 DSH/Codex 修复到读回一致、
Claude 文件字节与 mtime 不变、网关无新请求且来源卡片显示成功与时间。第二步用
`docker compose up -d --force-recreate` 重建隔离的 Web 容器（保留数据挂载）以丢失
`~/.claude.json` 可写层，验证黄色丢失提示与「去预览」不自动勾选/写入，手动勾选
Claude 的 MCP、授权并确认后四个条目恢复、提示消失。第三步在新凭据版本保存同地址
（连接绑定变化）并重启，验证核对跳过、显示「连接已变更，请到配置同步页重新预览确认。」
与「去预览」，且所有工具路径零改动、网关无新请求、`last_reconcile` 记录 `skipped`。
结束时检查状态、渲染文件、日志与捕获页面中没有合成密钥或管理员口令，也没有外部
资源请求；`E2E_KEEP_TMP=1` 保留临时目录排查。本地可用 `bash -n` 与
`tests/e2e-web-sync-restart.sh --self-test`（桩 docker，不需要 Docker）验证脚本自身。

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
实际发布端口，但携带回环 Host/SNI；未配置 `MULTICA_WEB_ALLOWED_HOSTS` 时管理台
只回应回环 Host（其他返回 421），非回环发布时从另一台机器访问需先在本机把回环
端口转发到发布地址再经 SSH 本地端口转发访问（见 [监听地址与端口访问](web-security.md#监听地址与端口访问)）。项目名唯一，停止脚本只清理自己记录的项目和
临时目录，并使用一次性容器清理 UID 1000 属主的 0700 临时树：

```bash
IMAGE=multica-runtime:ppy56-candidate tests/web-browser-start.sh
tests/web-browser-stop.sh
```

## 独立部署（原生模式）构建与测试

- `scripts/build-dsh-bundle.sh`：在联网构建机从 `multica-ai/dsh-multica-runtime` 构建 `@multica-ai/dsh-runtime` 的 `.tgz`，供 standalone 发行包内置。
- `scripts/build-dependency-bundles.sh`：在联网构建机打包离线 `npm` 与纯 JS `pnpm@10.34.10` 的 `.tgz`（`offline/deps/{npm,pnpm}.tgz`），供 Web 无 root / 离线自动修复 npm/pnpm。
- `scripts/build-standalone.sh`：离线交叉编译 `CGO_ENABLED=0` 的 `runtime-manager`，生成含可选离线 `multica`、内置 `dsh-bundle/dsh-runtime.tgz`、`deps/{npm,pnpm}.tgz`、`install-standalone.sh`、systemd unit 模板与 `SHA256SUMS` 的 tarball。
- `scripts/install-standalone.sh`：安装到 `~/.local/lib/multica-web/<ver>`、初始化 secrets（只补缺）、复制内置 DSH bundle 到稳定数据目录并配置 `MULTICA_DSH_PROFILE_BUNDLE`、把内置 `deps/{npm,pnpm}.tgz` 复制到 `~/.local/share/multica-web/deps/`、渲染 systemd user unit。
- 原生模式 Go 单元测试：`go test ./internal/web -run 'TestDaemonRunnerSystemd|TestNative|TestEnsurePrivateDir|TestInstallMulticaCLI'` 与 `go test ./internal/render -run TestSymlinkRefusalLeavesLinkAndTargetUnchanged`。
- 完整说明见 [docs/standalone.md](standalone.md)。
