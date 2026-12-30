# Web 管理台：安全、状态与恢复

本文记录运行锁、状态快照、接管标记、`web-init` 恢复/口令轮换、目录权限、TLS/私有 CA、监听地址与安全行为。用户操作入口见 [README](../README.md) 的常见问题。

## 运行锁、状态与入口门禁

Web 启动时先以非阻塞内核 flock 获取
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
  于管理监听的运行时内核完成：HTTPS 模式下缺少证书或管理摘要、HTTP 模式下缺少管理
  摘要时监听关闭（进程保持存活）但运行时仍启动并按模式运行。这类未登记启动在确实没有运行写活动时不改写既有状态快照（不推进
  修订号、不更新启动时间）；缺少快照时仍会创建，已有 pending 仍按规则恢复。锁占用/
  标记损坏/状态只读时不登录不启动并保留管理页供重试；管理监听端口绑定失败时服务以
  退出码 1 结束，并关闭运行时、取消启动自动流程并释放运行锁。
- 服务地址（Multica 连接与 Magpie 页面连接共用同一套目标核准规则）同时接受 HTTP
  与 HTTPS 根地址（默认端口分别为 80 / 443）；主机是回环或未指定字面量
  （`127.0.0.1`、`::1`、`0.0.0.0`、`::`）或正好 `localhost` 的目标一律拒绝（即使
  列入 `MULTICA_WEB_ALLOWED_TARGETS`，继承配置也拒绝），因为 Web 出口代理无法约束
  直连回环或未指定地址。接管模式下，明文 HTTP 目标即使解析到公网地址也必须由部署者
  在 `MULTICA_WEB_ALLOWED_TARGETS` 中逐字列出（会明文传输 PAT 或 Magpie 密钥），未
  列入时保存、预览、登录与查询都拒绝并提示「HTTP 明文目标（即使解析到公网地址）会
  明文传输 PAT 或 Magpie 密钥，必须由部署者在 MULTICA_WEB_ALLOWED_TARGETS 中逐字
  列出后才可使用。」；公网 HTTPS 目标默认允许，非公网 HTTPS 目标需列入名单。目标
  展示、比较、凭据绑定与 `MULTICA_WEB_ALLOWED_TARGETS` 匹配都使用含 scheme 的规范
  地址（`http://host:80/path` 与 `https://host:443/path` 是不同目标），条目按
  Multica 的解析器比较并保留路径前缀（如 `/v1`）；给 Magpie 用时请写不带 `/v1` 的
  服务根地址。接管模式按该规则校验；继承模式中部署者配置的 `MULTICA_SERVER_URL` /
  `MAGPIE_BASE_URL` 视为已核准（HTTP 亦然），不要求列入名单，但 Web 页面查询与模型
  刷新仍要求非回环、非未指定根地址并在每次请求重新解析校验；连接保存与预览遇到回环
  或未指定地址（字面量）时提示「回环或未指定地址（`127.0.0.1`、`::1`、`0.0.0.0`、
  `::`、`localhost`）无法由 Web 登录出口代理约束，已拒绝；请部署者改用可经代理访问
  的地址。」。继承态环境变量地址被回环/未指定规则拒绝时，Magpie 页面显示
  「MAGPIE_BASE_URL 是回环或未指定地址，页面不能代为查询密钥和刷新模型，工具配置
  不受影响。」，下一步为「需要页面查询时，请部署者修改 MAGPIE_BASE_URL，改用可经代理
  访问的地址。」，不再提核准名单；启动自动配置仍沿用旧入口渲染器的地址处理。
  预览/保存归一化并显示前后地址，解析失败允许保存/预览；Multica 地址变化必须重新
  输入 PAT，Magpie 地址变化必须重新输入密钥（空白或仅空白的密钥在弹出确认框前就被
  拒绝），旧凭据不会发往新目标；保存即接管但不登录、不启动 daemon，也不写宿主
  `.env`。清除凭据进入已停用且不自动停止运行中的 daemon；可选同时删除 profile 登录，
  仅当当前 profile 登录匹配当前生效或已保存版本时允许（提交后清理幂等可重试）。
- Magpie 页面的密钥查询/模型刷新请求使用独立严格客户端：忽略环境代理、不跟随
  重定向、响应上限 8 MiB；HTTPS 目标强制 TLS ≥ 1.2，HTTP 目标使用普通 HTTP 客户端
  （不做 TLS、不加载私有 CA），并按共享目标规则映射本地失败（分类「目标未获核准」、
  原因「目标未经核准或连接到了非核准地址，已拒绝。」、下一步「请核对目标地址或部署者
  核准名单后重试。」；未列入名单的明文 HTTP 目标改显示上述 HTTP 明文提示，下一步
  「请部署者在 MULTICA_WEB_ALLOWED_TARGETS 中逐字列出该 HTTP 根地址后重试。」）；
  TLS 失败原因使用「无法建立安全连接：证书或 TLS 版本不符合要求。」。Magpie 网关返回的查询/刷新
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
  HTTP(S) 出口只经过一个仅存在于登录期间的 `127.0.0.1` 回环出口代理：HTTPS 目标
  接受 `CONNECT` 隧道，HTTP 目标接受普通绝对 URI 转发（去掉 `Proxy-Authorization`/
  `Proxy-Connection`，不自行跟随重定向，并逐次重新解析校验）；只接受规范目标的精确
  主机+端口、自行解析并校验地址后按解析地址拨号；其他目标、其他端口、跳转到其他来源
  的后续请求、未列入核准名单的明文 HTTP、回环或未指定结果（字面量或解析到回环/未指定）
  以及接管态未列入核准名单的非公网结果都归本地分类「目标未获核准」。主机名解析失败
  （解析器报错或无结果）、代理解析失败以及已解析地址的拨号失败归「网络不可达或证书
  错误」。继承态中部署者写死的 `MULTICA_SERVER_URL` 视为已核准（HTTP 亦然），不必
  列入 `MULTICA_WEB_ALLOWED_TARGETS`，但仍必须是 HTTP 或 HTTPS、非回环、非未指定，
  并同样经过该出口代理；接管态 HTTP 目标必须逐字列入名单（即使解析到公网地址），
  非公网 HTTPS 目标也必须列入名单。启动前的目标检查失败时不把 PAT 交给 CLI；CLI
  成功但没有经该代理建到规范目标（HTTPS 隧道或 HTTP 转发）不提交并归「CLI 缺失或
  版本未验证」。代理自身不跟随重定向，重定向目标会在后续请求时按主机、端口或协议
  不匹配被拒绝。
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
  输出）并归一化状态/版本/设备名（设备名只接受当前生效的 Web 管理名称或当前受管 daemon
  启动时使用的名称；Web 修改仅允许 64 个字符以内的中英文、数字与 `. _ -`，并在保存前
  校验预览确认令牌）：退出码 0 须带可识别状态词，退出码 1 仅当状态词为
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

## web-init 与恢复/轮换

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
- 证书 SAN：新生成的管理证书除回环 `localhost`、`127.0.0.1`、`::1` 外，还包含
  `MULTICA_WEB_ALLOWED_HOSTS` 中显式列出的 IP/DNS SAN（去重；条目必须是 IP 或
  合法主机名，可带端口但 SAN 忽略端口）。已有证书不会被普通 `web-init` 或
  `serve` 静默覆盖或改写；如果已有证书未覆盖某个允许的 Host，`web-init` 会先
  校验现有证书并通过后仅输出警告、返回成功，`serve` 启动时也输出警告并继续
  加载现有证书。需要让证书覆盖新 Host 时，显式运行 `--rotate-certificate`
  （别名 `--reissue-certificate`）；
- 再次运行普通 `web-init` 是幂等的：不修改已有口令、摘要、证书、主密钥、状态或
  可选 `multica_pat`；`web-init` 只打印路径与恢复提示，不打印口令、摘要或密钥
  内容。

## serve 的只读降级

摘要或证书/私钥缺失、无效时，`serve` 关闭管理监听并记录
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
# 显式重签管理证书与私钥（仅替换这两个文件，SAN 覆盖回环与当前 MULTICA_WEB_ALLOWED_HOSTS）
docker compose -f docker-compose.yml -f docker-compose.web.yml --profile web-init run --rm --no-deps web-init web-init --rotate-certificate
```

`--rotate-certificate` 与 `web-init` 共用同一部署本地锁；只替换
`secrets/web-tls/admin.crt` 与 `secrets/web-tls/admin.key`，先写私钥再写证书，
写证书失败时回滚旧私钥并删除新私钥，不触碰口令、摘要、主密钥、状态快照或
`multica_pat`。它会准备并收紧 `secrets/web-tls` 目录（0700），不改写其他目录
元数据，也拒绝替换符号链接/非普通文件。重签后需重启管理服务才生效，命令输出会
给出具体重启命令（与轮换口令相同：
`docker compose -f docker-compose.yml -f docker-compose.web.yml up -d --force-recreate runtime`）。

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
| `secrets/web-tls/` | `/run/web-tls`（整目录只读） | `admin.crt`（自签名 ECDSA P-256，SAN 含 `localhost`、`127.0.0.1`、`::1` 及 `MULTICA_WEB_ALLOWED_HOSTS` 的 IP/DNS）与 `admin.key` |
| `data/multica/`、宿主 `~/.claude` 等 | 原有挂载 | 与经典模式相同 |

## Linux UID 规则

镜像以基础镜像的 `ubuntu` 用户（UID/GID 1000）运行，生成的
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

## 读取管理口令（无需 sudo，不放宽权限）

`data/web-host/admin-password.txt`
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

## 运行时接管标记与业务 PAT 注入点

`~/.multica/web-runtime/takeover.json`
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

## 证书信任

浏览器首次访问 `https://127.0.0.1:18443/` 会提示自签名证书；可先
查看 SHA-256 指纹，再导入系统或浏览器信任库：

```bash
docker run --rm --entrypoint /bin/cat \
  -v "$PWD/secrets/web-tls:/run/web-tls:ro" \
  multica-runtime:latest /run/web-tls/admin.crt | openssl x509 -noout -fingerprint -sha256
```

## Magpie 私有 CA

设置 `MULTICA_WEB_MAGPIE_CA_FILE` 后，Web 页面密钥查询与模型刷新请求的严格客户端会从系统根证书池（或测试注入的根证书池）起步，把该 PEM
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

## 监听地址与端口访问

管理台只监听容器内 `8443`，Compose 默认只把宿主机端口发布到 `127.0.0.1`，并允许
宿主机端口与容器端口不同：产品覆盖层固定 `MULTICA_WEB_LISTEN` 为 `:8443`，
只把 `MULTICA_WEB_PORT` 作为宿主发布端口配置项。默认协议是 HTTPS
（`MULTICA_WEB_SCHEME=https`），管理台默认只回应回环 Host（`localhost`、
`127.0.0.1`、`[::1]` 及其端口形式），其他 Host（包括局域网 IP）一律返回 421；
默认证书也只含回环 SAN。

内网 HTTPS 部署需同时设置 `MULTICA_WEB_ALLOWED_HOSTS`（逗号分隔 IP/域名，例如
`172.16.2.73,admin.internal`）：

- Host 白名单：`requireAllowedHost` 与 `sameOrigin` 在回环之外只接受显式列出的
  Host（忽略端口，按规范化主机名或 IP 精确匹配；拒绝含 scheme、路径、通配符、
  无效端口或未指定地址的条目），未列出的 Host 仍返回 421，跨源/错误 Origin 仍
  返回 403。
- 证书 SAN：首次 `web-init` 生成的证书包含这些 Host 对应的 IP/DNS SAN；已有证书
  不会被普通 `web-init` 静默覆盖，若未覆盖白名单 Host 只会输出警告。`web-init`
  服务通过 Compose 环境读取 `MULTICA_WEB_ALLOWED_HOSTS`（写入 `.env` 或从当前
  shell 导出），首次初始化和手动重签命令一致。已在运行的部署需显式执行下面的
  重签命令，再重启 `runtime` 服务：

```bash
docker compose -f docker-compose.yml -f docker-compose.web.yml --profile web-init run --rm --no-deps web-init web-init --rotate-certificate
docker compose -f docker-compose.yml -f docker-compose.web.yml up -d --force-recreate runtime
```

- 端口发布：`docker-compose.web.yml` 仍默认发布到 `127.0.0.1`；如需从内网其他
  主机直接访问，由部署者通过自己的 Compose override 或宿主防火墙/反向代理调整
  端口发布，管理台自身仍按 Host 白名单与证书 SAN 校验。

### 明文 HTTP 模式

显式设置 `MULTICA_WEB_SCHEME=http` 时（默认仍为 `https`，不配置时行为不变）：

- `serve` 不读取也不要求 `secrets/web-tls/admin.crt`/`admin.key`，跳过证书加载，
  使用 `http.Serve` 监听，仍校验 `web_admin_digest` 管理口令摘要；缺失或损坏摘要
  时管理监听照常关闭并记录日志。
- 会话 Cookie 跟随协议：HTTP 下 `Secure=false`，且不能使用浏览器会拒收的
  `__Host-` 前缀，改为 `multica_session` 与 `multica_pre`（`__Host-` 前缀只用于
  HTTPS）；`HttpOnly`、`SameSite=Strict`、`Path=/`、空闲 30 分钟/最长 8 小时规则
  保持不变。HTTPS 下仍为 `__Host-multica_session`/`__Host-multica_pre` 且
  `Secure=true`。
- CSRF / Origin 按当前协议匹配：HTTP 模式只接受 `http://<当前Host>` 同源；
  `https://` Origin、跨源、错误端口或缺失 Origin 的写请求返回 403。HTTP 下同样
  受 `MULTICA_WEB_ALLOWED_HOSTS`（及默认回环 Host）约束，未列出的 Host 返回 421。
- 该开关只影响 Web 管理台自身监听与 Cookie；Multica / Magpie 的上游服务根地址
  同时支持 HTTP 与 HTTPS（明文 HTTP 目标仍须显式列入 `MULTICA_WEB_ALLOWED_TARGETS`，
  回环与未指定地址规则不变）。HTTP 模式会把管理口令与 Cookie 明文传输，只应显式用于
  隔离内网环境。

`WEB_BIND_ADDR` 只是测试脚本（`tests/e2e-web-a.sh`、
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

## 首次启动、口令恢复/轮换与只读保护

以下场景按真实文件移动/恢复执行，并断言 `state.json` 字节和 mtime 不被改动；
文件内容比较在同镜像一次性容器内完成，读取失败明确 FAIL，宿主只比较容器返回的
标量/元数据：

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

## 安全行为

口令原值和摘要不会进入日志或页面，验证通过前不返回容器、服务地址或
配置信息；服务端内存会话使用随机 256 位 ID，登录轮换，空闲 30 分钟或最长 8 小时
失效；HTTPS 下 Cookie 为 `__Host-` 前缀、Secure、HttpOnly、SameSite=Strict、
Path=/，HTTP 下为 `multica_session`/`multica_pre`、无 Secure、其余属性相同；
写请求只接受同源 POST，严格核对 Origin/CSRF（按当前协议与 Host），响应禁跨域、
禁嵌帧、禁缓存（CSP `default-src 'self'`、`form-action 'self'`，无内联脚本/
样式）。HTTPS 下缺摘要或证书、HTTP 下缺摘要时管理监听关闭并记录日志，`serve`
保持运行，B 段 daemon 接入后不会被阻断；
缺主密钥、错密钥、损坏快照或更高版本快照时状态只读报错、禁止覆盖，也不回退到
继承凭据。`state.json` 使用内核文件锁、同目录临时文件同步后原子替换。
凭据存储 v1 只定义信封与 AAD 绑定契约（服务、规范化目标、不可变凭据版本），
不绑定整个快照 `revision`；A 段不提供凭据写入界面，写路径与恢复行为属于 B–D 段。
