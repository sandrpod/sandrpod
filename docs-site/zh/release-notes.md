---
title: 发布说明
description: 每个版本改了什么，其中哪些改动会破坏东西。
---

# 发布说明

## 0.13.19

Toolbox 新增服务端递归文件搜索与内容过滤，同步对齐 `langchain-sandrpod 0.3.0`（`deepagents 0.7` 后端契约）。

| 领域 | 改了什么 |
|---|---|
| Toolbox 搜索 | `GET /files/search?recursive=true` 支持递归 glob（`*.py`、`src/**/*.py`、花括号展开），仅返回常规文件，携带 `truncated` / `truncation_reason` 并完整执行 hardlock 与符号链接门禁；`GET /files/find?detail=true` 新增 `glob`、`ignore_case`、`max_count`、可重复 `exclude_dir` 及 `truncated`。不传新参数时两接口完全保持原样 |
| LangChain SDK | `langchain-sandrpod 0.3.0`（已发布 PyPI，要求 `deepagents>=0.7.49`）：将异步文件方法指回文件 API 以避免绕过权限门禁，对齐 `write`/`read`/`execute`/`grep`/`glob` 的 0.7 契约，对旧版 toolbox 自动客户端降级，并在 CI 中跑 LangChain 沙箱一致性套件 |

## 0.13.18

一处修复，针对员工机与托盘部署：超时的同意对话框可能迟迟不返回。

| 领域 | 改了什么 |
|---|---|
| 授权弹窗 | 对话框的 stdout 是 prompter 持有的管道，它启动的任何子进程都会继承。超时杀掉对话框后，孙进程仍持有管道，`Wait` 会一直等到它退出，于是超时永远不返回。现在每个平台（zenity、kdialog、osascript、PowerShell）的排空都以一秒为上限，之后按原本语义报告超时 |

## 0.13.17

控制面转发进 worker 的路径上，两处重定向处理修复。跑共享集群或 E2B 兼容面的
部署建议升级。

| 领域 | 改了什么 |
|---|---|
| 重定向 | 隧道客户端与 poder 的流式代理客户端不再跟随 `3xx`：沙箱自己控制 `Location`，worker 的 mux 又会把 `..` 路径答成重定向，跟随其中任何一个都会以服务端身份把请求重新发往别的沙箱的 toolbox 或 poder 内部路由。`3xx` 现在原样转交调用方 |
| 点段 | `%2e%2e` 解码后就是 `..`，此前会到达 worker，被其 mux 清洗成跨沙箱的重定向。`/api/v1/sandboxes/{name}/…` 与 E2B 端口代理在拼接路径前拒绝解码后的 `.` / `..` 段，返回 `400` |

## 0.13.16

一次全仓库审计：每个对外表面都有安全修复，并修掉了一批只在重启、重试和多租户
环境下才暴露的可靠性问题。如果跑的是共享集群、E2B 兼容面、员工机 agent，或除
`local` 以外的云厂商，建议升级。

| 领域 | 改了什么 |
|---|---|
| 调度 | SQLite/PostgreSQL 上的选点只校验了第一个能力要求，带出口策略的 gVisor 沙箱可能落到 runc 节点、GPU 沙箱可能落到 CPU 节点。现在每一项能力都必须满足 |
| 孤儿机器 | 云主机在开机后失败（等待超时、没拿到公网 IP、跨地域创建）时曾经无人认领、持续计费；现在各厂商自行回收，调度器再保留 ID 兜底 |
| 跨地域 | 阿里云与 GCP 创建时用请求里的地域/可用区，其余所有调用却用配置里的——那台机器查不到、连不上、也删不掉。现在直接拒绝不一致 |
| SQL 后端 | Job 的 routing key 从未落库，导致 Outbox 按显示名找沙箱、取消创建匹配不上、状态回报更新错行。另有三处读改写补上 `FOR UPDATE`，不分页的租户列表不再返回全平台数据 |
| 快照 | 镜像按产出它的沙箱做归属，并记录 owner：常用的“创建 → 快照 → 删除沙箱”流程里镜像仍然可用可删 |
| 凭证 | 流式/WebSocket 代理不再把平台 token 送进沙箱；调用方传入的 `NO_PROXY=*` 不再能绕过 MCP 桥的出口代理（loopback 仍直连）；托盘设置页不再原样渲染规则路径（存储型 XSS） |
| worker | 每次删除都在内存注册表里泄漏一条记录，重试创建会删掉工作区卷，`/execute` 会掐断任何超过 60 秒的命令。三处都已修复，worker 状态改为实时 inspect |
| 审计 | 上传器会被空的轮转文件永久卡住，轮转文件名同秒冲突，末尾半行的轮转文件永远排不空 |
| SDK 与 CLI | 读 `mcp.json` 的瞬时错误曾让 `mcp add` 用单个 server 覆盖整份配置；`create` 遇到 4xx 会白等 15 分钟（同名的 409 还会报成功）；`fs upload` 失败也打印成功；所有比服务端先到期的客户端超时都被加长或加了缓冲 |
| 清理需显式开启 | **全部八家**云厂商的 `Cleanup()` 现在都必须设置 `SANDRPOD_<PROVIDER>_ALLOW_CLEANUP=1` 才执行：它会删除该地域所有租户的实例，此前六家毫无保护 |

另：空闲回收不再反复“停止”已 STOPPED 的沙箱（它的生命周期是保留窗口）；未设
TTL 的 GPU 沙箱按配置上限钳制；AWS 只有在凭证真实可解析时才注册。

## 0.13.15

被删除的机器可以重新注册了。

| 领域 | 改了什么 |
|---|---|
| agent 注册 | 在控制台删除直连（agent）沙箱会按"工作区 + 显示名"打上墓碑，防止仍在重试的 agent 立刻把记录建回来。此前每次被拒绝都会续期墓碑，于是一个一直重试的 agent 会让墓碑永不过期——删掉记录再重装 agent，机器就会永久收到 `410 Gone`，只能重启服务端才能恢复 |
| 现在 | 续期以删除后十分钟为上限：删除在一段时间内仍然"删得掉"，之后 agent 可以重新注册 |

## 0.13.14

一处修复，针对员工机 agent。

| 领域 | 改了什么 |
|---|---|
| agent | `/api/v1/sandboxes/<name>/toolbox/mcp` 现在能在直连 agent 上到达 MCP 桥：之前它被转给内嵌 toolbox，返回 404（`mcp/manifest` 同）。容器沙箱不受影响 |
| 范围 | 只改 `mcp` 子路径，其余 `/toolbox/` 请求仍交给 toolbox；`-mcp-enabled=false` 时行为不变 |

## 0.13.13

沙箱自带的 MCP 端点现在也带工作类工具。

| 领域 | 改了什么 |
|---|---|
| `/mcp` 新增工具 | `exec`、`read_file`、`write_file`、`edit_file`，与桌面工具并列——只拿到沙箱 MCP 地址的 agent 现在可以直接在沙箱里干活 |
| 同一条执行路径 | 每个调用都走 `SandboxOps`，即 toolbox 自己的 executor 和路径鉴权：员工机上的权限门禁、命令黑名单、OS 沙箱、出网环境和审计全部生效 |
| 哪里不提供 | `mcp-gateway`、`--mcp-only` 和 agent 本地管理 socket 不提供；toolbox 设了 `-token` 却没有 `-mcp-token` 时也会隐藏（否则可绕过 toolbox 令牌） |

## 0.13.12

四处租户边界上的安全修复。使用共享节点池、E2B 兼容面，或在 `sandrpod-agent` 上
跑 MCP 服务的部署建议升级。

| 领域 | 改了什么 |
|---|---|
| Worker 身份 | worker 凭据只能使用新 id 或本租户已有的 poder id；绑定到某台机器的 key 只能连那台机器。此前握手会接受任意 id，改写记录的 workspace 并接管它的隧道 |
| E2B 兼容面 | 沙箱主机名不再落到控制面；桌面/调试端口与私有端口需要沙箱 owner（或管理员、或该沙箱的 envd token）；envd token 被限制在自己的沙箱数据面，不再等同 API key；端口代理转发前剥离平台凭据；签名上传只能写签名指定的路径，上限 100 MiB |
| MCP（agent） | stdio MCP 服务改用 toolbox 的子进程环境并在 OS 沙箱内启动，与 agent 的其他进程一致；spawn 授权按"实际运行内容"的摘要而不是服务名记录（`-mcp-sandbox=false` 可恢复旧行为） |
| 限流与文件 | 低于 0.5 req/s 的限流重新可用；新增可选的 `-auth-fail-limit N`，同一地址多次凭据错误后临时拒绝；`files/permissions` 能解析用户名、如实报告 chown 失败、未指定 mode 时不再改动权限 |

## 0.13.11

修复嵌套目录写文件与快照 fork 拷贝 `/workspace` 卷的问题。

| 领域 | 改了什么 |
|---|---|
| Toolbox 文件上传 | `POST /files/upload`（`sandbox_write_file`）在通过权限校验后自动创建缺失的父目录，不再因父目录不存在报 500 |
| 快照 Fork | `DockerPoder.copyVolume` 直接复用当前已就绪的快照镜像拷贝 `/workspace` 卷，避免 worker 未配 `SANDRPOD_TOOLBOX_IMAGE` 时静默回退为空工作区 |

## 0.13.10

修复平台层 `/mcp`（`sandbox_list`）的 JSON Schema 序列化问题。

| 领域 | 改了什么 |
|---|---|
| 平台层 MCP | `required` 为空时不再输出 `"required": null`（修复严格校验 JSON Schema 的 MCP 客户端禁用 `sandbox_list` 的问题），同时为 `sandbox_list` 补充可选分页参数 `limit` / `offset` |

## 0.13.9

统一平台层 MCP（`/mcp`），通过单一静态入口即可发现并调用任意沙箱内的全部 MCP 工具。

| 领域 | 改了什么 |
|---|---|
| 平台层 MCP | 移除 `/mcp` 上硬编码的 5 个 `desktop_*` 转发工具，改为通用元工具 `sandbox_mcp_list` 和 `sandbox_mcp_call`（总计 15 个正交工具）；配置一个固定 URL 即可统一调用桌面、Obscura 无头浏览器及沙箱 `mcp.json` 里的全部工具 |
| 路由与性能 | 统一经 `/api/v1/sandboxes/{sandbox}/mcp` 转发（同时支持容器与直连 `sandrpod-agent`），按 `(caller, sandbox)` 缓存 `Mcp-Session-Id` 5 分钟并在会话失效时自动重握手重试 |
| 安全边界 | 转发前将平台 Bearer Token 移入会被剥离的 `X-Sandrpod-Token`，仅透传显式指定的 `mcp_token`，确保平台 API Key 绝不泄露到沙箱 |

## 0.13.8

给计量/审计消费者提供可计费的沙箱生命周期事件。

| 领域 | 改了什么 |
|---|---|
| 事件 | 沙箱从 `RUNNING`/`STOPPING` 进入 `STOPPED`/`ERROR` 时发 `sandbox.stopped`，恢复运行时发 `sandbox.started`——覆盖 REST start/stop、E2B pause/resume、空闲回收、心跳对账和任务状态回报五条路径 |
| 载荷 | 与其他沙箱事件相同的 owner / CPU / 内存 / GPU / runtime 字段，另加 `from` |
| 兼容性 | 纯增量：创建仍发 `sandbox.running`，删除仍发自己的事件，忽略未知事件的下游不受影响 |

## 0.13.7

三处安全修复，涉及 worker 权限边界与文件门禁。使用员工机模式（`sandrpod-agent`）
或签发过 API key 的部署建议升级。

| 领域 | 改了什么 |
|---|---|
| 文件搜索 | `files.find` / `files.search` 改为逐路径鉴权，不再只校验根目录：hardlock 下的文件被跳过，符号链接无法越出授权目录，`../` 爬不出去，FIFO 也不会再卡死搜索 |
| API key | 吊销最后一把 key 不再把服务器变成匿名管理员入口：索引一旦持有过 key 就保持鉴权，最后一把 key 会被拒绝（除非配置了静态 token），且拒绝与删除是原子的 |
| 任务 | 删除 `GET /api/v1/jobs/poll`：没有客户端在用，而任何 worker 凭据（包括租户的 provision token）都能借此读到所有租户待创建请求及其环境变量 |

## 0.13.6

AWS provider 再修五处，逐条在真实账号上验过。

| 领域 | 改了什么 |
|---|---|
| 实例状态 | 已终止实例报 `TERMINATED` 而不是 `STOPPED`——等待实例消失的调用方不再看到一台"永远停不掉"的机器 |
| 区域字段 | `GetVM` 的 Region 填请求的区域，而不是可用区 |
| 清理 | `Cleanup` 必须显式设 `SANDRPOD_AWS_ALLOW_CLEANUP=1`：它会终止该区域**所有** SandrPod 实例，不分租户，所以不能靠一次方法调用触发 |
| 机型 | `ListInstanceTypes` 改调 `DescribeInstanceTypes`（`us-east-1` 分页返回 1373 个机型），原静态列表仅作离线兜底 |
| 计费归属 | EBS 卷与实例一起打标签，成本分摊和按标签找孤儿都能看到它 |

## 0.13.5

云 provider 按调度器的假设逐条审计，并在真实账号上各跑了一遍。

| 领域 | 改了什么 |
|---|---|
| AWS | 强制 IMDSv2 且 hop limit 为 1；每次 `RunInstances` 带 `ClientToken`，SDK 重试不会多开一台在计费的机器；公网 IP 缺子网、region 与 `AWS_REGION` 不一致都会被前置拒绝；`SANDRPOD_SPOT_AWS` 真正请求竞价；只有 `Success` 算 SSM 命令成功；删除已终止实例不再报错；实例没跑起来会如实报错而不是返回 pending |
| 腾讯云 | TAT 命令给 15 分钟预算（默认 60 秒，装 Docker + 冷拉镜像必然超过）；没到实例的命令会重试；竞价必须带最高价（`SANDRPOD_SPOT_MAX_PRICE[_TENCENT]`）；删除撞上"终止进行中"会重试；zone 与地域不匹配前置拒绝；NAT 部署的"不要公网 IP"被尊重 |
| 部署 | 大陆网络下钉住 `SANDRPOD_TOOLBOX_IMAGE` / `SANDRPOD_EGRESS_IMAGE` 让调度器预拉——否则首次创建会卡在镜像拉取上超时 |

## 0.13.4

一次权限收窄、一个调度修复，以及竞价容量。

| 领域 | 改了什么 |
|---|---|
| 安全 | worker 凭据只能用隧道握手、任务轮询、自身心跳、邀请换取凭据，以及 agent 直连的两个调用（capabilities、出网决策）；沙箱 API 由中间件按白名单拒绝 |
| 调度 | 异步创建在 VM 启动期间是 `PROVISIONING`，resume pass 不再把几分钟的 provisioning 当作丢投递判死；被放弃的行 30 分钟后回收 |
| 云 | 阿里云竞价实例，开关 `SANDRPOD_SPOT_ALIYUN`（`SpotAsPriceGo`）；默认关闭，按量付费不变 |
| 运维 | `poder -version`；`deploy/prometheus/sandrpod-alerts.yml`，基于 `/metrics` 的五条告警 |

## 0.13.3

为嵌入构建导出 `server.VerifyProvisionToken`。

| 领域 | 改了什么 |
|---|---|
| 嵌入 | 自带 `Config.Authenticator` 的程序不会走引擎内置的 token 校验；现在它可以验证调度器签发的每机凭据，而不是把每个被 provision 的 worker 都拒之门外 |

使用内置认证器的服务行为不变。

## 0.13.2

两个修复：一个收窄了被 provision 的机器能做什么，另一个让「没确认送达的创建」真的可以被重投。

| 领域 | 改了什么 |
|---|---|
| 安全 | 调度器开出来的 VM 拿到的是每机一份的 provision token（worker 角色、绑定请求它的 workspace、用平台 secret 签名），不再是平台 admin token，无法管理整个集群 |
| 可靠性 | outbox 认领改用行里实际存储的时间拼写；由导入、`psql` 或旧版本写下的 job 不会再永远停在 `PENDING` 而日志里一个字都没有 |
| 测试 | `SANDRPOD_RESUME_STALE_AFTER` / `SANDRPOD_RESUME_INTERVAL` 让多实例检查用快节拍跑 resumer，不再和生产节奏赛跑 |

没有 schema 变更。worker 不升级也能用这两个修复。

## 0.13.1

修复控制台使用的 pinned create 路径上的持久化。

| 领域 | 改了什么 |
|---|---|
| 持久化 | 指定 worker 的创建现在和调度路径一样默认 `persist_data`；桌面沙箱 stop/start 后不再丢失 `/workspace` |

## 0.13.0

第一个支持 **可选 gVisor 运行时** 的版本。

| 领域 | 改了什么 |
|---|---|
| 运行时 | `runtime: "gvisor"`（CLI `--runtime gvisor`）让沙箱以 `runsc` 运行；worker 宣告 `gvisor` 能力，没有可用节点时创建返回 `409` |
| 节点安装 | `deploy/node-install.sh` 默认安装并注册 gVisor；`--no-gvisor` 可关闭 |
| 网络 | gVisor 沙箱用 `SANDRPOD_GVISOR_DNS` 获得上游 resolver；egress sidecar 写入 `/etc/hosts`，实时网络更新后同步更新 |
| 限制 | gVisor 下快照/分叉返回 `409`（`docker commit` 不捕获 runsc 写入）；GPU + gVisor 返回 `400` |
| CLI | `sandrpod-cli 0.7.3` 增加 `--runtime` |

## 0.12.1

修复 0.12.0 新增的 E2B 快照与 fork 路径。

| 领域 | 改了什么 |
|---|---|
| E2B fork | 子沙箱创建在持有源快照的 worker 上，不再被调度到没有该镜像的节点 |
| E2B 快照 | `create_snapshot` 返回的 ID 就是 Docker 实际存储的 `repo:tag`，`list_snapshots` / `delete_snapshot` 看到同一个值 |
| 放置 | 指定 worker 的创建与正常调度使用同一套租户规则；平台持有的沙箱可以 fork 回源 worker |

## 0.12.0

E2B 表面补到可以无保留地跑官方 SDK，同工作区沙箱也不再共享网络。

| 领域 | 改了什么 |
|---|---|
| E2B 快照 | `create_snapshot` / `list_snapshots` / `delete_snapshot` 映射到 worker 快照镜像；删除时同时清本地 tag 和 registry 副本 |
| E2B fork | `fork` 先给源沙箱做快照，再启动请求的数量，逐项返回成功/失败 |
| E2B 网络更新 | `PUT /sandboxes/{id}/network` 替换运行中沙箱的 egress sidecar；给从未有过策略的沙箱新增策略会明确拒绝，因为 Docker 不能给运行中的容器换网络 |
| 私有端口 | `allowPublicTraffic=false` 让所有公共沙箱端口都要求签名 URL 或 API key |
| 隔离 | 每个非 egress 沙箱独立网桥（`sandrpod-s-<hash>`）；worker 自己接入，删除沙箱时一并清理 |
| 限额 | CPU/内存/存储有安全默认值，不再以 0 传给 Docker 变成"无限"；无主历史记录只对 admin 可见 |
| 出网 | egress sidecar 镜像缺失时会按需拉取，而不是让策略创建失败 |
| CLI | `sandrpod-cli` 0.7.2 独立发布（snapshot `--timeout`、`fs grep` 响应处理、0600 配置） |

## 0.7.1

修的是只有真实部署才会遇到的路径。

| 领域 | 改了什么 |
|---|---|
| PostgreSQL 放置 | worker 选择用了一个 SQLite 专有的 SQL 函数，所以在 PostgreSQL 上没有任何查询能匹配，调度器报"30 秒内没有 worker 注册"。现在放置正常。 |
| 多实例路由 | 创建可以跨实例（`POST /internal/provision`），不再因为选中的 worker 隧道在对端而失败；隧道归属由心跳续期，转发不再在 worker 连上 90 秒后失效 |
| 投递持久性 | 创建把载荷写进 `jobs.request`，崩溃后任何实例都能恢复；认领是 compare-and-swap，所以恰好一个实例投递 |
| 已删除的沙箱 | 恢复器不再重建记录已被删除的沙箱 |
| E2B envd | envd 主机会路由到网关（之前会落到控制面），并且托管构建自带密钥解析器时也会接受 per-sandbox envd token |
| CLI | `sandrpod-cli` 0.7.1 已发布；`egress`、`session` 和当前的 `fs` 语义都在发布包里 |

## 0.7.0

让引擎可以被嵌入的那个版本。

| 改动 | 破坏性 |
|---|---|
| `pkg/server` 承载 API 服务（`cmd/server` 只剩一个 `main`） | Go API：版本号 ldflags 符号位置变了 |
| `SelectBestFor(region, provider, require)` 多了一个 `tenant` 参数 | Go API：编译错误，一行迁移 |
| `Config.Authenticator` / `Admission` / `Events` | 只增 |
| `RoleWorker`：join token 只能到达两条路由 | 只增 |
| 读不到的资源读数变成 `-1`（原来是 `0.5`） | 行为：乘 100 的仪表盘要处理符号 |
| 沙箱创建从 4.2 秒降到 230 毫秒（镜像已缓存） | — |

逐条变更与每个破坏点的迁移方式：
[UPSTREAM_CHANGES.md](https://github.com/sandrpod/sandrpod/blob/main/docs/UPSTREAM_CHANGES.md)。

## 支持策略

支持最新的 tag 版本。更早的 tag 在 90 天内继续接收安全修复。`main` 是开发线，不是
发布版本。

## 变更记录

完整的变更记录，包括不值得写进发布说明的修复：
[CHANGELOG.md](https://github.com/sandrpod/sandrpod/blob/main/CHANGELOG.md)。
