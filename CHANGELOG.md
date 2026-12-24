# Changelog

## [0.6.8] - 2026-12-24

- 抬 `requires_kore` 上界至 `<0.3.0`，兼容内核 0.2.0；按 RELEASE.md §1 因 `info.json` 改变 dist sha 做 patch bump

## 0.6.7 (2026-12-08)

- feat(engine): 新增 `container.engine.install`（D2）：经内核 root-action 通道执行「包索引刷新 → 安装 → 回读版本」，
  按本机发行版探测 apt-get / dnf；`dry_run=true` 只给包管理器 / 包名 / 命令 / 风险，不执行；
  真实执行需 `confirm=true`，结果区分 `executed` 与 `verified`，回读版本未变不报成功。
- security(engine): 包名限 ADR-0075 闭集 `docker.io | docker-ce | containerd.io`，
  闭集外（含 podman）返回 `E_UNSUPPORTED`；装前确认未安装，已安装拒装；
  通道缺失 `E_NEED_ROOT`，dnf 外部仓库缺包等安装失败 `E_UPSTREAM`，不伪造成功。
- chore(root): 新增 6 条 root_actions（pkg-apt-update / pkg-apt-install / pkg-dnf-makecache /
  pkg-dnf-install / pkg-apt-remove / pkg-dnf-remove，共 9 条 ≤20）；install 声明
  `writes_host=true` + `target` + `purge_kind=package.remove`，成功后进 changes.jsonl 可回滚。
- docs: `info.json` / `manifest.json` 版本 bump 0.6.6 → 0.6.7；新增方法级能力
  `container.engine.install=system:admin`（方法数 25，命令数仍 27）。
- test: 进程内 fake RootAction 断言 dry_run 零调用、update→install 调用序列与 id/args、
  闭集外与 podman 拒绝、已装拒装、E_NEED_ROOT、confirm 缺失拒绝、回读版本未变不报成功。
- scope: 本仓 dist 未重打、kore-plugins 索引未更新、UI 未改（后续卡处理）；
  引擎卸载与跨版本迁移、容器编排（G-11）均不在本版范围。

## 0.6.6 (2026-12-04)

- feat(restore): 新增 `container.restore`（D6）：镜像走 `docker image load -i`，卷走一次性 helper 容器解包；
  文件必须位于插件备份目录白名单内（拒绝 `..`、符号链接、非普通文件、扩展名不符）。
- feat(restore): 默认**不覆盖**——镜像先读备份内 `manifest.json` 的 `RepoTags` 并预检本机标签，
  卷先探测是否非空；命中即 `E_CONFLICT`，需显式 `overwrite=true`。
- feat(rotate): 新增 `container.backup.rotate` / `container.backup.rotate.undo`（D6）：超出 `keep` 的旧备份
  `rename` 到 `<KORE_STATE_DIR>/container-backups/.trash/<rotation_id>/` 并写回滚清单，不直接删除；
  `undo` 按清单移回，目标已存在则跳过不覆盖。
- fix(backup): 备份落盘前拒绝覆盖同名文件（同一秒重复备份 → `E_CONFLICT`）。
- chore: 版本 bump 0.6.5 → 0.6.6；新增 3 个方法（`restore` / `backup.rotate` / `backup.rotate.undo`，均为 `system:admin`）。
- test: 备份路径白名单、轮转 + 回滚、非法 kind/keep/rotation_id、未注入状态目录 fail-closed、
  dispatch 确认与边界拒绝。
- test(vm): 在临时 Ubuntu Noble VM（docker 29.1.3）验证 `docker image save/load` 的
  `Loaded image:` 输出、卷 tar 备份/恢复、非空卷探测与 `.trash` 移动/回滚；临时 VM 已清理。

## 0.6.5 (2026-12-04)

- feat(backup): 新增 `container.backup` / `container.backups`（D6）：镜像走 `docker image save`，
  卷走一次性只读 helper 容器打包；产物只写 `<KORE_STATE_DIR>/container-backups`，未注入状态目录
  时 fail-closed；镜像引用/卷名先过白名单，文件名收敛防路径穿越；备份必须 `confirm=true`。
- feat(monitor): 新增 `container.diskUsage`（D7）：`docker system df` 优先 JSON，失败退回文本表格解析。
- chore: 版本 bump 0.6.4 → 0.6.5（minor：新增方法面）。
- test: 新增 `docker system df` JSON/表格解析、文件名收敛、卷名校验、备份目录缺失、
  dispatch 与非法输入拒绝用例。

## 0.6.4 (2026-12-04)

- feat(engine): 新增 `container.engine`（D1 版本发现 + D5 运行态）：读 docker CLI / daemon 版本、
  API 版本、存储驱动、cgroup、rootless、资源计数，以及 `docker` systemd 单元的 active / enabled；
  缺失与降级都落在结果字段（`error_code` / `hint` / `install_hint`），不抛协议错误。
- feat(engine): 新增 `container.engine.upgrade`（D10）：只读探测 apt / dnf 的已装与候选版本，
  返回可复制升级命令，`executed` 恒为 false——ADR-0022 形状表没有包管理器，插件不越权代执行。
- feat(engine): 新增 `container.engine.start` / `stop` / `restart`（D5）：经内核 root-action 通道执行
  `systemctl <动词> <unit>`，unit 由插件白名单收窄到 `docker` / `docker.service` / `containerd`
  （含 `.service`），`stop` / `restart` 必须 `confirm=true`；提权通道缺失时 `E_NEED_ROOT` 并给手工命令。
- chore(sdk): `kore/pkg/pluginapi` 0.1.3 → 0.5.0（需要 `systemctl start|stop|restart` 的受控写形状）。
- test: 新增引擎解析单测（CLI / version / info / apt policy）、方法面 dispatch 与拒绝用例、
  root_actions「声明 ↔ 代码」一一对应校验，以及包管理器形状不可声明的反例自证。
- chore(release): 版本 bump 0.6.3 → 0.6.4（minor：新增方法面与 root_actions）。

## 0.6.3 (2026-12-01)

- fix(errors): docker 连接失败族从 3 条旧文案补齐为 **5 类**——经典 CLI（`Cannot connect to the Docker
  daemon ...`）、经典问句（`Is the docker daemon running?`）、Desktop/context（`docker daemon is not
  running`）、docker 29+ 新 CLI（`failed to connect to the docker API ...`，含 socket 路径不存在与主机名
  解析失败）、旧版 HTTP 客户端包装（`error during connect: ...`）。五类统一 `E_UNSUPPORTED` +
  `detail.reason=docker_missing`，并给出可操作提示（启动 dockerd、检查 `DOCKER_HOST` / `docker context` /
  主机名解析、远程 daemon 查网络与 TLS），同时保留 CLI 原文；不再让 docker 29 的缺失 socket 落到通用
  `E_UPSTREAM`。
- fix(errors): 契约边界不变——`permission denied` + docker.sock 仍优先返回 `E_NEED_ROOT`（ADR-0018），
  超时 / SIGKILL / daemon 业务错误 / 镜像仓库 DNS 失败 / 容器内应用 `connection refused` 仍为
  `E_UPSTREAM`（裸的 `connection refused` / `no such host` 刻意不入连接失败族，避免误判容器输出）。
- test(fault): `real_daemon_test.go` 的 `unix_socket_missing` 收紧为硬断言 `E_UNSUPPORTED` +
  `detail.reason=docker_missing` + 保留 docker 29 新文案原文（原口径接受 `E_UPSTREAM`，属生产分类缺口）；
  新增连接失败族正/反向单测（含权限分支优先级与误判防护）。
- chore(release): 版本 bump 0.6.2 → 0.6.3（patch：仅错误分类与测试，无协议/方法面变更）。

## 0.6.2 (2026-11-30)

- test(boundary): 新增 `tests/boundary/` 五个文件（公共夹具 + 异常输入 / 权限 / 资源耗尽 / 并发四类边界），
  覆盖方法名域、params 形状、容器 ID 1..128、logs tail 1..2000、since 64、stop timeout 0..300、
  update 内存 6MiB..1TiB 与 CPU 0.01..1024、镜像引用 255、exec denylist 与 root confirm、
  保护名单名称/完整 ID/短 ID 命中拒绝、非 linux 全量 E_UNSUPPORTED；含 `t.Parallel`、`go func`、`sync.WaitGroup` 并发证据。
- chore(depth_level): `basic` → `production`，补齐 G-20 判据①要求的边界用例（fault 已达标）。
- chore(release): 版本 bump 0.6.1 → 0.6.2（仅测试与深度等级，patch）。

## 0.6.1 (2026-11-25)

- docs(l10n): 新增 zh/en/es/fr/de/ru/pt 七语 locale 与 docs/DETAIL 文档，README 顶部加语言切换行（无日语、无 ja 文件）
- docs(oss): 补齐 .github/dependabot.yml（npm + github-actions weekly）、.github/CODEOWNERS、SECURITY.en.md 忠实译文
- docs(wiki): 落盘六页 wiki 源文档；CONTRIBUTING 补 Git Flow 分支模型与 SSH 签名约定；README 增加中文 star 提示

## 0.6.0 (2026-11-24)

- feat(config): 补齐配置契约 `container.config.get` / `container.config.set`（docs/PLUGIN-CONFIG.md §1/§2），
  统一配置面板可为本插件渲染独立设置表单——不再依赖 `KORE_*` 环境变量 + 重启内核
- feat(config): schema 显式定义 3 个真实可配置项（`docker_bin` / `protected_containers` / `docker_timeout_ms`），
  全部中文 label+help+default+required，类型仅 string/list/int（G-24 禁 object/any）；container 不持有 daemon
  凭据，无 sensitive 字段，如实标注（G-30）
- feat(config): 优先级 `config.json` > 环境变量 > 代码默认值；启动加载损坏文件即失败，不静默回退（§3/§4）
- feat(config): `config.set` 校验 → 0600 原子写 → 更新内存 → 返回 applied；三项均按每次调用重读实现热生效
  （`restart_required=false`），失败项返回 E_INVALID 且不改旧配置（§5/§8）
- test(config): 新增契约测试——schema 逐字段核对、三来源 source、set 正反例与持久化读回、sensitive 掩码工具、
  dispatch 完全限定名/裸名路由命中；`go test ./...` 与 `go test -race ./...` 全绿
- chore(release): 版本 bump 0.5.5 → 0.6.0（feat：运行时行为变更，按 G-17 发版纪律）

## 0.5.5 (2026-11-24)

- chore(depth_level): `production` → `basic`，依据 `PLUGIN-CATALOG.md` §6.1 升级判据——升 `production` 要求
  ①边界用例覆盖（异常输入 / 并发 / 权限不足 / 资源耗尽各 ≥1 例并进 CI）与 ②故障注入通过**两条都满足**；
  本仓 `tests/fault/` 四类故障注入真实 PASS（②达成），但 `tests/boundary/` 不存在、并发用例
  （`t.Parallel`）0 命中，①无证据 → 原 `production` 属单维度达标的**过度声明**，索引的 `basic` 才是正确值
- chore: **不是降级缺陷**——零代码变更，执行面 / 拒绝清单 / 故障矩阵均未改；边界用例与高级配置延到 v1.1
- chore(release): 版本 bump 0.5.4 → 0.5.5（`info.json` 在 dist 包体内，改元数据必须 bump，RELEASE §1）

## 0.5.4 (2026-11-23)

- **行为变更**：`docker.sock` 无权访问时由 `E_UNSUPPORTED` 改为 **`E_NEED_ROOT`**（`detail.reason=need_root`），对齐 ADR-0018 降级矩阵（container × docker.sock）；message 提示「由管理员通过内核提权通道（`root_actions`）授权后重试」，仍不引导加入 docker 组（等价 root、绕过审计）
- fix: 权限分支前移到「daemon 不可达」之前——docker 无权访问 socket 的输出同时含 `permission denied` 与 socket 路径，原先会被 daemon 分支吞掉并误报成「daemon 没启动」
- 保持不变：非 Linux / 无 docker CLI / daemon 不可达仍 `E_UNSUPPORTED`；拒绝清单与逃逸参数仍 `E_UNSUPPORTED`；保护名单仍 `E_UNAUTHORIZED`
- 前端影响：可据 `code=E_NEED_ROOT` 区分「权限不够去授权」与「依赖缺失去装 docker」，不再靠 message 字符串判别

## 0.5.3 (2026-11-23)

- fix: 修正 docker 权限引导——不再建议加入 docker 组（与 ADR-0018 冲突）；socket 权限错误改为「请通过内核提权通道授权，或由管理员按最小权限原则自行配置」，代码注释写明 docker 组等价 root、会绕过提权审计

## 0.5.2 (2026-11-23)

- fix: `container.exec` 错误码语义修正——拒绝清单/逃逸参数 → `E_UNSUPPORTED`、root 未确认 → `E_INVALID`、docker 不可用 → `E_UNSUPPORTED`；三类统一带显式 `detail.reason`（`denylist` / `escape_flag` / `confirm_required` / `docker_missing`），前端不再靠 message 字符串判别

## 0.5.1 (2026-11-23)

- build(dist): 定位 `size_bytes` ±1/±2 根因——该字段写在 `info.json` 内、info.json 又在包内（**自指**），且改数字会同时改变 deflate 匹配与 `SHA256SUMS` 里的 info.json 摘要，映射**非单调**（61 点窗口实测 -29..+32 字节跳变）；`make dist` 改为**先搜精确不动点（±64 窗口，声明 == 实测）**，找不到才回退 ±2 并打 WARN（口径：声明值仅供预检，权威尺寸=release 资产实测）
- chore: 本仓示例——size_bytes 由 1527625 收敛到 **1527627**（与实测逐字相等）

## 0.5.0 (2026-11-23)

- feat: `container.exec` 一次性命令执行——固定 argv、不经 shell；`timeout_ms` 缺省/越界夹取到 **30s** 并标 `timeout_clamped`；stdout/stderr 各截断 **256 KiB**（标 `truncated`）；默认容器内**非 root**（`user` 可显式指定），root 需 `root:true` + `confirm:true`；内置拒绝清单与逃逸参数拦截
- test: argv 透传 / 超时夹取 / 输出截断 / 拒绝清单与 confirm 门禁

## 0.4.1 (2026-11-23)

### Changed

- 提升为 `production` 深度等级（`depth_level`），故障注入测试已覆盖 6 个场景

## 0.4.0 (2026-11-23)

- feat: `info.json` 新增方法级 `method_capabilities`（12 条）：读方法 `list` / `inspect` /
  `logs` / `stats` / `images` / `health` → `system:read`；写方法 `start` / `stop` /
  `restart` / `pull` / `rmi` / `update` → `system:admin`。此前只有插件级 capability，
  内核按方法授权与审计的粒度不足（§3.5 #12）
- feat: `container.images`（只读列镜像，`docker images --format '{{json .}}'`，含 `dangling` 标记）
- feat: `container.health`（投影 inspect 已有的 `state`/`health` 字段，不额外起 docker 子进程）
- feat: `container.update`（`docker update --memory/--cpus` 改资源限额，至少给一项；
  必须 `confirm=true`；写前解析容器真实身份并过保护名单）
- feat: `container.pull` / `container.rmi` 显式镜像管理；`pull` 只由用户显式触发
  （`confirm=true`），插件不做后台拉取、无 ticker；输出受 64 KiB 预算限制
- security: **明确不做 `exec` / `shell` / `attach`**——插件进程按 ADR-0018 保持低权
  （真 root 部署下降权到 `kore-<id>`），容器内命令执行等同绕过插件权限模型，且容器
  编排属 G-11 不做项。调用 `container.exec` 等方法在触达 docker 前返回
  `E_UNSUPPORTED` 并说明理由；没有白名单命令、没有交互式入口、没有输出采集面
- security: 镜像引用形状校验（首字符字母/数字，仅字母数字与 `. _ / : @ -`，上限 255）
  在触达 docker 前拒绝空白、引号、`$()` 与 `-` 开头的 flag 注入；`rmi` 被运行中容器
  引用时映射 `E_CONFLICT`，拉取鉴权失败映射 `E_UNAUTHORIZED`
- test: `info.json` 的 `method_capabilities` 与代码方法表逐条一致性表驱动测试（含
  capability 分类与「无遗漏 / 无多余」）；镜像解析、`pull`/`rmi`/`update` 参数与确认、
  保护名单拒绝、`health` 投影、`exec`/`shell` 拒绝用例
- docs: README 补齐新方法、安全护栏与权限矩阵；`logs` 注释里的「缺省 100」更正为 200

## 0.3.0 (2026-11-23)

- feat: `container.logs` 新增可选 `since`（原样作为 `docker logs --since` 的 argv 元素，
  支持 Go 时长 / Unix 秒 / RFC3339，形状校验拒绝空白等明显误传），`tail` 缺省 100 → 200
- feat: `container.list` 每条新增 `protected` 布尔：命中保护名单的容器由前端展示锁标并禁用启停
- feat: 保护名单短 ID 改为 ≥6 位十六进制**双向**前缀匹配——名单给完整 ID、`docker ps` 只
  拿到 12 位短 ID 时同样命中
- feat: `container.inspect` 资源限额新增 `restart_policy`（docker HostConfig.RestartPolicy.Name）
- test: `TestProtectedListFlag`（stop common-mysql 被 E_UNAUTHORIZED 拒绝 + list 标记）、
  `since` 形状校验、反向短 ID 前缀命中


## 0.2.0 (2026-11-23)

- feat: 真实容器列表/详情/日志/启停/统计（去 noop）
- build: 位级可复现打包（stage chmod + tar --mode 归一、size_bytes 收敛），二进制改嵌 manifest.json，消除同版本 sha 漂移

## 0.1.0 (2026-11-23)

- feat: 新建 container 插件骨架，复用 kore.plugin.v1 握手与会话循环
- feat: `container.list` / `container.inspect` 从 noop 占位改为**真实 docker CLI**：
  `docker ps --format '{{json .}}'`（`all` 可选）解析为
  `{id,name,image,state,status,ports,created,running_for}`；
  `docker inspect` 收敛为 `{id,name,image,state,config,network,mounts,resources,health}`
  （`restart_count` 取顶层字段、端口数组化、网络 IP 确定性选取）
- feat: `container.logs`（`docker logs --tail N`，stdout+stderr 合并，单行 ≤8 KiB、
  总量 ≤2 MiB、超限标记 `truncated`）、`container.start` / `container.stop` /
  `container.restart`（stop/restart 必须 `confirm=true`，`timeout` 0..300 秒）、
  `container.stats`（`docker stats --no-stream` 解析 CPU%/内存/网络 IO/块 IO/PIDs）
- security: 容器标识只接受 `^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`，注入形状在触达
  docker 前返回 `E_INVALID`；所有调用固定 argv、不经 shell；单命令 20s 超时
- security: `KORE_PROTECTED_CONTAINERS` 保护名单（名称 / 完整 ID / ≥6 位十六进制
  短 ID）+ 自动探测宿主自身容器 ID，命中时 start/stop/restart 返回 `E_UNAUTHORIZED`
- security: inspect 的 env 名称含 `PASS/TOKEN/SECRET/KEY` 时值替换 `***`；
  非 Linux / 无 docker CLI / daemon 不可达 / 无 socket 权限返回 `E_UNSUPPORTED`
- refactor: 方法名按协议统一为 `<plugin-id>.<action>`，只接受 `container.*`；
  移除 `noopExecutor` 与 `managed` / `applied` 占位语义
- test: `internal/containerop` 覆盖 ID 正则与注入、保护名单、confirm 必填、ps/inspect
  fixture、env 脱敏、logs 单行截断、stats 换算；`tests/fault/` 扩为四类故障注入
  （kill / timeout / disk / cgroup）覆盖七个方法
- test: 新增 `tests/e2e/` 真实 docker 端到端（list → inspect → logs → stats →
  stop 缺 confirm 被拒 → stop/start/restart → 注入拒绝 → 保护名单拒绝 → 清理），
  默认跳过，`KORE_CONTAINER_E2E=1` 开启
- build: 确定性打包（--sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner +
  gzip -9n + chmod 归一）
- build: go:embed 源改为静态 manifest.json（不含 size_bytes），消除打包自指震荡
