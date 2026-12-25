# REST API 全量路由

本文列出管理 GPUWorks 资源的 HTTP 接口，包括节点、模型、部署与设置。管理接口以 `/api/v1` 为前缀；
鉴权与响应约定统一列在开头，接口按资源类型查阅。路径中的 `{id}`、`{uuid}` 等须替换为实际资源标识。

第一次调用可先看[登录并查询推理服务列表](api-conventions.md#示例登录并查询推理服务列表)，其中包含地址、登录、请求和响应示例。

调用模型推理使用另一组接口：`/v1/*` 是对外的 OpenAI 兼容网关，`/api/v1/playground/v1/*` 是
Playground 内部代理。它们的调用规则见 [OpenAI 兼容网关](openai-gateway.md)，本文不重复列出。
批处理的 OpenAI 兼容接口（`/v1/files`、`/v1/batches`）例外：它们与管理接口的批处理路由一起列在 [Batches](#batches批处理任务) 一节。

## 鉴权模型

### 先区分凭证的用途

鉴权首先确认“谁在请求”，再检查“这个身份能否执行当前操作”。应按访问目的选择凭证；管理、节点接入和推理凭证不能相互替代：

| 凭证 | 代表谁、用在哪里 | 如何携带 |
|---|---|---|
| 管理登录会话 | 已登录的用户，用于管理 API 和控制台 | 浏览器使用 `gpuworks_session` Cookie；程序取登录响应的 `token`，放入请求头 `Authorization: Bearer <JWT>` |
| 平台 API 令牌 | 令牌所属用户，用于程序访问管理 API | `Authorization: Bearer gwp_…`；权限还受令牌范围限制 |
| 节点 token | 某个已登记的节点，用于 agent 接入 | `GET /api/v1/agent/connect` 的 hub 握手（WebSocket 升级后建立 yamux 连接） |
| 推理 API key | 推理调用方，用于 `/v1/*` 网关 | 见 [OpenAI 兼容网关](openai-gateway.md)；不用于登录管理 API |

管理登录会话的 Cookie 与 JWT 是同一次登录的两种凭证，均须关联服务端仍有效的会话。
凭证缺失、无效或会话失效时，返回 `401 AUTHENTICATION_REQUIRED`。登录与失效规则见下文 [Auth](#auth)。

### 路由表的“鉴权”列

| 标记 | 调用要求 |
|---|---|
| `JWT` | 有效的管理身份即可；可使用登录会话，或在允许的范围内使用平台 API 令牌 |
| `JWT(admin)`、`admin` | 除管理鉴权外，当前用户角色还必须是 `admin`；否则返回 `403 ADMINISTRATOR_REQUIRED` |
| 管理会话 | 只接受登录后的 Cookie 或 JWT，不接受平台 API 令牌 |
| `无` | 不校验管理 JWT；接口自身仍可能有来源检查等约束 |

`JWT` 是表中的历史简写，不表示只能通过 Bearer JWT 调用。节点接入等采用专用凭证的路由，会在表中单独标明。

每条管理路由还声明一个动作（`<资源>.<动词>`，如 `nodes.read`），完整对照见[路由的动作](#路由的动作)。

### 平台 API 令牌的额外限制

平台令牌按所属用户的**当前角色**执行，再受自身 `read` 或 `write` 范围限制。
例如，普通用户的 `write` 令牌也不能执行管理员专属操作。创建与撤销方式见 [Platform Tokens](#platform-tokens平台-api-令牌)。

| 条件 | 行为或错误 |
|---|---|
| 使用 `read` 或 `recoverable` 令牌 | 按请求匹配到的路由（及其 query）的影响等级放行（[ADR 0133](../adr/0133-assistant-and-token-changes-by-effect.md)）：`read` 令牌允许 GET、HEAD、OPTIONS、`POST /api/v1/mcp`，以及不改状态的预演、探测与测试（如 `POST /api/v1/evaluate`、`PUT /api/v1/deployments/{id}?dry_run=1`），其他请求返回 `403 PLATFORM_TOKEN_READ_ONLY`；`recoverable` 令牌另外允许可恢复的修改，不可恢复的请求（删除、卸载、升级、租机、凭据与安全配置等）返回 `403 PLATFORM_TOKEN_RECOVERABLE_ONLY`，`params` 为 `{scope, effect}`；扩展路由的写请求按不可恢复处理。接口是否支持该 HTTP 方法仍按具体路由判断。交出接入令牌的 GET（`GET /api/v1/kube/clusters/{uuid}/manifest`、`GET /api/v1/slurm/clusters/{uuid}/setup`）按不可恢复处理：拿到令牌就能往平台接入机器，之后的请求撤不回，所以 `read` 与 `recoverable` 令牌都拿不到。列表与详情里带凭据的字段（Kubernetes 条目的 `apply_command`、`verify_command`，Slurm 条目的 `setup_command`、`check_command`、`remove_command`、`uninstall_agents_command`，节点详情的 `token` 与 `install_command`）同样只给 `write` 令牌与登录会话，其余字段不变。部署启动配置里的密钥只给能编辑部署的调用方，见[启动配置里的密钥](#启动配置里的密钥) |
| 使用任何平台令牌访问 `/api/v1/platform-tokens`、`auth/activity` 或 Web 终端（`GET /api/v1/nodes/{uuid}/terminal`） | 返回 `403 PLATFORM_TOKEN_NOT_ALLOWED`；这些操作只能在登录会话中执行。终端对 `write` 令牌同样拒绝 |
| 令牌未知、已过期，或所属用户已删除 | 返回 `401 AUTHENTICATION_REQUIRED` |
| 带了平台令牌，但 server 此刻读不到令牌或所属用户的记录（例如控制面数据库正在换 leader） | 不能判断令牌是否有效，返回 `503 SERVICE_UNAVAILABLE`，带 `Retry-After: 2`；令牌不用换，稍后重发即可。原因记在 server 日志里（`api could not check the platform token`，同一段故障约 10 秒记一行） |

### 无需登录的安装与探活入口

以下入口不在 `/api/v1` 下，公开访问：

| 路径（均为 GET） | 用途 |
|---|---|
| `/install.sh` | agent 安装脚本 |
| `/healthz` | 探活与负载均衡健康检查；管理面 `/api/v1/healthz` 仍需鉴权 |
| `/dl/gpuworks-agent-<os>-<arch>` | 下载指定操作系统与架构的 agent 二进制 |
| `/dl/gpuworks-agent.run` | agent 离线安装包 |
| `/dl/gpuworks-agent.run.sha256` | 离线包的校验和，使用 `sha256sum` 格式 |

下载由节点接入功能的监听地址提供。离线包是自解压 sh 脚本，包含 linux-amd64、linux-arm64、darwin-arm64
的 agent 和 `install.sh`，不含节点 token。server 没有内嵌任何 agent 时，离线包返回 404。

## 错误与响应约定

### JSON 字段与列表结构

JSON 字段按 [API 规范](api-conventions.md) 使用 snake_case，例如 `node_uuid`。
返回一组对象时，元素放在 `items` 字段内，不直接返回数组。`total` 表示筛选后的总命中数：
不分页时等于 `items` 的长度；分页时可能大于本页条数。

| 列表形式 | 响应结构与含义 |
|---|---|
| 不分页 | `{"items": [...], "total": N}`，返回全部命中对象 |
| 按页码分页 | 另有 `page` 与 `page_size`，分别表示当前页码与请求的每页条数 |
| 按游标分页 | 返回 `{"items": [...]}`；游标标记上次读到的位置，总数是否返回由接口决定 |

### 错误响应怎么读

先检查 HTTP 状态，再读 `error`（错误说明）、`code`（稳定错误码）与 `params`（相关取值）。
普通错误可能只有 `error`，不能假定都有 `code` 或 `params`。
示例与通用处理见 [HTTP API 规范：错误](api-conventions.md#错误)；下文只列接口特有的限制与错误。

### 节点与部署：页码、筛选和排序

以下规则适用于 `GET /api/v1/nodes` 和 `GET /api/v1/deployments`。两者均需管理鉴权，无请求体；
以下参数放在 URL 查询字符串中，均可省略：

| 参数 | 类型 | 默认值与用法 |
|---|---|---|
| `page` | 整数 | 页码从 1 开始；启用分页但省略本参数时取 1 |
| `page_size` | 整数 | 每页 1–200 条；启用分页时默认 50 |
| `q` | 字符串 | 省略时不按名称筛选；不区分大小写的子串匹配，具体匹配字段见下方对应资源 |
| `state` | 字符串 | 省略时不限状态；多个值以逗号分隔，满足任意一个即可 |
| `sort` | 字符串 | 省略或为空时最新优先；`sort=<列>` 升序，`sort=-<列>` 降序，可选列见下方对应资源 |

只要带 `page` 或 `page_size` 就分页，响应包含 `items`、`page`、`page_size`、`total`。
两个参数都不带时，返回全部命中的对象，便于脚本与程序化调用；筛选与排序仍然生效。
处理顺序是**先筛选全部对象，再排序，最后取当前页**，排序值相同的对象保持最新优先。

非法页码或页大小返回 `400 LIST_PAGE_INVALID`，不会静默改成默认值。
未知筛选值或排序列返回 `400 LIST_FILTER_INVALID`。

`GET /api/v1/inference-templates` 使用同一套页码校验与响应结构，但**始终分页**，默认第 1 页、每页 50 条，
另有自己的硬件与文本筛选：`gpu` 为卡名，`vendor` 可选，`cc` 和 `arch_id` 需要同时提供 `gpu`。这些参数是调用方提供的筛选条件，不代表服务器已检测或验证该硬件。每行带 `master_state`：模板各 spec 的权重来源对应的已登记模型（与部署表单可选的模型同一规则）中有一个在节点或共享存储上有就位文件时为 `present`，有已登记模型但都没有就位文件时为 `absent`（节点上的共享存储缓存不算），没有已登记模型时为 `unregistered`。模板详情不带此字段。`GET /api/v1/models`、`GET /api/v1/gpus` 也支持分页，参数见各自路由条目。

### 实时事件流与响应压缩

`GET /api/v1/events` 和 `GET /api/v1/instances/{uuid}/logs` 是 SSE，即服务器持续推送的事件流，
使用 `Content-Type: text/event-stream`，不能按一次性 JSON 响应读取。
其中 `/api/v1/events` 只通知哪些资源发生了变化，不携带资源对象；客户端收到通知后重新拉取相应资源。
`deployment`、`instance`、`batch`、`benchmark`、`apikey` 事件的 `key` 是某个租户的一行，只发给读得到这一行的账号：该行所在租户的账号，以及能做 `fleet.read` 的账号（对任何租户的 `deployment` 与 `instance`）。别的租户的 `batch`、`benchmark`、`apikey`，平台管理员也收不到 `key`。其余账号收到的同一事件 `key` 为空，`reason` 只在它是由小写字母、`_`、`-`、`:` 组成的短词时保留：它知道哪个列表可能变了，不知道别的租户的哪一行变了。没有记下租户的这几种事件对所有账号都是 `key` 为空：agent 成批上报的 `instance` 进度（`reason` 为 `progress`），以及 server 重启后补发的通知。账号能做什么随登录每秒重新核对一次，对打开着的连接同样生效。
其余事件里，`account_state`（`key` 为 `<租户 id>:<账号 id>`）只发给该账号所在租户的账号，`tenant_state` 只发给默认租户的账号；平台数据的事件（节点、存储、网络、设置等）原样发给默认租户的账号。默认租户之外的账号只在所有租户共用的目录（`model`、`image`、`inference_template`）的事件上收到 `key` 与原样的 `reason`；`modelfile` 的事件，以及 `node` 的上下线（`state:` 开头）与例行状态上报（`status`），`key` 为空，`reason` 按上面的短词规则保留；别的平台数据事件只有事件名，因为角色上限不给它看这些数据。连接建立时的 `node`（`connected`）与合并的 `status` 照常发出。
每个 agent 每分钟上报一次状态，对应 `node` 事件的 `reason` 为 `status`；同一条连接上这类事件每 5 秒最多推送一次：
窗口内第一条立即推送，其余合并为窗口结束时的一条，`key` 为空。节点的其他变化（上下线、调度、删除等）不合并。
连接建立时先推送 `node`（`reason` 为 `connected`；在控制面集群的 leader 任期内另带 `since`（RFC3339 UTC，本任期开始时刻）与 `since_reason: "leader_change"`，平台管理员还带 `leader_change`，即本成员为什么成为 leader：`{at, notice, code, params, message}`，`at` 是接管时刻，`notice` 为真表示计划外、且不超过 24 小时的换主，数据库进程启动后的第一个任期没有它；单机都省略，见 [ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) 决策 8）和一条 `ping`，之后每 2 秒推送一条 `ping`（`event: ping`、`data: {}`）。`ping` 不对应任何资源，只说明连接仍在传输，客户端不需要为它重新拉取；它是具名事件而不是 SSE 注释，因为 `EventSource` 不把注释交给页面。控制台在断开或收到可重试结束事件后 3 秒内重连到新 leader，在收到过 `ping` 的连接上约 4 秒没有收到任何事件时，认为连接已经失效（例如控制面地址切换到另一个成员后，旧连接既不断开也不再传输），断开并立即重连；没有推送过 `ping` 的连接不按此判断。
`/api/v1/instances/{uuid}/logs` 打开时先推送容器最近 200 行，之后跟随新输出；实例所在节点的 agent 暂未连接时返回 503 并带 `Retry-After: 2`，客户端按它的秒数等待后重新打开。节点已记为离线超过 2 分钟时返回 409 `NODE_OFFLINE`（`params.node`），不带 `Retry-After`：客户端停止重试并显示原因。
跟随结束时（客户端断开除外），流的最后一个事件是 `event: end`，`data` 为 `{"code", "error", "params"?, "retry"}`：`code` 说明原因，`error` 是英文 fallback，`retry` 由服务器决定客户端是否应重新打开。`LOG_FOLLOW_CONTAINER_STOPPED`（容器没在运行）与 `LOG_FOLLOW_BROKEN`（容器运行中，但运行时的日志读取进程反复刚开始就退出，`params` 带 `runtime`、`restarts`；容器日志文件多半已损坏，重建实例才能恢复）的 `retry` 为 `false`；`LOG_FOLLOW_UNAVAILABLE`（agent 打不开容器日志，`params.runtime`）、`LOG_FOLLOW_NO_RUNTIME`（节点没有配置容器运行时）与 `LOG_STREAM_ENDED`（agent 没有给出原因，例如老版本 agent）的 `retry` 为 `true`。

常规管理资源接口返回 `Content-Type: application/json` 时，请求带 `Accept-Encoding: gzip` 可启用 gzip 压缩。
事件流、日志流、文件与镜像传输保持原样，WebSocket 升级不受影响。

### 设置变更怎样下发到节点

修改拉取凭据、网络与加载、节点标签、存储（新建、编辑、节点例外）、孤儿容器清理开关或镜像目录时，保存后立即返回，不等节点收到：server 为受影响的每个在线节点安排一次状态下发，各节点各自下发、互不等待，短时间内的多次修改合并下发，下发的是当时的最新状态；镜像目录在第一次变更后约 250 ms 下发，期间的修改合在这一次里。返回成功只表示修改已保存。某个节点暂时收不到时不影响其他节点，它重新连上时会收到完整的最新状态。删除存储仍会等在线节点收到后才返回。

## Auth

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| POST | `/api/v1/auth/login` | 用户名密码登录，创建持久化会话；返回绑定会话的 JWT 并写不透明 Cookie。账号绑定了[两步验证](#两步验证)时不建会话，返回下一步与登录票据 | 无 |
| POST | `/api/v1/auth/login/mfa` | 两步验证的第二步：`{ticket, method?, code, tenant?}`，成功时与一步登录的成功响应相同 | 无 |
| POST | `/api/v1/auth/logout` | 撤销所提交凭证对应的会话并清除 Cookie；重复退出幂等 | 无 |
| GET | `/api/v1/auth/me` | 返回当前用户与实时权限；不延长空闲期限 | 管理会话或平台 API Token |
| POST | `/api/v1/auth/activity` | 报告真实操作并延长空闲期限；无请求体，成功返回 204 | 管理会话 |
| POST | `/api/v1/auth/password` | 修改当前登录用户自己的密码；成功后该用户的全部管理会话失效 | 管理会话 |
| PUT | `/api/v1/auth/display-name` | 设置当前账号自己的显示名：`{display_name}`，返回与 `auth/me` 相同的结构；只对没有链接外部身份的账号开放 | 管理会话 |
| GET | `/api/v1/auth/mfa` | 当前账号的两步验证：server 支持的每种方法，各带是否已绑定、绑定与最近使用时刻和可做的动作 | 管理会话 |
| POST | `/api/v1/auth/mfa/totp/enrollment` | 开始绑定身份验证器应用（TOTP）：返回新密钥、`otpauth://` URI 与绑定票据；此时什么都不保存 | 管理会话 |
| POST | `/api/v1/auth/mfa/totp` | 完成 TOTP 绑定：`{token, code, current_password}` | 管理会话 |
| POST | `/api/v1/auth/mfa/{method}/remove` | 解绑当前账号某种方法：`{code, current_password}` | 管理会话 |
| GET | `/api/v1/auth/sign-in-options` | 登录页的登录方式：`{local_password, password_form, entries:[{source,label,icon,url}], refusal?, return_path?, notice?, tenant?}`；`?tenant=<slug>` 是租户登录页 `/t/<slug>/login` 的方式 | 无 |
| GET | `/api/v1/auth/sign-in/start?source=<来源>` | 通过身份连接器登录的起点：设浏览器绑定 Cookie，302 到连接器的起始路由 | 无 |
| GET | `/api/v1/auth/complete?ticket=<票据>` | 在开始登录的浏览器里兑换登录票据，建会话后 302 到控制台 | 无（浏览器绑定 Cookie） |

### 登录请求与响应

`POST /api/v1/auth/login` 无需已有登录凭证。请求体使用 JSON，发送 `Content-Type: application/json`；
没有路径参数或查询参数。

| 请求字段 | 类型与要求 | 含义与限制 |
|---|---|---|
| `username` | 字符串，必填 | 用户名；查找用户时去除首尾空白，最多 256 个字符，不得包含控制字符 |
| `password` | 字符串，必填 | 该用户的密码，按原值校验，不去除空白 |
| `tenant` | 字符串，可选 | 账号所在租户的 slug，来自登录页路径 `/t/<slug>/login`；不给或为 `""` 时是默认租户（[ADR 0136](../adr/0136-tenant-accounts-sign-in-and-compatibility.md) 决策 3.1）。只在这个租户里查找账号；没有租户用这个 slug 时与用户名或密码错误一样回答 `401 INVALID_CREDENTIALS`，并且与未知用户名一样先做一次密码哈希，回答与耗时都不透露租户是否存在；限流按这个 slug 下的账号计，与未知用户名相同 |

请求体上限为 1 MiB，必须是一个 JSON 对象，不能拼接多个 JSON 值。
成功返回 HTTP 200，并通过 `Set-Cookie` 写入 `gpuworks_session`。响应结构示意：

```json
{
  "token": "<JWT>",
  "user": {"id": 1, "username": "admin", "role": "admin"}
}
```

`token` 是后续请求使用的 JWT；`user` 包含用户 ID、用户名和角色（`admin` 或 `user`）。
完整请求示例见[设置地址并登录](api-conventions.md#1-设置地址并登录)。

`auth/me` 返回当前用户信息和新密码的长度要求，结构为 `{"id":1,"username":"admin","display_name":"","role":"admin","local_admin":true,"can_set_display_name":true,"password_policy":{"min_length":8,"max_length":128},"mfa_methods":[],"tenant":{"id":1,"slug":"default","name":"Default","sign_in_path":"/login"}}`。
`mfa_methods` 是账号已绑定的[两步验证](#两步验证)方法，没有时为 `[]`；平台 API Token 访问时总是 `[]`。
`tenant` 是账号所在的租户，也就是会话所在的租户，不论从哪个登录页开始；控制台清单给出 `tenant_shown` 时，控制台据此在账号菜单显示登录后实际所在的租户（只有默认租户、也不能建别的租户的安装不显示）。`tenant.sign_in_path` 是这个租户的登录页（默认租户是 `/login`，别的租户是 `/t/<slug>/login`），控制台退出登录后回到这里。
`display_name` 是账号的[显示名](#显示名)，没有时为 `""`。`can_set_display_name` 表示当前请求能否用 `PUT /api/v1/auth/display-name` 改自己的显示名：用登录会话访问、且账号没有链接任何外部身份时为 `true`；平台 API Token 总是 `false`。控制台只按它决定是否给出入口。
`local_admin` 表示当前请求是否享有插件宿主的本地管理员兜底（见[可安装扩展](../dev/extensions.md#本地管理员兜底)）：只有角色为 `admin`、库里标记为本地管理员、且用登录会话访问时才为 `true`；平台 API Token 总是 `false`。它只用于显示。
Cookie 设置为 `HttpOnly`、`SameSite=Lax`，其中保存的是不透明会话凭证，不是 JWT。
请求同时带 Bearer 与 Cookie 时优先使用 Bearer；无效 Bearer 不会回退到 Cookie。

用户名或密码错误返回 `401 INVALID_CREDENTIALS`；登录过于频繁返回 `429 LOGIN_THROTTLED`，
按响应头 `Retry-After` 指定的秒数等待后重试。失败按账号所在租户里的账号计数：猜一个租户的账号不会让另一个租户的同名账号变慢，同一账号的改密码（`POST /api/v1/auth/password`）与登录共用这个计数。账号所在的租户已停用返回 `403 TENANT_DISABLED`（先于账号自己的状态）；账号已停用返回 `403 USER_DISABLED`；账号已锁定返回 `403 ACCOUNT_LOCKED`（`params.reason`，有结束时间时另带 `params.until`）；`server.yaml` 的
`auth.local_password` 为 `local_admin` 而该用户不是本地管理员时返回 `403 LOCAL_PASSWORD_DISABLED`
（这几种都在密码校验通过之后才判断，不向其他人透露账号状态）。其他错误见[常见 HTTP 状态与错误码](api-conventions.md#常见-http-状态与错误码)。

### 两步验证

账号可以绑定第二因素（[ADR 0143](../adr/0143-multi-factor-sign-in.md)）。server 支持的方法是一份清单，今天只有 `totp`（身份验证器应用，RFC 6238：SHA-1、6 位、30 秒，前后各容一个步长）；控制台按 server 下发的方法渲染，不自己判断。两步验证只作用于用户名密码登录，经身份连接器登录的二次验证由身份源负责。

**登录。** 绑定了第二因素的账号，`POST /api/v1/auth/login` 密码正确后不建会话、不写 Cookie，返回 HTTP 200：

```json
{"next_step": "mfa", "methods": ["totp"], "ticket": "<ticket>", "expires_at": "2026-12-13T08:05:00Z"}
```

这是登录的下一步，不是失败，所以不带错误码。客户端在 `expires_at` 之前调 `POST /api/v1/auth/login/mfa`：

| 请求字段 | 类型与要求 | 含义 |
|---|---|---|
| `ticket` | 字符串，必填 | 第一步返回的登录票据 |
| `code` | 字符串，必填 | 所选方法的当前验证码；空格与连字符忽略 |
| `method` | 字符串，可选 | `methods` 之一；不给或为 `""` 时是账号的第一种方法 |
| `tenant` | 字符串，可选 | 第一步所用的租户 slug，默认租户不给 |

成功返回与一步登录相同的响应（`token`、`user` 与 Cookie）。票据 5 分钟有效、只能用一次，server 只存它的哈希；每张票据最多试 5 次错误的验证码，第 5 次之后作废；账号的密码被修改或重置时，它未完成的票据一并作废。票据未知、过期、已用或已作废返回 `401 MFA_CHALLENGE_INVALID`，需从密码重新登录；验证码错误返回 `401 MFA_CODE_INVALID{method}`。每个验证码只接受一次，同一个码不能用于两次登录。

限流：第一步密码正确但还差第二步时不清零该账号的失败计数，第二步的错误验证码与错误密码一样计入登录失败（同一个 `429 LOGIN_THROTTLED`）。

**绑定与解绑。** 以下路由只接受登录会话（平台 API 令牌返回 `403 PLATFORM_TOKEN_NOT_ALLOWED`），做与登录相同的来源检查，需要当前密码的请求与修改密码共用登录限流：密码正确而验证码错误也计入登录失败，只有绑定或解绑成功才清零失败计数，修改密码同样只在改成功时清零。

- `GET /api/v1/auth/mfa` 返回 `{"methods":[{"method":"totp","enrolled":false,"enrolled_at":null,"last_used_at":null,"can_enroll":true,"can_remove":false}]}`：server 支持的每种方法一项，`can_enroll`、`can_remove` 是此刻可做的动作。
- `POST /api/v1/auth/mfa/totp/enrollment`（无请求体）返回 `{secret, otpauth_uri, token, expires_at, digits, period_seconds}`。把 `otpauth_uri` 显示为二维码给身份验证器应用扫描，或手动输入 `secret`。此时什么都不保存；`token` 10 分钟内有效。已绑定时返回 `409 MFA_ALREADY_ENROLLED`。
- `POST /api/v1/auth/mfa/totp` 带 `{token, code, current_password}` 完成绑定，返回与 `GET /api/v1/auth/mfa` 相同的结构。当前密码错误返回 `400 CURRENT_PASSWORD_INVALID`，验证码错误返回 `400 MFA_CODE_INVALID`，`token` 过期或不是本账号的返回 `400 MFA_ENROLLMENT_INVALID`（重新开始绑定）。已有的会话不受影响。
- `POST /api/v1/auth/mfa/{method}/remove` 带 `{code, current_password}` 解绑，返回与 `GET /api/v1/auth/mfa` 相同的结构。未知方法返回 `400 MFA_METHOD_UNKNOWN`，没绑定返回 `409 MFA_NOT_ENROLLED`。

server 没有主密钥、无法加密第二因素时，这些路由返回 `503 MFA_UNAVAILABLE`。丢失设备的恢复见下文[账号](#accounts账号与外部身份)的 `POST /api/v1/users/{id}/mfa/reset`，本地管理员用 `gpuworks reset-password`（它同时清除该账号的全部第二因素）。

### 通过身份连接器登录

身份连接器是对接站点身份源（OIDC、SAML、办公平台的 OAuth2 等）的扩展模块；账号与会话仍由 server 建立
（[ADR 0085](../adr/0085-external-identity-connectors.md)）。没有装任何连接器时，`entries` 为空，登录页只有密码登录。

`GET /api/v1/auth/sign-in-options` 不需登录，返回：

```json
{"local_password":"all","password_form":"shown","entries":[{"source":"acme","label":"Acme ID","url":"/api/v1/auth/sign-in/start?source=acme"}],"refusal":{"code":"IDENTITY_USERNAME_TAKEN","params":{"username":"alice"},"message":"another account already has this username"}}
```

| 字段 | 含义 |
|---|---|
| `local_password` | `server.yaml` 的 `auth.local_password`：`all`，或 `local_admin`（只有本地管理员用密码登录，见[配置](configuration.md)） |
| `password_form` | 登录页怎样放密码表单：`shown`，或 `folded`（`local_password` 为 `local_admin` 且有可用的连接器时，表单折叠在「以本地管理员身份用密码登录」之后），或 `hidden`（`local_password` 为 `local_admin` 时非默认租户的登录页：本地管理员都在默认租户里，那一页上没有人能用密码登录） |
| `entries` | 这个登录页上现在可用的入口：连接器可以让自己的入口只出现在某些租户的登录页上 |
| `entries[].source` | 连接器的来源名 |
| `entries[].label` | 按钮文字，由连接器给出，原样显示 |
| `entries[].icon` | 连接器给出的图标名，原样返回；这是预留字段，控制台目前不显示它 |
| `entries[].url` | 按钮链接，即 server 的登录起点；非默认租户的登录页上带 `&tenant=<slug>` |
| `refusal` | 这个浏览器上一次经连接器登录被拒的原因，是一条产品消息 `{code, params, message}`（同评估接口的产品消息：`message` 是英文兜底文字，`SERVICE_UNAVAILABLE` 时为空，界面按 `code` 与 `params` 显示本地化文字）；没有时不出现。来自拒绝 Cookie（见下文），码只会是下表之一 |
| `return_path` | 那次被拒的登录是从某个租户的登录页开始、而连接器的回调把浏览器送到了 `/login` 时，那一页的路径（`/t/<slug>/login`）：登录页转到那里显示拒绝。只在不带 `?tenant=` 的请求里、与 `refusal` 一起出现 |
| `tenant` | 带 `?tenant=<slug>` 时，这个登录页登录到的租户 `{slug, name}`；默认租户的 `/login`（不带参数）没有这个字段，只有默认租户、也不能建别的租户的安装（控制台清单不给 `tenant_shown` 时）对 `?tenant=default` 同样不给。没有租户用这个 slug（含空值）时回答 `404 TENANT_NOT_FOUND`（`params.slug`），参数给了不止一次时回答 `400 FIELD_INVALID`。知道 slug 才能看到租户的名字，没有租户列表。连接器的入口默认出现在每个租户的登录页上，经连接器登录落在登录工单写明的租户，与登录页无关（ADR 0136 决策 4） |
| `notice` | `local_password` 为 `local_admin` 而现在没有可用的连接器时，登录页说明除本地管理员外没人能登录的原因：连接器提供了入口但现在不可用（功能被锁定或隐藏）时为 `{code:"IDENTITY_SOURCES_UNAVAILABLE", message}`，这个登录页上根本没有连接器的入口时为 `{code:"IDENTITY_SOURCES_NOT_CONFIGURED", message}`；其他时候不出现 |

所属功能被锁定或隐藏的连接器不出现在 `entries` 里。登录页只按这份答复渲染：放不放、折不折密码表单，显示什么拒绝，都由 server 决定；地址栏里的参数不起作用。

一次登录的经过：

1. 浏览器打开 `GET /api/v1/auth/sign-in/start?source=<来源>`。server 生成一个随机的浏览器绑定，连同来源名写进一次性 Cookie（`HttpOnly`、`SameSite=Lax`、10 分钟，路径 `/api/v1/auth`；`Secure` 与会话 Cookie 相同），再 302 到连接器的起始路由，查询参数 `handle` 是由来源与绑定派生、反推不出绑定的句柄。来源不存在或不可用时同样走拒绝 Cookie 302 到 `/login`（见下），登录页显示 `IDENTITY_SOURCE_UNAVAILABLE`，来源是本服务端某个扩展提供了登录入口的时带 `params.source`；不会跳转到别处。从租户登录页开始时另带 `tenant=<slug>`：slug 一并写进绑定 Cookie，并以查询参数 `tenant` 告诉连接器，只作提示，会话落在票据的租户里；没有租户用这个 slug（或给了不止一次）时同样以 `IDENTITY_SOURCE_UNAVAILABLE` 拒绝。不带 `tenant` 等同于从 `/login` 开始，连接器的入口不在某个登录页上也不影响从链接开始登录。
2. 连接器把浏览器带去身份源，回来后自己校验，再由 server 签发绑定到 `handle` 的一次性票据（60 秒内有效，只能兑换一次，库里只存哈希），并把浏览器 302 到 `GET /api/v1/auth/complete?ticket=<票据>`。连接器被拒时（例如 `IDENTITY_NOT_PROVISIONED`），server 直接把浏览器送到登录页，带上拒绝。
3. `/api/v1/auth/complete` 先确认该来源的登录仍可用，再兑换票据：只核对票据与浏览器带来的绑定 Cookie 是否对应（票据须是为浏览器开始登录时的那个来源签发的），不看 `Origin` 与 `Sec-Fetch-Site`（经身份源跳回的这次请求本来就是跨站的）。对应且账号启用时建立会话、写会话 Cookie，302 到 `/`；绑定 Cookie 无论成败都被清除。

出示过的票据一律作废：不论兑换成败，也不论请求是否带了绑定 Cookie、Cookie 是否成形、来源是否仍可用，带来的票据都被删除，在另一个浏览器里试过一次就不能再试。两个请求同时兑换同一张票据时只有一个成功。

登录被拒时，server 写一张一次性的拒绝 Cookie `gpuworks_sign_in_refusal`（属性同绑定 Cookie，60 秒；内容是码与参数，用 master key 为此单独派生的密钥签名），302 到开始登录的那个登录页，不带参数：`/login`，或租户的 `/t/<slug>/login`。连接器回调里的拒绝总是先到 `/login`，再由 `return_path` 转回租户的登录页；只转回一次，那一页取过登录方式之后，再打开 `/login` 就留在 `/login`。登录页读 `sign-in-options` 的 `refusal` 显示它：读取不清除它，下一次 `sign-in/start` 或任何一次登录成功时清除；签名不对、过期或码不在下表的 Cookie 当作没有。登录页可能显示的拒绝只有下表这些，其他原因记在 server 日志里，显示为 `SERVICE_UNAVAILABLE`：

| 码 | 情况 |
|---|---|
| `IDENTITY_TICKET_INVALID` | 票据不存在、过期、已用过，不是为这个浏览器开始登录的来源签发的，或与这个浏览器的绑定不对应（例如在另一个浏览器打开了兑换链接） |
| `IDENTITY_SOURCE_UNAVAILABLE` | 开始登录时，或签发票据之后，该来源的登录不可用（没有扩展经它提供登录，或功能被锁定、隐藏）；来源有登录入口时带 `params.source` |
| `TENANT_DISABLED` | 登录到的租户已停用；还没有账号的人不会在其中建账号 |
| `USER_DISABLED` | 账号已停用 |
| `ACCOUNT_LOCKED` | 账号已锁定（`params.reason` 为 `admin`、`policy` 或 `security`，有结束时间时另带 `params.until`） |
| `IDENTITY_NOT_PROVISIONED` | 这个外部身份没有链接账号，而现在不为它建号：`auth.external.provision` 为 `existing`，或连接器以不建号的方式完成登录（例如它的功能只读时，见 [ADR 0135](../adr/0135-account-display-name-and-sign-in-without-provisioning.md)） |
| `IDENTITY_USERNAME_TAKEN` | 连接器要建的账号的用户名已被占用（`params.username`） |
| `IDENTITY_SIGN_IN_FAILED` | 身份源没有确认这次登录：身份源拒绝了，或带回的结果校验不过（`params.source`、`params.label`，文字用 `label`） |
| `SERVICE_UNAVAILABLE` | server 没能完成登录（例如读写数据库失败）；错误记在 server 日志里，重新开始登录即可 |

三条路由都按客户端地址限流，超出返回 `429 TOO_MANY_REQUESTS` 并带 `Retry-After`。`sign-in/start` 与 `complete` 的规则同扩展的 `public` 路由（每个地址每条路由每分钟 60 次、突发 30）。`sign-in-options` 每个地址每分钟 1200 次、突发 600：一家公司的全部浏览器常常经同一个 NAT 地址到达，上班时几千人几乎同时打开登录页，每次打开读一次；这个应答只读内存，不碰数据库，宽的额度不让谁多占什么。兑换先在只读连接上查票据，查不到不会占用唯一的写连接。

整台服务端被限制时，这三条路由，以及连接器标为 `SignIn` 的起始路由与回调路由照常可用：它们是登录。模块的其他 `public` 路由按方法分类（见 [ADR 0088](../adr/0088-extension-public-routes-under-a-platform-limit.md)）。

### 修改密码

`POST /api/v1/auth/password` 只修改当前登录用户自己的密码，只接受登录会话（平台 API 令牌返回 `403 PLATFORM_TOKEN_NOT_ALLOWED`），并做与登录相同的来源检查。

| 请求字段 | 类型与要求 | 含义 |
|---|---|---|
| `current_password` | 字符串，必填 | 当前密码，按原值校验 |
| `new_password` | 字符串，必填 | 新密码，须满足[管理员密码规则](security.md#管理员密码) |

成功返回 `200 {"status":"password_changed"}`，并清除当前 Cookie：该用户的全部管理会话（含本次）失效，需用新密码重新登录。若数据目录里的 `initial-credentials` 记录的正是该用户，server 尝试删除该文件，删除失败只记告警日志。

两个密码在同一次请求里都会被检查，错误一律返回 400：

| 情况 | 错误码 | 说明 |
|---|---|---|
| 当前密码错误 | `CURRENT_PASSWORD_INVALID` | 新密码同时不合规时，`params.new_password` 给出新密码的错误码 |
| 新密码长度不在范围内 | `PASSWORD_LENGTH` | `params.min`、`params.max` 为长度上下限 |
| 新密码是常见弱口令、整段重复或连续字符 | `PASSWORD_GUESSABLE` | |
| 新密码含控制字符或不是合法 UTF-8 | `PASSWORD_CHARACTERS` | |
| 新密码与当前密码相同 | `PASSWORD_UNCHANGED` | 只在当前密码正确时判断 |

校验当前密码与登录共用限流（按来源地址和账号所在租户里的用户名计数），过于频繁返回 `429 LOGIN_THROTTLED` 并带 `Retry-After`。当前密码正确只在密码改成功时清零该账号的失败计数，新密码不合策略或与当前密码相同时不清零。

### 会话什么时候失效

会话默认在 24 小时无真实操作后失效，从登录起最长保留 7 天；Cookie 的过期时间按后一个绝对期限设置。
两项期限可配置，见[管理会话配置](configuration.md#管理会话)。登录响应中的 JWT 自身有效期为 24 小时，
且必须同时关联有效会话；不能仅凭 JWT 尚未过期认定登录仍有效。

| 情况 | 处理结果 |
|---|---|
| 调用 `auth/me` 或被动轮询 | 不延长空闲期限 |
| 通过登录会话执行管理写请求，或调用 `auth/activity` 报告真实操作 | 延长空闲期限，但不延长从登录起计算的绝对期限 |
| 修改或重置密码（控制台或 `reset-password`） | 撤销该用户的管理会话，关联的 JWT 同时失效；不撤销平台 API 令牌和 API key |
| 账号被停用（`POST /api/v1/users/{id}/disable`） | 立即删除该用户的全部管理会话；登录、平台令牌与推理 API key 一律拒绝（`USER_DISABLED`）；数据和 key 保留，重新启用后照常可用 |
| 租户被停用（`POST /api/v1/tenants/{id}/disable`） | 立即删除这个租户的全部管理会话；它的账号的登录、平台令牌与推理 API key 一律拒绝（`TENANT_DISABLED`），别的成员上的平台令牌与 key 在一分钟之内；账号、数据与 key 保留，重新启用租户后照常可用 |
| 账号被锁定（`POST /api/v1/users/{id}/lock`） | 立即删除该用户的全部管理会话；登录与平台令牌拒绝（`ACCOUNT_LOCKED`），推理 API key 照常可用；解锁或锁到期之后照常登录 |
| 退出登录 | 撤销所提交凭证对应的会话，关联的 JWT 同时失效，并清除 Cookie；重复退出仍可成功 |
| 升级前未绑定会话的 JWT 或旧 Cookie | 需要重新登录 |

平台 API 令牌按自己的范围和有效期独立鉴权，不通过 `auth/activity` 延期。

### 登录接口的错误与来源检查

会话失效返回 `401 AUTHENTICATION_REQUIRED`；会话存储不可用返回 503。
登录、退出，以及使用登录会话的管理写请求会检查请求来源；跨来源请求返回 `403 MANAGEMENT_ORIGIN_REJECTED`。

## Accounts（账号与外部身份）

账号默认只有安装时创建的那个管理员。管理员在这里查看账号、停用与恢复账号、锁定与解锁账号、吊销一个账号的全部 API key，并维护账号到外部身份源的链接
（[ADR 0085](../adr/0085-external-identity-connectors.md)、[ADR 0100](../adr/0100-account-and-tenant-states.md)）；身份连接器（例如钉钉）在登录时按链接找到账号，
它不能创建管理员，也不能停用、锁定或改动管理员。

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/users` | 本租户（平台管理员可用 `?tenant_id=` 指定租户）的全部账号，含已停用、已锁定的：`{items:[{id,username,display_name,role,local_admin,disabled,disabled_at,state,lock,api_keys_active,api_keys_usable,mfa_methods,actions,created_at,updated_at}], total}`，字段见下文[账号的状态字段](#账号的状态字段)。带 `page` 或 `page_size`（每页 1 到 200 个，缺省 50）时按 id 顺序只返回那一页：`{items, page, page_size, total}`，`total` 是租户的账号数；不带这两个参数时返回租户的全部账号（为脚本保留），控制台应分页读取；不接受 `q` 与 `state`（`400 LIST_FILTER_INVALID`） | 管理员登录会话 |
| POST | `/api/v1/users` | 在本租户建一个成员账号：`{username, password?, display_name?}`。`username` 在租户内唯一；给了 `password` 就是它的本地密码，不给则没有密码，只能经之后链接的外部身份登录。总是成员，管理员角色只经 `grant-admin` 授予。返回 201 与这个账号 | 管理员登录会话 |
| POST | `/api/v1/users/{id}/password` | 管理员为别的账号设置密码：`{password}`，按密码规则校验，删除该账号的全部会话，平台令牌与 API key 不变。不能用它改自己的密码（`409 OWN_PASSWORD_RESET`，改自己的密码用 `POST /api/v1/auth/password`），也不能改本地管理员的密码（`409 LOCAL_ADMIN_PASSWORD_RESET{id}`，本地管理员自己改，或由运维在服务端用 `gpuworks reset-password` 重置）。返回更新后的账号 | 管理员登录会话 |
| POST | `/api/v1/users/{id}/grant-admin` | 让账号成为它所在租户的管理员，不带请求体；已是管理员原样返回。返回更新后的账号 | 管理员登录会话 |
| POST | `/api/v1/users/{id}/revoke-admin` | 让账号成为成员，不带请求体；已是成员原样返回。返回更新后的账号 | 管理员登录会话 |
| POST | `/api/v1/users/{id}/disable` | 停用账号：删除其全部会话，登录、平台令牌与推理 API key 一律拒绝。返回更新后的账号 | 管理员登录会话 |
| PUT | `/api/v1/users/{id}/display-name` | 设置账号的[显示名](#显示名)：`{display_name}`，`""` 清除。管理员与链接了外部身份的账号也可以改。返回更新后的账号 | 管理员登录会话 |
| POST | `/api/v1/users/{id}/enable` | 恢复账号；数据与 key 照常可用，锁定不受影响。返回更新后的账号 | 管理员登录会话 |
| POST | `/api/v1/users/{id}/lock` | 锁定账号：`{reason, until?}`，`reason` 为 `admin`、`policy` 或 `security`，`until`（RFC 3339，可省略）是自动解锁的时刻。删除其全部会话，登录与平台令牌以 `ACCOUNT_LOCKED` 拒绝，推理 API key 照常可用。已锁定的账号再锁定时换成新的原因与结束时间，锁定开始的时刻不变。返回更新后的账号 | 管理员登录会话 |
| POST | `/api/v1/users/{id}/unlock` | 解锁账号；没有锁定的账号原样返回，停用不受影响。返回更新后的账号 | 管理员登录会话 |
| POST | `/api/v1/users/{id}/mfa/reset` | 清除别的账号的全部[两步验证](#两步验证)方法（账号丢了设备时），不带请求体；删除该账号的全部会话，下次只用密码登录。没有绑定的账号原样返回。不能清自己的（`409 OWN_MFA_RESET`，自己用 `POST /api/v1/auth/mfa/{method}/remove`），也不能清本地管理员的（`409 LOCAL_ADMIN_MFA_RESET{id}`，由运维在服务端用 `gpuworks reset-password`）。返回更新后的账号 | 管理员登录会话 |
| POST | `/api/v1/users/{id}/revoke-api-keys` | 在一个事务里吊销该账号全部未吊销的 API key：`{revoked, user}`，`revoked` 是吊销的个数，`user` 是更新后的账号 | 管理员登录会话 |
| GET | `/api/v1/users/{id}/identities` | 该账号的外部身份链接：`{items:[{id,source,subject,created_at,last_sign_in_at}], total}` | 管理员登录会话 |
| POST | `/api/v1/users/{id}/identities` | 新增链接：`{source, subject}`，返回 201 与这条链接 | 管理员登录会话 |
| DELETE | `/api/v1/users/{id}/identities/{identityID}` | 删除该账号的一条链接，返回 204 | 管理员登录会话 |

- 这些路由只接受登录会话：平台 API 令牌返回 `403 PLATFORM_TOKEN_NOT_ALLOWED`，成员返回 `403 ADMINISTRATOR_REQUIRED`。
- 账号不存在（或 id 不是正整数）返回 `404 USER_NOT_FOUND`；链接不存在、或属于别的账号，返回 `404 EXTERNAL_IDENTITY_NOT_FOUND`。
- `source` 是身份连接器的来源名，须匹配 `[a-z][a-z0-9_]{1,31}`；`subject` 是身份源里不变的 id，1 到 256 字节。不合规返回 `400 EXTERNAL_IDENTITY_INVALID`，同一对已经链接过返回 `409 EXTERNAL_IDENTITY_TAKEN`。
- 整台服务端被限制（只读或锁定）时，停用账号与删除链接照常可用：它们只收回权限；启用账号与新增链接会给出权限，按改动拒绝（`403 PLATFORM_READ_ONLY` / `PLATFORM_LOCKED`）。
- 账号不存在、id 不是正整数，或账号属于别的租户，`lock`、`unlock`、`revoke-api-keys`、`display-name`、`password`、`grant-admin` 与 `revoke-admin` 返回 `404 USER_NOT_FOUND`。
- 租户（[ADR 0136](../adr/0136-tenant-accounts-sign-in-and-compatibility.md) 决策 1、2）：这些路由都只作用于一个租户的账号，不带参数时是调用方自己的租户。平台管理员可以带 `?tenant_id=<id>` 读写那个租户的账号，不改变自己的租户；参数不是恰好一个、不带前导零的正整数（不超过 4294967295）返回不带参数的 `404 TENANT_NOT_FOUND`，是这样的整数但没有这个租户时带 `{tenant_id}`。别的调用方带这个参数一律 `403 ACTION_NOT_ALLOWED{action}`（`action` 是路由的动作 `users.read` 或 `users.manage`），即使它指的是自己的租户。
- 角色：默认租户的管理员就是平台管理员，所以默认租户里的账号（本地管理员在内）不能经 `grant-admin` 或 `revoke-admin` 改角色，不论谁调用，都返回 `409 PLATFORM_ADMIN_ROLE_FIXED{id}`。其他租户没有管理员底线：可以撤销最后一个租户管理员，再由平台管理员授予。角色与停用、锁定无关，停用或锁定的账号也可以改角色。改角色在本进程立即作用于该账号的平台令牌与 API key，其他成员在缓存到期时（平台令牌 1 分钟，API key 5 分钟）跟上；会话按请求读库，下一个请求就按新角色。`actions` 里的 `can_grant_admin` 与 `can_revoke_admin` 给出此刻能做哪一个，默认租户里两者都是 `false`。
- 建账号与设置密码的输入：`username` 是 1 到 64 个字符、首尾没有空白、不含控制或不可见字符的文本，不合规返回 `400 USERNAME_INVALID{max}`；租户里已有这个用户名返回 `409 IDENTITY_USERNAME_TAKEN{username}`；密码不合规则返回与修改密码相同的 `400 PASSWORD_LENGTH` 等码；显示名不合规返回 `400 DISPLAY_NAME_INVALID`。服务端配置为只有本地管理员能用密码登录（`auth.local_password: local_admin`）时，带 `password` 的建账号与设置密码返回 `409 LOCAL_PASSWORD_DISABLED`（先于读账号），不带密码的建账号照常可用。设置密码的拒绝依次是：自己的账号 `OWN_PASSWORD_RESET`，账号不存在 `USER_NOT_FOUND`，本地管理员 `LOCAL_ADMIN_PASSWORD_RESET`，最后才按密码规则校验。
- 锁定的输入：`reason` 不在 `admin`、`policy`、`security` 之中（包括省略）返回 `400 STATE_REASON_INVALID{reason}`；`until` 不晚于当前时间返回 `400 ACCOUNT_LOCK_UNTIL_INVALID{until}`；输入先于账号检查。
- 整台服务端被限制时，锁定账号、吊销全部 key 与 `revoke-admin` 照常可用（只收回权限）；解锁、`grant-admin`、建账号与设置密码会给出权限，按改动拒绝。设置显示名（管理员的与账号自己的）按改动拒绝。只拒绝增长写入时，建账号、设置密码、`grant-admin` 与 `revoke-admin` 照常：账号不占任何资源。
- 不能停用或锁定最后一个能登录的本地管理员（`local_admin` 为真、已启用且此刻没有锁定的管理员），返回 `403 LAST_LOCAL_ADMIN`：平台要保留一个能在身份源不可达时登录的账号，这也让管理员无法把自己挡在外面。带 `until` 的锁在到期之前算锁定；已经不能登录的本地管理员不在这条底线里。停用或锁定普通管理员或成员不受限制。
- 停用立即生效于本进程；集群里其他成员最晚 5 秒后拒绝该用户的推理 API key（缓存的 key 每 5 秒重读一次所属用户；成员读不到数据库时最晚 30 秒，30 秒内没能成功重读的 key 按暂时不可用回 503），平台令牌最晚在缓存（1 分钟）到期时失效。会话按请求读库，所有成员立即失效。锁定同样立即删除会话，平台令牌在本进程立即拒绝、其他成员最晚 1 分钟后拒绝；锁定不动 API key。吊销全部 key 在本进程立即生效，其他成员同样最晚 5 秒后生效（读不到数据库时最晚 30 秒）。
- 锁定按读判断是否到期，不写库：`until` 过了之后，账号读作未锁定，`lock` 为 `null`，不发事件；过期的锁留在行上，直到下一次锁定或解锁。
- 锁定与停用互相独立：一个账号可以同时被锁定和停用，这时按停用拒绝；解锁停用的账号，它仍是停用的；启用锁定的账号，它仍是锁定的。
- 被锁定的账号用密码登录，在密码校验通过之后返回 `403 ACCOUNT_LOCKED`，参数 `reason` 与可选的 `until`；经身份源登录时登录页显示同一个码。它的平台令牌返回同样的 `403 ACCOUNT_LOCKED`；它已有的会话读作不存在（`401 AUTHENTICATION_REQUIRED`）。
- 停用不中断已经在运行的工作：停用之前用该账号的 key 提交的[批处理](#batches批处理任务)照常发完它的请求，新的请求与新的批处理都被拒绝。
- 链接只能按 `(source, subject)` 查找账号，永不按用户名或邮箱自动匹配；把已有账号链接到外部身份只能由管理员在这里显式操作。

### 账号的状态字段

账号的状态由 server 算出，控制台照原样显示：

| 字段 | 含义 |
|---|---|
| `display_name` | 账号的[显示名](#显示名)，没有时为 `""` |
| `state` | `enabled`、`locked` 或 `disabled`；既停用又锁定的账号是 `disabled` |
| `lock` | 此刻生效的锁 `{reason, locked_at, until}`（停用的账号上也给出），没有锁或锁已到期时为 `null`；`until` 为 `null` 表示直到手动解锁 |
| `api_keys_active` | 该账号未吊销的 API key 数 |
| `api_keys_usable` | 这些 key 此刻能否调用网关：锁定的账号为 `true`（锁定不切断 key），停用的账号为 `false` |
| `mfa_methods` | 该账号已绑定的[两步验证](#两步验证)方法，没有时为 `[]` |
| `actions` | 此刻可做的动作 `{can_lock, can_unlock, can_disable, can_enable, can_revoke_api_keys, can_grant_admin, can_revoke_admin, can_reset_mfa}`：`can_reset_mfa` 在账号绑定了两步验证且不是本地管理员时为真；`can_lock` 与 `can_disable` 已算进最后一个本地管理员的底线，锁定的账号仍可再锁定（换原因或结束时间）；`can_unlock` 在有锁生效时为真；`can_revoke_api_keys` 在 `api_keys_active` 大于 0 时为真；`can_grant_admin` 在成员上、`can_revoke_admin` 在管理员上为真，默认租户里两者都是 `false`。它们只看账号本身，不看整台服务端是否被限制（限制下解锁与启用按改动拒绝，见上文） |

凭据疑似泄露时，锁定挡不住拿着 API key 的人：要停用账号，或吊销它的 key。

```json
{"id":2,"username":"member","display_name":"","role":"user","local_admin":false,"disabled":false,"disabled_at":null,"state":"locked","lock":{"reason":"security","locked_at":"2026-11-05T12:00:00Z","until":"2099-01-01T19:04:05Z"},"api_keys_active":2,"api_keys_usable":true,"mfa_methods":[],"actions":{"can_lock":true,"can_unlock":true,"can_disable":true,"can_enable":false,"can_revoke_api_keys":true,"can_grant_admin":false,"can_revoke_admin":false,"can_reset_mfa":false},"created_at":"2026-11-01T08:00:00Z","updated_at":"2026-11-02T09:00:00Z"}
```

### 显示名

显示名是账号上可选的、给人看的名字（[ADR 0135](../adr/0135-account-display-name-and-sign-in-without-provisioning.md)）。它不唯一，不用于登录、查找或链接账号；控制台用它称呼账号时，用户名也看得到。

- 请求体是 `{"display_name":"…"}`，不认识的字段返回 400。先去掉首尾空白；剩下的须是合法 UTF-8、最多 128 个字符、不含控制字符，否则（包括省略 `display_name` 或为 `null`）返回 `400 DISPLAY_NAME_INVALID`，参数 `max`（128）。去掉空白后为空即清除。输入先于账号检查。
- 有三个来源会写它：管理员用 `PUT /api/v1/users/{id}/display-name`；身份连接器在创建账号与目录同步时按身份源的资料写（不能改管理员的，见[可安装扩展](../dev/extensions.md#身份连接器)）；没有链接外部身份的账号用 `PUT /api/v1/auth/display-name` 改自己的。
- 链接了外部身份的账号改自己的显示名返回 `403 DISPLAY_NAME_SET_BY_IDENTITY_SOURCE`：显示名由身份源决定，下一次同步会覆盖它；管理员仍可以改。
- 每次修改写一行 `account changed` 日志，`action` 为 `display_name`，不记新值与旧值。

## Tenants（租户）

平台管理员在这里建租户、读租户、改租户的名字，以及停用与启用租户（[ADR 0136](../adr/0136-tenant-accounts-sign-in-and-compatibility.md) 决策 11，[ADR 0100](../adr/0100-account-and-tenant-states.md) 决策 5）；没有扩展设定租户容量时不能新建租户，已有的租户不受影响（见下）。六条路由都属于动作 `tenants.manage`（平台范围、管理员级别），只有平台管理员能调：默认租户的成员返回 `403 ADMINISTRATOR_REQUIRED`，别的租户的调用方（管理员在内）返回 `403 ACTION_NOT_ALLOWED{action}`，所以租户自己的管理员不能启用自己的租户。租户不删除。

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/tenants` | 按 id 顺序列出全部租户（默认租户在前）：`{items:[租户], total, actions:{can_create}, create_refusal}`。带 `page` 或 `page_size`（每页 1 到 200 个，缺省 50）时只返回那一页：`{items, page, page_size, total, actions, create_refusal}`；不接受 `q` 与 `state`（`400 LIST_FILTER_INVALID`） | 管理员登录会话 |
| POST | `/api/v1/tenants` | 建租户：`{slug, name, admin?: {username, password?, display_name?}}`。给了 `admin` 时，在同一个事务里按 `POST /api/v1/users` 的规则建这个账号并让它成为新租户的管理员；任何一步被拒都什么也不建。返回 201 与租户，另带 `admin`（建出的账号，字段同账号列表；没有要求时为 `null`） | 管理员登录会话 |
| GET | `/api/v1/tenants/{id}` | 读一个租户 | 管理员登录会话 |
| PATCH | `/api/v1/tenants/{id}` | 改租户的名字：`{name}`，只有 `name` 能改，`slug` 建好之后不变。名字与原来相同时什么也不写。返回改后的租户 | 管理员登录会话 |
| POST | `/api/v1/tenants/{id}/disable` | 停用租户：`{reason}`，`reason` 为 `admin`、`policy` 或 `security`。返回停用后的租户；已停用的租户原样返回，保留第一次停用的原因与时间，什么也不写。效果见下面的[停用与启用租户](#停用与启用租户) | 管理员登录会话 |
| POST | `/api/v1/tenants/{id}/enable` | 启用租户，不带请求体。返回启用后的租户；已启用的租户原样返回，什么也不写 | 管理员登录会话 |

租户的字段：

| 字段 | 含义 |
|---|---|
| `id` | 租户 id，默认租户是 1 |
| `slug` | 登录路径里的名字，建好之后不变 |
| `name` | 显示的名字 |
| `state` | `enabled` 或 `disabled` |
| `disable` | 停用时为 `{reason, disabled_at}`：停用的原因（`admin`、`policy` 或 `security`）与停用的时间（UTC）；启用时为 `null` |
| `created_at` | 建租户的时间（UTC） |
| `sign_in_path` | 这个租户的用户登录的页面：默认租户是 `/login`，别的租户是 `/t/<slug>/login` |
| `actions` | 此刻能做的动作 `{can_rename, can_disable, can_enable}`：`can_disable` 在租户不是默认租户且已启用时为 `true`；`can_enable` 在租户已停用时为 `true`；server 被限制（只读或锁定）时 `can_rename` 与 `can_enable` 为 `false`，`can_disable` 不受影响 |

列表的 `actions.can_create` 说此刻 `POST /api/v1/tenants` 能不能建租户；不能时 `create_refusal` 是建租户会得到的拒绝 `{code, params?, message}`，能时为 `null`。控制台据此在提交之前显示拒绝。

能建多少个租户由扩展推送的租户容量决定（ADR 0136 决策 11.4）。没有扩展设定租户容量时只允许默认租户：建租户返回 `409 TENANT_CAPACITY_NOT_SET`（没有参数），已有的租户不受影响；扩展设定的容量到了时返回 409，码与参数是扩展的通知。服务端（集群里是 leader）刚开始服务、还没读回生效的容量时，建租户返回 `503 TENANT_CAPACITY_NOT_READ` 并带 `Retry-After: 1`，列表的 `create_refusal` 同为这条。

```json
{"code":"TENANT_CAPACITY_NOT_SET","error":"a new tenant cannot be created: no extension sets a tenant capacity"}
```

```json
{"items":[{"id":1,"slug":"default","name":"Default","state":"enabled","disable":null,"created_at":"2026-12-10T08:00:00Z","sign_in_path":"/login","actions":{"can_rename":true,"can_disable":false,"can_enable":false}},{"id":2,"slug":"acme","name":"Acme","state":"enabled","disable":null,"created_at":"2026-12-10T09:30:00Z","sign_in_path":"/t/acme/login","actions":{"can_rename":true,"can_disable":true,"can_enable":false}}],"page":1,"page_size":50,"total":2,"actions":{"can_create":true},"create_refusal":null}
```

- `slug` 是 2 到 32 个字符的 `a-z`、`0-9` 与 `-`，以字母开头、不以 `-` 结尾，不合规返回 `400 TENANT_SLUG_INVALID{min, max}`；已有租户用这个 slug（`default` 是默认租户的）返回 `409 TENANT_SLUG_TAKEN{slug}`。`name` 去掉首尾空白后不能为空、最多 128 个字符、不含控制字符，否则返回 `400 TENANT_NAME_INVALID{max}`（建租户与改名都一样，改名时省略 `name` 也是这个码）。依次检查 slug、名字、管理员；管理员的拒绝码与 `POST /api/v1/users` 相同（`USERNAME_INVALID`、`DISPLAY_NAME_INVALID`、`PASSWORD_LENGTH` 等），服务端配置为只有本地管理员能用密码登录时，带 `admin.password` 返回 `409 LOCAL_PASSWORD_DISABLED`。
- 租户不存在或 id 不是正整数返回 `404 TENANT_NOT_FOUND`（id 是数字时带 `tenant_id`）。
- 能建多少个租户由编译进服务端的模块推送的租户容量决定（[可安装扩展](../dev/extensions.md#租户容量)）：数的是全部租户（默认租户在内），超出时返回 `409`，码与参数是推送方给出的通知。容量调低到已有的租户数之下时，已有的租户一个也不动，只是不能再建。没有扩展设定租户容量时只允许默认租户，建租户返回 `409 TENANT_CAPACITY_NOT_SET`（见上文）。
- 整台服务端被限制为只读或锁定时，建租户与改名按改动拒绝（`403 PLATFORM_READ_ONLY` 或 `PLATFORM_LOCKED`，或限制方给出的通知），列表的 `create_refusal` 就是这条拒绝；只拒绝增长写入时两者照常：租户不占任何资源。
- 建租户在回答 201 之前把本成员 `ux.db` 与 `stats.db` 的租户记录提到数据库 `tenancy` 标记的版本（[升级与兼容](../how-to/upgrade-and-compatibility.md)）；这一步失败时回答 500，租户已经建好，下一次启动按标记补上；所以建租户回答 500 之后先重新读租户列表，不要重发同一个请求（重发得到 409 `TENANT_SLUG_TAKEN`）。集群里的其他成员在各自下一次启动时提升。
- 每次建租户、改名、停用与启用写一行 `tenant changed` 日志：`action`（`create`、`rename`、`disable` 或 `enable`）、`actor_user_id`、`tenant_id`，建租户另带 `slug` 与给了管理员时的 `admin_user_id`。

### 停用与启用租户

停用的租户拒绝它的账号的一切凭据，不再开始新的工作，正在运行的照常运行（[ADR 0100](../adr/0100-account-and-tenant-states.md) 决策 5 与 7）。账号自己的行不写：启用之后每个账号回到原来的状态，停用的、锁定的仍是停用的、锁定的。停用的回答：

```json
{"id":2,"slug":"acme","name":"Acme","state":"disabled","disable":{"reason":"policy","disabled_at":"2026-12-13T10:00:00Z"},"created_at":"2026-12-10T09:30:00Z","sign_in_path":"/t/acme/login","actions":{"can_rename":true,"can_disable":false,"can_enable":true}}
```

- `reason` 不在 `admin`、`policy`、`security` 之中（省略也算）返回 `400 STATE_REASON_INVALID{reason}`；请求体里有不认识的字段返回 400。默认租户不能停用：`409 TENANT_DEFAULT_PROTECTED`。租户不存在返回 `404 TENANT_NOT_FOUND`。
- **凭据。** 停用在同一个事务里删除这个租户的全部管理会话。之后它的账号的密码登录（密码正确时；密码不对仍是 `401 INVALID_CREDENTIALS`）、新会话、经身份连接器的登录与票据兑换、平台令牌都返回 `403 TENANT_DISABLED`，先于账号自己的 `USER_DISABLED` 与 `ACCOUNT_LOCKED`；推理 API key 在网关路由上返回 `403 TENANT_DISABLED`，在 Files 与 Batches 上返回 `403 tenant_disabled`（[OpenAI 兼容网关](openai-gateway.md#认证)）。
- **生效的时间。** 登录、建会话、票据兑换与下面每一种新工作的写入都在自己的事务里读租户的行，在每个成员上立即生效。平台令牌、推理 API key 与已有会话的检查读每个成员内存里的停用租户快照：写停用或启用的成员当即重建它，别的成员每分钟重读一次，所以集群里经另一个成员写的停用或启用在一分钟之内到达这个成员（会话已在停用时删除，这一分钟里能被回答的只有平台令牌与 API key）。快照读不出来时，别的租户的 key 返回 503（可以重试），不当作有效；默认租户从不读快照。快照之后新建的租户是启用的：租户建出来总是启用的，只有停用把它放进快照。PD 角色增加单元也读快照，所以经另一个成员写的停用到达之前它可能被接受；接受的单元由控制器按下面的「放置」等待，不会被放置。
- **新的工作。** 下面的写入对停用的租户返回 `409 TENANT_DISABLED`，什么也不写：新建或克隆部署、启动已停止的部署、增加副本（`PUT /api/v1/deployments/{id}/replicas`、PD 角色增加单元、定时的副本数）、唤醒（手动、定时与等待中的唤醒）、带启动、唤醒、增加副本或单元（含把单元换到别的节点）的编辑（`PUT /api/v1/deployments/{id}`）、重启（`POST /api/v1/deployments/{id}/restart`、单个副本的 `POST /api/v1/instances/{uuid}/restart` 与会重启副本的编辑，重启的副本无法被替换）、创建批处理（控制台；`/v1/batches` 返回 `409 tenant_disabled`）与创建评测运行。减少的写入照常：停止、休眠、减少副本、删除。定时任务被拒时记 `SCHEDULE_ACTION_FAILED`，`reason_code` 为 `TENANT_DISABLED`；等待中的唤醒不记失败，继续等待，直到租户重新启用或等待超时。已经创建的批处理照常跑完，但目标部署休眠时，唤醒被拒，批处理等到完成时限结束。评测不同：新的工作是开始评测，而排队的运行在准入时才开始，所以已排队、还没开始的评测运行在开始前失败，`BENCHMARK_CREDENTIAL_EXPIRED`，`reason` 为 `tenant_disabled`，不论它经不经网关。已经开始的直接发压运行照常跑完；经网关发压的用这个租户的 key，此后的请求被网关拒绝。
- **放置。** 控制器不为停用的租户放置副本：要放的副本以调度原因 `tenant_disabled` 等待，约每分钟重新检查一次。因此停用的租户因节点故障失去的副本，在租户重新启用之前不会补上；排空节点时它的替换副本同样等待，旧副本留在原处照常运行；停用时已在进行的滚动重启停下，不再下线任何副本，租户重新启用后继续；改了切分的部署，旧的一代照常运行，租户重新启用后才替换。启用时立即把这个租户的部署排进控制器的队列，等待的副本随即放置。
- **整台服务端被限制时。** 停用收回访问，只读或锁定时照常可用；启用交还访问，按改动拒绝（`403 PLATFORM_READ_ONLY` 或 `PLATFORM_LOCKED`，或限制方给出的通知），这时 `can_enable` 为 `false`；只拒绝增长写入的限制照常放行启用。
- **事件。** 提交之后，停用为每个删除的会话发一个 `management-session` 事件（`reason` 为 `tenant-disabled`），再发一个 `tenant_state` 事件（`key` 为租户 id，`reason` 为 `disabled`）；启用发 `tenant_state`（`enabled`）。状态没有变化的重复请求什么也不发。事件流只把 `tenant_state` 发给默认租户的账号。

## Nodes（节点接入）

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/agent/connect` | agent 长连接 WS upgrade 入口 | 节点 token（非管理 JWT） |
| GET | `/install.sh` | curl\|sh 安装脚本 | 无 |
| GET | `/api/v1/healthz` | 健康检查（管理面）：正文同 `/healthz`。控制面集群的成员另带本成员的回答 `live`、`business_ready`、`schedulable`、`entry_candidate`（布尔值；`/api/v1/readyz` 因资格确认已在就绪余量内、到 leader 的成员通道不通或时钟偏差回 503 时，`business_ready` 与 `entry_candidate` 为 false），出现过拒绝后还有 `business_refusals`（按拒绝代码给出进程启动以来的次数），有成员证书时还有 `certificate_expires_at`（本成员出示的证书中最早的到期时间，RFC 3339，见 [ADR 0119](../adr/0119-member-certificate-renewal.md)），不是 leader 的成员量过时钟后还有 `clock_offset`（本成员时钟减 leader 时钟的中位数 `offset_ms`、误差界 `uncertainty_ms`、参照的 `leader`、状态 `state` 为 `ok`/`warn`/`closed`、测量时间 `measured_at`，见 [ADR 0109](../adr/0109-member-serving-state.md) 决定 12），存储停顿告警成立时还有 `storage_stalls`（码 `code` 与参数 `tier`、`recorded_tier`、`election_timeout_ms`、`threshold_ms`、`log_write_max_ms`、`loop_late_max_ms`、`over_minutes`、`window_minutes`，第一个码另有 `suggested_tier` 与 `steps`，第三个码另有 `limit_ms`，以及成立时间 `since`，见 [ADR 0125](../adr/0125-storage-stalls-against-the-election-timeout.md)），数据目录余量采样后还有 `storage_headroom`（级别 `level` 为 `ok`/`low`/`critical`、可用字节 `available_bytes`、总字节 `total_bytes`、所需字节 `required_bytes`、临界字节 `critical_bytes`、采样时间 `sampled_at` 与 `member_storage_headroom` 诊断检查 `check`，见 [ADR 0109](../adr/0109-member-serving-state.md) 决策 7），信任根摘要落后时还有 `material_digests`（码 `code` 为 `CLUSTER_MATERIAL_DIGESTS_BEHIND` 或 `CLUSTER_MATERIAL_DIGESTS_STALE`，参数 `oldest_age_ms`、`warn_ms`、`limit_ms`、`entries`、`bytes`、`read_bytes_per_s`，以及成立时间 `since`，见 [ADR 0109](../adr/0109-member-serving-state.md) 决定 10），出现慢于存储档位预算 S 的资格确认续期后还有 `proof_renewals`（进程启动以来的慢续期计数 `slow_count`、档位 `tier`、预算 `slow_renewal_ms` 以及最近一次慢续期的总耗时 `last_total_ms`、就绪结论 `last_ready`、失败阶段 `last_failure_stage`、各阶段耗时明细 `last_stages` 与观测时间 `last_observed_at`，见 [ADR 0109](../adr/0109-member-serving-state.md) 决定 10），数据档物料存在缺失或不稳定文件时还有 `materials`（`missing`、`material_unstable`，见 [ADR 0148](../adr/0148-data-materials-degrade-trust-roots-close.md) 决策 6），leader 等待全体成员构建一致以重放内嵌目录时还有 `catalog_replay`（`state`、`reason`、`build`、`seeded_build`、`total_members`、`matching_members`、`mismatched_members`、`unanswered_members`、`since`，见 [ADR 0151](../adr/0151-start-steps-in-a-cluster.md) 决策 1–2），并带 `Cache-Control: no-store`；客户端是否接受 gzip 不影响这些字段 | JWT |
| GET | `/api/v1/readyz` | 业务就绪检查（无需登录，供负载均衡与集群入口探测）：就绪时 200，正文固定为 `{"status":"ready"}`；业务库不可读或成员尚未开放业务时 503（某个设置项存的值读不出不算：它只在 `GET /api/v1/settings` 与该项的读取处报出）；控制面集群中不是 leader 的成员到 leader 的成员通道被判定不通时也是 503（拒绝代码 `leader_unreachable`），它的时钟与 leader 相差超过 30 秒时同样是 503（拒绝代码 `clock_skew`，产品码 `CLUSTER_CLOCK_SKEW`，回到 5 秒以内后恢复）；成员的数据被集群恢复取代（它看到同一集群更高的代际）时同样是 503（拒绝代码 `cluster_data_superseded`，产品码 `CLUSTER_DATA_SUPERSEDED`，不带 `Retry-After`，直到进程停止）；响应不含任何配置、身份或计数 | 无 |
| GET | `/api/v1/entry-proof` | 入口证明（无需登录，每个监听器均回答，成员业务关闭时亦回答）：校验 `nonce`（16–64 位十六进制，非法回 400 `ENTRY_PROOF_NONCE_INVALID`）；集群成员返回 ed25519 公钥 SPKI、集群代际、就绪状态与签名（不含证书），单机返回本进程启动随机密钥的 HMAC；按来源 50 次/秒（突发 100）与进程 500 次/秒限速，超限回 429 与 `Retry-After: 1`，经成员通道预登记的核对随机数免限速 | 无 |
| GET | `/api/v1/peer-transfers` | 当前管理节点进程的 peer 传输观测；可选单个 `transfer_id`，返回有效中继预算、活动中继数、带宽额度等待数、累计结果及有界运行观测。无对应观测返回空列表，未接入观测能力返回 503；非法筛选返回 400。计数为内层 TLS 流字节，不代表文件校验进度。在控制面集群的 leader 任期内另带 `since`（RFC3339 UTC，本任期开始时刻）与 `since_reason: "leader_change"`，单机省略（[ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) 决策 8）。 | JWT |
| GET | `/healthz` | 健康检查（无需登录，供探活/负载均衡）：进程在运行就回 200，正文为 JSON `{"status":"ok","version":…,"edition":…,"nodes":…,"sessions":…}`，`nodes`、`sessions` 是节点数与 agent 连接数。节点数最多等 1 秒，读不出（库出错或停顿）时不等，同样回 200，正文只有 `status`、`version`、`edition`，不报 0。控制面集群的成员业务关闭时（尚未开放、材料资格证明失效、集群升级窗口内、业务被撤下，或请求进入后业务才关闭）回的也是这一份：两个计数要由业务服务读取，成员不给出。业务是否就绪看 `/api/v1/readyz` | 无 |
| GET | `/api/v1/engines?target_vendor=amd` | 面向指定厂商的引擎参数字典。省略 `target_vendor` 时使用通用画像，未知厂商返回 400。当引擎返回 `image_dependent: true` 时，可传入解析出的 `image` 镜像引用，P/D 部署同时传 `pd=true`。只有参数依赖镜像时才读取目录，读取需要 `images.read`，无权限返回 403 `ACTION_NOT_ALLOWED`。昇腾仅在非 P/D 且系统目录中的 CANN vLLM 镜像明确支持内存层时发布 `kv_offloading_size`。不支持的层及其依赖键从 `param_specs`、`quick_form_keys` 与 `param_dict` 移除。`kv_offload_backend` 的选项与 `kv_backends` 一致，没有可选后端时不发布。AMD 画像只表示实现准入范围，不证明特定 GPU/ROCm 版本已通过真机验收 | JWT |
| GET | `/api/v1/accelerator-vendors` | 加速卡厂商字典，由各厂商的定义给出，与集群里有哪些节点无关：每项含 `id`、`brand`、`frameworks`（归属该厂商的镜像框架）、`runtimes`（卡可承载负载的运行时驱动，空表示只发现和监控）、`features`（卡上提供的平台功能）、可选的 `partition_backend`（dGPU 后端）。控制台据此得到厂商的顺序、名称与框架归属 | JWT |
| GET | `/api/v1/nodes` | 节点列表；带 `page`/`page_size` 时分页并可按 `q`/`state`/`label` 筛选（见“错误与响应约定”）；`source=` 按来源筛选，逗号分隔的几个值任一满足即可：`provider:<外部平台账号 id>` 是经该账号接入的节点（装在它的实例上，或经由它接入的集群），`cluster:<集群条目 uuid>` 是经该集群接入的节点，`manual` 是手动添加的节点；不存在的账号或集群匹配不到任何节点，格式不对的值回 400 `LIST_FILTER_INVALID`；分页响应另带 `sources`：全部节点（不受筛选影响）有哪些来源可选，每项 `{value,provider_name?,provider_kind?,cluster_name?,nodes}`，`value` 即上面的筛选值，账号在前、集群其次、`manual` 最后，账号的 `nodes` 含它的集群的节点；每项的 `source` 是节点经由的外部平台 `{resource,provider_id?,provider_name?,provider_kind?,cluster_uuid?,cluster_name?}`（`resource` 为 `vm`、`container`、`host`、`kubernetes` 或 `slurm`，判断不出资源类型时（账号的类型能接入几种实例、而实例没有说明自己是哪种，或类型未知）为空字符串，字段仍然出现；自行接入的集群没有 `provider_*`；手动添加的节点没有 `source`）；server 读不到节点来源时，每项改带 `source_unknown: true`、没有 `source`（与手动添加的节点区分；读到时省略该字段），分页响应的 `sources` 为空数组，带 `source=` 筛选时回 500；从 Kubernetes 集群接入的节点带系统标签 `gpuworks.ai/kubernetes-cluster` 与 `gpuworks.ai/kubernetes-node`（见“节点标签：写入的与生成的”），被 Kubernetes cordon 时 `cordon_reason` 为 `kube_unschedulable` | JWT |
| GET | `/api/v1/nodes/facets` | 筛选项及节点数量分布；查询参数 `q`、`state`、`label` 同节点列表，返回用户标签、系统标签与卡型号分布（含已报告的 `arch_id`），见[节点列表](#节点列表的筛选与返回字段) | JWT |
| GET | `/api/v1/dashboard/summary` | 仪表盘汇总：节点按状态计数与硬件合计、部署按状态计数、按厂商与按标签（`label_key`，缺省或无节点带该 key 时取最常用的 key）分组的容量；另含当前 GPU 指标、卡占用、在途任务，字段见[仪表盘汇总](#仪表盘汇总的返回字段) | JWT |
| GET | `/api/v1/dashboard/attention` | 概览「需要关注」：每类需要处理的对象一项 `{code,count,list,filter,objects?}`，计数与列表筛选由 server 用同一谓词算出，字段见[需要关注](#需要关注) | JWT |
| POST | `/api/v1/nodes` | 创建待接入节点，返回安装命令与 token；完整字段与条件见[创建节点的连接参数](#创建节点的连接参数) | JWT(admin) |
| GET | `/api/v1/agent/rejects` | 最近被拒绝的连接尝试（内存环形缓冲）；在控制面集群的 leader 任期内另带 `since`（RFC3339 UTC，本任期开始时刻）与 `since_reason: "leader_change"`，单机省略（[ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) 决策 8） | JWT |
| GET | `/api/v1/agent/upgrade-errors` | 最近 agent 升级失败记录 | JWT |
| POST | `/api/v1/agent-upgrades/preview` | 预览全平台或指定节点的升级资格与目标版本 | JWT(admin) |
| POST | `/api/v1/agent-upgrades` | 创建升级批次，提交预览的 UUID 快照、目标和 manifest 指纹及幂等键 | JWT(admin) |
| GET | `/api/v1/agent-upgrades/summary` | 读取运行中 Server 的 Agent 目标版本、各组计数及活动批次 ID。可执行集合 `align` 为 `upgrade`（较低）、`downgrade`（较高）、`different_build`（先后未知）之和。`check` 统计暂不可升级的在线 Agent，`offline` 单独统计离线 Agent。节点分页支持以 `align`、三个可执行分组、`check` 或 `all` 作为 `agent_upgrade` 筛选，先筛选再分页，返回全局 `agent_fleet`、行级 `agent_eligibility` 及可执行行的 `agent_version_change` | JWT |
| GET | `/api/v1/agent-upgrades` | 分页列出升级批次与阻止新建批次的排队项 `blocked_by_item` | JWT |
| GET | `/api/v1/agent-upgrades/{id}` | 获取批次进度、计数与全平台升级名额 `slots` | JWT |
| GET | `/api/v1/agent-upgrades/{id}/items` | 分页查询逐节点结果，可按 state 筛选；运行中批次的排队节点带等待原因 `wait` | JWT |
| POST | `/api/v1/agent-upgrades/{id}/stop` | 停止尚未开始的节点，继续观察当前节点 | JWT(admin) |
| POST | `/api/v1/agent-upgrades/{id}/continue-preview` | 重新预览暂停批次的剩余节点 | JWT(admin) |
| POST | `/api/v1/agent-upgrades/{id}/items/{uuid}/release` | 管理员记录核实结论，把“结果未知”的节点提前标记为已核实（可选；系统会在节点重新连接时自行判定，批次不再因它暂停） | JWT(admin) |
| POST | `/api/v1/nodes/precheck` | 检查 SSH 接入所需的主机环境与双向连通性；地址规则见[SSH 检查与安装](#ssh-检查与安装) | JWT(admin) |
| POST | `/api/v1/nodes/install` | 经 SSH 安装 agent；连接参数同创建节点，可用 `no_systemd` 选择 Linux 后台运行方式。冲突与替换条件见[SSH 检查与安装](#ssh-检查与安装) | JWT(admin) |
| GET | `/api/v1/nodes/{uuid}` | 节点详情（含 GPU 列表；管理员的登录会话与 `write` 令牌额外含 `token` 与 `install_command`，节点令牌就是 agent 的身份） | JWT |
| GET | `/api/v1/nodes/{uuid}/fs` | 节点文件系统浏览（本地模型注册用） | JWT |
| POST | `/api/v1/nodes/{uuid}/doctor` | 触发节点自检 RPC。`checks[]` 每项含 `stage`、`status`（`pass`/`warn`/`fail`/`skip`/`na`）、`code`（UPPER_SNAKE），agent 的发现另带 `finding`（`id`、`status`、`code`、依据与复核命令）；`summary` 是其中最严重的状态 | JWT |
| POST | `/api/v1/nodes/{uuid}/connection-diagnostics` | 在线经既有ctrl读取Agent运行态，无需SSH；另有保存地址、可选SSH检查及历史公网入口。空body或`{}`，不执行恢复或修改地址；见[节点连接诊断](#节点连接诊断) | JWT(admin) |
| POST | `/api/v1/nodes/{uuid}/upgrade` | 触发 agent 远程升级；Kubernetes 节点与普通节点一样原地升级（agent 运行在节点状态目录里，声明 `upgrade.kube_binary`）；没能从状态目录启动的（例如 noexec）不声明它，升级把它标为 `kubernetes` 并跳过 | JWT |
| PUT | `/api/v1/nodes/{uuid}/scheduling` | 设置 `scheduling` 为 `cordoned`、`draining` 或 `schedulable`，返回节点；非法值 400 `FIELD_INVALID`。各状态的影响见[节点调度与加速卡切换](#节点调度与加速卡切换) | JWT |
| PUT | `/api/v1/nodes/{uuid}/gpus/scheduling` | 设置一张卡是否接受新部署：`{"pcie_bdf":"0000:3f:00.0","scheduling":"stopped"}`（没有 PCI 地址的卡用 `uuid`）。`stopped` 禁用调度，`schedulable` 启用调度；两者一直有效，直到管理员手动改变，不随时间、上报或 server 重启失效。健康与平台外占用仍如实展示，未手动设置的卡仍按平台自动判定。返回节点（含卡），卡上 `scheduling_stopped`、`scheduling_allowed` 表示状态，`scheduling_actions` 给出现在可以做的操作；扩展保持的卡另带 `scheduling_held_by`（扩展的来源名）与 `scheduling_hold`（扩展给出的 `{code, params, message}`），见下面「扩展保持的卡」。非法值或没点名卡 400 `FIELD_INVALID`；节点或卡不存在 404；卡已直通或没绑定驱动时设为可调度 409 `CARD_NOT_OWNED`；扩展保持的卡设为可调度 409，`code` 与 `params` 由扩展给出（没有给 code 时为 `CARD_SCHEDULING_HELD`）；节点运行时不承载该卡厂商时设为可调度 409 `ACCELERATOR_RUNTIME_UNSUPPORTED`（`params` 带 `vendor`、`os`、`arch`、`runtime`、`required_os`、`required_arch`、`required_runtime`）或 `ACCELERATOR_RUNTIME_UNREPORTED`（节点未上报完整的运行时信息），此时卡上 `schedulable` 为假、`scheduling_actions` 为空、`runtime_refusal` 给出原因 | JWT |
| GET | `/api/v1/nodes/{uuid}/health-checks` | 节点每张卡每项检查的当前状态，按表格给出（只读 server 内存，不触达 agent）：`checks` 是列（只含有卡适用的检查，带周期秒数），`cards[].cells[]` 是格子（`status` 为 `pass`/`warn`/`fail`/`skip`/`na`，`code` 为发现码或未检查的原因码，如 agent 启动后还没运行过为 `CARD_CHECK_NOT_RUN_YET`；`checked_at`、`duration_ms`、`stale`），`cards[].worst`（按 `fail`、`warn`、`skip`、`pass`、`na` 取最严重的）、`cards[].can_recheck` 与 `summary`（各状态格子数）由 server 计算。老 agent 上报的小写码和旧状态词由 server 读入时换成这一套。`?pcie_bdf=`（或 `uuid=`）只看一张卡。节点还没上报时 `cards` 为空、`reports` 为 false；离线时给出最后已知状态并标 `stale`。可选 `notice` 为 server 计算的 `{code, level}` 提示，`level` 为 `info` 或 `warning`；码为 `CARD_CHECKS_OFFLINE`、`CARD_CHECKS_UNSUPPORTED`、`CARD_CHECKS_WAITING`、`CARD_CHECKS_STALE`、`CARD_CHECKS_PASSTHROUGH`、`CARD_CHECKS_NO_DRIVER`、`CARD_CHECKS_HELD_ELSEWHERE`、`CARD_CHECKS_NO_USABLE_CARDS` 或 `CARD_CHECKS_NO_CARDS`，可正常展示检查时省略。`reports` 仅表示当前快照含宿主机卡的检查，不能用于推断 Agent 能力。节点在线且已收到未过期的报告时，先解释所选卡的设备归属；全部卡不可由宿主机检查时，不因 Agent 缺少能力而提示升级。在控制面集群的 leader 任期内另带 `since`（RFC3339 UTC，本任期开始时刻）与 `since_reason: "leader_change"`，单机省略（[ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) 决策 8）。 | JWT |
| GET | `/api/v1/nodes/{uuid}/health-checks/detail?pcie_bdf=&check=` | 一张卡一项检查最近一次运行的详情（`last`；`last` 是跳过时另给 `last_ran`；更早出过问题时给 `last_problem`；每次运行含 `status`、`code`、`at`、`duration_ms`、`probe` 复核命令、`evidence`），经 RPC 向 agent 取，agent 只读内存、不跑命令。同一格并发请求只发一次，答案复用 5 秒；每节点最多 2 个、全局最多 16 个在途请求，超出 429（带 `Retry-After`）。缺卡或检查名非法 400 `FIELD_INVALID`；节点离线 409 `NODE_OFFLINE`；agent 版本过旧 409 `CARD_CHECKS_UNSUPPORTED`（两者都不发 RPC） | JWT |
| GET | `/api/v1/nodes/{uuid}/health-records` | 节点的失败记录（某项检查告警或失败的一段时间）：进行中的在前，其余新的在前；`?pcie_bdf=`（或 `uuid=`）、`?check=` 筛选，`page`/`page_size` 分页（默认每页 50）。每条含 `card_ident`、仍在节点上的卡的 `card_index`/`card_name`/`pcie_bdf`（已移除的卡 `removed` 为 true）、`check`、`status`（`warn`/`fail`）、`code`、`started_at`、`ended_at`（进行中没有）、`last_seen_at`、`duration_seconds`、`count`、`flapping`、`ongoing`、`first_evidence`、`latest_evidence`；`retention_days` 是保留天数（30） | JWT |
| POST | `/api/v1/nodes/{uuid}/gpus/recheck` | 立即对一张卡做一次运行时检查：`{"pcie_bdf":"0000:3f:00.0"}`（或 `uuid`）。结果像周期检查一样记到卡上，下一次上报卡的状态随之变化；返回同 `health-checks/detail` 的运行时检查详情（卡正在服务、被平台外进程占用、宿主暂时不能检查，或节点上另一项运行时检查正在进行（如这张卡超时后正在按更宽的预算复查，结论随下一次上报出现）时 `last.status` 为 `skip`，`last.code` 说明原因）。错误同上 | JWT |
| GET | `/api/v1/nodes/{uuid}/replicas` | 节点上仍在运行的实例与驱逐对它的处理：`{"scheduling", "items": [{"instance", "deployment_id", "deployment", "state", "kind"}]}`，`kind` 为 `pool`（迁到别的节点）、`pinned`（部署只钉在这台，等待）或 `named`（多机、PD 的 rank：驱逐时先在别的节点起替代，运行后切过去，没有节点可去则等待；强制驱逐才立即撤下）；已停止、已失败的实例不列。驱逐时还可返回 `drain_reason`（最近的结构化调度反馈）、`drain_reason_at`、`drain_message`（其他节点最近一次失败尝试的英文信息）与 `drain_failure`（该尝试的结构化失败原因，形状同实例的 `runtime_failure`；旧尝试缺省）。这些是现有观测，不是新的驱逐状态；反馈时间用于辨别历史记录。 驱逐时还可返回顶层 `drain_offline`，表示当前 agent 连接已离线，退役和容器移除尚无法确认；重连后此标记清除。 | JWT |
| POST | `/api/v1/nodes/{uuid}/evict` | 强制驱逐：不等替代副本，把节点上每个副本立即撤下（所在副本的 leader 进入排空，follower 随之），副本在能放的地方重建，不计入重试次数；返回 `{"evicted": [leader UUID…]}`（202）。节点仍可调度时 409 `NODE_SCHEDULABLE` | JWT |
| PUT | `/api/v1/nodes/{uuid}/labels` | 替换节点标签（key/value；空对象清空）。键名不得使用平台保留的 `gpuworks.ai/` 命名空间及其子域 | JWT |
| PATCH | `/api/v1/nodes/{uuid}/name` | 修改节点显示名。传入字符串 `name`，用 `{"name":""}` 清除显示名。缺少 `name` 或值为 `null` 时返回 400 `FIELD_INVALID`，保留原名 | JWT |
| PATCH | `/api/v1/nodes/{uuid}/accelerator` | 选择节点管理的加速卡厂商：`{"accelerator":"auto"}`，也可选 `nvidia`、`ascend`、`hygon`、`ppu`、`amd`。成功重启 agent 并返回节点；限制见[节点调度与加速卡切换](#节点调度与加速卡切换) | JWT |
| GET | `/api/v1/nodes/{uuid}/pull-proxy` | 节点使用的代理：`proxy`（首个选中它的代理条目，形同 `/pull/proxies` 的一项；没有条目选中时为 `null`，节点 agent 用自身环境）与 `runtime`：运行时类型，docker 节点另有 dockerd 实际使用的代理、与该条目是否一致（`applied`；节点没有代理时比较 systemd 当前加载的配置 `configured_*` 与实际值）、live-restore、`daemon.json` 是否也配了代理，以及 agent 的权限（`root` / `sudo` / `none`） | JWT |
| GET | `/api/v1/nodes/{uuid}/network` | 已删除：410 `SETTING_REMOVED`（`route` 指向 `/api/v1/pull/proxies`）。节点的代理与站点地址都在拉取设置里按节点标签配置（`/nodes/{uuid}/pull-proxy` 给出节点使用哪一条） | JWT |
| PUT | `/api/v1/nodes/{uuid}/network` | 已删除：410 `SETTING_REMOVED`，同上 | JWT(admin) |
| POST | `/api/v1/nodes/{uuid}/runtime/restart` | 重启节点的 dockerd 使代理生效，由 agent 执行（需 root 或免密 sudo）；失败 `RUNTIME_RESTART_FAILED`。dockerd 未开 live-restore 时节点上的容器会随之停止 | JWT(admin) |
| GET | `/api/v1/nodes/{uuid}/networks` | 节点每个角色解析到的网络（网卡/IP/HCA/提示）、管理网（地址、NAT、关闭的角色）与上报的网卡、RDMA 端口清单（带最近两分钟的收发速率）和加速卡网口清单（`accelerator_ports`） | JWT |
| GET | `/api/v1/nodes/{uuid}/ssh` | 查看节点 SSH 凭据配置（不含明文密钥） | JWT |
| PUT | `/api/v1/nodes/{uuid}/ssh` | 写入节点 SSH 凭据（离线恢复用） | JWT(admin) |
| DELETE | `/api/v1/nodes/{uuid}/ssh` | 删除节点 SSH 凭据 | JWT(admin) |
| PUT | `/api/v1/nodes/{uuid}/server-url` | 修改节点记录的管理节点接入地址，见[下文](#修改管理节点接入地址) | JWT(admin) |
| PUT | `/api/v1/nodes/{uuid}/server-dial-address` | 修改 Server 发起连接节点的地址，见[下文](#修改-server-发起连接节点的地址) | JWT(admin) |
| POST | `/api/v1/nodes/{uuid}/recovery/probe` | 手动触发一次离线节点恢复探测；什么都没做时 `skipped_code`（`RECOVERY_SKIPPED_*`）说明原因，失败时 `error_code` 是记在节点上的同一个码，`skipped_reason`、`error` 是英文原文 | JWT(admin) |
| POST | `/api/v1/nodes/{uuid}/token/regenerate` | 重新生成节点 token（会踢掉当前连接） | JWT(admin) |
| DELETE | `/api/v1/nodes/{uuid}` | 默认通过保存的 SSH 凭据卸载 agent（Kubernetes 节点不卸载：agent 属于集群的 DaemonSet，只要 DaemonSet 仍选中该节点就会重新接入），确认完成后删除记录，返回 `{"status":"deleted","agent_uninstalled":true}`。没有已保存的 SSH 凭据时回 409 `NODE_DELETE_SSH_REQUIRED`，保留节点并提示配置 SSH 后重试，或手动卸载后使用 `?force=true`。卸载未确认回 409 `NODE_UNINSTALL_UNCONFIRMED`，保留节点及 SSH 凭据，并提示修复 SSH 后重试或手动卸载后强制移除。显式 `?force=true` 跳过卸载，仅删除记录，返回 `agent_uninstalled:false`。有部署使用该节点（在其上有实例，或把它列为部署节点）时两种方式都先于卸载返回 409 `NODE_IN_USE`，`params.deployments` 列出各部署 `{id, name, state, instances}`，`count` 是调用方租户的这些部署数（列表至多 20 项）；节点由所有租户共用，这里只点名调用方租户的部署，别的租户使用该节点的部署只给个数 `other_tenants`（没有时不出现），`deployment_count` 是所有租户里的总数（参数形状见[「仍被使用」的拒绝](api-conventions.md#仍被使用的拒绝)）。`deletable_with_deployments` 表示调用方能否把它们与节点一起删除：它们全部已停止且已没有任何实例记录，并且全在调用方的租户里，或调用方是平台管理员；此时带 `?delete_stopped_deployments=true` 会把这些部署（含别的租户的）与节点在同一事务里一起删除，仍有运行中的、或调用方不能删别的租户的部署时整体拒绝，什么都不删；节点上还有不属于任何部署的实例时回 409 `NODE_DELETE_HAS_INSTANCES`（`instance_count`）；计算实例数时不算该节点上只等待被移除的实例行（它们随节点一起清掉）。SSH 卸载完成后才因新出现的部署被拒时，参数另带 `agent_uninstalled: true`，节点保留，可改用 `force=true` 重试。force 非布尔值或重复参数回 400；节点不存在回 404 | JWT |
| GET | `/api/v1/events` | SSE 变更事件流（集群 leader 任期内首帧 `node` `connected` 事件带 `since` 与 `since_reason: "leader_change"`，平台管理员还带换主原因 `leader_change`，单机省略） | JWT |

### Agent 批量升级

管理员先向 `/api/v1/agent-upgrades/preview` 提交全平台范围（不受节点列表的筛选、分页影响）：

```json
{"scope":"all"}
```

也可提交 `{"node_uuids":["node-a"]}`。预览返回完整 `node_uuids` 快照、`target_version`、`manifest_fingerprint`、逐节点资格 `nodes`、资格计数 `counts` 和 `blocked_by_item`：另一个批次仍有节点排队（包括已暂停的批次）时，它是该批次排在最前的节点（`run_id`、`node_uuid`、`name`，`reason` 为 `active_run`），此时创建返回 409 `AGENT_UPGRADE_ACTIVE`；占用名额的升级不阻止创建。创建请求必须复用该快照及目标：

```json
{
  "node_uuids": ["node-a", "node-b"],
  "expected_target_version": "v0.6.0",
  "expected_manifest_fingerprint": "<preview.manifest_fingerprint>",
  "idempotency_key": "<client-generated-unique-key>"
}
```


预览的 `target_build` 与版本更新接口的 `server.current_build` 共用当前构建说明：包含 `version`、`kind`（`stable`、`prerelease`、`development`、`unknown`）、可用时的 `commit`、`built_at`、`build_channel`、`published_version` 与 `published_at`。构建时间属于当前运行版本，不是远端候选时间；发布字段只在已验签索引的版本号、完整 commit 和构建时间均匹配时填写。Agent 预览只读取已有发布检查缓存，不新增出网请求；更新源不可用或记录不匹配时仍可预览本地制品。

成功返回 202 和批次对象，含 `id`、`state`、`counts` 与 `slots`。批次对象不再有 `blocked_by_item`（阻止新建批次的排队项见批次列表与预览的顶层 `blocked_by_item`）。`slots` 是全平台的升级名额：`limit` 是同时占用名额的升级数上限（服务端常量，8），`in_use` 是正在占用的数目（在途的升级，加上超时后 5 分钟保留期内结果未知的升级），单节点升级与批量升级共用。逐节点结果中，只有运行中（未暂停、停止或中断）批次的排队节点带 `wait`，每个节点一个原因，按以下优先级：`own_attempt_held`（本节点在 `run_id` 批次中的上一次升级仍占用名额）、`first_node_pending`（批次还没有节点确认到达目标版本，先只升级一台；带正在升级的那台，没有在途的先行节点时不带节点）、`conflicts_with`（与 `run_id`、`node_uuid`、`name` 所指占用名额的节点承载同一部署，二者不同时升级；有多台时给开始最早的那台）、`slots_full`（名额已满）。下一轮就会开始的排队节点没有 `wait`。例如 `{"code":"conflicts_with","run_id":47,"node_uuid":"node-a","name":"gpu-a"}`。同幂等键与相同请求返回原批次；修改请求或目标/制品变化返回 409，需重新预览。`GET /agent-upgrades`、`GET /agent-upgrades/{id}/items` 支持 `page`、`page_size`；逐节点结果可用单个 `state` 筛选。`processed` 包含所有终态，不等于 `succeeded`；`unconfirmed` 是未知结果：超时后 5 分钟内占用它自己的名额，其他名额照常继续；批次中最近结算的两台都是结果未知时批次暂停，`pause_reason` 为 `repeated_unknown_outcome`（安装包不可用时为 `artifact_unavailable`）。有 Agent 升级占用执行名额或批次仍有排队节点时，升级 server 的接口返回 409：`SERVER_UPGRADE_WAITS_FOR_AGENT`（`params.count` 是占用名额的升级数；`params.node` 是名额最晚释放的那台，`params.run_id` 是它所在的批次；`params.minutes` 是最多还要等的分钟数）或 `SERVER_UPGRADE_WAITS_FOR_AGENT_BATCH`（`params.run_id`、`params.queued`）。

停止取消尚未开始的节点：排队中的，以及还在排空请求、尚未下发升级的；已下发的继续观察到结束。继续时先调用 `continue-preview`，再次创建时增加 `source_run_id` 指向原批次，原队列的撤销与新批次创建原子完成。管理员可选择向 `items/{uuid}/release` 提交 `{"note":"处理依据"}`，提前把结果未知的节点标记为已核实，成功返回 204；原结果保留，新增核实审计。查询接口可供管理身份读取，批量写入仅管理员且拒绝只读平台令牌。旧的单节点升级路由保留原权限，返回 202 时增加 `run_id`，与批量升级共用执行名额。操作和业务影响见[升级 Agent](../how-to/upgrade-and-compatibility.md#升级-agent)。

### 节点列表的筛选与返回字段

`GET /api/v1/nodes` 与 `/api/v1/nodes/facets` 显式读取已提交的最新节点与加速卡事实，并刷新共享机群快照；外部数据库连接提交的修改无需等待快照过期。未提交的修改不可见，长写事务不阻塞这些读取。后台监控与控制器继续使用机群快照的上报窗口。

`q` 匹配节点名称、主机名、UUID。`state` 只表示 agent 的连接状态：`online`、`offline`、`connecting`，
加速卡的问题不改变它。可排序的列为 `name`、`state`、`agent_version`、`gpu_count`、`cpu_cores`、`mem_total`、`created_at`。

节点对象始终返回 `has_gpu`：`true` 表示已有探测清单包含加速卡（包括直通、无驱动或故障卡），`false` 表示最近成功探测确认没有卡，`null` 表示尚未收到探测结果，或空清单来自失败探测。探测失败时保留已有卡的存在事实，连接状态不影响此字段。`gpu_count` 只统计节点自有卡容量，因此可能小于 `gpus` 硬件清单长度。

分页时，节点对象省略 `topology`（拓扑）和 `path_usage`（路径用量），详情见 `GET /api/v1/nodes/{uuid}`。
分页响应另带两个不受筛选影响的字段：`all` 是全部节点数；`labels` 是全体节点的用户标签，结构为 `[{"key", "values"}]`。

按标签筛选使用 `label=key=value`，可重复传入。同一个 key 的多个值之间为“或”，不同 key 之间为“且”，
与部署放置条件使用同一套匹配规则。
以 `gpuworks.ai/` 开头的 key 匹配系统标签，例如 `gpuworks.ai/vendor=nvidia`、`gpuworks.ai/gpu-model=A100`；
其他 key 匹配用户标签。不存在的系统 key 或非法取值返回 `400 LIST_FILTER_INVALID`。

`GET /api/v1/nodes/facets` 用于获取**筛选项和对应节点数量**，接受相同的 `q`、`state`、`label`。
部署表单与放置条件编辑器可直接用它生成选项与计数，无须先读取全部节点。返回内容包括：

| 内容 | 含义 |
|---|---|
| 命中节点数 | 满足当前筛选条件的节点总数 |
| 用户标签值、系统标签值 | 每个值附带携带它的节点数；系统标签带服务端显示文本，不含节点自身的 `gpuworks.ai/node` |
| 卡型号 | `vendor`、`name`、`cc` 描述厂商、名称、计算能力；已报告时含 `arch_id`，不同架构分别统计；`model` 对应系统标签 `gpuworks.ai/gpu-model` 的值 |
| 每种卡型号的数量与显存 | 节点数，以及 `cards`（卡数）、`memory_bytes`（最大单卡显存） |

### 仪表盘汇总的返回字段

`GET /api/v1/dashboard/summary` 的计数都由 server 算好，仪表盘只做展示。除节点计数和容量分组外，主要字段如下：

| 字段 | 含义 |
|---|---|
| `current_metrics.vram_used_bytes`、`current_metrics.vram_total_bytes` | 在线节点自有卡的显存已用与总量，只累加最近两分钟内两项都有采样的卡，两者之比即显存利用率；没有这样的卡时均为 `null` |
| `deployments.running`、`warming`、`sleeping`、`pending`、`other` | 部署按有效状态分桶，每个部署只落一个桶，相加等于 `total`。`warming` 为拉镜像或启动中，`sleeping` 为整体休眠或正在休眠，`pending` 为等待放置，`other` 包含部分就绪（`partial`）的 PD 部署以及已停止、失败或离线等部署 |
| `cards` | 与 `GET /api/v1/scheduling/overview` 的 `summary` 相同的卡状态计数，另加 `allocated`；调度总览无法构建时为 `null`，表示未知而非没有卡 |
| `cards.allocated` | 部署占用的卡数，即 `awake + asleep`：休眠部署的卡仍为唤醒保留，算作已分配；平台外占用、不健康和离线的卡不算。`allocated / cards` 即分配率 |
| `tasks.batches` | 调用者可见的批处理数（管理员为全部用户，其他用户只算自己的）：`active` 为执行或收尾中，`waiting` 为校验输入中；未启用 Batch API 或计数失败时为 `null` |
| `tasks.benchmarks` | 已准入、等待开始或运行中的评测数，统计全部用户（评测不按用户归属） |
| `tasks.benchmarks_queued` | 排队中、尚未准入的评测数，同样统计全部用户；与 `tasks.benchmarks` 分开计 |

### 需要关注

`GET /api/v1/dashboard/attention` 列出概览「需要关注」的各类对象，返回 `{items,total,unavailable}`。每一项是一类对象：

| 字段 | 含义 |
|---|---|
| `code` | 类别码：`NODE_OFFLINE`（离线节点）、`GPU_UNUSABLE`（分配状态为 `unusable` 的卡，与 `dashboard/summary` 只算自有卡的 `unusable_gpus` 口径不同）、`DEPLOYMENT_FAILED`（状态为 `failed` 的部署）、`CLOUD_ACCOUNT_INVALID`（状态为 `invalid` 的云账号，每个平台类型一项）、`CLUSTER_ENROLLMENT_STALLED`（外部平台页里长时间没有节点接入的行：接入的集群条目处于 `stalled` 的云账号一行，加上独立接入且 `stalled` 的集群各一行）；控制台按码取文案 |
| `count` | 这一类对象的个数，只列出大于 0 的类别 |
| `list`、`filter` | `list` 是对象所在的集合（`nodes`、`gpus`、`deployments`、`providers`、`kube_clusters`、`slurm_clusters`），`filter` 是该集合列表接口的查询参数，每个参数一组值（`{"state":["offline"]}`），请求时用逗号连接；用它请求列表得到的 `total` 就是 `count`，计数和列表筛选在 server 上是同一个谓词。`providers` 的 `state=stalled` 是例外，见下 |
| `objects` | 对象本身 `{id,name,provider_id?}`，只在全部类别合计不超过 5 个时给出，每一项都给；`id` 是集合详情用的标识（节点和集群条目的 UUID、卡的 UUID（没有 UUID 的卡为空，它没有详情）、部署和云账号的 id），`provider_id` 只在从云账号接入的集群条目上出现；`list` 只在对象属于另一个集合时出现（外部平台页里独立接入的集群条目，值为 `kube_clusters` 或 `slurm_clusters`） |

外部平台页按状态筛选时，留下哪些行由 server 的一次筛选决定：`GET /providers?state=<状态>` 留下自身处于该状态的云账号，**以及**它接入的集群条目处于该状态的云账号，并在 `standalone_entries` 里给出处于该状态的独立接入集群条目的 UUID（带 `state` 时总有这个数组，不带时省略）；独立接入的条目以 `GET /kube/clusters?state=`、`GET /slurm/clusters?state=` 筛选得到的也是这些。`CLUSTER_ENROLLMENT_STALLED` 的 `count` 就是这些行数（云账号行加 `standalone_entries`），对象合计不超过 5 个时逐个给出。三个接口的 `state` 都接受这六个值（`valid`、`invalid`、`active`、`pending`、`stalled`、`revoked`，即 `GET /providers/kinds` 的 `states`）：账号状态对集群条目不成立，条目的接入状态对云账号自身不成立。页面用 `standalone_entries` 留下独立接入的行，两个条目列表照常不带筛选读取，展开云账号行、删除确认里「从它接入的集群」都用全部条目，前端不做判断。

`total` 是各项 `count` 之和；`unavailable` 是这次算不出的类别码，这些类别不出现在 `items` 里，也不当作 0。各类都读 server 的快照（节点、GPU 清单、部署列表）或很小的表（云账号、集群条目），不在每次请求时读全部节点或实例。节点读的是共享的节点快照，它在节点事件宣告的变化之后的下一次读时重建；不宣告的写入（例如另一个进程直接写库）最多 10 秒后才反映到 `NODE_OFFLINE` 的计数，这段时间里它可能与 `GET /nodes?state=offline`（每次读都重建）不一致。

### 节点连接诊断

`POST /api/v1/nodes/{uuid}/connection-diagnostics` 由管理员手动触发，接受空请求或 `{}`，拒绝自定义 URL、SSH 参数与其他字段。通过指定节点的既有会话读取运行态；SSH 旁路仅使用该节点已存身份与地址。不执行恢复、不修改地址/token/安装配置，也不重启或重装 Agent；SSH 沿用现有主机密钥策略。

| 字段 | 含义 |
|---|---|
| `node_uuid`、`checked_at`、`connect_mode`、`saved_server_url` | 节点、报告时间、连接方向、安全保存地址；不是运行进程配置回读 |
| `last_seen_at`、`recovery_phase`、`recovery_attempts`、`last_probe_at`、`last_recovery_error`、可选 `last_recovery_code`（最后错误的码，旧记录没有）、可选 `last_reject_reason`/`last_reject_at` | 已有上报、恢复与受控拒绝历史，不是本次执行恢复；未知拒绝原因不回显 |
| `exposure` | `null` 或 `{url,state,observed_at}`，公网连接器最近记录及原时间；不是本次存活检查 |
| `checks` | `agent_control` 表达本次RPC/离线/旧版/失败；另有可选 `ssh`、`configuration`、`node_http`。每项有 `stage`、`outcome`、`vantage`，有证据才有 `target`、`source`、`observed_at`、`http_status` |
| `agent_report?` | 清洗后的已有 `DoctorReport`，仅白名单 `connection.*` primitive Facts；`report` 为空，不透传 Findings、typed evidence 或其他原文 |
| `guidance` | 本地化指引码，区分运行态、SSH快照、HTTP范围、本地CLI和手动同步地址 |

在线且宣告 `node.connection_diagnostics` 能力的 Agent，经独立轻量 RPC 返回接收请求的那条连接的快照，`connection.source=agent_runtime`：实际 Server URL、连接方向、当前 ctrl/data、真实传输阶段状态/耗时/原始时间及可用代理事实。Server 最多等待 15 秒，Agent 自行限制 10 秒；取消HTTP等待不等于远端执行已取消。不新建连接、不运行完整 `node.doctor`；能力检查后换成旧会话也不会误跑硬件自检，旧会话迟到结果丢弃。尝试 RPC 后不再串行执行 SSH。

`agent_control.outcome=runtime_snapshot` 表示本次控制通道往返与安全快照成功，不证明业务传输或推理健康。data `attached` 只是当时连接，`detached` 表示等待重连，不会自动切回 ctrl；`disabled`、`not_negotiated`、`pending`、`unknown` 不可混用，缺字段不补成功。在线RPC不伪造CLI-only日志历史。

SSH 的 `vantage=control_plane` 描述控制面登录节点；HTTP 的 `vantage=node` 是SSH环境访问保存URL的健康接口，可能不同于Agent代理环境。`configuration.source=state_file|legacy_arguments` 仅表示快照来源，不保证覆盖flags/env后的有效配置。`server_dial` 不主动访问控制面URL，此项不适用。

离线、旧版、取消、超时或无效响应仍可返回 HTTP 200 的部分报告，须逐项看 `outcome`。可用SSH为旁路，否则从节点控制台运行 `gpuworks-agent doctor --connectivity --state <实际目录>`。HTTP健康成功不证明WS/认证/SSE成功；地址差异只提示核对，不自动修改地址。

请求体不是合法 JSON、拼接多个值或超过 1 KiB 时为400 `NODE_CONNECTION_DIAGNOSTICS_INPUT`，带了任何字段（如 `url`）时为400 `REQUEST_FIELD_UNKNOWN`（`params.field` 为该字段，不回显其值）；读取节点设置失败为500 `NODE_CONNECTION_SETTINGS_UNAVAILABLE`、不回显DB错误；未知节点404。

返回不含 SSH 密码、私钥、节点 token、完整配置、进程参数或环境变量。该 POST 接口没有接入 AI 助手现有的只读 GET 工具，不能仅因出现在接口目录中就认为助手已能执行这次诊断。

### 创建节点的连接参数

`POST /api/v1/nodes` 创建待接入节点，返回安装命令与 token。连接方向决定地址字段的要求：

- **`agent_dial`（`connect_mode` 的默认值）**：请求体必须带 `server_url`，即 agent 将拨号的地址；UI 用浏览器当前地址预填。
  缺失时返回 400 `SERVER_URL_REQUIRED`。地址必须为不含账号、查询或片段的绝对 http(s) 地址，否则返回 400 `SERVER_URL_INVALID`。
  接入之后，`server_url` 是平台记录的地址，SSH 带外恢复和重装命令用它，只由管理员修改（[下文](#修改管理节点接入地址)）。在线的 agent 在握手里报告它实际连接的地址（不论来自配置文件、环境变量还是参数；诊断握手 smoke 不算），节点详情在它与记录不同时以 `agent_server_url` 给出，供管理员采用；server 不存它，也不自动采用。
- **`server_dial`**：agent 从不连接 server，因此 `server_url` 可省略，传了也不保存；响应里的 `server_url` 为空。
  `install_command` 返回[离线包](../how-to/connect-nodes.md#离线包)的命令：`sh gpuworks-agent.run --token '…' --connect-mode server_dial --listen '…'`。
- **监听地址**：`server_dial_listen` 缺省为 `0.0.0.0:18800`；必须是有效的 `host:port` / `:port`，端口在 1–65535 之间，否则返回 400 `SERVER_DIAL_LISTEN_INVALID`（`address`）。

**接入限制**：server 上可以注册节点接入守卫（供扩展模块使用，例如站点的节点上限）。守卫拒绝新节点时，`POST /api/v1/nodes`、`POST /api/v1/nodes/install`、`POST /api/v1/providers/{id}/install` 与 `POST /api/v1/providers/{id}/instances` 回 403，`code` 与 `params` 由守卫给出（守卫没有给 code 时为 `NODE_ENROLLMENT_REFUSED`），不创建节点；SSH 安装、云实例安装与租用实例在动手之前就先检查。Kubernetes agent 被拒时 `/api/v1/kube/enroll` 回 403 `KUBE_ENROLL_REFUSED`（`params.reason: enrollment_refused`，`params.refusal_code` 是守卫的 code，守卫的其余参数一并带上），agent 视为最终结果；Slurm agent 被拒时 `/api/v1/slurm/enroll` 回 403 `SLURM_ENROLL_REFUSED`，`params` 相同。接入过的节点重新注册从不被拒。集群条目尚无节点接入时的 `apply` 同样先检查。没有注册守卫时，上述接口的行为不受影响。

### 修改管理节点接入地址

`PUT /api/v1/nodes/{uuid}/server-url`（管理员）修改节点记录的 `server_url`，即 SSH 带外恢复重装 agent 和重装命令所用的地址；节点上 agent 的配置不变。请求体 `{"server_url": "…"}`，要求同创建节点。节点详情的 `server_url_editable` 为 true 时可以修改：agent 连接 server，且接入时记录了地址（Server 发起连接、Kubernetes、Slurm 接入的节点没有）。成功返回 200 与节点详情（不含 token）。

| 情况 | 响应 |
|---|---|
| 节点不存在 | 404 |
| 节点没有可修改的地址 | 409 `SERVER_URL_NOT_APPLICABLE` |
| `server_url` 为空 | 400 `SERVER_URL_REQUIRED` |
| 不是不含账号、查询或片段的绝对 http(s) 地址 | 400 `SERVER_URL_INVALID`（`url`） |

### 修改 Server 发起连接节点的地址

`PUT /api/v1/nodes/{uuid}/server-dial-address`（管理员）修改 server 连接 `server_dial` 节点用的地址，用于节点换了 IP 或端口映射：agent 不连接 server，server 无从得知新地址。请求体 `{"host_address": "…"}`，写法同创建节点：只给主机时加上节点的监听端口（`server_dial_listen`），`主机:端口` 原样使用（端口映射）。成功返回 200 与节点详情（不含 token），其中 `server_dial_address` 是保存后的地址；server 随即忘掉该节点之前的重连失败：节点离线时，下一轮重连（默认间隔 10 秒）就按新地址连接；节点在线时当前连接不变，断开后按新地址重连。CompShare、Vast、RunPod 租用的节点，带外恢复按云厂商当前的端口映射改写这个地址。节点详情的 `server_dial_address_editable` 为 true 时可以修改，即节点是 `server_dial`。

| 情况 | 响应 |
|---|---|
| 节点不存在 | 404 |
| 节点由 agent 主动连接（`agent_dial`） | 409 `SERVER_DIAL_ADDRESS_NOT_APPLICABLE` |
| `host_address` 为空 | 400 `HOST_ADDRESS_REQUIRED` |
| 地址或端口无效 | 400 `HOST_ADDRESS_INVALID`（`address`） |

### SSH 检查与安装

`POST /api/v1/nodes/precheck`、`POST /api/v1/nodes/install` 和 `PUT /api/v1/nodes/{uuid}/ssh` 共用以下 SSH 认证字段：

| 字段/取值 | 含义 |
|---|---|
| `auth_mode: "platform_key"` | 仅尝试 server 的平台密钥，无需提交密码或私钥 |
| `auth_mode: "private_key"` | 仅尝试 `private_key_pem` 中的私钥 |
| `auth_mode: "password"` | 仅尝试 SSH `password` 协议，口令放在 `password` |
| `auth_mode: "keyboard_interactive"` | 仅尝试 SSH `keyboard-interactive` 协议，复用 `password`；支持一次非回显密码应答及有限的无问题信息轮次，不支持多问题、多次口令或 MFA |
| `auth_mode` 省略或为空 | 按已有凭据依次尝试平台密钥、用户私钥、用户密码、云实例密码，最后用请求或已保存的 `password` 尝试键盘交互认证；不可用的凭据跳过 |

显式指定方式时不回退到其他协议。认证方式无交集时，错误会说明已配置的方式并提示核对目标 SSH 配置或选择键盘交互认证；网络及主机密钥错误保持原分类。

安装成功或保存凭据时仍尝试授权平台公钥，成功后清除密码/私钥，授权失败才保留所用凭据。`GET /api/v1/nodes/{uuid}/ssh` 的 `auth_mode` 表示保存的凭据类型，不保存本次选择的协议：保留口令时为 `password`，不回传 `keyboard_interactive`；空凭据为 `platform_key`，私钥为 `private_key`。响应不含明文口令或私钥，`has_password` / `has_private_key` 表示是否保存；后续恢复使用上述自动顺序。

预检查、SSH 安装（`checks`）、云主机安装（`checks`、`precheck_details`、`install_details`）和保存 SSH 凭据（`platform_key`）返回的每一项检查都是同一形状 `{id, status, code?, params?, message?, evidence?}`：`id` 为 lower_snake 的检查标识（如 `ssh_auth`、`install_dir_space`、`server_reachability`）；`status` 只取 `pass`/`warn`/`fail`/`skip`/`na`，`skip` 表示应查但没查成（探测超时、缺少前提），`na` 表示不适用于这台主机，二者都不是通过；`code` 为 UPPER_SNAKE 的结果码，`params` 为其插值参数，客户端按 `apiError.<code>` 渲染，`message` 只是英文 fallback；`evidence` 是远端命令、SSH 或云厂商 API 返回的原文，不作为说明文字。没有 `code` 的 `pass` 只报告所观察到的内容（在 `evidence` 里）。云主机安装的 `checks` 固定为 `precheck`（预检查各项中最严重的状态，`params.checks` 列出需关注项的 id）、`install_agent`，以及 `agent_dial` 或 `server_dial`。

`POST /api/v1/nodes/precheck` 检查主机环境，连通性检查按连接模式和检测结果返回，可能包含：

- `server_reachability`：节点能否访问 server。
- `server_to_agent`：server 能否拨通 `host_address`（缺省为 SSH 主机）。地址带端口时用该端口，否则取 `server_dial_listen` 的端口（默认 `0.0.0.0:18800`）；`server_dial` 模式下不通为 `fail`，而非 `warn`。
- `connectivity`：连通性总结。处理方法见[节点与 server 网络不通](../how-to/connect-nodes.md#节点与-server-网络不通)。

`agent_dial` 能连通 server 时，不显示后两项。

`POST /api/v1/nodes/install` 在 Linux 与 macOS 上均上传 agent 和 `install.sh` 后执行脚本。
`server_url` 与 `server_dial_listen` 的要求、错误码同[创建节点](#创建节点的连接参数)。Linux 的运行方式为：

- 默认注册 `gpuworks-agent.service`。
- `no_systemd: true` 使用 nohup，不改已有服务或其他目录的 agent，也不因主机已经接入而拒绝安装。
  只有安装目录内已有 agent 运行时，返回 409 `NODE_INSTALL_EXISTING_AGENT_SAME_DIR`（`dir`）；确认替换后带 `replace_existing_agent` 重试。
  安装目录的某级上级目录对专用运行用户 `udocker` 关闭、且探测确定该节点会以 root agent + runveil + 专用用户运行时，返回 400 `NODE_INSTALL_DIR_UNTRAVERSABLE`（`dir`、`mode`、`install_dir`、`fix`），不上传 agent；`POST /api/v1/providers/{id}/install` 同样返回。预检查请求可带 `runtime_driver`，使该行判断与安装一致。

macOS 忽略 `no_systemd`。

`install_dir` 省略时用 `/opt/gpuworks`，默认目录不可写时回退到 `/tmp/gpuworks`；显式填写的目录不可写时安装失败，不回退。

### 节点调度与加速卡切换

`PUT /api/v1/nodes/{uuid}/scheduling` 的三个取值影响如下：

- `cordoned`：不再启动新副本，已有副本继续服务。候选池单列为 `cordoned`；手动放置的多机或 PD rank 指定了该节点时等待，原因为 `node_cordoned`；自动放置的在副本要启动时把这些 rank 换到别的节点（`UNIT_PLACED`）。
- `draining`：同时逐个迁走这台节点上的副本；先在其他节点启动替代副本，运行后再排空原副本，每个部署一次一个。多机与 PD 副本同样先起后切（替代节点同计算网络、同 GPU 架构、卡空闲，运行后放置才改写，时间线 `NODE_DRAIN_MOVED`），没有节点可去时留在原处等待。钉在这台节点上的单机部署不迁。
- `schedulable`：恢复调度，等待中的副本立即重试。

节点的 `scheduling_by` 说明当前状态是谁设的：`operator`（经这个接口设的）或 `platform`（平台自动停止调度）；可调度或升级前就停止的节点没有这个字段。
平台只解除自己设的停止调度。`scheduling_by` 为 `platform` 时，`cordon_reason` 给出现在的原因：`runtime_gpu_blocked`（运行时无法运行实例：给不了容器加速卡，或指定的运行时根本没起来，具体原因见节点的 `runtime_gpu_blocked`：`gpu_plugin_missing`、`gpu_runtime_unconfigured`、`runtime_unreachable`、`runtime_setup_failed`）、`card_needs_host_reboot`（有卡要重启主机或断电才能恢复）、`kube_unschedulable`（Kubernetes 已 cordon 该节点，Kubernetes 里 uncordon 后平台随之恢复）或 `slurm_node_unavailable`（Slurm 不会在这台节点上启动作业，见下；Slurm 恢复后平台随之恢复）。
借 Slurm 的卡的节点（[接入 Slurm 集群](../how-to/connect-slurm-nodes.md)）带 `slurm_node`（它在 Slurm 里的名字）。Slurm 不会在节点上启动作业时（占位作业会一直排队），另带 `slurm_unavailable`（`gres_missing`：slurmd 登记的 GPU 比 Slurm 管控节点配置的少，通常是没有 `gres.conf`；`invalid_registration`：登记被拒绝；`down`：down 或无响应；`drained`：drained 或 draining）和 `slurm_reason`（Slurm 自己的 Reason 原文，只用来显示），同时 `cordon_reason` 为 `slurm_node_unavailable`；还带 `slurm_fixes`，即 server 按该状态给出的恢复步骤，按顺序排列，每步是 `{code, commands}`：`code` 为 `gres_conf`（在 Slurm 管控节点的 `gres.conf` 里加一行，命令就是 server 按该节点的卡数拼好的那一行，例如 `NodeName=gpu000 Name=gpu File=/dev/nvidia[0-1]`；只有 NVIDIA 卡且知道卡数时才有）、`reconfigure`、`resume`、`restart_slurmd`、`resume_drained`、`check_slurmd`，客户端按 `code` 显示自己语言的说明，`commands` 原样显示；`gres.conf` 的行也可由集群条目的「检查并应用」在 Slurm 管控节点上补上（见下面 Slurm 一节）。Slurm 恢复运行作业后这些字段随下一次上报消失，平台随之解除自己设的停止调度。

平台停止调度后，经这个接口设为 `schedulable` 立即生效，原因还在时下一次上报会再次停止。
扩展模块还可以把节点保持在停止调度状态（扩展停止调度）：被保持的节点在下一次上报时（或扩展立即应用时）设为 `cordoned`，`scheduling_by` 为扩展的来源名；从不设为 `draining`，已有副本照常服务，实例失败或丢失后在这台节点上原地重建（不多于原来的卡；新增副本与新部署照样等待）。扩展停止调度高于平台、低于管理员：平台原因消失不会解除它；保持期间设为 `schedulable` 回 409，`code` 与 `params` 由扩展给出（没有给 code 时为 `NODE_SCHEDULING_HELD`），设为 `cordoned` 或 `draining` 照常生效。扩展不再保持后，平台原因还在时回到平台停止调度，否则恢复可调度。
整台服务端受限（只读或锁定）时，设为 `cordoned`、`draining` 与把卡设为 `stopped` 照常可用，设为 `schedulable`（节点或卡）返回 403 与限制的码（[ADR 0091](../adr/0091-reducing-writes-under-a-platform-limit.md)）。
节点的 `uncordon` 说明此时设为 `schedulable` 的结果，由 server 判定：`allowed`；`confirm`（平台有停止调度的原因，下一次上报会再次停止）；`refused`（扩展保持中，`cordon_message` 是扩展给出的 `{code, params, message}`）。
扩展保持的卡：扩展模块还可以把单张卡保持在停止调度状态。被保持的卡在节点下一次上报时（或扩展立即应用时）不再接受新部署，卡上 `schedulable` 为假，`scheduling_held_by` 为扩展的来源名，`scheduling_hold` 是扩展给出的 `{code, params, message}`，`scheduling_actions` 只给 `stopped`；节点本身不停止调度，卡上已运行的实例照常服务。它高于管理员的启用、低于管理员的禁用：保持期间 `PUT /api/v1/nodes/{uuid}/gpus/scheduling` 设为 `schedulable` 回 409（`code` 与 `params` 由扩展给出，没有给 code 时为 `CARD_SCHEDULING_HELD`），设为 `stopped` 照常生效；保持结束后卡按管理员的决定或平台判定接受部署。调度器的拒绝原因为 `gpus_held`（参数 `gpus`、`count`、`node`）。

`PATCH /api/v1/nodes/{uuid}/runtime` 设置节点的容器运行时偏好 `{runtime: auto|docker|nerdctl|udocker}`，由 agent 接受后保存。节点的 `runtime_choices` 列出这个节点可以设置的值，按展示顺序：Mac 只有 `auto`，其他节点是全部四种；**Kubernetes 节点没有这个字段**（实例是集群里的 Pod，没有运行时可选），对它设置返回 409 `NODE_RUNTIME_KUBE_NODE`。非法值回 400 `NODE_RUNTIME_INVALID`。

`GET /api/v1/nodes/{uuid}` 带 `container_resource_limits`，说明节点能否执行推理容器的 CPU 与内存上限（ADR 0121），取自 agent 当前的连接，不落库：`status` 为 `supported`（agent 声明了 `launch.resource_limits`）、`unsupported`（`code` 是 agent 报告的原因 `RESOURCE_LIMITS_RUNTIME_UNSUPPORTED` 或 `RESOURCE_LIMITS_CGROUP_UNAVAILABLE`，`params.runtime` 是节点的运行时；agent 太老、没有报告原因时为 `AGENT_UPGRADE_REQUIRED`）或 `unknown`（节点离线）。写了上限的部署不会放到 `unsupported` 的节点上。节点列表不带这个字段。

`GET /api/v1/nodes/{uuid}` 对 NVIDIA 实例 Pod 只靠 `CUDA_VISIBLE_DEVICES` 限定到自己那张卡（软隔离：Pod 能看到节点的全部 GPU 设备）的 Kubernetes 节点带 `gpu_isolation`：`level`（`soft`）、`reason`（`cdi_names_missing`：工具包按 CDI 名解析 `NVIDIA_VISIBLE_DEVICES`，而没有 CDI spec 给卡命名）、`toolkit`（`gpu_operator` 或 `host`，agent 能判断时给出）、`cards`，以及 `fixes`：每项有 `code` 与按顺序原样执行的 `commands`，由 server 按 `toolkit` 选出适用的。它来自 agent 最近一次状态上报，不入库：节点离线、严格隔离或旧 agent 时没有这个字段；节点列表不带它。

`GET /api/v1/nodes/{uuid}` 对内核会让 UCX（NIXL 自带，PD 的 `vllm-nixl-ucx`、`sglang-nvidia-nixl-ucx` 经它传 KV）卡住的节点带 `ucx_netlink_hang`：`kernel`（内核版本，读不到时省略）与 `fixes`——每项有 `code`（`disable_ipv6_now`、`disable_ipv6_persist`）与按顺序原样执行的 `commands`（关闭整机 IPv6，前者到重启前有效，后者写入 `/etc/sysctl.d/90-gpuworks-ucx.conf` 持久化）。它来自 agent 最近一次状态上报（每 15 分钟复查），不入库：节点离线、不受影响或旧 agent 时没有这个字段；节点列表不带它。

`PATCH /api/v1/nodes/{uuid}/accelerator` 供一机多厂商选择管理哪家的卡。agent 接受后原地重启，选择才保存。
返回节点的 `accelerator_preference` 表示选择；`accelerator_vendors` 列出主机各厂商的 `{vendor, cards, model}`。

- 非法值：400 `NODE_ACCELERATOR_INVALID`；主机没有该厂商的卡：400 `NODE_ACCELERATOR_NOT_ON_HOST`。
- 节点有未停止的实例：409 `NODE_ACCELERATOR_HAS_INSTANCES`（`params.count`）；agent 拒绝或离线也返回 409。
- 节点不存在：404。

### 节点标签：写入的与生成的

节点有两种标签，在 DTO 里是两个字段：

- `labels`：运维写的（`PUT /api/v1/nodes/{uuid}/labels`），键值自定。
- `system_labels`：平台从节点自身事实算出来的，只读。不落库，每次读取现算，所以换卡、改网络、
  重命名网络之后立刻反映出来。

生成的键都在保留命名空间 `gpuworks.ai/` 下，写入的标签不得使用该命名空间及其子域
（`rack.gpuworks.ai/...`），这样看键名就知道是平台的事实还是人写的。网络加载用的标签同此规则。
升级到引入这条规则的版本时，迁移 119 删除节点上已有的这类键（不分大小写），按这类键加载的网络
一并删除；部署里引用这类键的标签条件不改，因为删掉条件等于放宽约束——这样的部署在有人修改它之前
不会被调度到任何节点。

| 键 | 值 | 说明 |
|---|---|---|
| `gpuworks.ai/node` | 节点 UUID | `display` 是节点名 |
| `gpuworks.ai/vendor` | 规范厂商 id | 整机一个 |
| `gpuworks.ai/cpu-arch` | `amd64` / `arm64` | |
| `gpuworks.ai/gpu-model` | 规范化后的型号 | 每种型号一条，混卡节点有多条 |
| `gpuworks.ai/gpu-arch` | 厂商内的架构代际（`turing`、`910b`…） | 认不出的卡不出这条 |
| `gpuworks.ai/compute-network` | 网络 ID；管理网承担时为 `management` | 该角色无网络时不出这条 |
| `gpuworks.ai/storage-sync-network` | 同上 | |
| `gpuworks.ai/serving-network` | 同上 | |
| `gpuworks.ai/storage` | 存储 ID | 适用于该节点的每个存储一条；`display` 是存储名 |
| `gpuworks.ai/provider` | 云平台类型（`runpod`、`vast`、`autodl`、`compshare`…） | 仅经云账号租用的节点；手动添加的节点没有 |
| `gpuworks.ai/region` | 云平台自己的地域名 | 同上 |
| `gpuworks.ai/kubernetes-cluster` | 集群 UUID | 仅从 Kubernetes 集群接入的节点；`display` 是集群名，改名不影响匹配 |
| `gpuworks.ai/kubernetes-node` | Kubernetes 里的节点名 | 同上；`display` 同值 |
| `gpuworks.ai/slurm-cluster` | Slurm 集群条目的 UUID | 仅从 Slurm 集群条目接入的节点（手动装了 agent、只是向 Slurm 借卡的节点没有）；`display` 是条目名，改名不影响匹配 |
| `gpuworks.ai/slurm-node` | Slurm 里的节点名 | 同上；`display` 同值 |

同一个键可以有多条（值是集合）。每条是 `{key, value, display, display_code}`：`value` 是用于匹配的
字面值，`display` 是展示文本，`display_code` 只在值是平台词汇（厂商、管理网）时给出，指向客户端
已有的翻译；客户端优先用 `display_code`，取不到时用 `display`。网络和节点的值是 ID 而不是名字，
所以改名只改 `display`，不影响按标签做的匹配。

## Kubernetes（集群接入）

一个 Kubernetes 集群以一个 DaemonSet 接入：管理员创建集群，在集群里 `kubectl apply` 返回的命令，被选中的每个 GPU 节点上的 agent 用集群的接入令牌换取自己的节点 token，之后与普通节点一样。

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/kube/clusters` | 集群列表，可按 `state` 筛选（下述四个值，逗号分隔，其他值回 400 `LIST_FILTER_INVALID`；`valid`、`invalid` 是云账号的状态，对条目都不成立，带它们的列表为空，以便把同一个筛选同时交给账号和条目）：`{items:[{id,uuid,name,namespace,server_url,agent_image,agent_image_source,effective_agent_image,vendors,node_selector,runtime_class,image_pull_secret,containerd_socket,state_dir,api_server,engine_ports,idle_return_seconds,priority,allow_preemption,cluster_uid,stalled,revoked,state,category,resources,node_count,created_at,pool_ids,namespace_shared_with,can_apply,can_remove,operation_blocked?,apply_command?,verify_command?,remove_commands?,source?:{provider_id,provider_name,provider_kind,cluster_id}}], total}`；`apply_command` 含接入令牌，只给管理员的登录会话与 `write` 令牌，**AI 助手读这个接口时一律不含它**；`verify_command` 是 apply 之后逐个节点检查 agent Pod 的命令（`curl -fsSL '<server>/kube/check.sh?token=…' \| bash`），同样含接入令牌，给谁同 `apply_command`，令牌吊销后不再给出；条目没有厂商：`vendors` 是已接入节点按厂商的计数 `[{vendor,nodes}]`（节点最多的在前，`vendor` 为空表示没有上报加速卡的节点），每个 agent 自己识别所在节点的厂商；`remove_commands`（只给管理员，吊销过的条目也有）是把条目的 agent 从集群里移走的 kubectl 命令，按顺序执行：删 DaemonSet（`kubectl -n <命名空间> delete daemonset gpuworks-agent --ignore-not-found --wait`）、删 ClusterRoleBinding `gpuworks-agent-<命名空间>`、删 ClusterRole `gpuworks-agent-<命名空间>`、删 PriorityClass `gpuworks-inference-<命名空间>`、删命名空间，都带 `--ignore-not-found`，不需要接入令牌；`source` 只在从云账号的集群接入时出现；`namespace_shared_with` 是用同一命名空间、又可能属于同一集群的其他条目名（升序；还没有节点接入的条目算在内，已知属于不同集群的不算），同一集群里后应用的会接管前一个的 agent，控制台据此提示；`pool_ids` 是云条目选用的节点池 ID（升序，手动条目为空数组，云账号删除后仍保留）；`cluster_uid` 在首个节点接入前为空；`idle_return_seconds` 为 -1 表示借到的卡不归还；`agent_image_source` 是条目从哪个仓库拉发布的 agent 镜像（`dockerhub`、`swr`、`quay`），`effective_agent_image` 是 manifest 实际写的镜像（`agent_image` 非空时就是它）；`stalled` 由 server 算：没有节点接入、未吊销且创建超过 `GET /kube/defaults` 的 `stalled_after_seconds`，客户端据此提示排查；`state` 是条目所处的状态，客户端显示和筛选都用它，按顺序判断：`revoked`（令牌已吊销）、`stalled`（同上）、`pending`（还没有节点接入）、`active`（已有节点接入）；`category` 为 `kubernetes`，`resources` 为 `[{type:"kubernetes"}]`，即 `GET /providers/kinds` 的 `categories` 里 Kubernetes 那一项，独立接入的条目在外部平台列表里按它归类；`can_apply`、`can_remove` 说明 server 能否把 manifest 应用到来源集群、从中删除，不能时 `operation_blocked` 给原因：`no_source`（手动建的条目，server 没有进入集群的途径）、`private_api`（云厂商说该集群的 API Server 没有公网地址，只能在集群内网里用 `kubectl apply`；云账号暂时问不到时不判定，操作本身会报告失败）、`revoked`（令牌已吊销，只拒绝应用，仍可删除）。云厂商的集群列表在 server 里缓存 1 分钟，列表轮询不会每次访问云 API | JWT |
| GET | `/api/v1/kube/defaults` | 集群表单要用的字典：`{namespace, state_dir, engine_ports, idle_return_seconds, idle_return_keep(-1，即 idle_return_seconds 里表示不归还的值), agent_image, stalled_after_seconds, agent_image_source, agent_image_sources:[{id, image}], priority, priority_max, allow_preemption, check_codes:{precheck:[], verify:[]}}`；`check_codes` 是两个检查脚本（预检查、apply 之后的检查）会输出的状态码，按客户端解释它们的顺序排列：`OK`、`IMAGE_PULL_FAILED`、`SERVER_UNREACHABLE`（只有预检查）、`PULL_SECRET_MISSING`（只有预检查）、`NO_NODE_SELECTED`、`NOT_SCHEDULED`、`POD_CREATE_FAILED`、`CONTAINER_FAILED`、`STILL_STARTING`、`DAEMONSET_MISSING`（只有 apply 之后的检查）、`APPLY_FAILED`（只有预检查）、`KUBECTL_MISSING`、`KUBECTL_FAILED`；`priority` 是创建请求省略时的优先级（10000），取值 0 到 `priority_max`，`allow_preemption` 默认 false；`agent_image` 是默认仓库（`agent_image_source`，华为云 SWR）在当前运行环境版本的镜像，`agent_image_sources` 列出发布 agent 镜像的全部仓库（默认的在前）及各自的镜像；`namespace`、`state_dir`、`engine_ports`、`idle_return_seconds`、`agent_image` 是创建请求省略对应字段时 server 采用的值，客户端只当提示展示，留空即可；字典里没有厂商（条目没有厂商，RuntimeClass 只影响 NVIDIA 的实例 Pod，其他厂商的设备经 agent 自带的 device plugin 交给实例，不受它影响） | JWT |
| POST | `/api/v1/kube/clusters` | 创建集群：`{name, server_url, namespace?(gpuworks-system), agent_image?(自己的镜像；留空则不写入条目，manifest 渲染时用 `agent_image_source` 仓库里当前运行环境版本的镜像), agent_image_source?(dockerhub\|swr\|quay；省略时新建手动条目为华为云 SWR（持久化为 swr）；已有历史空来源仍按 Docker Hub 解释，云条目按集群地域选：阿里云中国内地地域为 swr，其余 dockerhub；其他值回 400), node_selector?("k=v,k2=v2"), runtime_class?(只影响 NVIDIA 的实例 Pod；空表示各节点自己判断：有 nvidia RuntimeClass 就用，没有用默认运行时), image_pull_secret?(命名空间里 docker-registry Secret 的名称，agent 镜像用它拉取；空表示不用), containerd_socket?(空表示 agent 自己找), state_dir?(/opt/gpuworks), api_server?("https://host:port"，空表示用集群的 kubernetes Service), engine_ports?(40000-42767), idle_return_seconds?(60), priority?(10000，0 到 1000000000：占位与实例 Pod 的 PriorityClass 数值), allow_preemption?(false：PriorityClass 写 preemptionPolicy: Never), provider_id?, provider_cluster_id?, provider_pool_ids?(provider_id 与 provider_cluster_id 同给：从云账号的这个集群接入，见 GET /providers/{id}/clusters；此时 `provider_pool_ids` 必填，是条目要用的该集群的 GPU 节点池，可以多个、任意厂商，`node_selector` 不能再给；手动条目不带这三项，仍用自由格式的 `node_selector`)}`，返回 201；参数不可用回 400 `KUBE_CLUSTER_INVALID`（`field`、`reason`；节点池不存在或没有选也是它；条目没有厂商，节点池可以是任意厂商），重名回 409 `KUBE_CLUSTER_NAME_TAKEN`；同一来源集群已有条目回 409 `KUBE_CLUSTER_SOURCE_TAKEN`（`cluster`，一个集群只有一个条目，要用更多节点池改它的节点池）；创建时 server 向云厂商核对节点池，云厂商报错回 424 | JWT(admin) |
| POST | `/api/v1/kube/precheck` | 接入前的预检查脚本：`{server_url, namespace?, agent_image?, agent_image_source?, node_selector?, image_pull_secret?}`，省略的字段取新建手动条目的默认值（同 `POST /kube/clusters`），返回 `{script, file_name("gpuworks-precheck.sh"), image, server}`：`image` 是每个选中节点要拉的 agent 镜像，`server` 是它们要连的 `host:port`（URL 没写端口时 http 为 80、https 为 443）。脚本用 bash 在能用 kubectl 访问集群的机器上执行：在要接入的节点上起一个临时 DaemonSet `gpuworks-precheck`（节点选择、容忍、拉取凭据、主机网络与 DNS 同正式 agent，不要特权），每个节点输出一行“节点 状态码 详情”（状态码见 `GET /kube/defaults` 的 `check_codes.precheck`），全部通过时退出码为 0，结束时删掉它建的对象。什么都不保存，脚本里没有接入令牌；不支持按节点池选节点的云条目。参数不可用回 400 `KUBE_CLUSTER_INVALID`（`field`：`server_url`、`node_selector`、`image_pull_secret`、`agent_image_source`，其余为 `manifest`） | JWT(admin) |
| PUT | `/api/v1/kube/clusters/{uuid}/pools` | 替换条目的节点池：`{provider_pool_ids}`，规则同创建（至少一个、都属于条目的来源集群，否则 400 `KUBE_CLUSTER_INVALID`；节点池可以是任意厂商）；返回更新后的集群（同 GET 列表的一项，字段仍在顶层）外加 `stopped_instances`（见下，没有时为空数组）。manifest 随即按新节点池渲染，**集群里的 DaemonSet 要重新应用 manifest 才会变**（`POST …/apply` 或 kubectl）；去掉的节点池上的 agent 随之退出，节点离线；离线 15 分钟后，server 请同条目另一个在线 agent 确认节点是否还在、是否还运行条目的 agent Pod，都不是且节点上没有实例时自动删除节点记录（条目里没有别的在线节点时不问，手动删除）。请求体可带 `confirm_drop_instances`（布尔，默认 false）：去掉节点池会让仍有实例运行的节点退出选择时，未确认回 409 `KUBE_SELECTION_DROPS_INSTANCES`（`nodes`：每项 `node_uuid`、`node_name`、`kube_node`、`deployments`；`verified`：false 表示没有在线 agent 可问，列出的是所有还有实例的节点，只是可能受影响），带 `true` 重发才保存；节点池没变不询问。带 `true` 重发时，server 先重新计算退出的节点，请求停止这些节点上还没结束的实例（与保存在同一个事务里，校验与重名检查失败时不停任何实例；状态改为 `removing`，同一部署在其他节点上的副本不动，不等 agent 停完；server 确认节点会退出时还把它们设为停止调度，已停止调度或排空的保持原状；`verified` 为 false 时只停实例、不设停止调度），再保存；`stopped_instances` 列出被请求停止的实例：`instance_uuid`、`deployment`（部署名）、`node_uuid`，没有节点退出时为空数组手动条目或来源云账号已删除回 409 `KUBE_CLUSTER_NO_SOURCE`；更早建的、用自由格式节点选择器的云条目，改节点池后只按节点池选节点（节点选择器被清空） | JWT(admin) |
| PUT | `/api/v1/kube/clusters/{uuid}` | 修改条目：请求体字段都可选，省略表示不改，空字符串表示清空：`name, node_selector, agent_image, agent_image_source, image_pull_secret, runtime_class, containerd_socket, api_server, engine_ports, idle_return_seconds, priority, allow_preemption`，另可带 `confirm_drop_instances`（布尔，默认 false，不是条目的设置）；未知字段回 400，`namespace`、`server_url`、`state_dir` 创建后固定，不能改；云条目按节点池选节点，改动 `node_selector` 回 400 `KUBE_CLUSTER_INVALID`（改节点池用 `PUT …/pools`）。`node_selector` 改了、让仍有实例运行的节点退出选择时，server 请条目里一个在线 agent 读取这些节点判断，未确认回 409 `KUBE_SELECTION_DROPS_INSTANCES`（参数同 `PUT …/pools`），带 `confirm_drop_instances: true` 重发才保存，server 先请求停止退出节点上的实例再保存（语义同 `PUT …/pools`）；选择没变不询问、不停任何实例。校验同创建：回 400 `KUBE_CLUSTER_INVALID`（`field`、`reason`），重名回 409 `KUBE_CLUSTER_NAME_TAKEN`，uuid 不存在回 404。返回 `{cluster, changed, reapply, commands, stopped_instances, warnings}`：`cluster` 同 GET 列表的一项，`changed` 是改动了的字段的 JSON 名（升序），`reapply` 为 true 表示 manifest 变了、集群里仍跑旧的，要再应用一次才生效；`commands`（只给管理员，手动建且未吊销的条目）是一行 kubectl 命令：`kubectl delete priorityclass gpuworks-inference-<命名空间> --ignore-not-found && <apply 命令>`（Kubernetes 不能原地改 PriorityClass 的数值与 `preemptionPolicy`，之前的优先级改动也可能还没应用）；manifest 没变时为空；`stopped_instances` 是确认后被请求停止的实例（`instance_uuid`、`deployment`、`node_uuid`），没有时为空数组；`warnings` 是允许保存但需要知道的事（每项 `code`、`params`，没有时为空数组）：改 `engine_ports` 后若运行中实例占用的端口落在新范围之外，带一条 `KUBE_ENGINE_PORTS_OUTSIDE`（`range`：新范围；`instances`：每项 `instance_uuid`、`deployment`、落在范围外的 `ports`），保存照常成功、这些实例保留原端口。云条目用 `POST …/apply` 应用，server 自己先删后建变了的 PriorityClass。`runtime_class`、`engine_ports`、`idle_return_seconds` 不在 manifest 里：保存后 server 立即把它们发给条目的在线 agent（离线的重连时取到），不用重新应用、不重启 agent，所以只改这三项时 `reapply` 为 false、`commands` 为空；新值对之后起的实例 Pod、之后分配的实例端口与之后的归还判断生效，已经在跑的实例不变（含端口落在新范围之外的实例，见 `warnings`） | JWT(admin) |
| GET | `/api/v1/kube/clusters/{uuid}/manifest` | 集群的 manifest（`application/yaml`），含接入令牌 | JWT(admin)；平台令牌须为 `write`（交出接入令牌按不可恢复处理） |
| GET | `/api/v1/kube/clusters/{uuid}/rollout` | 从云账号接入的条目：server 用云账号现取的临时凭据读集群里 agent DaemonSet 与 Pod 的状态，逐个节点判定，返回 `{done, poll_after_seconds?, desired, rows:[{node?, pod?, code, detail?}]}`；`code` 取自 `GET /kube/defaults` 的 `check_codes.verify`，判定规则与 `GET /kube/check.sh` 相同（拉取失败的 `detail` 取自 kubelet 事件）；`node` 与 `pod` 都没有的行说的是整个 DaemonSet（`DAEMONSET_MISSING`、`NO_NODE_SELECTED`、`POD_CREATE_FAILED` 等）；`desired` 是 DaemonSet 要的 Pod 数，还没算出或没有 DaemonSet 时为 null；`done` 为 false 时再等可能改变结果，客户端在 `poll_after_seconds`（10）秒后再问。只读集群，不保存。手动建的条目回 409 `KUBE_CLUSTER_NO_SOURCE`；取不到凭据或集群拒绝回 424 `KUBE_CLUSTER_OPERATION_FAILED`（`step`：`kubeconfig` 或 `api_server`，`reason`） | JWT(admin) |
| POST | `/api/v1/kube/clusters/{uuid}/revoke` | 吊销接入令牌：已接入节点不受影响，新节点不能再接入 | JWT(admin) |
| POST | `/api/v1/kube/clusters/{uuid}/apply` | 把集群的 manifest 应用到它的来源集群：`{dry_run}`（必填，缺省回 400 `KUBE_CLUSTER_INVALID`，不会默认执行）；server 向云账号现取短期 kubeconfig（不保存，ADR 0063），逐个对象 server-side apply，`dry_run` 时只让 API server 检查；PriorityClass 的数值或 `preemptionPolicy` 变了时 Kubernetes 不允许原地更新，server 先删后建，这一项的 `action` 是 `replace`。返回 `{dry_run, results:[{kind,name,namespace?,action(create\|update\|replace\|failed\|not_tried\|dependent),error?}]}`；云账号签不出凭据或集群拒绝时回 424，体内同样带 `results`，另有 `code: KUBE_CLUSTER_OPERATION_FAILED`、`params:{step(kubeconfig\|api_server),reason}`；手动建的条目或云账号已删除回 409 `KUBE_CLUSTER_NO_SOURCE` | JWT(admin) |
| POST | `/api/v1/kube/clusters/{uuid}/remove` | 从来源集群删除 manifest 的对象（先删 DaemonSet，再按相反顺序删其余对象；集群级对象按命名空间命名，同一集群其他条目的不受影响；`action` 另有 `delete\|absent`）；请求、响应与错误同 apply | JWT(admin) |
| DELETE | `/api/v1/kube/clusters/{uuid}` | 删除集群，返回 204；仍有节点时回 409 `KUBE_CLUSTER_HAS_NODES`（`node_count`） | JWT(admin) |
| GET | `/kube/manifest.yaml?token=` | 凭接入令牌取 manifest，供 `kubectl apply -f`；令牌未知或已吊销回 404 | 接入令牌 |
| GET | `/kube/check.sh?token=` | 凭接入令牌取 apply 之后的检查脚本（`text/x-shellscript`），供 `curl … \| bash`：只读条目命名空间里的 `gpuworks-agent` DaemonSet，每个节点输出一行“节点 状态码 详情”（状态码见 `GET /kube/defaults` 的 `check_codes.verify`）；令牌未知或已吊销回 404 | 接入令牌 |
| POST | `/api/v1/kube/enroll` | agent 用 `{token, cluster_uid, node_name}` 换节点 token：返回 `{node_uuid, node_token, idle_return_seconds}`；同一集群的同一节点总是得到同一个节点；令牌首次使用时绑定集群 UID，之后其他集群回 403 `KUBE_ENROLL_REFUSED`（`params.reason: other_cluster`），未知或已吊销回 403（`params.reason: unknown_token`；注册过的 agent 保留自己保存的身份）；一个 Kubernetes 节点同一时间只属于一个条目：同一集群的另一个条目选中同一节点，且那个条目在该节点上的 agent 在线或 15 分钟内见过时，回 403（`params.reason: node_taken`，`params.entry` 是占着节点的条目名），之后节点可以转到另一个条目 | 接入令牌 |

## Slurm（集群接入）

一个 Slurm 集群以一个健康检查接入：管理员创建集群条目，在 Slurm 管控节点上以 root 执行返回的命令（把 `HealthCheckProgram` 写进 slurm.conf），每台 GPU 计算节点上的 slurmd 运行检查脚本，脚本在本机装好 agent，agent 用条目的接入令牌换取自己的节点 token，之后与普通节点一样；以后扩容的节点同样自己接入。

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/slurm/clusters` | 条目列表，可按 `state` 筛选（同 kube，逗号分隔，其他值回 400 `LIST_FILTER_INVALID`，账号状态同样列出空列表）：`{items:[{id,uuid,name,server_url,slurm_cluster_name,run_as,account_user,install_dir,script_dir,sbatch_args,idle_return_seconds,pending_timeout_seconds,revoked,state,stalled,node_count,online_count,slurm_gpu_nodes,list_as_of?,missing_count,missing_nodes,waiting?,shared_storage_hint?,category,resources,source?,can_apply,can_remove,operation_blocked?,delete_with_nodes_allowed,delete_with_nodes_blocker?,created_at,setup_command?,check_command?,remove_command?,uninstall_agents_command?}], total}`；这些命令含接入令牌，只给管理员的登录会话与 `write` 令牌，**AI 助手读这个接口时一律不含它们**，吊销过的条目没有 `setup_command` 和 `check_command`（后者是同一条命令加 `-s -- --check`：只检查、什么都不改）；`state` 与 kube 相同：`revoked`、`stalled`（没有节点接入、未吊销且创建超过 `stalled_after_seconds`）、`pending`、`active`；`slurm_cluster_name` 是 Slurm 自己的 `ClusterName`，首个节点接入时绑定，之前为空；`node_count` 是已登记的节点数，`online_count` 是其中 agent 在线的节点数，`slurm_gpu_nodes` 是已登记的 agent 最近一次上报的 `sinfo` GPU 节点数（还没有上报为 0），但不少于 `node_count`：登记过的节点都有 GPU（只在有 GPU 的节点上装 agent），而上报最长晚一个上报周期，节点刚登记时它可能还没列出来，所以不会出现已接入多于 GPU 节点，`missing_count` 是其中没有在线 agent 的节点数，`shared_storage_hint` 建议把集群的共享文件系统登记为模型存储，`{name,type,path,label_key,label_value}` 是控制台预填添加存储表单的内容（`type` 为 `shared_dir`，按 `gpuworks.ai/slurm-cluster` 标签适用于条目的节点），只给从阿里云 E-HPC 集群创建、未吊销、已有节点接入、且这些节点上还没有任何启用的共享存储（`nfs`、`nfs_cache`、`shared_dir`）的条目，目录是 E-HPC 从集群 NAS 挂到每台节点的 `/opt` 下的 `/opt/gpuworks-models`；`list_as_of`（RFC 3339）只在条目有已登记节点却没有一个 agent 在线、名单又不为空时出现：名单只由 agent 上报，这时它是 agent 离开前的那份，最多新到最后一个 agent 被看到的时间，就是这个值；`missing_nodes` 是其中按名称排序的前 `missing_nodes_limit` 个 `{name,reason,slurm_state,slurm_reason?,node_uuid?}`，`node_uuid` 只给登记过且离线的节点，`DELETE /api/v1/nodes/{uuid}` 删除它时也把它从名单里去掉（下一次上报重新存整份名单，节点还在集群里就回到名单），`reason` 为 `not_enrolled`（该节点从未登记：健康检查还没在它上面跑过，或本机没有 NVIDIA GPU）或 `offline`（登记过但 agent 不在线），`slurm_state`/`slurm_reason` 是 Slurm 对该节点的原话；`waiting` 只在还没有节点接入且未吊销时给出，是 server 对「为什么还没有节点」的判断 `{reason, hosts?}`：`joining`（看到过 setup 执行，且距今不到两个健康检查周期，即 10 分钟：健康检查在一到一个半周期内到各节点，再留半个周期，所以还没有节点联系过 server 是正常的，不是问题；这段时间里条目也不算 `stalled`）、`no_compute_nodes`（云厂商的集群列表说它没有计算节点，实时读取：E-HPC 的 `ListClusters` `Nodes` 三项计数之和为 0）、`server_unreachable`（平台最近一次检查或应用发现有主机访问不到条目的 `server_url`，`hosts` 是这些主机 `{role, name, status, reason}`）、`no_node_called`（看到过 setup 执行——有人取了接入命令的脚本，或平台应用过——已过上述时间，仍没有节点向 server 问过令牌状态或登记）、`not_applied`（没看到过 setup 执行；检查命令 `&check=1` 取脚本不算）；后三项是 server 自己看到的事，只存在内存里、不落库，重启后忘记，所以对创建早于 server 本次启动的条目不下这些结论，没有可说的原因时不给 `waiting`；`category` 为 `slurm`，`resources` 为 `[{type:"slurm"}]`，即 `GET /providers/kinds` 的 `categories` 里 Slurm 那一项；`source` 是条目所属云账号的集群 `{provider_id,provider_name,provider_kind,provider_cluster_id}`；`can_apply` 为 true 表示平台能经云账号在 Slurm 管控节点上执行 setup（有来源、未吊销，账号的驱动能在 Slurm 管控节点上执行命令，集群的调度器是 Slurm），`can_remove` 表示能把 setup 撤出集群（同 `can_apply`，但吊销过的条目也可以）；不能时 `operation_blocked` 给原因：`no_source`（手动建的条目）、`no_provider`（来源账号已删除）、`provider_unsupported`（账号的驱动不能在 Slurm 管控节点上执行命令）、`cluster_unknown`（上次同步里没有该集群的节点，云账号的集群列表里也没有它）、`cluster_listing_pending`（集群列表还在后台读取，没有更早的可用，下次轮询就有）、`cluster_listing_failed`（集群列表读取失败、密钥无权列出或缺了某个地域，不能断定集群不在账号里）、`not_slurm_cluster`（集群用别的调度器）、`revoked`（令牌已吊销，只拒绝应用）；客户端据此显示「检查并应用」、置灰并给出原因，不自己判断；集群的地域和调度器来自上次同步里它的节点，没有节点时来自云厂商的集群列表（server 在后台按账号单独读取，缓存 1 分钟，一个请求最多等 5 秒，等不到用上一次的列表，没有时是 `cluster_listing_pending`；列表轮询不会每次访问云 API，也不会因为云 API 慢而在可用和置灰之间跳；更换账号密钥或删除账号时丢弃）；`delete_with_nodes_allowed` 表示条目的节点都离线、没有实例、也没有部署指定其中的节点（包括已停止的部署），即 `DELETE …?with_offline_nodes=true` 此刻会成功；不能时 `delete_with_nodes_blocker` 是原因，按顺序取第一个：`online`（有 agent 在线）、`instances`（有节点上还有实例）、`deployments`（有部署指定了其中的节点，删除会回 409 `SLURM_CLUSTER_NODES_IN_USE` 并列出这些部署）；只有前两项都不成立的条目才去查部署 | JWT |
| GET | `/api/v1/slurm/defaults` | 表单要用的字典：`{run_as, install_dir, script_dir, idle_return_seconds, idle_return_min_seconds, idle_return_max_seconds, pending_timeout_seconds, pending_timeout_min_seconds, pending_timeout_max_seconds, health_check_interval_seconds, stalled_after_seconds, report_interval_seconds, missing_nodes_limit, quick_tunnel_url}`；`report_interval_seconds` 是 agent 上报与取设置的间隔，即编辑设置后传到各节点最长要等多久；`quick_tunnel_url` 是平台自己此刻的临时公网地址（`gpuworks expose` 的 Cloudflare quick 入口开着且在线时的地址），没有时为空串：条目的 `server_url` 不要填它（连接器重建后会变），表单据此提示，不阻止 | JWT |
| POST | `/api/v1/slurm/clusters` | 创建条目：`{name, server_url, run_as?(root), account_user?, install_dir?(/var/lib/gpuworks), script_dir?(/opt/gpuworks-slurm), sbatch_args?, idle_return_seconds?(60), pending_timeout_seconds?(600), provider_id?, provider_cluster_id?}`，`provider_*` 要同时给（云账号的 HPC 集群，同一集群只能建一个条目，否则 409 `SLURM_CLUSTER_SOURCE_TAKEN`）；参数不可用回 400 `SLURM_CLUSTER_INVALID`（`params.field`、`params.reason`），重名回 409 `SLURM_CLUSTER_NAME_TAKEN`；返回 201 与列表里的一项（含三条命令） | JWT(admin) |
| PUT | `/api/v1/slurm/clusters/{uuid}` | 修改条目：字段都可选，省略表示不改，空字符串表示清空：`name, account_user, sbatch_args, idle_return_seconds, pending_timeout_seconds`；`server_url`、`run_as`、`install_dir`、`script_dir` 已写进节点上的脚本，不能改，带这些字段或未知字段回 400；返回 `{cluster, changed}`，`changed` 是改动字段的 JSON 名（升序）。agent 在下一次上报时取到新设置（最长 `report_interval_seconds`），集群上不用重新执行任何命令 | JWT(admin) |
| GET | `/api/v1/slurm/clusters/{uuid}/setup` | 管理员在集群上执行的命令：`{setup_command?, check_command?, remove_command, uninstall_agents_command, setup_url?, check_script_url?, default_interval_seconds}`，都在 Slurm 管控节点上以 root 执行；吊销后没有 `setup_command`、`check_command`、`setup_url`、`check_script_url`。卸载分两步：先执行 `uninstall_agents_command`，等一个健康检查周期（各节点上的 agent 在下一次检查时自行卸载），再执行 `remove_command`（还原 slurm.conf 并 `scontrol reconfigure`） | JWT(admin)；平台令牌须为 `write`（交出接入令牌按不可恢复处理） |
| GET | `/api/v1/slurm/clusters/{uuid}/script` | 控制台「查看脚本」：Slurm 管控节点会拿到的 setup 脚本全文（`text/x-shellscript`，内含检查脚本），与 `GET /slurm/setup.sh` 的区别只有接入令牌，令牌在这里一律显示为 `REDACTED-ENROLLMENT-TOKEN`；吊销过的条目也能取，未知条目回 404；AI 助手读不了这个接口 | JWT(admin) |
| POST | `/api/v1/slurm/clusters/{uuid}/revoke` | 吊销接入令牌：已接入节点不受影响，新节点不能再接入；`remove_command` 与两个脚本仍然可取，以便卸载；返回列表里的一项 | JWT(admin) |
| DELETE | `/api/v1/slurm/clusters/{uuid}` | 删除条目，返回 204；仍有节点时回 409 `SLURM_CLUSTER_HAS_NODES`（`node_count`；节点页删除这些节点不需要 SSH）。卸载了 agent 的集群用 `?with_offline_nodes=true` 连节点一起删：没有节点在线、也没有节点上有实例时才执行，否则 409 `SLURM_CLUSTER_NODES_ONLINE`（`count`）或 `SLURM_CLUSTER_NODES_HAVE_INSTANCES`（`count`），有部署指定其中的节点（包括已停止的）时 409 `SLURM_CLUSTER_NODES_IN_USE`（`deployments` 列出调用方租户的部署 `{id, name, state, instances}`，`count` 是调用方租户的这些部署数（列表至多 20 项），别的租户的部署只给个数 `other_tenants`，没有时不出现，`deployment_count` 是所有租户里的总数），都是什么都不吊销、不删；只等待被移除的实例行随节点一起清掉；先吊销条目再删节点、最后删条目（吊销后健康检查不能再把刚删的节点登记回来；吊销之后某一步失败，条目保持吊销）；检查之后才有部署指定某个节点或节点上才有实例时，按调用方回 409 `NODE_IN_USE` 或 `NODE_DELETE_HAS_INSTANCES`，那个节点保留，条目保持吊销；`with_offline_nodes` 不是单个布尔值回 400 `SLURM_CLUSTER_INVALID` | JWT(admin) |
| POST | `/api/v1/slurm/clusters/{uuid}/apply` | 由平台在集群的 Slurm 管控节点上执行 setup（阿里云 E-HPC 经云助手；Slurm 管控节点的实例 ID 来自 `ehpc:GetCluster`），仅 `can_apply` 为 true 的条目；请求体 `{"dry_run": bool}`，`dry_run` 必填（缺省、不是布尔值或不是单个 JSON 对象回 400，缺省回 `SLURM_CLUSTER_INVALID`，`params.field` 为 `dry_run`），不会因为漏写而直接应用：`true` 只做检查（见下），`false` 才应用；可重复执行（扩容出的计算节点下一次会补上 `gres.conf` 行）。先给 Slurm 自己列出的节点（`scontrol -o show node`）里配置的 `Gres=` 含 `gpu:N` 而 `gres.conf` 里没有它的 gpu 行的追加 `NodeName=<n> Name=gpu File=/dev/nvidia0`（多卡为 `/dev/nvidia[0-<N-1>]`，N 是它的 `gpu:N`，带类型和插槽后缀的写法也认；节点和卡数不依赖云账号同步到的实例，所以没同步过的新集群、名字不合 `<集群>_<主机>` 的节点照样补），已有它的 gpu 行（含 `NodeName` 表达式覆盖、`NodeName` 在行内任何位置、没有 `NodeName` 的通用 gpu 行）一律不动；再取并执行条目的 setup 脚本（写检查脚本与接入令牌文件、必要时分发到各节点、改 slurm.conf、`scontrol reconfigure`）；最后把仍因缺 GPU 被 drain 的节点 `state=resume`，管理员自己设的 drain 不动。同一 Slurm 管控节点上同时只执行一次：客户端等待超时断开后重试，上一次可能还在 Slurm 管控节点上执行，这时回 424 `SLURM_APPLY_FAILED`（`step: run`，`reason: busy`），等几分钟再重试。等待至多 6.5 分钟，成功返回 `{status, manager_instance, steps:[{id,status}], gres:{added,present,no_gpu_gres}, distribute:{shared,ok,failed}, resumed_nodes, resume_failed_nodes, reach, cluster}`：`status` 为 `ok` 或 `partial`（做完了但有要手工处理的，见各步），`steps` 依次为 `gres`、`check_script`、`distribute`、`slurm_conf`、`reconfigure`、`resume`，询问过主机时最后还有 `reach`，状态 `pass`、`warn`、`skip`；`reach` 是 server 地址（`server_url` 的 `/healthz`）能否被访问的逐主机答案 `{hosts:[{role, name, status, reason?}], nodes_unlisted?, nodes_permission?}`：`role` 为 `controller` 或 `node`，`status` 为 `ok`、`failed` 或 `unknown`（没能询问，不算失败），`reason` 对 `failed` 是 `dns`、`connect`、`timeout`、`tls`、`http`、`no_curl`、`other`，对 `unknown` 是 `not_asked`、`node_not_running`、`assistant_offline`、`command_failed`；Slurm 管控节点由 setup 脚本自己问（也问经 root ssh 够得到的节点，除非平台自己问节点），GPU 计算节点由平台经云助手逐个问（节点清单来自 E-HPC 的 `ListNodes`，只问有卡且在运行的节点，最多 8 个并发、总共 90 秒，与 Slurm 管控节点上的执行同时进行），`nodes_unlisted` 是列不出计算节点的原因（`permission_missing`，此时 `nodes_permission` 是缺的权限，如 `ehpc:ListNodes`；或 `failed`），有主机 `failed` 时 `reach` 步为 `warn`、`status` 为 `partial`；`no_gpu_gres` 是云账号同步列出有卡、而 Slurm 的 `Gres=` 里没有 `gpu` 的节点名（没有追加：补了 slurmd 会拒绝这些节点；没同步到的节点没有这一项）。不能执行时 409 `SLURM_APPLY_NOT_APPLICABLE`（`reason`：`no_source`、`no_provider`、`not_slurm_cluster`、`cluster_unknown`（最近一次同步里没有该集群的节点）、`cluster_listing_pending`、`cluster_listing_failed`（见条目列表）、`provider_unsupported`、`revoked`）；其余失败 424：`SLURM_APPLY_PERMISSION_MISSING`（`permission`，如 `ehpc:GetCluster`、`ecs:RunCommand`）、`SLURM_APPLY_MANAGER_UNKNOWN`、`SLURM_APPLY_FAILED`（`step`：`cluster`、`assistant`、`run`、`gres`、`setup`、`resume`；`reason` 是脚本给的稳定词，如 `busy`、`server_unreachable`、setup 预检的 `not_root`、`slurmctld_unreachable`、`conf_unreadable`；`output` 是 Slurm 管控节点上最后几行输出；`reason` 为 `server_unreachable` 时另有 `url`（Slurm 管控节点访问不到的管理节点接入地址，不含一次性地址的随机码）和 `kind`（`dns`、`connect`、`timeout`、`tls`、`http`、`no_curl`、`other`，取自 curl 的退出码））。**`dry_run: true` 只检查，什么都不改**：不追加 `gres.conf` 行、不写文件、不分发、不改 slurm.conf、不 `scontrol reconfigure`、不 resume 节点，用的是同一份只读逻辑，所以它报告的就是随后 `dry_run: false` 要做的事；失败和拒绝的错误码同应用（Slurm 管控节点打印的不是计划同样回 424 `SLURM_APPLY_FAILED`），成功返回 `{dry_run: true, status, manager_instance, slurm_cluster, gres:{would_add:[{node,files,line}],present,no_gpu_gres}, script:{check_script,token_file,shared,fstype,copy_to,copy_files}, conf:{path,changed,interval,node_state,block,chained_program?,chained_state?,commented:[{line,key,value}],includes,unnamed_program?}, configless, rearm, resume_nodes, warnings, reach, cluster}`：`would_add` 是会追加的 gres 行（`line` 是写进 `gres.conf` 的原文），`shared` 为 false 时 `copy_to` 是会复制到的节点、`copy_files` 是文件，`conf.block` 是会加进 slurm.conf 的块里的三行设置原文，`conf.changed` 为 false 表示 slurm.conf 已经是 setup 会写成的样子，`commented` 是会按原位注释掉的集群原有 `HealthCheck*` 设置（它的程序由检查脚本接着调用，`chained_program`、`chained_state`），`includes`、`unnamed_program` 是 setup 看不到的 `Include` 文件和 slurmctld 在跑而 slurm.conf 没写的程序，`configless` 为 false 时 slurm.conf 要自己复制到各节点，`rearm` 为 true 表示会取消之前武装的 agent 卸载，`resume_nodes` 是会被 resume 的节点；`warnings` 是代码，各自会让 setup 以 `partial` 结束：`conf_include`、`program_not_in_conf`、`not_configless`、`no_gpu_gres`、`server_unreachable`（有主机访问不到 server 地址，`reach` 说是哪些，读取方式同上，只读），`status` 有警告时为 `partial`，否则 `ok`；只读脚本打印的 `GWKS_APPLY`、`GWKS_SLURM` 标记行。云助手的命令里只有一次性 setup 地址（`/slurm/setup.sh?once=<码>`，随机码只存在 server 内存里，十分钟内有效、取一次即作废，apply 结束时没用掉的也作废），接入令牌只出现在 Slurm 管控节点下载到的脚本正文里（由它写进仅 root 可读的令牌文件），所以云账号里保留 30 天的调用记录里没有令牌；卸载的两步（`remove`）同样 | JWT(admin) |
| POST | `/api/v1/slurm/clusters/{uuid}/remove` | 卸载的两步由平台在 Slurm 管控节点上执行，条件同 apply（吊销过的条目也可以）：`{"step":"uninstall_agents"}` 让各节点的检查脚本在下一次运行时卸载 agent，返回 `wait_seconds`（一个健康检查周期）与 `next_step: "remove_check"`；等够之后 `{"step":"remove_check"}` 还原 slurm.conf 并 `scontrol reconfigure`（没有可还原的返回 `status: "noop"`）。返回 `{step, status, manager_instance, wait_seconds, next_step?, cluster}`；`step` 不认识回 400 `SLURM_CLUSTER_INVALID`；失败码同 apply | JWT(admin) |
| GET | `/slurm/setup.sh?token=` | 凭接入令牌取 Slurm 管控节点上执行的 setup 脚本（`text/x-shellscript`；命令行选项 `--remove`、`--uninstall-agents`、`--interval N`、`--check`（只检查，什么都不改，打印同样的 `GWKS_SLURM` 标记，`status=plan` 代替 `status=ok`，再加 `install_mode`、`distribute_plan`、`conf_comment`，最后 `step=done mode=check`；不能和 `--remove`、`--uninstall-agents` 同用）；每步输出一行 `GWKS_SLURM key=value` 标记）；令牌未知回 404，吊销过的令牌仍可取（卸载要用）；平台自己在云集群 Slurm 管控节点上执行时改用 `?once=<码>`（一次性，见 apply），码未知、已用或过期回 404 | 接入令牌 / 一次性码 |
| GET | `/slurm/check.sh?token=` | 凭接入令牌取检查脚本（setup 也会把它写到脚本目录）；脚本里没有令牌，令牌由 setup 写到脚本目录的 `token` 文件（仅 root 可读），检查脚本读它；同上 | 接入令牌 |
| GET | `/slurm/token-status?token=` | 检查脚本在安装 agent 前问的一句话：`{"status":"active"\|"revoked"\|"unknown"}`，只此而已；吊销过的令牌不再装新 agent（已接入的 agent 照常运行） | 接入令牌 |
| POST | `/api/v1/slurm/enroll` | agent 用 `{token, slurm_cluster_name, node_name}` 换节点 token：返回 `{node_uuid, node_token, settings:{sbatch_args,idle_return_seconds,pending_timeout_seconds,account_user}}`；同一条目的同一 Slurm 节点总是得到同一个节点；令牌首次使用时绑定 `slurm_cluster_name`，之后其他 Slurm 集群回 403 `SLURM_ENROLL_REFUSED`（`params.reason: other_cluster`），未知或已吊销回 403（`unknown_token`），同一 Slurm 集群的另一个条目在 15 分钟内持有该节点回 403（`node_taken`，`params.entry` 是持有者），接入守卫拒绝新节点回 403（`enrollment_refused`，`params.refusal_code` 是守卫的码；agent 不退回已存身份，最多每分钟重试一次，有余量后接入；已接入的节点重新接入不经过守卫） | 接入令牌 |
| POST | `/api/v1/slurm/gpu-nodes` | 已登记的 agent 上报本 Slurm 集群的节点（`sinfo -a`，含隐藏分区）：`{digest, state_digest, nodes?:[{name,listed_only?,state,reason?,gpus}]}`，凭节点自己的 token（`Authorization: Bearer`）。`digest` 是成员（节点名、是否 GPU 节点、GPU 数）的摘要，`state_digest` 是 GPU 节点状态与原因的摘要；`listed_only` 的节点没有 `gpu` GRES，只记名字（让「不在名单里」等于「离开了集群」，也不计入 GPU 节点数）。server 记着每个条目最近存下的两个摘要，都相同则只回设置，不读库；不同时（且该条目一分钟内没写过库）回 `need_nodes: true`，agent 再带 `nodes` 上报（空数组表示集群没有节点）；成员变了才整表替换，只有状态或原因变了只改变了的那几行，没变则不写库；返回 `{need_nodes, settings}`；token 不是 Slurm 节点的回 401 | 节点 token |

## Models（模型）

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/models` | 模型列表；支持 `page`/`page_size`、`q`、`source`（`huggingface/modelscope/url/local`）、`operation`、`source_id`；后三项可用逗号分隔，`source_id` 整体匹配、不区分大小写。`sort` 为 `name/source/source_id/published_at/created_at/weight/presence`。分页返回 `presence{ready_nodes,cached_nodes,ready_storages,in_flight,in_flight_percent,failed}` 就位汇总及全量 `summary`；逐位置明细查模型详情；`batch_delete_limit` 是批量删除一次最多删除的模型数，`batch_delete_filter_selectable` 表示当前筛选结果（`total` 条）能否一次批量删除（大于 0 且不超过上限），控制台据此决定是否提供「选择全部筛选结果」。见[列表筛选与就位汇总](#列表筛选与就位汇总) | JWT |
| GET | `/api/v1/models/presence?ids=1,2` | 只读取指定模型的就位摘要，用于下载进度更新。`ids` 必填，逗号分隔的正整数，最多 200 项，重复编号去重；返回以模型编号为键的对象，每项形状同列表的 `presence`。已知但无副本的模型各项为 0；不存在或已删除的编号省略。非法、空或超量参数返回 400，存储读取失败返回 500。普通进度事件只刷新当前页摘要，状态或模型变更继续刷新完整列表 | JWT |
| GET | `/api/v1/models/catalog` | 在线模型目录。通过 `source`（`modelscope` 或 `huggingface`）和 `path` 请求公开模型列表、README 或 ModelScope 默认分支提交。管理节点按来源规则访问，返回源站正文；Hugging Face 续页信息在 `X-Catalog-Link`。 | JWT |
| POST | `/api/v1/models` | 注册公共仓库模型（HF/ModelScope）。来源站点明确回答没有该仓库或该版本时返回 422 `MODEL_REPO_NOT_FOUND` / `MODEL_REVISION_NOT_FOUND`，不登记；请求体带 `force: true` 时仍登记。站点不可达、拒绝访问（401/403）或只有镜像站回答 404 时照常登记（201），原因写在 `metadata_notice`。同一来源、来源 ID（不区分大小写）、版本与子目录已登记过时返回 409 `MODEL_ALREADY_REGISTERED`，`params.id`、`params.name` 是已有模型，不改动它；未指定版本时按站点钉住的提交判断 | JWT |
| POST | `/api/v1/models/preview-url` | 预览 HTTP 模型目录（`url`）；必须为带主机名的 http/https URL，不允许内嵌凭据。非法地址返回 400 `MODEL_SOURCE_URL_INVALID`，合法但不可读取的目录返回 502 `HTTP_DIRECTORY_UNREACHABLE` | JWT |
| POST | `/api/v1/models/register-url` | 注册 HTTP 模型目录（`source_url`，可选 `source_id`、`name`）；地址校验与 preview-url 相同，注册成功返回 201。来源 ID 已登记在另一个地址时：新目录的权重字节数与已登记的相同，视为同一模型换了地址，记录的 `source_url` 改为新地址，各节点已有的文件保留；不同或无法比较则返回 409 `MODEL_SOURCE_ID_TAKEN`，不改已有记录 | JWT |
| POST | `/api/v1/models/local/preview` | 预览节点本地目录是否可注册为模型。传入 `storage_id` 时，以该节点上的存储根目录检查模型。目录位于共享挂载时返回 `MODEL_FILE_SHARED_MOUNT`。 | JWT |
| POST | `/api/v1/models/local` | 注册节点本地模型。`create_only: true` 要求提供 `storage_id` 并重新验证目录归属。同一模型 ID 的架构冲突返回 409 `MODEL_SOURCE_ID_TAKEN`，已有副本返回 409 `MODEL_ALREADY_REGISTERED`。普通登记仍可刷新既有模型元数据。共享挂载返回 `MODEL_FILE_SHARED_MOUNT`，删除待确认时拒绝刷新。 | JWT |
| GET | `/api/v1/models/{id}/logo` | 模型 logo 图片 | JWT |
| GET | `/api/v1/models/{id}` | 模型详情 | JWT |
| PATCH | `/api/v1/models/{id}` | 修改本地 / HTTP 目录模型的来源 ID（`{"source_id"}`，详情的 `source_id_editable` 表示可改）；公共仓库模型 400 `MODEL_SOURCE_ID_FIXED`，与已有模型重名 409 `MODEL_SOURCE_ID_TAKEN`，有进行中的复制、下载或删除 409 `MODEL_TRANSFER_ACTIVE`；已有副本路径不变 | JWT |
| DELETE | `/api/v1/models/{id}` | 删除模型。有部署引用时返回 409 `MODEL_IN_USE`，`params.deployments` 列出各部署 `{id, name, state, instances}`，`count` 是调用方租户的这些部署数（列表至多 20 项）；模型由所有租户共用，这里只点名调用方租户的部署，别的租户引用它的部署只给个数 `other_tenants`（没有时不出现），`deployment_count` 是所有租户里的总数（参数形状见[「仍被使用」的拒绝](api-conventions.md#仍被使用的拒绝)）。`deletable_with_deployments` 表示调用方能否把它们与模型一起删除：它们全部已停止且已没有任何实例记录（还留着停止或失败的实例记录，说明容器清理或资源释放尚未完成），并且全在调用方的租户里，或调用方是平台管理员；此时带 `?delete_stopped_deployments=true` 会把这些部署（含别的租户的）与模型在同一事务里一起删除，仍有运行中的、或调用方不能删别的租户的部署时整体拒绝 | JWT(admin) |
| POST | `/api/v1/models/batch-delete` | 批量删除模型（规则见[批量操作的实现规则](../dev/batch-operations.md)）。请求体给 `ids`（所选或当前页）或 `filter`（当前筛选结果：`{q, source[], operation[], source_id[]}`，含义同 `GET /api/v1/models` 的查询参数）二者之一；`filter` 必须同时带用户确认时看到的数量 `expected_total`，server 重新求值后数量不同返回 409 `BATCH_SELECTION_CHANGED`（`params.expected`、`params.matched`），不删除任何模型。可选 `delete_stopped_deployments`，含义同单条删除。范围为空返回 400 `BATCH_SELECTION_EMPTY`；超过 `batch_delete_limit`（200）返回 400 `BATCH_SELECTION_TOO_LARGE`（`params.limit`、`params.count`）；范围写法不对返回 400 `FIELD_INVALID`。每个模型按单条删除的语义处理，所有模型在同一个事务里删除，但每个模型各用一个 savepoint，一个被拒绝不影响其他模型。返回 200 `{total, deleted, not_found, failed, items[]}`，`items` 按 id 升序，每条 `{id, name?, status, code?, params?, message?, deleted_deployments?, deleted_other_tenants?}`：`status` 为 `deleted`、`not_found`（已不存在，不算失败）或 `failed`；`deleted_deployments` 是一起删除的调用方租户的部署 `{id, name}`，`deleted_other_tenants` 是一起删除的别的租户的部署个数（只有平台管理员能删，没有时不出现）；失败条目的 `code`、`params` 与单条 `DELETE` 对同一原因返回的一致（如 `MODEL_IN_USE` 及其 `deployments`、`other_tenants`、`deletable_with_deployments`；缓存删除未确认等单条以 409 `CONFLICT` 回答的原因，条目上同样是 `CONFLICT`，`message` 为同一段英文）。数据库写失败时整批返回 500，什么都没删除 | JWT(admin) |
| POST | `/api/v1/models/{id}/metadata/refresh` | 重新拉取模型元数据（config/README/logo）。什么都没读到时按来源站点的回答报错：404 `MODEL_REPO_NOT_FOUND` / `MODEL_REVISION_NOT_FOUND`、403 `MODEL_REPO_ACCESS_DENIED`（`params.host`、`params.repo`、`params.status` 为站点与它的 HTTP 状态码）；站点没有给出关于仓库的回答时 502 `MODEL_METADATA_UNREACHABLE` 或 `MODEL_METADATA_FORBIDDEN` | JWT |
| POST | `/api/v1/models/{id}/download` | 发起公共仓库下载：`storage_id` 选存储（省略为默认存储），本地存储再给 `node_uuid` 或 `node_uuids`，共享存储由一台写入节点下载一次；已经有这个模型的节点或共享存储不重新下载，全部已有时回 200 `{"status":"present"}`，否则回 202 `{"status":"downloading"}` | JWT |
| POST | `/api/v1/models/{id}/download/cancel` | 取消指定存储的模型下载（`storage_id`，本地存储另带 `node_uuid`）；空体、纯空白与 `{}` 均选择默认存储，本地存储仍需 `node_uuid`；保留已下载数据以供重试 | JWT |
| POST | `/api/v1/models/{id}/copy` | 在两个位置之间复制模型文件：`source`/`target` 各为 `{storage_id, node_uuid?}`；同一节点能读源写目标时本机复制，否则节点间直传；源与目标为同一位置返回 400，共享存储按存储 ID 判定（忽略节点）；离线或不可写等状态冲突仍返回 409 | JWT |
| POST | `/api/v1/models/{id}/nodes/{uuid}/cache/retry` | 重试失败的 NFS Cache 复制（`preparation.retryable=true`），请求体 `{storage_id}`，接受返回 202。非失败任务、节点未连接、容量不足、旧任务未确认退出或并发变化返回 409 `MODEL_CACHE_RETRY_BLOCKED` | JWT |
| DELETE | `/api/v1/models/{id}/storages/{storage_id}` | 从共享存储删除模型文件（及 NFS 加缓存的各节点缓存），返回 `{"deleted","size_bytes","files_kept"?}`；有活跃部署在读时 409 `MODEL_IN_USE`，`params.deployment_ids` 只列调用方租户的部署，别的租户的计数在 `other_tenants`，没有时不出现；别的 gpuworks 在用时 409 `STORAGE_SHARED_BY_OTHER_CONTROL_PLANES`，`?force=1` 强制。本安装的控制面身份读不出或存不进时不删除、不问节点：与数据库的连接断开回 503（可重试），其他数据库错误回 500。导入来的目录删除前经一个能检查的可写节点重新检查，已不是一个完整模型（如强制导入的上级目录）时只删记录、保留文件，`files_kept` 为 true；目录已不在时只删记录；可写节点都是老 agent 时返回 409 `AGENT_UPGRADE_REQUIRED`，检查失败时返回 409，都什么都不删。原写入节点退役后，可按[存储恢复流程](../how-to/storages.md)核验待确认删除。 | JWT(admin) |
| POST | `/api/v1/models/{id}/register-path` | 将节点已有路径登记为该模型的本地文件 | JWT |
| POST | `/api/v1/models/{id}/nodes/{uuid}/sync` | 从显式选定的源节点做节点间直传同步（`source_node`、可选 `rate_limit_kib_s`；不带源节点时沿用失败记录的源节点重试） | JWT |
| POST | `/api/v1/models/{id}/nodes/{uuid}/sync/probe` | 测试源节点到目标节点的直连握手，不传字节 | JWT |
| POST | `/api/v1/models/{id}/nodes/{uuid}/sync/cancel` | 取消节点间同步 | JWT |
| DELETE | `/api/v1/models/{id}/nodes/{uuid}` | 驱逐节点上的模型文件（本地存储或节点缓存，`?storage_id=` 指定存储）（有活跃部署占用时返回 409 `MODEL_IN_USE`，`params.deployment_ids` 只列调用方租户的部署，别的租户的计数在 `other_tenants`，没有时不出现），返回 `{"logical_bytes","physical_bytes","files_kept"?}`；该路径上进行中的下载先被取消并等其结束，返回后可立即重新下载。登记或导入来的目录删除前重新检查，已不是一个完整模型（如强制登记的上级目录）时只删记录、保留文件，`files_kept` 为 true；目录已不在时只删记录；节点是老 agent 时返回 409 `AGENT_UPGRADE_REQUIRED`，检查失败时返回 409，都什么都不删。删除已有副本须传入 `file_id` 和 `expected_path`。相对路径还须提供 `expected_root`。目录或根变更时返回 409 `MODEL_FILE_CHANGED`。已有待确认操作的错误参数含 `removal_id`。在线只读确认须带原确认参数和 `verify_removal_id`，仅在 Agent 核对原盘标识且模型路径与暂存数据均已不存在时解除登记。普通重试同样核对原盘。旧操作没有盘标识时，只有仍存在且身份相符的暂存目录可重试清理，否则需离线核验原盘。Agent 缺少对应能力时返回 409 `AGENT_UPGRADE_REQUIRED`。 | JWT(admin) |

自动下载、复制及部署获取在同一存储、同一节点上为不同模型保留独立目录。空 `revision` 仍表示来源的默认分支，与显式 `main` 是不同身份；若历史默认目录已被另一模型占用，新副本使用带 `-model-<模型ID>` 后缀的目录，重试保留该目录。节点回报绝对路径后仍检查占用；后缀目录也被占用时拒绝写入，下载、复制和同步接口返回 409 `MODEL_FILE_PATH_OCCUPIED`（`storage_id`、`path`、`model_id`）。既有副本不会自动搬迁，手动登记仍使用调用方指定的目录；该检查不识别不同存储定义或符号链接指向同一物理目录的情况。

### 列表筛选与就位汇总

模型详情的本地节点行与共享存储行可带 `transfer_error_code`，列文件阶段的终态分类为：`MODEL_DOWNLOAD_NETWORK_EXHAUSTED`（瞬时网络或上游错误重试耗尽）、`MODEL_DOWNLOAD_SOURCE_NOT_FOUND`（仓库或版本不存在）、`MODEL_DOWNLOAD_SOURCE_ACCESS_DENIED`（401/403）、`MODEL_DOWNLOAD_SOURCE_THROTTLED`（持续限流）、`MODEL_DOWNLOAD_SOURCE_REJECTED`（其他确定的来源拒绝）。`message` 保留原始平台和地址错误详情，页面同时展示分类与详情。`retry` 在下载正等待向同一地址重试时出现，为 `{attempt, attempts, wait_seconds, throttled, cause, file, listing}`（`file` 是正在重试的仓库内文件路径，最多 256 字节：更长时从前面截掉、保留结尾的文件名并加 `…` 前缀，控制字符、双向控制字符和行、段分隔符替换为 U+FFFD，所以它不一定是原样路径，不能拿去和仓库文件列表做精确匹配；重试的是文件列表时 `listing` 为 `true`、不带 `file`）：下一次是第 `attempt` 次（共 `attempts` 次）、`wait_seconds` 秒后重试；`throttled` 表示来源主动要求等待（429/503），否则 `cause` 是上次失败的最内层原文（最多 160 字节，仅作证据展示）。它来自 agent 的实时进度、只在内存中保留，字节继续到达或换地址即消失，不落库；旧 agent 不发送时省略。旧 agent、未知错误或多个来源失败类型不一致时可省略该字段；省略不代表成功。重新发起下载会清理旧下载错误码、分配新的传输 ID，迟到的旧任务回报不能覆盖新任务。节点间同步停在 `download_required` 的行，`transfer_error_code` 说明这次复制为什么结束：`PEER_TRANSFER_CANCELED`（操作员取消）、`PEER_TRANSFER_INTERRUPTED`（协调它的 server 进程停止，接手时源节点不在）、`PEER_SOURCE_DISCONNECTED`（源节点在发送中与协调它的 server 断开会话，`message` 是会话错误）、`PEER_DIRECT_CONNECT_FAILED`（源节点连不上目标节点且未经中继，`message` 是连接错误）、`PEER_SOURCE_UNAVAILABLE`（所选源节点在选定或开始时、或两次中继忙的尝试之间已离线、已没有完整副本或与目标没有存储同步网络）、`NODE_OFFLINE`（两次中继忙的尝试之间目标节点离线）、`PEER_TARGET_UNCONFIRMED`（源已发完，目标没有在确认等待内上报装好）、`PEER_PUBLIC_DOWNLOAD_UNAVAILABLE`（自动选源的复制失败后，改用公共下载没能准备好，`message` 是原因）、`PEER_TRANSFER_FAILED`（其他失败，`message` 是原文），都可以重试；`PEER_NO_SOURCE`（没有在线节点有这个模型，模型也没有公共来源）要先让有副本的节点上线或给模型设置来源。源或目标节点的存储正在重新挂载、拒绝这次复制时，行保持 `syncing`、`transfer_error_code` 为 `STORAGE_REMOUNTING`，从原源再试一次；紧接着的下一次又被重新挂载拒绝，就停在 `download_required`：源节点拒绝记 `PEER_SOURCE_UNAVAILABLE`，目标节点拒绝记 `PEER_TARGET_STORAGE_UNAVAILABLE`，`message` 是节点的原文。目标节点上报的失败与它的拒绝带目标侧的码，`message` 是节点的原文：`PEER_RECEIVE_INTERRUPTED`（归档没有完整到达：连接断开，或源没有及时连上）、`PEER_TARGET_DISK_FULL`（目标空间不够）、`PEER_COPY_INVALID`（收到的副本解不开或校验不过）、`PEER_TARGET_STORAGE_UNAVAILABLE`（目标存储不可用）、`PEER_TARGET_UNSUPPORTED`（目标运行时不能载入镜像归档）、`PEER_ARCHIVE_TOO_LARGE`、`IMAGE_ARCHIVE_LOAD_FAILED`（镜像归档到了，载入失败）；它们取代 server 的 `PEER_TRANSFER_FAILED` 与 `PEER_TARGET_UNCONFIRMED`。源节点因自己的副本没能发完时带源侧的码，`message` 是源节点的原文：被要求发送时已没有完整副本（模型目录不在或没下完、运行时里没有这个镜像）记 `PEER_SOURCE_UNAVAILABLE`，副本在但读不出（发送前检查或发送中途模型文件缺失、读错误，镜像保存失败）记 `PEER_SOURCE_READ_FAILED`，应检查源节点上的副本或换一个源节点。旧 agent 不带码的失败上报记 `PEER_TRANSFER_FAILED`。

`GET /api/v1/models` 不带分页参数时返回全部模型及逐节点、存储的就位明细。模型是平台的目录，每个租户读到的相同，但文件在哪是机群的事：默认租户之外的调用方读这个列表和 `GET /api/v1/models/{id}` 时没有 `nodes` 与 `storages`，其余字段相同；筛选和排序仍按完整的行计算。
带 `page` 或 `page_size` 时返回 `{items, page, page_size, total, summary}`：

- 每行省略 `readme`、`nodes`、`storages`，改用 `presence{ready_nodes, cached_nodes, ready_storages, in_flight, in_flight_percent, failed}` 汇总就位情况；明细查 `GET /api/v1/models/{id}`。
- `summary{registered, ready_files, sources, weight_gib}` 统计全部模型，不受筛选影响。

查询参数按下面的含义使用：

| 参数 | 用法 |
|---|---|
| `q` | 名称、来源 ID 或修订的子串 |
| `source` | `huggingface`、`modelscope`、`url`、`local`，多个值用逗号分隔 |
| `operation` | 能力类型，多个值用逗号分隔，满足任意一个即可 |
| `source_id` | 来源 ID 整体匹配，不区分大小写；多个值用逗号分隔，可按模板权重源查已注册模型 |
| `sort` | `name`、`source`、`source_id`、`published_at`、`created_at`、`weight`、`presence`；`published_at` 是源站创建时间，缺失时取最近更新；`presence` 按就位节点数排序 |

### 登记节点已有路径

`POST /api/v1/models/{id}/register-path` 请求为
`{"node_uuid":"…","path":"/data/existing-model","storage_id":1}`。
`path` 是节点已有目录的宿主机路径，调用方应提供绝对路径；允许位于所选本地存储根目录之外。
`storage_id` 选择记录归属，不是路径范围限制；省略时优先采用该模型在节点上已有副本的存储，否则取默认本地存储。
该操作只登记已有文件，不复制或搬迁目录。共享存储的库导入使用存储扫描/导入接口。

成功返回 `200 {"status":"registered"}`。节点检查目录（agent 的 `model.inspect_dir`）并返回每条发现，是否登记由管理节点决定：
目录可读、有非空文件且没有未完成下载，元数据识别出恰好一个完整模型入口时才登记；GGUF 等自带元数据的格式不要求 `config.json`。`registered` 表示调用方选定的模型目录已登记，
不保证引擎可以加载该模型。不能用“路径在存储范围外”判断请求无效。

请求加 `"force":true` 用于识别规则或识别代码误判的目录。空目录（`empty_model_directory`）、未完成的下载（`unfinished_download`，确认是残留时删除 `.part` 文件即可）和已知属于另一模型的组件（`model_component`）仍会阻止登记。其余发现可越过，包括未识别出或识别出多个模型、未知组件、缺失的文件和无法读取的文件。
成功响应带 `registration_findings` 列出这些发现（`status` 为 `warn`），server 日志记一条 warn（节点、路径、越过的检查）。越过发现的登记不改写模型已有的元数据；目录本身完整时，带不带 `force` 结果相同。`POST /api/v1/models/local` 与 `POST /api/v1/storages/{id}/import` 的每个导入项接受同样的 `force`，检查与判定相同；导入项的发现在 `imported[].registration_findings`，拒绝原因在 `failed[].error_detail`。

空 `path` 返回 400；目标模型不存在返回 404；目录未通过检查返回 409 `MODEL_DIRECTORY_REJECTED`，`params.findings` 列出全部发现（`check`、`status`、`path`、`detail`，阻止登记的为 `fail`），`params.forceable` 为 true 表示带 `"force":true` 重试会登记（带 `force` 被拒时总是 false），已有登记不被替换。
同名文件已完整、大小等于 `.part.state` 记录的 `.part`/`.part.state` 残留不算未完成下载。agent 不支持 `model.inspect_dir` 时返回 `AGENT_UPGRADE_REQUIRED`，需先升级 agent。真实节点 RPC 不可用等错误也可能返回 409，调用方应结合错误内容处理。

## Images / Storages（镜像目录与存储策略）

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/images` | 镜像系列列表 | JWT |
| GET | `/api/v1/images/versions` | 镜像版本行列表；每行带 `present_nodes`/`total_nodes` 与 `reference_count`，不带逐节点行（节点行见系列详情） | JWT |
| GET | `/api/v1/images/engines` | 镜像表单可选的引擎字典 `[{"name","label"}]`，按展示顺序：全部部署引擎加目录专用的 `vllm-omni` | JWT |
| GET | `/api/v1/images/community/repos` | 社区镜像仓库卡片（内置六类与 `image_community_catalog` 设置合并后的结果，不含 tag） | JWT |
| GET | `/api/v1/images/community/browse` | `?repo=` 列出该仓库上游的全部 tag（任意仓库均可，不做 semver 过滤；内存缓存 1 小时）；仓库名为空或格式错误返回 400，上游报告仓库不存在返回 404 | JWT |
| PATCH | `/api/v1/images/versions/{id}` | 修改镜像版本行：只接受 `enabled` 与 `registry_sources`（系统版本也可加获取地址）；其他键回 400 `REQUEST_FIELD_UNKNOWN`（`params.field` 为该键），请求体不是合法 JSON 时 400 `IMAGE_VERSION_PATCH_INVALID`，镜像目录不承载启动配置（ADR 0031） | JWT(admin) |
| GET | `/api/v1/images/{id}` | 镜像系列详情；各版本的节点行带 `node_name`、`node_state`、`image_digest_id`、`updated_at`，节点间同步来的行另带 `source_node_name`。`state` 只表示节点运行时里有没有该镜像；上一次获取的结局看 `transfer_error_code` 与 `message`：`present` 且 `transfer_error_code=IMAGE_REFETCH_FAILED` 表示强制重新获取失败、节点保留了原有镜像，`message` 是失败原因，保留到下一次获取；`PEER_TRANSFER_CANCELED` 表示节点间传输被操作员取消；`PEER_DIRECT_CONNECT_FAILED` 表示源节点连不上目标节点且未经中继，`message` 是连接错误；`PEER_TRANSFER_INTERRUPTED` 表示协调这次节点间传输的 server 进程停止，接手时源节点不可用，可以重试；`PEER_SOURCE_DISCONNECTED` 表示源节点在发送中与协调它的 server 断开会话，`message` 是会话错误，可以重试；`PEER_SOURCE_UNAVAILABLE` 表示所选源节点在选定或开始时、或两次中继忙的尝试之间已离线、不再有这个镜像或与目标没有存储同步网络；`NODE_OFFLINE` 表示两次中继忙的尝试之间目标节点离线；`PEER_TARGET_BUSY` 表示目标正在另一次传输中接收这个镜像；`PEER_ARCHIVE_TOO_LARGE` 表示镜像归档超过节点间传输的大小上限；`PEER_TARGET_UNCONFIRMED` 表示归档已发完，目标没有在确认等待内上报载入；`PEER_TAKEOVER_FAILED` 表示协调它的 server 进程停止后，源节点在线，但宽限内没能重新开始复制；`PEER_TRANSFER_FAILED` 表示其他失败，`message` 是原文；这些都可以重试。目标节点上报的失败与它的拒绝带目标侧的码，`message` 是节点的原文：`PEER_RECEIVE_INTERRUPTED`（归档没有完整到达：连接断开，或源没有及时连上）、`PEER_TARGET_DISK_FULL`（目标空间不够）、`PEER_COPY_INVALID`（收到的副本解不开或校验不过）、`PEER_TARGET_STORAGE_UNAVAILABLE`（目标存储不可用）、`PEER_TARGET_UNSUPPORTED`（目标运行时不能载入镜像归档）、`PEER_ARCHIVE_TOO_LARGE`、`IMAGE_ARCHIVE_LOAD_FAILED`（镜像归档到了，载入失败）；它们取代 server 的 `PEER_TRANSFER_FAILED` 与 `PEER_TARGET_UNCONFIRMED`。源节点因自己的副本没能发完时带源侧的码，`message` 是源节点的原文：被要求发送时已没有完整副本（模型目录不在或没下完、运行时里没有这个镜像）记 `PEER_SOURCE_UNAVAILABLE`，副本在但读不出（发送前检查或发送中途模型文件缺失、读错误，镜像保存失败）记 `PEER_SOURCE_READ_FAILED`，应检查源节点上的副本或换一个源节点。旧 agent 不带码的失败上报记 `PEER_TRANSFER_FAILED`。`present` 行带上面某个节点间传输码时，表示强制重新获取以这个码失败、节点保留了原有镜像 | JWT |
| PATCH | `/api/v1/images/{id}` | 修改镜像系列：`enabled`；社区/自定义系列另可改 `common_args`/`common_env`（系统系列 400 `OFFICIAL_IMAGE_SERIES_MANAGED`） | JWT(admin) |
| DELETE | `/api/v1/images/{id}` | 删除社区/自定义镜像版本；系统镜像 400 `OFFICIAL_IMAGE_DELETE_FORBIDDEN`，仍被部署、未结束的实例或模型引用时 409 `IMAGE_IN_USE`（`deployment_count`、`instance_count`、`model_count`，与系统镜像删除/弃用同一引用口径） | JWT(admin) |
| DELETE | `/api/v1/image-series/{id}` | 删除社区/自定义镜像系列；任一版本仍被引用时 409 `IMAGE_IN_USE`（参数同上，为各版本之和） | JWT(admin) |
| POST | `/api/v1/images/import` | 两种请求体：带 `schema_version` 的系统目录 manifest（schema 2/3，其他值 400），或社区/自定义添加用的 `{"series":[...]}`（不能写 `source=official`）。自定义添加的 JSON 按[请求体](api-conventions.md#请求体)规则读，未知键、类型错误、重复键回 `REQUEST_FIELD_*`；旧版导出文件里的旧键照收不用：系列的 `vendors`，每个版本的 `vendors`、`supported_gpus`、`unsupported_gpus` 与已移出目录的启动默认值（`command_mode`、`model_mount_path`、`entrypoint_display`、`cmd_display`、`env`、`docker_args`、`extra_mounts`，ADR 0031）；响应在 `{items, total}` 之外带 `ignored_keys`，按文件顺序列出收下未用的每个旧键的路径（如 `series[0].versions[1].env`），没有时为 `[]`。这些键保留到 ADR 0031 之前的版本不再支持为止，之后与其他未声明的键一样回 `REQUEST_FIELD_UNKNOWN`。YAML（`Content-Type` 为 YAML，或不是 JSON 的请求体）按同样的规则读：未知键、重复键、类型不对（含该写文本的地方写了列表或映射）回同样的 `REQUEST_FIELD_*` 与路径；YAML 只报出错的行，按值的种类、原文与目标类型仍定不下是同一行里哪一个（flow 写法）时，`params.field` 为 `body`，不带 `expected` | JWT(admin) |
| POST | `/api/v1/images/sync` | 从发布通道更新系统镜像目录；忽略请求体，返回版本计数与系列。当前目录是手工上传的且与渠道目录不同时，须带 `?replace_uploaded=true` 才替换。错误见[目录导入结果](#目录导入结果) | JWT(admin) |
| POST | `/api/v1/images/preview-archive-url` | 下载前解析 `docker save` 归档 URL：`{"url"}` → `url`、`size_bytes`、`repo_tags`、`previewable`，可选的 `metadata_by_tag` 按引用返回引擎、框架、各自版本和宿主架构 | JWT(admin) |
| GET | `/api/v1/images/nodes/{uuid}/runtime-images` | 扫描带标签的节点镜像。可选查询参数 `namespace`；返回镜像引用、不可变标识、大小及来源和部署用的 namespace。 | JWT(admin) |
| POST | `/api/v1/images/nodes/{uuid}/runtime-images/inspect` | 检查所选镜像的配置并回填目录字段。将同一选择和 `node_uuid` 作为 `runtime_image` 随单个自定义版本提交到 `POST /api/v1/images/import`。 | JWT(admin) |
| POST | `/api/v1/images/nodes/{uuid}/preview-archive-path` | 在所选节点预读本地镜像 tar，输入 `{"archive_path":"/absolute/file.tar"}`，返回 `repo_tags` 和可选的 `metadata_by_tag`，用于回填所选引用及其配置。`IMAGE_ARCHIVE_PREVIEW_FAILED` 的 `params.reason` 区分文件不存在、权限不足、文件类型错误、归档无效和超时。 | JWT(admin) |
| POST | `/api/v1/images/{id}/nodes/{uuid}/sync` | 触发节点镜像获取：空请求体按[拉取设置](../how-to/configure-pull-settings.md)拉取（与部署启动同一份候选，不能指定仓库）；`source: url` / `url-relay` 从 HTTP 归档导入；管理员可用 `source: local` 和计算节点上的绝对路径 `archive_path` 加载本地文件，显式传 `force: true` 可替换已存在的镜像，同一节点的活动传输继续复用。节点已持有镜像时，普通本地导入返回 202、状态 `present` 且无传输 ID。节点加载启动失败返回 409 `IMAGE_ARCHIVE_LOAD_FAILED` 和分类原因 `params.reason`。路径或来源组合无效返回 400 `IMAGE_ARCHIVE_PATH_INVALID`；或从 `source_node` 节点间直连同步（可选 `rate_limit_kib_s`，不受同步组限制）。`source` 取 `""`、`default`、`url`、`url-relay`、`local` 以外的值回 400 `IMAGE_SOURCE_REMOVED`；来源规则让该节点无处可拉时回 409 `IMAGE_SOURCE_FORBIDDEN`；`"force":true` 时节点上已 `present` 也重新拉取。目标节点的 agent 刚断开、30 秒内有过心跳的，请求最多等 5 秒让它重连再继续，重试同样；等不到，或节点更早就已离线，回 409，`error` 为 `target node is offline`。`source_node` 不等：源节点没有连接时立即回 409（`selected source node is offline…`），可以改选别的源节点 | JWT（本地文件需 admin） |
| POST | `/api/v1/images/{id}/nodes/{uuid}/sync/probe` | 测试 `source_node` 到目标节点的直连握手，不传字节 | JWT |
| POST | `/api/v1/images/{id}/nodes/{uuid}/sync/retry` | 重试节点镜像获取；节点间同步沿用记录的源节点与上次限速。重试本地导入需管理员重新提供 `source: local` 和 `archive_path`，空请求重试上次的本地文件返回 400 `IMAGE_ARCHIVE_PATH_REQUIRED` | JWT（本地文件需 admin） |
| POST | `/api/v1/images/{id}/nodes/{uuid}/cancel` | 取消该节点上进行中的镜像传输 | JWT |
| DELETE | `/api/v1/images/{id}/nodes/{uuid}` | 从节点删除该镜像 | JWT(admin) |
| POST | `/api/v1/images/{id}/nodes/{uuid}/inspect` | 读取节点上镜像的 OCI 配置（`entrypoint`/`cmd`/`env`/`volumes`）与镜像 id；配置只在响应里返回，不写回目录 | JWT(admin) |
| GET | `/api/v1/storages` | 存储列表（类型、路径或导出、节点汇总与问题节点、模型数、在用部署）；本地存储的 `nodes.on_shared_fs` 是目录落在共享文件系统上的节点数，`?all_nodes=1` 时这些节点的状态带 `shared_fs:{type,source?}`（如 `nfs4`、`10.0.0.5:/opt`；mountinfo 没说时 `type` 为 `network`） | JWT |
| GET | `/api/v1/storages/{id}` | 单个存储；`?all_nodes=1` 返回每个节点的状态。节点状态带 `checks`（每项 `id`、`status`、可选 `message`）；检查 `mount_options` 比较节点挂载时用的选项与存储现在的有效选项：`pass` 一致，`warn` 码 `STORAGE_MOUNT_OPTIONS_OUTDATED`（`params`：`mounted`、`wanted`），无法比较时 `skip`，码为 `STORAGE_MOUNT_OPTIONS_UNKNOWN`（不知道节点用的选项）、`STORAGE_MOUNT_OPTIONS_NOT_MOUNTED`（尚未挂好）或 `STORAGE_MOUNT_OPTIONS_NODE_OFFLINE`（节点离线），不由 agent 挂载的（本地、已挂好的共享目录、使用已有挂载）为 `na`；过期不影响节点可用。节点状态还带 `can_remount` 与不能时的 `remount_blocked`（码加参数：`STORAGE_REMOUNT_NOT_NEEDED`、`STORAGE_REMOUNT_NODE_OFFLINE`、`STORAGE_REMOUNT_AGENT_TOO_OLD`，或 `STORAGE_REMOUNT_IN_USE`，`params.instances` 为读取它的运行中实例数），列表接口不带 | JWT |
| POST | `/api/v1/storages` | 添加存储；NFS 类先在一台节点上试挂，写不进去的保存为停用（只读）。校验错误按原因区分，均为 400：`STORAGE_PATH_INVALID`（路径格式不对，`params.path`）、`STORAGE_PATH_DENIED`（位于 `storage_denied_paths` 下，`params.path`）、`STORAGE_PATH_REQUIRED`（缺目录）、`STORAGE_CACHE_LIMIT_NEGATIVE`（缓存上限为负）；修改、试挂与节点覆盖同样适用 | admin |
| PATCH | `/api/v1/storages/{id}` | 修改名称、启用、默认、节点范围、路径、挂载选项、缓存目录与上限、`nfs`↔`nfs_cache` 类型；`nfs_cache` 改为 `nfs` 时节点缓存须先清空，否则 409 `STORAGE_CACHE_NOT_EMPTY`（`params`：`entries`、`nodes`、`transferring`、`node_uuids`）；可带读取时的 `expected_updated_at` 防止覆盖并发修改，版本变化返回409 `STORAGE_CONFIG_CHANGED` | admin |
| DELETE | `/api/v1/storages/{id}` | 移除存储对象（不删文件），并从模型列表移除只存放在此存储上的模型；有部署绑定、或部署所用模型只存放在此存储上时 409 `STORAGE_IN_USE`：`deployments` 列出 `{id, name}`，`instances` 列出仍在读它的文件的实例 `{id, name}`（`id` 是实例 uuid，`name` 是其部署名），另有 `deployment_count`、`instance_count`（参数形状见[「仍被使用」的拒绝](api-conventions.md#仍被使用的拒绝)） | admin |
| POST | `/api/v1/storages/probe` | 在一台节点上试挂一个存储定义，不留下挂载。结果含实际 `node_uuid`、`node_name`、`target`（本次实际检查的 export 或目录 path）及 `checked_at`（控制面收到并解码结果的时间），只说明这台节点这次检查的结果；旧版本响应可缺后两字段 | admin |
| GET | `/api/v1/storages/{id}/control-planes` | 共享存储上还有哪些 gpuworks 在用（心跳），同时刷新本安装的心跳。本安装的控制面身份读不出或存不进时不写心跳、不问节点：与数据库的连接断开回 503（可重试），其他数据库错误回 500；没有在线可写节点等其余失败回 409 | JWT |
| PATCH | `/api/v1/storages/{id}/node-overrides` | 原子修改固定 `node_uuids` 的缓存例外；`cache_path`/`cache_max_bytes` 缺省保持、null继承，限额0表示不限；新例外不扩大节点范围 | admin |
| POST | `/api/v1/storages/{id}/cache/reconcile` | `{node_uuids,mode:"trim"或"clear"}` 提交后台缓存整理，202返回accepted数量；逐节点结果见存储详情cache状态 | admin |
| POST | `/api/v1/storages/{id}/remount` | `{node_uuids}`（1 到 256 个，不重复，否则 400 `FIELD_INVALID`，`params.field` 为 `node_uuids`）：在这些节点上用存储现在的选项重新挂载（[ADR 0116](../adr/0116-storage-remount-on-demand.md)）。逐节点按库里的最新数据重算 `can_remount`，只给可以的节点发 RPC；200 返回 `results`，与请求顺序一致，每项 `node_uuid`、`remounted`，成功时带 `mount_options`，否则带 `error`（码加参数）：节点不存在 `NOT_FOUND`，存储不适用 `STORAGE_REMOUNT_NOT_APPLICABLE`，`remount_blocked` 的各码，或 agent 的拒绝 `STORAGE_REMOUNT_IN_USE`、`STORAGE_REMOUNT_BUSY`、`STORAGE_REMOUNT_PROBE_FAILED`（原挂载未动，`params` 带 `reason`、`detail`）、`STORAGE_REMOUNT_UMOUNT_FAILED`（原挂载仍在，`params.detail`）、`STORAGE_REMOUNT_MOUNT_FAILED`（存储在该节点变为失败，之后由存储检查用新选项重挂，`params` 带 `reason`、`detail`）；存储不存在 404 | admin |
| GET | `/api/v1/storages/{id}/model-files` | 存储里的模型文件：共享存储每个模型一行，本地存储与 `nfs_cache` 的节点缓存每台节点一行（含最近使用时间与绑定的部署） | JWT |
| POST | `/api/v1/storages/{id}/scan` | 扫描共享存储里的模型目录，分页（`cursor`） | admin |
| POST | `/api/v1/storages/{id}/import` | 导入扫描到的目录，只写数据库。**要点**：先 `POST /api/v1/storages/{id}/scan` 取候选，`items[]` 每项用候选的 `rel_path`、`source`、`source_id`、`revision` 原样提交 | admin |
| DELETE | `/api/v1/storages/{id}/cache` | 淘汰 `nfs_cache` 存储所有可淘汰的节点缓存，`?node_uuid=` 限一台；返回 `removed`、`freed_bytes` 与 `failed`（每项 `node_uuid`、`node_name`、`message`）；有失败时 409 `STORAGE_CACHE_CLEAR_FAILED`（`params`：`failed` 节点数、`node` 首个节点名），离线且没有这份缓存的节点不算失败 | admin |
| GET | `/api/v1/storages/{id}/files` | 浏览存储里的文件（[ADR 0053](../adr/0053-storage-files.md)）：`?path=`（相对存储根，空为根）`&cursor=&limit=`（每页至多 500，按名字字节序，`next_cursor` 为空即最后一页）；返回 `{path, node_uuid, writable, items[{name, path, dir, symlink, size, mtime, writable}], next_cursor}`。顶层 `writable` 表示当前目录能否新建子项，条目 `writable` 表示能否改名/删除；符号链接只列出、不跟随。共享存储可省略 `node_uuid`（自动选在线、ready、agent 支持且数据通道已连接的节点，优先可写节点），本地存储必填，否则 400 `STORAGE_FILE_NODE_REQUIRED`。当前本地目录和目录条目可带 `model_action`，含已登记副本的 `file_id` 或用于登记预览的 `register_path`；没有该字段时不提供模型动作。符号链接不会提供登记动作。`nfs_cache` 浏览的是 NFS 本身，不是节点缓存 | admin |
| GET | `/api/v1/storages/{id}/files/download` | 下载文件或目录：`?node_uuid=&path=&format=zip\|tar.gz`。文件原样返回（`Content-Length`、`application/octet-stream`）；目录边打包边传（默认 zip，`application/zip` 或 `application/gzip`，无 `Content-Length`），符号链接跳过并在包内 `SKIPPED_SYMLINKS.txt` 列出；`Content-Disposition: attachment` 带文件名（目录加 `.zip`/`.tar.gz`）。开始传字节之前的错误返回 JSON，之后出错直接断开连接。存储停用时仍可下载 | admin |
| PUT | `/api/v1/storages/{id}/files/upload` | 单请求流式上传：`?node_uuid=&path=&extract=tar\|tar.gz\|zip&overwrite=true\|false`，请求体为文件字节（`application/octet-stream`）。`path` 不解压时是目标文件，解压时是解压到的目标目录。server 不落盘、不缓存，`Content-Length` 作为预期大小（缺省为未知）；agent 先写入 `.gpuworks/incoming/` 暂存，完成（含解压）后原子改名到目标再回结果，返回 `{path, bytes, files}`。所有不需要 agent 的检查都在读请求体之前完成 | admin |
| POST | `/api/v1/storages/{id}/files/mkdir` | `{node_uuid, path}` 新建目录（含缺失的上级），已存在的目录不报错；返回 `{path}` | admin |
| POST | `/api/v1/storages/{id}/files/rename` | `{node_uuid, from, to}` 改名或移动，两端都须在可写区域、目标不得存在；返回 `{path}` | admin |
| DELETE | `/api/v1/storages/{id}/files` | `?node_uuid=&path=` 删除文件或目录：先移进存储的回收目录，后台删除字节；204 | admin |
| GET | `/api/v1/storages/settings` | 控制面显示名与缓存盘保留空间 | JWT |
| PATCH | `/api/v1/storages/settings` | 修改上述设置 | admin |
| GET | `/api/v1/storages/usage` | 各节点模型盘用量统计 | JWT |

### 登记节点已有镜像

管理员先调用 `GET /api/v1/images/nodes/{uuid}/runtime-images`。`list` 为响应，`selectedIndex` 为用户选择的行。读取该行的 `ref`、`identity`，再从列表顶层读取 `runtime`、`namespace` 和 `target_namespace`。Docker 的两个 namespace 均为空字符串。nerdctl 的 `namespace` 是来源，`target_namespace` 是该节点的部署目标。

```js
const row = list.items[selectedIndex];
const selection = {
  ref: row.ref,
  identity: row.identity,
  runtime: list.runtime,
  namespace: list.namespace,
  target_namespace: list.target_namespace
};
const inspectBody = selection;
const importBody = {
  runtime_image: { ...selection, node_uuid: nodeUUID },
  series: [{
    source: "custom", engine: "vllm", framework: "cuda",
    versions: [{ image_ref: row.ref, framework_version: "13.0" }]
  }]
};
```

将 `inspectBody` 提交到同一节点的 `POST .../runtime-images/inspect` 读取元数据。补齐目录字段后，将 `importBody` 提交到 `POST /api/v1/images/import`。`nodeUUID` 与 GET 路径中的节点相同。示例中的引擎、框架和版本应使用该镜像的实际值。需要跨 namespace 复制时，导入请求返回已登记的版本，节点在后台复制。通过节点分布查看传输状态、已复制字节或取消任务。

### 存储配置与缓存状态

- `updated_at` 用作编辑版本；target 的 `override_only: true` 表示纯节点配置例外，不参与范围选择。省略或为 `false` 时保留显式选择语义。
- NFS 缓存节点可带 `cache{used_bytes,reclaimable_bytes,protected_bytes,limit_bytes,state,reason?,message?}`。
  `state` 为 `pending`、`running`、`failed`、`offline`、`blocked`、`satisfied` 或 `unavailable`。
- `cache` 缺省表示统计未知，不能当成 0；新目录未验证时，不用旧目录的磁盘容量代替。

### 存储文件操作的范围与错误

上传、新建目录、改名、删除只允许在 `files/` 与 `.gpuworks/apps/` 之下进行；这两个区域目录本身不能删除或改名。

| HTTP 状态 | 错误码 | 含义 |
|---|---|---|
| 403 | `STORAGE_FILE_REGION_READONLY` | 路径不在可写区域，或试图修改区域目录本身 |
| 400 | `STORAGE_FILE_PATH_INVALID` | 路径含 `..`、反斜杠，或解析后穿出存储根 |
| 404 | `STORAGE_FILE_NOT_FOUND` | 路径不存在 |
| 409 | `STORAGE_FILE_EXISTS` | 目标已存在 |
| 409 | `STORAGE_FILE_AGENT_UNSUPPORTED` | 节点 agent 不支持文件操作，`params.node` 指出节点 |
| 422 | `STORAGE_FILE_EXTRACT_FAILED` | 解压失败 |
| 503 | `STORAGE_FILE_DATA_LANE_UNAVAILABLE` | 上传或下载开始时节点数据通道未连接，什么也没有传，可重试；传输途中通道断开时是 500 与同一个码，部分内容可能已经写入，先查看目标再决定是否重传 |
| 502 | `STORAGE_FILE_OPERATION_FAILED` | 其他节点侧操作失败 |

还可能返回 409 `STORAGE_DISABLED`（写操作）、`STORAGE_NOT_WRITABLE`、`NODE_OFFLINE` 或 `STORAGE_UNAVAILABLE_ON_NODE`。

### 目录导入结果

`POST /images/sync` 与带 `schema_version` 的 `POST /images/import` 导入系统目录，返回
`{catalog_version, created, updated, deleted, deprecated, skipped:[], series:[...]}`。
计数按版本行；`series` 是导入后的系统系列。manifest 未列出的系统版本，无引用时删除，有引用时弃用。
社区/自定义导入返回受影响的系列 `{items:[...], total}`。

失败时不修改目录，按以下错误处理：

- 发布源均不可达：502 `UPDATE_SOURCES_UNAVAILABLE`；有索引但没有与索引一致的目录文件：502 `UPDATE_DOWNLOAD_FAILED`。
- 通道未发布目录：404 `UPDATE_NOT_PUBLISHED`。
- 版本类型没有在线渠道：409 `UPDATE_NO_CHANNEL`，改为上传目录文件。
- 内容非法：400 `IMAGE_MANIFEST_INVALID`；与社区/自定义行同名或同 ref 冲突：400 `IMAGE_IMPORT_CONFLICT`。
- 上传旧版服务的兼容目录时返回 400 `IMAGE_MANIFEST_LEGACY_PROJECTION`。响应中的 `params.path` 为 `image_catalog_v10.path`，请下载签名渠道索引中该字段指向的文件再上传。

`POST /images/sync` 遇到手工上传的目录且渠道目录与它不同、又没带 `replace_uploaded=true` 时返回 409 `IMAGE_CATALOG_UPLOADED`（`params.current`、`params.latest` 是两个目录版本），目录不变。

版本行的 `rolling_tag`、`deprecated`、`deprecated_since` 描述滚动 tag 与弃用状态；
`reference_count` 统计引用该 ref 的部署、未结束实例与模型数。镜像是平台的目录，每个租户读到的相同，但谁在用、哪些节点上有不是：默认租户之外的调用方读到的 `reference_count` 只数自己租户的部署与未结束实例（模型是平台目录，照常计入），系列详情的版本行也不带逐节点的 `nodes`；`present_nodes`、`total_nodes` 照常。
格式与导入规则见[镜像目录与推理镜像家族](image-families.md)。

## Inference Templates（推理目录/模板）

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/inference-templates` | 推理模板列表。在线目录可同时传 `weight_provider`、`weight_repo`、`weight_revision`，仅返回权重来源、仓库 ID 和提交版本均匹配仓库根目录的规格。每行的 `master_state`（`present`/`absent`/`unregistered`）说明对应的已登记模型是否有就位文件，规则见上文「节点与部署：页码、筛选和排序」 | JWT |
| DELETE | `/api/v1/inference-templates?model_id=…` | 按 model_id 删除自定义模板及全部档位。存在部署引用时返回 409 `INFERENCE_TEMPLATE_DEPLOYMENT_REFERENCE`（`deployments` 列出 `{id, name}`，`deployment_count`），其他模板引用时返回 409，都保留全部档位。删除单个档位（`DELETE /api/v1/inference-templates/spec`）被部署钉住时回 409 `INFERENCE_SPEC_DEPLOYMENT_REFERENCE`（`spec` 加同样的 `deployments`、`deployment_count`）。删除单个方案时传入 `keep_template=true`，若只剩最后一个方案则拒绝删除并返回 409 `STATE_CHANGED`。省略此参数时，删除最后一个自定义方案会一并删除其自定义模板。 | JWT(admin) |
| GET | `/api/v1/inference-templates/index` | 模板索引（轻量列表，用于选择器） | JWT |
| GET | `/api/v1/inference-templates/organizations` | 模板涉及的组织/发布方列表 | JWT |
| GET | `/api/v1/inference-templates/chips` | 模板声明支持的静态加速卡目录（含规范 `key`、`display_name`、可选 `aliases`、`arch_id`） | JWT |
| GET | `/api/v1/inference-templates/chips/resolve` | 只读解析自定义关注芯片（`name`、`vendor`、可选 `cc`、`arch_id`）；空查询返回各厂商自定义录入 `vendor_profiles`，否则返回目录/别名命中、跨品牌冲突、环境重复、字段校验码与全平台匹配试算 | JWT |
| GET | `/api/v1/inference-templates/my-chips` | 当前集群实际探测到的加速卡列表，含 `key`、`vendor`、`name`、`display_name`、可选 `cc` 和已报告的 `arch_id`；未报告架构时省略 `arch_id` | JWT |
| GET | `/api/v1/inference-templates/summary` | 模板统计摘要 | JWT |
| GET | `/api/v1/inference-templates/weight-models` | 某个 spec 声明的权重来源对应的已登记模型（`template_id`、`spec_source`、`spec_name` 必填，缺一 400 `TEMPLATE_WEIGHT_MODELS_QUERY_INVALID`，spec 不存在 404）：`models` 为服务任一来源的模型（按 repo id 不区分大小写匹配，完整仓库可服务子目录请求，新的在前，各一次，行格式同分页列表；按 rank 拆分的来源只列 rank 0 的制品，且 revision 已知时须与来源写的一致）；`sources` 按声明顺序列出各来源，`reuse_model_id` 是选择该来源时复用的同 provider 最新模型 | JWT |
| GET | `/api/v1/inference-templates/weight-source-probe` | 部署表单在登记前测试某个 spec 声明的一个权重来源（`template_id`、`spec_source`、`spec_name`、`provider`、`repo_id` 必填，缺一 400 `WEIGHT_SOURCE_PROBE_QUERY_INVALID`；`revision`、`subfolder` 按声明原样带上，spec 没有声明这个来源时 400 `WEIGHT_SOURCE_NOT_DECLARED`，spec 不存在 404）。由管理节点按登记时的规则读取来源，返回 `{proceed, present?, host?, reason?}`：读到仓库时 `proceed: true`、`host` 为应答的地址；否则 `proceed: false`，`reason` 的码与登记的 `metadata_notice` 相同（`MODEL_REPO_NOT_FOUND`、`MODEL_REVISION_NOT_FOUND`、`MODEL_REPO_ACCESS_DENIED`、`MODEL_METADATA_UNREACHABLE`、`MODEL_METADATA_FORBIDDEN`）。选择该来源会复用的已登记模型在节点或共享存储上已有就位文件时不访问站点，直接返回 `proceed: true, present: true` | JWT |
| GET | `/api/v1/inference-templates/channels` | 列出支持的模板渠道和默认渠道，查询无需外网。 | JWT |
| GET | `/api/v1/inference-templates/channels/{channel}` | 查询所选签名目录中本版本支持的模型和档位，返回渠道、版本、包摘要和导入权限。 | JWT |
| GET | `/api/v1/inference-templates/channels/{channel}/spec` | 按列表给出的 `package_digest`、`model_id` 和 `spec_name` 查看在线档位详情，包含模型说明、镜像、权重来源、API、监控和附件。 | JWT |
| POST | `/api/v1/inference-templates/channels/{channel}` | 用同样的三个字段导入指定档位及其依赖，保留渠道和版本。目录更新时返回 409，覆盖同名用户档位需明确传 `overwrite: true`。模型标识已被共享模板库之外的模板使用时返回 409 `ONLINE_TEMPLATE_MODEL_ID_TAKEN`，传 `overwrite` 也不能导入。 | JWT(admin) |
| GET | `/api/v1/inference-templates/export` | 传入 `model_id` 下载当前模型的模板包，包含说明、附件和引用的组件模型信息。可同时指定 `spec_source` 和 `spec_name` 导出单个档位，存在同名档位时必须指定。 | JWT(admin) |
| GET | `/api/v1/inference-templates/export/{digest}` | 按内容摘要导出可执行模板包 | JWT(admin) |
| GET | `/api/v1/inference-templates/model/*` | 按模型路径获取模板详情。`can_delete` 表示当前调用方有权请求删除整个模板。多方案模板中，`can_delete_spec` 为真表示允许删除其中的自定义方案。引用检查在删除时执行。 | JWT |
| GET | `/api/v1/inference-templates/yaml?model_id=…` | 按导入格式返回平铺 YAML。编辑器可传 `spec_source=user` 或 `upstream` 读取指定来源的全部方案，原样保存时保留所有字段。详情预览同时传 `spec_source` 和 `spec_name`，仅返回所选方案。仅在未指定来源或模板归用户时写出 `readme_*` 字段。 | JWT |
| GET | `/api/v1/inference-templates/schema` | 平铺 YAML 编辑器的字典：字段的补全、悬停说明与客户端首轮校验所需的约束（权威校验仍在导入时）；可选 `spec.gpus.arch_id` 必须非空且与已报告架构 ID 精确匹配（忽略大小写，缺失时不匹配） | JWT |
| POST | `/api/v1/inference-templates/clone` | 克隆模板为可编辑的用户档位。传入 `source_model_id`，可同时指定 `spec_source` 和 `spec_name` 克隆单个档位。内置与用户档位同名时必须指定，否则返回 409 | JWT(admin) |
| POST | `/api/v1/inference-templates/evaluate` | 检查平铺 YAML 或目录包，不写入；请求与 `import` 相同，支持 `?overwrite=true`。返回 200 `{valid, errors, warnings}`；检查范围与结果见[导入前检查](#导入前检查) | JWT(admin) |
| POST | `/api/v1/inference-templates/import` | 导入模板/目录包；成功返回 `{models, package_digest}`，有警告时多一个 `warnings`（同 `evaluate`，无警告时不出现该字段） | JWT(admin) |
| POST | `/api/v1/inference-templates/sync` | 「检查更新」：从发布通道取官方推理模板目录包，按 upstream 来源对账（用户档位不动）；请求体忽略。返回 `{models, package_digest, version}`；本 server 读不懂的模型或 spec 被跳过并保持原样，此时多一个 `skipped: [{model_id, spec?, reason}]`（跳过整个模型时不带 `spec`，见[官方目录包里读不懂的内容](inference-catalog-package.md#官方目录包里读不懂的内容)）；目录包 schema 高于本 server 时 409 `UPDATE_CATALOG_INCOMPATIBLE`；目录包整体读不了（损坏、清单不符，或没有一个模型读得懂）时 400 `OFFICIAL_CATALOG_NEEDS_NEWER_SERVER`（`params.error` 带原始报错，界面提示该版本推理模板依赖最新版本服务端）；其余错误见[目录导入结果](#目录导入结果) | JWT(admin) |
| POST | `/api/v1/inference-templates/official` | 上传官方推理模板目录包（请求体为 `.tar.gz` 目录包，上限 32 MiB），与「检查更新」走同一条 upstream 对账，返回与跳过规则相同；不是目录包时 400 `OFFICIAL_CATALOG_PACKAGE_REQUIRED`，目录包整体读不了时 400 `OFFICIAL_CATALOG_NEEDS_NEWER_SERVER` | JWT(admin) |

模板包结构与导入规则见[可执行推理目录包](inference-catalog-package.md)。

`GET /api/v1/inference-templates/index` 默认保留完整索引。带 `compatibility=detected&vendor=<已知厂商>` 时，服务端按在线节点实际报告的卡计算每个 profile 的 `detected_compatible`，并返回参与计算的 `hardware`；可加 `node_uuid` 限定手工选择的节点；它要读这个节点，所以还需要 `nodes.read`，没有的调用方（默认租户之外的调用方都没有）不论节点存不存在都得到 `403 ACTION_NOT_ALLOWED`，`params.action` 为 `nodes.read`。无效 mode/vendor 返回 400，未知节点返回 404；离线节点没有兼容卡。该字段仅表示芯片规则匹配，不保证显存、具体选卡或完整启动可准入，这些仍由部署 evaluate 判断。

传入 `related_to=org/model` 可仅查询当前用户可见的同模型模板。响应的 `model_key` 指向解析出的原模型。各方案按可用数据返回 `weight_sources` 和 `context_length`，优先采用方案声明的上下文上限。有节点读取权限且检测到显卡时，响应还包含 `detected_compatible`。同模型查询不返回 `hardware`。

模板详情的 `detected_support` 提供服务端选择的 `preferred_engine` 与 `warnings`（含 `alternative_available`）。前端只展示这些事实；列表硬件过滤、详情与推荐共用服务端 chipmatch 的 unsupported 否决和特异性规则，不在浏览器重新编译名称正则或推导架构资格。

### 市场签名方案的离线预览

集群允许在线浏览时，`GET /api/v1/auth/me` 返回 `template_market_online: true`。激活离线目录后返回 `template_market_local: true`，允许浏览、预览和导入目录中的精确版本。只有在线来源可解析粘贴的市场链接。两者均未开启时隐藏「模板市场」，仍可查看已导入副本及上传单个签名文件。这些字段仅决定入口可见性。服务端每次读取目录均检查联动策略。浏览需要 `templates.read`，导入需要 `templates.manage`，进入部署配置还要检查 `deployments.create`。

管理员先通过 `GET /api/v1/server/template-repository` 读取 `revision`，再向同一路径提交 `PUT`。内网市场的请求体为 `{"revision":"<revision>","mode":"private","enabled":true,"endpoint":"https://market.internal"}`。服务端通过 HTTPS 获取并固定仓库标识和公钥，验证三份签名流后一起保存，无需传入 `hub_id` 或 `trust`。声明 `flitai` 标识的内网地址在尚未固定 FlitAI 公钥时返回 422。使用 FlitAI 时传入 `mode=flitai` 和 `enabled=true`，省略地址。升级而来的控制面在管理员这样启用前不访问公网市场。版本过时返回 409。完全离线时设置 `mode=offline`、`enabled=false`，省略地址。已安装的目录过期或核验失败时，仍会切换为离线并移除该目录，响应中的 `offline_unavailable` 为 `true`。使用 `multipart/form-data` 上传时，`config` 是同一 JSON 文本，`catalog` 是签名 ZIP。首次离线导入且没有可信公钥时，另在 `config.trust` 传入独立获取的 `trust.json` 文本。详见[配置模板市场仓库](../how-to/deploy-offline.md#配置模板市场仓库)。保存后由数据库决定来源，旧 `online.json` 不再生效。

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/community/plans` | 检索已核验的本地索引，关联当前副本。离线配置返回 403 `COMMUNITY_OFFLINE` | JWT |
| GET | `/api/v1/community/plans/{plan_id}` | 必传 `hub` 和 `release_id`，只读同版签名详情、可选展示资料、本地差异和适配检查。此接口不发票据或下载原件 | JWT |
| GET | `/api/v1/community/copies` | 返回 `items, total`。每个只读副本提供 `copy_id, revision`、原档位名、发布者和当前发布版本。`template_id, local_spec_name` 对应当前版本的本地目录父记录和受管档位 | JWT |
| POST | `/api/v1/community/imports/resolve-link` | 本地解析受信市场的导入链接，仅返回指定版本的定位信息 | JWT |
| POST | `/api/v1/community/imports/preview` | 按精确版本在线预览或上传一份签名文件，核对差异、风险、文件和资源，不安装模板 | JWT(admin) |
| POST | `/api/v1/community/imports` | 确认在线或离线导入、切换版本，按幂等键复用结果 | JWT(admin) |
| POST | `/api/v1/community/copies/{id}/clone` | 复制为可独立编辑的用户模板，保留来源。返回 201 及 `template_id, spec_name` | JWT(admin) |
| DELETE | `/api/v1/community/copies/{id}` | 检查运行引用后移除市场副本，成功返回 204 | JWT(admin) |
| DELETE | `/api/v1/community/stages/{id}` | 取消本人本租户的暂存授权，重复取消返回 204 | JWT(admin) |

克隆和删除都需要 `Idempotency-Key` 和强版本标记 `If-Match: "1"`，其中 1 换成列表返回的 `revision`。同一账号重试同一操作时复用原结果。版本过期返回 412，同键不同请求或存在运行引用返回 409。版本的 `docker_args` 含有普通导入会拒绝的参数时，克隆返回 400 和该参数的错误码，见[docker 参数里不允许的项](deployment-launch-sources.md#docker-参数里不允许的项)。删除检查所有版本及派生模板，保留快照、私有来源和共享权重。冲突信息只列出调用方有权读取的部署 ID。

通用导入、覆盖与评估检测到市场信封时先验签。有效原件返回 409 `COMMUNITY_PREVIEW_REQUIRED`，请改用市场预览和确认。错签或撤回不能转为普通导入。无信封 YAML 仍按用户模板处理。原件下载使用 `GET /api/v1/inference-templates/export`，指定 `model_id`、`spec_source=community`、`spec_name=<local_spec_name>`。按摘要和整模型导出都不能重封装受管档位。命令行使用 `gpuworks community export --server URL --copy-id ID --token-file PATH --out PATH`。客户端按实收 SHA-256 校验，目标文件必须尚不存在。

评估已导入的市场方案时，先用 `GET /api/v1/inference-templates/weight-models` 查询本地权重。将副本的 `template_id`、`community` 和 `local_spec_name` 分别传给 `template_id`、`spec_source` 和 `spec_name`。再向 `POST /api/v1/evaluate` 提交完整部署配置，使用同一个目录父记录 `template_id`、`template_spec_source=community`、`template_spec_name=<local_spec_name>` 和选中的本地权重 `model_id`。选择可见副本时只能部署当前版。私有派生模板使用自己的父记录、`user` 来源和精确档位名，限所属租户的创建账号访问，保留原始发布版本。

服务端从本地原件复核签名和已知撤回，按最终启动参数、选中节点的 GPU、镜像与可读权重重新计算。评估成功时，受管档位的响应附带 `community_check`，包含 `token`、`hub`、`plan_id`、`release_id`、`source`、`effective_config_sha`、`risks`。票据最长有效五分钟，重启后失效。操作者、租户、版本、参数、实际资源或风险变化后请重新评估。普通模板不返回该字段。`risks` 按本次请求实际启动的内容判断，凡是不能确定无害的设置都列为高危项，规则见[模板与受管部署的风险规则](#模板与受管部署的风险规则)。

明确确认启动后，向 `POST /api/v1/deployments` 提交评估时的部署配置。请求须各带一个 `X-Community-Check`、`X-Accepted-Risks` 和 `Idempotency-Key`。高危 ID 取自本次评估，去重排序后用逗号连接。无高危项时显式传空风险头。幂等键为 1–128 个可见 ASCII 字符，不能含逗号。服务端重新核对实际资源和信任状态，在同一事务内创建部署，保存原版本、启动参数、附件引用和票据消费记录。201 表示创建成功。请通过 `GET /api/v1/deployments/{id}` 检查实例状态后再验证推理。

同一租户和账号在 24 小时内以原键重试同一档位的相同请求，可取回原部署 ID，服务重启后仍有效。原键改请求返回 409 `IDEMPOTENCY_CONFLICT`。换键重用票据返回 409 `PREVIEW_CONSUMED`。未提交成功且评估已过期时需要重新评估。

编辑受管部署时，部署始终使用创建时的原版本，副本之后升级、移除，或私有副本被所有者改写，都不影响编辑，租户内能编辑部署的账号都可以操作。带 `deployment_id` 的 `POST /api/v1/evaluate` 按该版本预览，不返回 `community_check`，也不要求节点已准备好镜像和权重。预览与 `PUT /api/v1/deployments/{id}`（含 `dry_run=1`）执行相同的检查。镜像、启动参数或容器覆盖有变化时，重新核验原版本的签名、撤回和信任有效期。若变化带来创建时未确认的高危项，返回 `DEPLOYMENT_EDIT_RISK_UNCONFIRMED`，`params.fields` 列出涉及的字段，请重新部署该模板并确认风险。启动参数和容器参数按单个高危选项及其取值比较，在已确认的高危选项旁增删普通参数可以直接保存。挂载按行比较，把已确认的可写挂载改为只读可以直接保存。完整启动命令（`manual_command`）按整段比较。启动配置不变的编辑不受影响，例如改名或调整副本数。刷新受管部署的镜像来源时，同样重新核验原版本，新来源带来未确认的高危项时返回相同的错误码。

受管部署不能克隆，也不能「克隆并修改」，因为副本是一次新的部署，需要重新核验版本并确认风险。部署详情、列表和 draft 的 `clone_eligible` 给出判断，`POST /api/v1/deployments/{id}/clone` 返回 409 `DEPLOYMENT_CLONE_MANAGED`。请从模板重新部署。

从受管部署另存时，先调用 `POST /api/v1/deployments/{id}/catalog-template`。当 `managed=true` 且 `saveable=true` 时，将原始附件包的解码字节或 YAML 原文提交至 `POST /api/v1/inference-templates/import?from_deployment={id}`，用 `X-Template-Save-Token` 携带 `save_token`。凭证有效五分钟，绑定操作者、租户、运行配置、来源和文件。参数变化后需重新预览。响应中的 `model_id` 指向新的私有模板。部署使用其他账号的私有模板时，仍返回 YAML 预览，`managed=true`、`saveable=false`，不签发凭证。源模板已删除时返回 409 `TEMPLATE_EXPORT_UNAVAILABLE`，`params.reason=template_missing`。

采用离线文件预置时，管理员在数据目录的 `marketplace/` 下预置 `trust.json`，其中 `hub_id` 为预设别名，`root` 和可选的 `official` 各含独立的 `key_id` 与无填充 Base64url 编码的 Ed25519 `public_key`。同目录放根签名的 `keys.json` 和可选的 `revocations.json`。单机重启时校验并接受更新，删除文件不会清空已知撤回。高可用成员启动时只读已复制的签名流，本地输入与库内记录不一致时停用预览。缺少受信材料时不能核验签名。完全离线且未安装目录时，JSON 版本引用返回 403。

单机也可在首次保存仓库设置前通过文件启用，方法是在 `marketplace/online.json` 写入 `{"enabled":true,"hub_id":"flitai","endpoint":"https://hub.example.org"}` 后重启。请用 `trust.json` 中的别名和对应的可信 HTTPS 源替换示例。服务启动后按出站策略同步密钥、撤回清单和签名索引，验签后保存在本地。正常情况下每轮结束后等 55 至 65 秒再检查，连续失败时逐步延长至最多 15 分钟。若 Hub 支持合并核对，三条签名流均未变化时只需一次请求。版本变化时立即保存，内容不变时仅定期保存核验时间。重启后首次成功核验前，页面显示上次写入数据库的时间。浏览最多复用五分钟的成功结果，签名材料到期时提前失效。后台同步不下载原件，不更新已导入副本。如需在新副本保存后发送匿名回执，在同一文件显式设置 `"import_receipts":true`，默认关闭。

首次保存设置前，公开市场与 Hub 不同源时，可在 `marketplace/online.json` 增加 `"market_origin":"https://market.example.org"` 并重启。该值仅用于比对粘贴链接，配置后取代默认的 `endpoint` 源。填写单个 HTTPS 源，不附加用户信息、路径、查询或片段。主机名忽略大小写，省略端口等价于 443。后续核验只访问已配置的 Hub。

开启联动后，`POST /api/v1/community/imports/resolve-link` 要求 `templates.read`。请求无查询参数，`application/json` 正文只接受 `{"link":"https://market.example.org/import/P2/R20"}`。两个标识均以 ASCII 字母或数字开头，最多 128 个字符，另可用 `._+-`。路径中的 `+` 保留原义，转成查询参数时编码为 `%2B`。附加字段、用户信息、转义、查询或片段返回 400 `COMMUNITY_LINK_INVALID`，未受信的市场源返回 422 `COMMUNITY_UNTRUSTED`，没有可用目录时返回 403 `COMMUNITY_OFFLINE`。解析只返回 `{"hub":"flitai","plan_id":"P2","release_id":"R20"}` 供后续查询，不联网、不读写目录、不签发预览票据。

查看指定版本时，`GET /api/v1/community/plans/{plan_id}?hub=flitai&release_id=…` 返回核验来源 `resolution_source`。有效目录精确命中时，`catalog` 响应提供目录修订号 `index_revision` 和目录核验时间。目录尚未建立、正常到期或缺少该版时，集群独立复核密钥、完整撤回清单和实时签名详情，无需等待索引同步。`release` 响应中的 `last_verified_at` 为本次单版核验时间，省略目录修订号、标题、引擎、量化、显卡选择条件和推荐标记。缺少依据的适配项显示待核验。

同一 Hub、方案和发布版本的并发读取共用公开资料，权限与本地差异按请求核对。每个 Hub 的单版读取每分钟最多发起 60 次，每个账号在同一 Hub 最多 12 次，超过限制返回 429 `TOO_MANY_REQUESTS`。暂时无法核验返回 500 `COMMUNITY_UNAVAILABLE`。冲突或撤回会阻止继续，集群不会改选其他版本。详情和预览分别合并并发读取。确认按方案串行核验，取件前后的检查均使用新的请求。各阶段共享单版读取限额。

在线或离线目录预览使用 `POST /api/v1/community/imports/preview` 和 `Content-Type: application/json`。请求仅含 `{"hub":"flitai","plan_id":"P2","release_id":"R20"}`，请使用指定版本的精确值。没有可用目录时返回 403，换版返回 409，下架或撤回返回 410，未知别名、过期或不可信材料返回 422。成功响应头 `X-Community-Resolution` 标明本次核验路径。`catalog` 核验三条签名流、详情和本地副本。`release` 在目录缺版时独立复验密钥、撤回清单、指定版本签名详情和本地副本，无需索引。缺少可信依据时，硬件和放置条件显示待核验。按版票据可用 `intent=import_only` 确认，保存后立即可通过 `GET /api/v1/community/copies` 查看。只读详情不发票据。预览不申请取件凭证、下载原件或写入副本。在线票据无法用于离线确认。

首页传 `limit`（1–100），可选 `hub, model_key, q, source, engine, gpu, compatible_only` 在集群内筛选。`model_key` 在分页前精确匹配模型 ID。`q` 按空白分词，忽略大小写，支持跨模型、方案、发布者、引擎和量化等字段组合查询，所有词都须命中。已识别的显卡型号和别名按方案的适配和排除规则筛选。例如 `qwen 5090` 查找支持 GeForce RTX 5090 的 Qwen 方案。搜索词与 `gpu` 筛选都不改变集群上报的显卡和 `gpu_match`。续页保持条件与页大小不变，把 `next_cursor` 作为 `cursor`，连同 `index_revision` 传回，直至 `next_cursor` 为 null。遇 409 `COMMUNITY_CATALOG_CHANGED` 时从首页重查。只传旧参数 `hub, q` 保留非分页响应。查看 `last_verified_at`、`expired` 和可选 `sync_failed` 判断时效，过期数据仅供浏览。

分页响应的 `page` 从 1 开始。请求上一页或末页时，将 `previous_cursor` 或 `last_cursor` 作为 `cursor` 传入，并携带相同的 `index_revision`。返回首页或更改每页条数时，省略 `cursor` 和 `index_revision`。

分页响应的 `engines` 列出当前目录中未撤销方案使用的全部引擎，不受筛选和分页影响。`gpu` 可指定目标显卡。若硬件目录未收录该型号，按名称精确匹配当前用户可见、可调度的显卡。`compatible_only=true` 仅保留与可见、可调度显卡型号匹配的方案。选中版本才检查卡数、显存、镜像、权重、资源分布和部署权限。信息或资源读取权限不足的项目显示待核验。未经签名的发布者声明仅供查看。

`templates.manage` 调用方用 `multipart/form-data` 的唯一 `file` 部分提交原始 YAML 或 `.gpuworks-catalog.tar.gz`，上限 16,000,000 字节。结构错误返回 400，超限返回 413，内容或签名无效返回 422，已知撤回返回 410，发布标识冲突返回 409。成功返回 200 和 `Cache-Control: no-store`。

`hub, plan_id, release_id, publisher_id, source, model_key, spec_name, version` 标识方案，`file_sha, manifest_sha, format, files, image, weights` 描述收到的文件及依赖。`last_verified_at` 是本地撤回清单的核验时间，未知为 null，`revocations_stale` 表示无法确认最新撤回状态。首次预览的 `expected_local_release_id` 为 null，已有副本时返回其当前发布 ID 和强 ETag。`diff` 列出变化，`risks` 保留原始字段和值。`risks` 除发布方签名声明的风险外，还包括服务端从模板内容自行识别的项目，如手工启动命令、启动前命令、备用镜像地址、随附文件，规则见[模板与受管部署的风险规则](#模板与受管部署的风险规则)。在线来源不提供模板正文时，预览只列出签名声明的风险，确认导入时先要求接受这些风险，再按下载的原件核对。原件中有未确认的高危项时返回 422 `RISK_ACK_REQUIRED` 并列出全部高危风险，核对后可用同一预览和新的幂等键重新提交。

`can_import` 表示内容允许在确认后保存。缺少硬件、镜像、权重或 `deployments.create` 仅影响 `blockers` 与 `can_deploy`。在线预览的 `REQUIREMENT_UNKNOWN` 表示部分条件待核验，不能进入部署配置。`can_deploy` 只反映本地预检，不预留资源。`preview_token` 绑定当前账号、租户、文件、签名清单和副本版本，有效期最长五分钟，截止时间为 `expires_at`。取消只需丢弃票据。重启后需重新预览。

确认时必须具有 `templates.manage`。在线预览后向 `POST /api/v1/community/imports` 直接提交 `application/json` 格式的 `metadata`，无文件、外部地址或下载凭证。离线预览后提交 `multipart/form-data`，包含预览时的原始 `file` 和唯一的 `metadata` JSON（不超过 64 KiB）。`metadata` 须有 `preview_token, expected_local_release_id, accepted_risk_ids, intent` 四个字段。首次导入显式传 null 且不带 `If-Match`。已有副本时传当前发布 ID 和预览返回的强 ETag 作为 `If-Match`，过期或缺失返回 412 `REVISION_MISMATCH`。接收人独立勾选全部高危风险，无高危项传空数组。遗漏、重复或额外确认返回 422 `RISK_ACK_REQUIRED`，`params.required_risk_ids` 列出必选 ID，`params.risks` 按预览 `risks` 的格式给出这些风险的内容。

`intent=import_only` 仅保存只读副本并返回 `next=copies`。`intent=configure` 再查 `deployments.create` 和资源，受阻时返回 422 `DEPLOYMENT_BLOCKED` 和 `params.blockers`，不保存。通过时返回 `next=configure`。成功均为 200，包含 `copy_id, release_id, reused, next`。`docker_args` 含有普通导入会拒绝的参数时，签名文件的预览和两种方式的确认都返回 400 和该参数的错误码，不保存；已导入的同一版本不受影响。导入不会下载镜像或权重，也不创建部署。升级保留旧版附件。

`intent=deploy_only` 返回 `next=deploy_only`、`template_id`、`local_spec_name`，不推进可见副本。新暂存返回 `stage_id`，仅限该租户、账号和发布版，有效期 15 分钟。将相同的 `stage_id` 放入评估和创建的 JSON 请求体。每个窗口使用自己的授权，创建事务成功时消费一次。取消后、过期后或缺失授权时不能使用旧评估启动。复用当前可见版本时省略该字段。副本响应总是带布尔值 `can_deploy`，旧响应缺失时隐藏启动入口。

普通依赖故障返回 500 `COMMUNITY_UNAVAILABLE`。只有控制面明确确认未执行的拒绝才返回 503。写入结果不明时返回 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN`，先读取结果，再按原幂等键和原请求恢复，不得另发新键。

在线确认沿用票据绑定的核验路径。目录路径要求三条签名流有效。按版路径在取件前后独立复查密钥、撤回清单和当前签名详情，不要求索引。写事务核对同一版本的摘要、签名流和本地副本修订号，不推进目录核验时间。同步追平后同版复用，冲突时停止。需要新文件时，由集群申请一次性凭证，限长读取并复核完整原件。同版复用已核验的本地原件。响应丢失或传输中断时用原键、原请求重试。已提交的结果直接返回，未完成的取件须重新申请凭证。版本或差异变化时重新预览。仅首次保存新副本可发送匿名回执，回执失败不影响导入。

每次确认带唯一的 `Idempotency-Key`（1–128 个可见 ASCII 字符，不含空格和逗号）。同一租户、账号和方案内，24 小时内用相同键重试相同请求返回原结果。文件摘要、票据、预期版本、确认集合和意图均须一致。请求变化返回 409 `IDEMPOTENCY_CONFLICT`，已消费票据换键重放返回 409 `PREVIEW_CONSUMED`。票据过期或不匹配返回 403 `PREVIEW_INVALID`。重新预览并确认当前已装版本时，`reused=true`，沿用首次保存的原件。

### 模板与受管部署的风险规则

市场版本与受管部署用同一套规则，导入预览、部署评估、创建、编辑和刷新镜像来源都按它判断。除引擎参数和环境变量只识别已知种类外，凡是不能确定无害的设置都是高危项，列出具体内容，接受后才能继续。签名声明的风险照常列出，下表是服务端判断的设置，其中一部分签名规则也会列出。

部署按实际启动的内容判断：命令、入口程序、启动前命令和环境变量都先填入模板放置解析器给出的变量，再判断和显示。之后增加的副本、重新调度的实例可能用别的显卡，解析器给出的变量也可能不同，所以判断不只看预览时的取值：

- 解析器只会给出数字、布尔值或 `"0,1"`、`"0.25"` 这样由数字组成的文本时，引用变量不需要接受。服务端另外把全部变量设为 1、再设为 `true` 各判断一次，由此多出的高危项一并列出。
- 其他解析器的变量，凡是被设置引用，该设置就是高危项 `unresolved_variable`，需要接受。内容是设置和引用的原文，后面是预览时的取值，如 `--tokenizer ${TOK} -> qwen/tok`。平台自己给出的变量不算，如 `${GPU_COUNT}`、`${GPUWORKS_API_PORT}`。脚本里解析器没有提到的变量名属于 shell，也不算。平台只填写模板的设置和手工命令（`command_mode` 为 `manual`）里的变量，手工命令里只填写带 `GPUWORKS_` 前缀的名字。部署自己填写的引擎参数、环境变量、入口程序、其他命令模式下的完整命令，以及写成参数列表的手工命令里不带前缀的名字，都原样进入容器，这些引用不算 `unresolved_variable`；设置本身是高危项的（如 `LD_PRELOAD`）仍按原文列出。

解析器的源码中出现其他文本（拒绝原因、比较用的文本和变量名除外），把 `gpu.names`、`gpu.vendor` 用在比较之外，或有服务端不认识的写法，都按可能给出文本处理。导入预览按模板原文判断，不填入变量。平台自己加的准备脚本和环境变量不算。端口、节点地址、模型路径、对外模型名这类由平台填写的值，在显示的内容里写作 `${GPUWORKS_API_PORT}` 这样的变量名。

| 设置 | 高危项 `code` | 不算高危的情况 |
|---|---|---|
| 容器参数 `docker_args` | `docker_option`，每个选项一项，带取值；签名规则已把整组参数列为 `privileged_docker_args` 时不重复列出 | 选项在 [ADR 0129](../adr/0129-container-host-access-refused-by-default.md) 决策 9 的清单里且取值不指向节点，并且不运行程序、不影响加载哪些代码、不改变域名解析、不把日志发往别处。所以 `--health-cmd`、`--workdir`、`--add-host`、`--dns` 及其他域名解析选项、`--annotation` 总是高危；`--label` 的键带命名空间（含 `.` 或 `/`）、`--log-driver` 不是 `json-file`、`local`、`journald`、`none`，或 `--log-opt` 写了地址、凭据、证书类的键时也是高危 |
| 环境变量 | `host_access_env`：厂商容器运行时据此交出设备或改动宿主机的变量（ADR 0129 决策 8）；`code_loading_env`：决定加载哪些代码的变量；`download_source_env`：更改下载来源的变量，或取值含网址 | 其他变量 |
| 启动命令 | `manual_command`：手工脚本，以及任何命令模式下的完整命令 `cmd_display`，内容是入口程序加全部参数；镜像自己的入口程序写作 `<image entrypoint>`。命令模式选 `image-entry` 而没有填命令和入口程序时也算，内容就是 `<image entrypoint>` | 引擎自己的命令。模板带有手工脚本、但部署选用引擎命令（`command_mode` 为 `engine`）时，没有运行的脚本不列出 |
| 模板的入口程序 | `custom_entrypoint`（`spec.entrypoint`） | 没有写入口程序，或手工脚本代替了它 |
| 启动前命令 | `pre_start_argv`；启动前脚本由签名规则列为 `pre_start_script` | 手工脚本已包含准备步骤（`command_includes_preparation`） |
| 随附文件 `assets` | `bundled_files`，每个文件一项，含解压位置 | 无 |
| 镜像 | `third_party_image`（按摘要固定）、`third_party_mutable_image`（按标签） | 地址属于受信的发布者。平台在 quay.io、华为 SWR 的 `gpuworks` 镜像仓库不在其中，直接用作镜像时是高危 |
| 备用镜像地址 `image_sources` | 同上 | 地址属于受信的发布者，或是平台在 quay.io、华为 SWR 的 `gpuworks` 镜像仓库 |
| 主机目录与命名卷 | `host_mount`，每行一项，含来源与目标 | 无 |
| 权重的挂载路径（模板组件、已注册模型、`model_mount_path`） | `model_mount`：发布者不受信，且路径不在模型目录内 | 路径是 `/model`、`/models`、`/draft`、`/engram`、`/cal` 或在其下，或发布者受信。主组件按可能装到该路径的全部来源判断：模板的权重来源加组件自己的来源；部署时按所选模型判断 |
| 引擎参数 | `trust_remote_code`、`engine_plugin`、`privileged_args`；`callable` 引擎只要写了参数，整条命令行就是 `custom_entrypoint`（`spec.args`） | `callable` 以外的引擎的其他参数 |

只有来自 Hugging Face 或 ModelScope 的模型能看出发布者，其他模型按不受信处理。挂载的已注册模型与模板组件一样参与 `trust_remote_code` 判断。

引擎参数和环境变量没有无害清单，只识别上表列出的种类。引擎参数的规则覆盖远程代码及其来源仓库、插件文件和签名规则列出的选项，识别缩写、点号和 JSON 写法。它不识别引擎以其他方式加载代码或读取文件的参数，也不判断自定义入口程序如何使用收到的参数。

编辑时按同一套规则比较前后两份启动配置，只拒绝新增或放宽的高危内容。两份配置都按上面的规则判断放置解析器的变量，与部署当前有没有实例、放在哪些显卡上无关。所以解析器只会给出数字时，去掉一个无害的覆盖、回到模板的值，可以直接保存；只改节点、显卡或副本数，不会带来新的高危内容。

解析器可能给出文本时，引用其变量的每项设置各算一个高危内容：恢复一项被部署去掉或替换过的这类设置会被拒绝。引用也可能代表来源仓库或允许远程代码的选项，所以模板参数里有这类引用时，新开启远程代码，或新增不受信的仓库，同样会被拒绝。这时需要重新部署该模板。

原来的启动配置已经无法生成启动命令时，没有可比较的已确认内容，编辑后的所有高危内容都算新增。

### 导入前检查

`POST /api/v1/inference-templates/evaluate` 接受与 `import` 相同的平铺 YAML 或 `.gpuworks-catalog.tar.gz` 目录包，也支持 `?overwrite=true`，使用相同的解析与校验。

返回 200 `{valid, errors, warnings}`。`errors`、`warnings` 的每项为 `{code, params, error}`：`code` 稳定，`error` 为英文文案，`params` 含 `model_id` 与 `spec`。
解析或校验失败时 `valid=false`，`errors` 带 import 会返回的相同错误码；没有专属码的解析错误为 `CATALOG_INVALID`，`params.detail` 保留原文。

该接口不检查同名用户档位是否已存在（实际 import 可能返回 409），不获取权重大小，也不写入模板或目录包存储。警告码见[推理目录语法参考](inference-catalog-spec.md#导入前检查与警告)。

## Deployments / Instances（部署与实例）

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/deployments` | 部署列表；带 `page`/`page_size` 时分页返回列表列，不带时返回全部命中的部署对象；分页与否都按 `q`/`state` 筛选，未知 `state` 400 `LIST_FILTER_INVALID`（见“错误与响应约定”）。`state` 取值含 `sleeping`/`asleep`，行上另有 `asleep_replicas`、`sleep_level`，见[部署的睡眠状态](#部署的睡眠状态stateasleep_replicassleep_level) | JWT |
| GET | `/api/v1/routing-policies` | 服务端下发的多副本路由策略及本地化说明 | JWT |
| POST | `/api/v1/deployments/preflight` | 多机推理部署前置检查（rank 分配、网络探测）。请求 `{node_uuids, port?, master_addr?, bandwidth?, seconds?}`；返回 `{ok, pairs}`，每个有向节点对是一项检查结果：`id` 为 `node_pair`，`status` 为 `pass` 或 `fail`，`code` 为 `PREFLIGHT_PAIR_REACHABLE`、`PREFLIGHT_PAIR_UNREACHABLE`、`PREFLIGHT_LISTENER_FAILED`、`PREFLIGHT_PROBE_FAILED` 或 `PREFLIGHT_BANDWIDTH_NOT_MEASURED`，`params` 含 `source`、`target`、`address`（监听失败另有 `port`），`message` 为英文 fallback；另有 `source_uuid`、`target_uuid`、`target`、`reachable`、`rtt_ms_p50`、`rtt_ms_p99`、`gbps`、`bandwidth_tested`、`bytes_sent`、`bytes_received`、`duration_seconds`。`evidence`、`bandwidth_evidence` 是 agent 或 RPC 的原话，只作证据。任一节点对 `fail` 时 `ok` 为 false。默认租户之外的调用方一律得到 `403 PREFLIGHT_NODES_NOT_VISIBLE`（无参数），在读请求、读节点和调用任何节点之前：节点是平台的，存在、不存在与离线的节点得到同一个回答 | JWT |
| POST | `/api/v1/deployments` | 创建部署。**要点**：最少只需 `{"model_id": N}`，模板、档位、镜像、节点与并行度由服务端选（单机请求不写 `placement_mode`、也不指定节点时按自动放置）；要指定模板与档位时传 `template_id` 与 `template_spec_name`（不是 `spec_name`）。先用同一请求体调 `POST /api/v1/evaluate`：`ok` 为 true 就原样提交，为 false 时按 `errors[].field` 改对应字段（`model_source` 只有 `{storage_id, provider}`：保存模型的存储与运行哪家权重来源，不接受镜像获取方式；`placement.pd` 为 PD 分离部署，见下）。对外模型名被本租户内未在删除的部署占用时返回 409 `SERVED_NAME_IN_USE`，`params` 包含 `served_name`、`deployment`、`deployment_id`；不填写时取模型名，同样校验。响应可带 `warnings`（码加参数，不阻止创建）：与评估对相同节点给出的镜像提示一致，如节点驱动低于镜像要求的 `IMAGE_DRIVER_COMPATIBILITY`，以及 dGPU 启动显存提示 `DGPU_STARTUP_MEMORY`，不经评估直接创建的调用方也能看到。会超出租户的[计数上限](#计数上限)时 409 `LIMIT_EXCEEDED`，什么都不写。默认租户之外的调用方读到的拒绝与评估守同一条规则：状态、码与节点名不变，`params` 在任意层级去掉评估去掉的那些键，不带 `diagnostics`；英文原文写出了去掉的值或拒绝没有码时，`error` 换成不写出它们的英文；成功时 `warnings` 的参数同样处理。 | JWT |
| GET | `/api/v1/deployments/{id}/candidates` | 查询下一个副本的候选池；`status` 为 `room/busy/unmet/cordoned/offline`，支持 `offset`、`limit`（1–200，默认 50）。返回全量 `counts`、`unmet_by_key` 与一页 `items`；`room` 不保证能放下模型，需结合部署的 `placement_status` 判断。见[候选池查询](#候选池查询) | JWT |
| GET | `/api/v1/deployments/{id}/draft` | 把部署读回成创建它的请求（`deployment`），附 `revision` 与不可编辑字段 `locked`；部署页的编辑与「克隆并修改」由此回填。内容含环境变量与启动参数的原值，只给能编辑部署的调用方：`read` 令牌返回 `403 PLATFORM_TOKEN_READ_ONLY`。见[编辑部署](#编辑部署) | JWT |
| GET | `/api/v1/deployments/{id}/example` | 调用该部署的请求示例：取模型声明的第一个操作，按对外模型名生成，返回 `request`（方法、端点与请求体）、`curl` 与 `python`，与 Playground 的示例同一来源。`?base_url=` 给出示例发往的地址（`http`/`https` 协议加主机，可带端口，不能带用户、路径、查询或片段，最长 512 个字符，否则 400 `DEPLOYMENT_EXAMPLE_BASE_URL_INVALID`）；不填时示例读 `GPUWORKS_URL`、`GPUWORKS_WS_URL` 环境变量。API key 始终是 `$GPUWORKS_API_KEY` 占位。模型没有声明操作时 409 `DEPLOYMENT_OPERATIONS_UNDECLARED`。部署列表的「复制 curl」用它 | JWT |
| PUT | `/api/v1/deployments/{id}` | 编辑部署。**要点**：请求体是完整的 draft（`GET /api/v1/deployments/{id}/draft`，含环境变量，AI 助手读不到），只改一项时用对应的子接口：副本数 `PUT .../replicas`，健康检查、路由、出让策略、调度需求等各有 `PUT .../<项>`。提交改过的 draft 与 `base_revision`，`?dry_run=1` 只返回变更计划。启动配置的变化按 `apply`（`rolling`/`all`/`none`）替换实例；省略 `apply` 时按计划的 `default_apply` 执行，先用 `?dry_run=1` 查看。见[编辑部署](#编辑部署)。随编辑启动或加副本会超出租户的[计数上限](#计数上限)时 409 `LIMIT_EXCEEDED`，什么都不写；租户已停用时，启动、唤醒、加副本或重启副本的编辑 409 `TENANT_DISABLED`。保留部署级 L2 命令时，不能把后续副本将使用的镜像改为已知无法从 L2 唤醒的镜像，否则返回 409 `SLEEP_L2_IMAGE_UNSUPPORTED`（`params.image`）。 | JWT |
| PUT | `/api/v1/deployments/{id}/requirements` | 替换普通单机部署的节点条件与放置策略，返回详情；只影响之后启动的副本，运行中副本不迁移；见[修改节点条件](#修改节点条件) | JWT |
| GET | `/api/v1/deployments/{id}` | 部署详情，无查询参数；直接返回部署对象，未找到 404。含 `state`（唯一该显示的状态，睡眠时为 `asleep`/`sleeping`）、`asleep_replicas`（因睡眠不被派发的副本数）、`sleep_level`（引擎上报的级别）、`instances`、`node_requirements`、`node_requirement_labels`、`placement_strategy`、`ready_replicas`（与 `asleep_replicas` 是同一组副本的两种计数，PD 按各角色汇总）、`health`、`tokenize_enabled`、`max_replicas`；`placement_status` 给出调度失败原因，`retry_exhausted` 标识耗尽重试次数的副本，`restart_requested_at` 标识滚动重启，多机副本见 `units`。见[查询部署详情](#查询部署详情)与[部署的睡眠状态](#部署的睡眠状态stateasleep_replicassleep_level) | JWT |
| PUT | `/api/v1/deployments/{id}/routing` | 修改路由策略（`least_request`、`prefix_affinity` 或 `failover`） | JWT + 管理员 |
| PUT | `/api/v1/deployments/{id}/dgpu` | 调整单机 dGPU 部署的 `vram_limit_gib`，返回立即生效的 `live` 与待重启的 `pending` 实例；见[调整显存上限](#调整显存上限) | JWT |
| PUT | `/api/v1/deployments/{id}/health-check` | 开关部署的健康检查并设阈值：`{"enabled": true, "threshold_sec": 60}`（`threshold_sec` 1–600，省略或 0 保持当前）。开启要求模型提供 chat、completions、embeddings、rerank 或 System One 决策，否则 400 `FIELD_INVALID`（`params.field` 为 `health_check`）；阈值越界 400 `FIELD_INVALID`；不重启实例，下一轮检查即按新设置。返回部署详情 | JWT |
| PUT | `/api/v1/deployments/{id}/tokenize` | 开关网关对该部署的分词转发（`/v1/tokenize`、`/v1/detokenize`）：`{"enabled": false}`。`enabled` 必填，缺省 400 `FIELD_INVALID`（`params.field` 为 `enabled`），不是布尔 400；部署不存在 404。不重启实例，网关路由表随变更事件重建后生效。返回部署详情（带 `tokenize_enabled`） | JWT |
| GET | `/api/v1/deployments/{id}/events` | 部署事件时间线（最新优先、游标分页、读取时折叠；`since`/`until` 只取时间窗口内的记录） | JWT |
| POST | `/api/v1/deployments/{id}/clone` | 克隆已保存的部署配置，包括节点条件与放置策略。容器覆盖原样复制；存着平台已管的 docker 参数时 400，见[docker 参数里不允许的项](deployment-launch-sources.md#docker-参数里不允许的项)。即使上游目录已移除原模板或档位，也可从部署快照克隆。副本的对外模型名为原名加 `-` 和 4 位随机小写字母或数字；请求体 `{"name": ...}` 同时设定部署名与对外模型名，被本租户内的部署占用时 409 `SERVED_NAME_IN_USE`。由市场模板创建的部署返回 409 `DEPLOYMENT_CLONE_MANAGED`。会超出租户的[计数上限](#计数上限)时 409 `LIMIT_EXCEEDED`，什么都不写。 | JWT |
| POST | `/api/v1/deployments/{id}/image-sources/refresh` | 让部署按模板档位当前的镜像来源拉取镜像（只改部署快照里的来源，下次拉取生效，不重启实例）。只在部署的 `image_sources_outdated` 为 `true` 时可用，否则 409 `DEPLOYMENT_IMAGE_SOURCES_CURRENT`；部署正在删除时 409 `DEPLOYMENT_DELETING`；期间快照被别的写入连续改动时 409 `DEPLOYMENT_CHANGED`；受管部署的新来源带来创建时未确认的高危项时 400 `DEPLOYMENT_EDIT_RISK_UNCONFIRMED`；部署不存在 404。成功返回部署详情 | JWT |
| POST | `/api/v1/deployments/{id}/catalog-template` | 把运行中的部署写成推理模板：先对 chat、completions、embeddings、System One 决策等低成本操作各发一个最小请求，再按部署实际运行的启动参数、权重 commit 与 GPU 生成平铺 YAML，不写入目录。见[另存为推理模板](#另存为推理模板) | JWT |
| POST | `/api/v1/deployments/{id}/stop` | 停止部署：删除全部实例，保留配置 | JWT |
| POST | `/api/v1/deployments/{id}/start` | 启动已停止的部署，按保留的配置重新调度（每个副本的重试次数重新计）；已在运行则不做任何事；删除中的部署 409 `DEPLOYMENT_DELETING`；可休眠的部署按创建同样检查所在节点的宿主内存，海光节点放不下休眠显存池时 409 `SLEEP_HOST_BACKING_INSUFFICIENT`（参数同创建），部署保持停止。会超出租户的[计数上限](#计数上限)时 409 `LIMIT_EXCEEDED`，什么都不写。 | JWT |
| DELETE | `/api/v1/deployments/{id}` | 删除部署 | JWT |
| POST | `/api/v1/deployments/{id}/sleep` | 休眠部署（`?level=1\|2`，默认 1；`?mode=wait\|abort`，默认 wait；`?wake_on_request=true\|false`，请求能否唤醒这次休眠，默认取部署的 `sleep_wakes_on_request`，其他值 400 `SLEEP_INVALID_WAKE_ON_REQUEST`）：睡眠意图写进每个活跃实例的期望状态，网关立即不再派发给它们。保持休眠（`wake_on_request` 为 false）时部署记为"整体处于睡眠命令下"（此后新起的实例也按此睡眠并被保持）；请求能唤醒时只点名醒着的副本，部署整体不在命令下。响应 `{"status":"sleeping","level","mode","wake_on_request"}`，时间线 `SLEEP_ORDERED` 记 `wake_on_request`。`?role=prefill` 只睡 PD 部署该角色的实例（响应带 `role`、`instances`），部署整体不算在睡眠命令下；非 PD 400 `PD_NOT_PD`，不是该部署模式的角色 400 `PD_ROLE_UNKNOWN`，模式不允许为空的角色（如 decode）400 `SLEEP_ROLE_CANNOT_EMPTY`。`level=1` 时本节点主机内存放不下将卸载的权重（可用内存减去 max(总量 5%, 4 GiB) 余量）409 `SLEEP_HOST_MEMORY_INSUFFICIENT`（`params.node`、`need_gib`、`available_gib`），改用 L2；节点没有最近的主机内存观测时不拦；实例带容器内存上限、而要搬进引擎进程的权重份额加上 CPU KV 层超过上限时 409 `SLEEP_MEMORY_LIMIT_INSUFFICIENT`（`params.node`、`limit_gib`、`need_gib`），改用 L2 或调高上限。要睡的副本里有唤醒还没落地的（已下令醒来、引擎仍上报休眠级别）时，这是部署范围的休眠命令，留下还在唤醒的副本：这些副本留下不睡，其余照常休眠，响应 200 另带 `instances`（休眠了的实例）和 `held_back`（每条 `{instance, code, params, message}`，码 `SLEEP_WAKE_IN_FLIGHT`，`params.instances` 是该实例，`waited_sec` 是唤醒已下达多少秒，时间线和 server 记下的下达时间都说不出时不出现，`limit_sec` 是唤醒的期限），部署整体不在这条命令下；要睡的全部都还在唤醒时，与休眠单个副本被拒一样整条 409 `SLEEP_WAKE_IN_FLIGHT`（参数同上），什么都不改。唤醒超过期限（10 分钟）还没落地按失败处理，不再留下，休眠照常写入，时间线记 `WAKE_NOT_LANDED`。已知无法在 L2 后重载权重的 runner 镜像会在写入休眠意图前返回 409 `SLEEP_L2_IMAGE_UNSUPPORTED`（`params.image`）。请选 L1 或更换为已验证支持 L2 的镜像。 | JWT |
| POST | `/api/v1/deployments/{id}/wake` | 唤醒部署：已睡着的实例须放得回原卡，否则 409 `WAKE_INSUFFICIENT_GPU_MEMORY`（全有或全无）。`?role=` 只唤醒 PD 该角色的实例。`?partial=true` 唤醒放得下的那部分，响应 `{"status":"waking","woken":[...],"refused":[{"instances","node","gpu_indexes","shortfall_gib","occupants"}]}`；一个也放不下时仍 409。409 的参数描述第一个被拒的节点，`refused` 列出全部被拒的副本；任何唤醒都会撤销部署整体的睡眠命令并解除被唤醒实例的保持休眠，要等位的唤醒（202 `waiting`）同时解除等位实例的保持。卡被平台外进程占着时 409 `WAKE_GPU_HELD_OUTSIDE`（参数同上，`refused[].held_outside` 为 true）。`?wait=true` 放得下的先醒、其余等位，`?yield=true`（可加 `&yield_level=1\|2`，默认 1，占用者主机放不下 L1 时自动改 2）先让占用者休眠再等位；响应见[唤醒等位与让位唤醒](#唤醒等位与让位唤醒) | JWT |
| POST | `/api/v1/deployments/{id}/units/suggest` | 为多机部署推荐一个副本的节点；请求体 `{"units":[...]}` 为已选副本，返回推荐 `unit` 或无法放置的原因，不保存；见[推荐多机副本节点](#推荐多机副本节点) | JWT |
| POST | `/api/v1/deployments/{id}/units/retry` | 让一个副本重新获得重试次数：请求体 `{"role","index"}`（普通部署 `role` 为空），该副本的失败尝试被移除（容器清理、时间线保留），控制器随后重建它，其他副本不受影响；没有该副本 404 `UNIT_UNKNOWN`，没有失败尝试或仍有实例 409 `UNIT_NOT_FAILED`，部署非运行中 409 `UNIT_RETRY_NOT_ACTIVE` | JWT |
| PUT | `/api/v1/deployments/{id}/replicas` | 单机部署修改副本数（增加时可加 `place_on` 指定新副本首次启动的节点），手动放置的多机部署修改副本节点列表，自动放置的多机部署按副本数增减（`place_on` 为新副本各 rank 的节点）；完整字段与条件见[普通部署的副本调整](#普通部署的副本调整)。会超出租户的[计数上限](#计数上限)时 409 `LIMIT_EXCEEDED`，什么都不写。 | JWT |
| PUT | `/api/v1/deployments/{id}/placement-mode` | 切换多机或 PD 部署的放置方式：请求体 `{"mode":"auto"}` 或 `{"mode":"manual"}`，不重启实例，单元沿用现有节点；切到 `auto` 同时去掉 PD 单元钉住的卡；200 返回部署详情（`placement_mode` 为新值）。`mode` 不是这两个值 400 `FIELD_INVALID`（`params.field` 为 `mode`），单机部署 400 `PLACEMENT_MODE_SHAPE`，PD 部署切到 `auto` 时放置在请求期间已被改动 409 `REPLICAS_CHANGED`，部署不存在 404；见[自动放置多机与 PD 部署](#自动放置多机与-pd-部署) | JWT |
| DELETE | `/api/v1/deployments/{id}/wake-waiting` | 撤销该部署所有等位中的唤醒，返回 `{"items":[实例 UUID],"total":n}` | JWT |
| POST | `/api/v1/deployments/{id}/wake-on-request` | 允许请求唤醒：解除该部署全部实例的保持休眠，不唤醒任何实例（休眠意图不变），并撤销部署整体的睡眠命令；返回 `{"released":[实例 UUID]}`，没有被保持的实例时为空列表。有解除时时间线记 `SLEEP_HOLD_RELEASED`（`instances`、`actor`）。部署不可睡 400（同休眠的码），部署不存在 404 | JWT |
| GET | `/api/v1/deployments/{id}/schedule` | 部署的定时计划，`{"items":[计划],"total":n}`；见[定时计划](#定时计划) | JWT |
| POST | `/api/v1/deployments/{id}/schedule` | 新建一条定时计划，201 返回该计划；校验失败 400 `SCHEDULE_INVALID` / `SCHEDULE_TIMEZONE_UNKNOWN` / `SCHEDULE_REPLICAS_MANUAL_PLACEMENT`（手动放置的多机或 PD 部署） / `SLEEP_NOT_ENABLED` / `SLEEP_ENGINE_UNSUPPORTED` | JWT |
| PUT | `/api/v1/deployments/{id}/schedule/{sid}` | 整条替换一条计划，请求体与新建相同，200；计划不属于该部署 404 | JWT |
| DELETE | `/api/v1/deployments/{id}/schedule/{sid}` | 删除一条计划，204；不存在 404 | JWT |
| PUT | `/api/v1/deployments/{id}/yield-policy` | 设置出让策略与参数：请求体 `{"policy":"timeslice","idle_sec":30,"sleep_level":"auto","max_serve_sec":120,"unfinished":"wait","unfinished_wait_sec":30,"hold_max_sec":600}`，`policy`（`never` / `idle` / `timeslice` / `anytime`）必填，其余都可省略，省略的取该策略的默认值，不适用的被忽略。200 返回存下的策略，不适用的参数不出现；设为 `idle` 而卡上已有另一个 `idle` 部署时多一个 `idle_neighbours`。没有 `policy`（`{}`，或只带参数）、取值不合法或越界 400 `YIELD_POLICY_INVALID`（`params.field`、`reason`：`required` / `invalid_value` / `out_of_range`，越界另带 `minimum`、`maximum`）；策略不是 `never` 而部署不可休眠 400 `SLEEP_NOT_ENABLED` / `SLEEP_ENGINE_UNSUPPORTED`；多机或 PD 部署设 `never` 以外的策略 400 `YIELD_POLICY_SHAPE`；见[出让策略](#出让策略) | JWT |
| PUT | `/api/v1/deployments/{id}/node-replacement` | 设置节点失联重调度的等待时间 `{"after_sec":600}`，0 为从不，否则 60–604800，200 返回同样的请求体；越界 400 `NODE_REPLACEMENT_INVALID`（`params.minimum`、`maximum`）；见[节点失联重调度](../how-to/node-failover.md) | JWT |
| GET | `/api/v1/scheduling/board` | 调度看板：`?page=&page_size=&q=` 分页的节点（每张卡的醒着占用、休眠残留、可用量、占用者与外部进程）加全集群的 `pending`（最近 30 分钟被调度拒绝的部署）、`waiting_wakes`、`upcoming`（未来 24 小时的计划动作）；`q` 匹配节点名称、主机名或 UUID；每张卡带服务端算出的 `state` 与 `switching`；已不再有 `recent`（最近的自动化事件看调度记录）；`?node=<uuid>` 只回答这一个节点（一行的 `nodes` 页，其余三项为空，不存在的节点 404），`?queues=1` 只回答后三项（`nodes` 为空页，不读任何节点）；见[调度看板](#调度看板) | JWT |
| GET | `/api/v1/scheduling/overview` | 调度总览：全集群每个节点、每张卡的紧凑状态与汇总，一次返回，供热力图使用；来自缓存（至多每 2 秒重建一次），带 `ETag`，`If-None-Match` 命中返回 304；见[调度总览](#调度总览) | JWT |
| GET | `/api/v1/scheduling/history` | 调度记录：全集群的调度事件，最新优先、游标分页（`limit`、`before`，同部署时间线），可按 `deployment_id`、`category`（`auto` / `failure` / `manual`，逗号分隔）、`since` / `until`（RFC 3339）筛选；每条带它涉及的节点 `nodes`（`uuid`、`name`）；报告某次尝试失败的条目（`REPLICA_REBUILT`、`UNIT_RETRY_EXHAUSTED`）另带 `logs`：该次尝试的实例 `instance` 与失败前 10 分钟到失败后 1 分钟的时间窗 `from` / `to`（Unix 毫秒），即日志页 `/logs?instance=&from=&to=` 的参数；非法筛选 400 `FIELD_INVALID`（`params.field`），非法游标或页大小 400 `EVENT_CURSOR_INVALID` / `EVENT_LIMIT_INVALID`；见[调度记录](#调度记录) | JWT |
| GET | `/api/v1/scheduling/timeline` | 驻留时间线：`?node=<uuid>`（可重复，至多 200 个，通常是被打开的节点）`&window=15m\|1h\|6h\|24h`（默认 6h），或自定义范围 `&since=<RFC 3339>&until=<RFC 3339>`（`until` 缺省为现在；至多 7 天；`until` 不晚于现在，容许一分钟的时钟偏差；不与 `window`、`hours` 同用）。每张卡窗口内各部署实例占用它的分段（`awake` / `asleep` / `switching` / `starting`），以及出现过的非常驻部署的统计；`?sharing=1&window=15m\|1h\|6h\|24h`（默认 6h）不带 `node`，只回答全集群出让策略不是 `never` 的部署（及窗口内参与过让位、已删除的部署）的统计（`nodes` 为空，约 30 秒缓存）；响应的 `windows` 列出这一读法可选的窗口；旧参数 `hours=6\|24` 仍可用，等同 `window=6h\|24h`；缺少 `node`（且没有 `sharing`）、`sharing` 不是 1 或与 `node` 同用、`window` 不在可选之列、`hours` 不是 6 / 24、`since` / `until` 不是 RFC 3339 时间、只有 `until` 没有 `since`、`since` 不早于 `until`、`until` 晚于现在、范围超过 7 天、`since` / `until` 与 `window` / `hours` / `sharing` 同用时 400 `FIELD_INVALID`（`params.field`，消息如 `window is one of 15m, 1h, 6h, 24h`），不存在的节点被略过；见[驻留时间线](#驻留时间线) | JWT |
| GET | `/api/v1/scheduling/activity` | 调度活动：`?window=15m\|1h\|6h\|24h\|7d`（默认 24h）或 `?since=&until=`（RFC 3339，`until` 缺省为现在）。按服务端选定的桶长（`bucket_seconds`）给出每桶各原因的调度事件数（`buckets[].counts` 与 `reasons` 同序）、各原因在范围内的合计 `reasons[]`（`key`、`count`）、范围内切换最频繁的至多 20 张卡 `top_cards[]`（`node_uuid`、`node`、`gpu_index`、`switches`），范围开头超出统计保留期时 `beyond_retention` 为 true；不读事件日志，约 30 秒缓存；`window` 不在可选之列、与 `since` / `until` 同用、只给 `until`、时间格式不对、`until` 不晚于 `since`、范围超过 1825 天时 400 `FIELD_INVALID`（`params.field`）；见[调度活动](#调度活动) | JWT |
| GET | `/api/v1/scheduling/yield-policies` | 出让策略字典：四个策略按等级从高到低，每个带 `defaults` 与可能适用的参数 `applies`，加只在另一个参数取某些值时才适用的条件 `applies_when`，各数值参数的范围 `bounds`（`at_most` 为不得超过的另一个参数）、`sleep_levels`、`unfinished`，客户端据此编辑，不另存默认值；见[出让策略](#出让策略) | JWT |
| PUT | `/api/v1/deployments/{id}/pd` | PD 部署调整各角色副本（`roles.<role>.units`）与 `fallback`；`mode`、角色的 `tp`/`pp`、`kv_load_failure` 不可变（`PD_IMMUTABLE`）；放置在请求期间已被别的写入改动 409 `REPLICAS_CHANGED`，不写入任何改动；非 PD 部署 400 `PD_NOT_PD` | JWT |
| POST | `/api/v1/deployments/{id}/restart` | 按当前配置重建部署，重置副本重试次数；请求体可选 `strategy`（默认 `rolling`，`all` 会中断服务）；租户已停用时 409 `TENANT_DISABLED`；见[重启策略](#重启策略) | JWT |
| POST | `/api/v1/evaluate` | 显存估算、调度试算与获取预估（不创建部署）：响应的 `acquisition` 含 `present`（已持有模型、目标节点读得到的存储）、`targets`（节点取模型时可保存到的存储）、`providers`（模板的权重来源）、`image`，请求指定了节点时的 `nodes[]`，以及目标节点已知时模板组件的 `components[]`（见「评估请求与获取预估」）。默认租户之外的调用方读到节点名、uuid、卡与分区的事实和状态，读不到平台的地址、主机路径、存储与其他租户的工作（ADR 0136）：`plan` 只有 `plan`、`ok`、`message`（没有 `explain`）；`acquisition` 只有 `providers`、`image.image` 与 `image.options`；没有 `eviction`、`diagnostics`；`preflight` 的检查没有 `evidence`；`pool_partition_capability` 只有 `backend`、`display_name`、`vendor`、`maturity`、`status`、`reason_code`；`mounts` 没有 `source` 与 `volume`，没有 `docker_args`；`rank_commands` 与 PD 单元没有 `rank_address`、`address`，每个启动命令与环境里，本节点的地址写成 `${GPUWORKS_NODE_ADDR}`，rank 0 或所在单元首节点的地址写成 `${GPUWORKS_MASTER_ADDR}`，其他节点的地址写成 `<address>`；`selected_node`、`candidates`、`eligible_nodes`、`gpu_candidates`、`warnings`、`errors` 与各处的码，参数在任意层级去掉 `address`、`host`、`ip`、`interface`、`network`、`network_id`、`storage`、`storage_id`、`path`、`probe_detail`（`COMPUTE_NETWORK_MISMATCH` 另去掉 `expected`），`plan_failed` 候选的 `message` 换成不写出原因的英文，写出了去掉的值或回答中地址的 `detail` 也去掉，英文原文写出了它们时一并去掉；评估本身被拒绝时与建部署的拒绝同样处理 | JWT |
| GET | `/api/v1/instances` | 实例列表，新的在前；带 `page`/`page_size` 时分页返回（`{items,page,page_size,total}`，见“错误与响应约定”），不带时返回全部命中（`{items,total}`）；分页与否都可按 `q`（实例 UUID、所属部署名或节点名的子串，不区分大小写）与 `state`（实例自身状态，逗号分隔：`pending`、`pulling`、`starting`、`optimizing`、`running`、`draining`、`removing`、`stopped`、`failed`、`pending-removal`，其他值 400 `LIST_FILTER_INVALID`）筛选；页码超过末页（无论多大）返回空 `items` 与真实 `total` | JWT |
| GET | `/api/v1/instances/{uuid}` | 实例详情。服务端推导的字段：`replica`（该实例承担的副本 `{role,index}`，不承担时缺省）、`asleep`（因睡眠不接收请求：已下令睡眠或仍在睡）、`desired_sleep`（下令的级别）、`sleep_held`（该实例的休眠由运维或定时计划下达，请求不唤醒它；保持按实例记录，唤醒只解除被唤醒实例的保持）、`can_sleep_alone` / `can_wake_alone`（能否单独睡、单独醒）；多机副本的 follower 不上报自己的睡眠级别，`sleep_level` 给的是它所在代 leader 的级别；`dist_role` 对未记录角色的旧行按 headless 与 rank 推出。失败的实例带 `runtime_failure`（`{code, params, message}`）：`code` 为失败码（如 `CONTAINER_EXITED`、`ENGINE_HEALTH_TIMEOUT`），`params` 为原因的类型化字段（`phase`、`exit_code`、`oom_killed`、`port`、`resource`、`detail`、`rank`、`node`、`evidence`，`memory_limit_bytes`：码为 `CONTAINER_OOM_KILLED` 且被杀实例的启动快照带内存上限时才有，是被杀时的上限，以及 `causes`：引擎输出显示的已知故障，各自为 `{code, params, message}`），`message` 为英文 fallback；老 agent 上报或旧行没有该字段，只有 `message`。`notes` 是服务端读实例时推导的非阻塞提示（`[{code, params}]`，没有时缺省），如实例所在的卡与平台外进程共用（`INSTANCE_CARD_SHARED_OUTSIDE`，参数 `gpu_indexes`、`foreign_bytes`、`foreign_gib`；占用未知时为 `INSTANCE_CARD_SHARED_OUTSIDE_UNKNOWN`），或实例所在节点的运行时根本没起来、实例在该节点上无法启动、检查或删除（`INSTANCE_NODE_RUNTIME_UNREACHABLE`、`INSTANCE_NODE_RUNTIME_SETUP_FAILED`，参数 `node`），不持久化。部署详情里的 `instances[]` 带同样的字段，PD 角色带 `may_be_empty`。`previous_attempt: true` 标记已被后续失败或已填充副本取代的历史失败尝试。某一 unit 类仍有未填充副本时，其最新失败保持为当前失败，省略该字段。实例详情、实例列表行（含过滤分页）与部署 `instances[]` 使用同一推导，不新增持久状态。`resources` 是实例启动快照里的容器 CPU 与内存上限及各自来源（`cpu_millis`、`memory_bytes`，0 为不限；`cpu_source`、`memory_source` 为 `deployment`、`template`、`site_default` 或 `none`），不限时省略；只有实例详情另带 `next_resources`：按部署、模板快照与站点默认现在的值、以该实例的卡数解析出的下次启动上限，只在数值与 `resources` 不同时出现，下次启动不限时改为 `next_unlimited: true`。 | JWT |
| GET | `/api/v1/instances/{uuid}/events` | 实例事件时间线（最新优先、游标分页、读取时折叠） | JWT |
| GET | `/api/v1/instances/{uuid}/launch-facts` | 实例启动事实三层投影（intent/resolved/runtime observation，unknown 不降级，敏感文本脱敏） | JWT |
| GET | `/api/v1/instances/{uuid}/logs` | 实例容器日志（SSE，经 agent logtail 隧道） | JWT |
| POST | `/api/v1/instances/{uuid}/sleep` | 只睡该实例所在的副本（`?level=`、`?mode=`、`?wake_on_request=` 同部署级）；多机副本的任一 rank 都代表整个副本，意图写在它的全部实例上，由 leader 的引擎带着 follower 一起睡，响应的 `instances` 列出全部 rank。部署其余副本照常服务，部署不算整体睡眠（该副本被重建时新实例醒着）。部署不可睡 400（同部署级的码）；实例没有在承担副本 409 `INSTANCE_NOT_SERVING`；PD 模式不允许为空的角色的最后一个醒着的副本 409 `SLEEP_ROLE_CANNOT_EMPTY`；副本的唤醒还没落地（期限之内）409 `SLEEP_WAKE_IN_FLIGHT`（参数同部署级），一个副本整体睡或不睡。已知无法在 L2 后重载权重的镜像同样返回 409 `SLEEP_L2_IMAGE_UNSUPPORTED`（`params.image`）。 | JWT |
| POST | `/api/v1/instances/{uuid}/wake` | 唤醒该实例所在的副本（多机副本同上，按整个副本），只检查这个副本放不放得回原卡（409 `WAKE_INSUFFICIENT_GPU_MEMORY`）；部署整体的睡眠命令随之撤销，其余睡着的副本保持睡眠。同样接受 `?wait=true`、`?yield=true`、`yield_level`，并可能返回 409 `WAKE_GPU_HELD_OUTSIDE` | JWT |
| POST | `/api/v1/instances/{uuid}/restart` | 重启该实例所在的副本（follower 代表它所在的整代）：默认让副本的 leader 进入 `draining`（网关不再派发新请求，处理完手上的请求后退役），同时启动替换实例；`?drain=false` 立即移除整代；不占用副本的重试次数；记部署事件 `REPLICA_RESTARTED{instance,drain}`；部署非 active 409 `DEPLOYMENT_NOT_ACTIVE`，实例没有在承担副本（失败、排空中、移除中）409 `INSTANCE_NOT_SERVING`；租户已停用时 409 `TENANT_DISABLED` | JWT |

实例启动事实接口的三层信息分别是：部署意图（intent）、解析后启动方案（resolved）和运行时观测（runtime observation）。
缺失或不可用的信息保持 unknown，不以其他层的信息代替；敏感文本脱敏。

### 另存为推理模板

`POST /api/v1/deployments/{id}/catalog-template` 请求体可省略，或为 `{"include_env": ["KEY", ...]}`：部署自己的环境变量默认全部不导出（常含令牌与主机路径），只有列出的 key 写进档位。`include_env` 非空时要求调用方能编辑部署（`deployments.update`，令牌作用域允许 `PUT /api/v1/deployments/{id}`）：`read` 令牌返回 `403 PLATFORM_TOKEN_READ_ONLY`；经 AI 助手或 MCP 发出时，不论令牌作用域都返回 `403 ASSISTANT_LAUNCH_SECRETS_REFUSED`。不带 `include_env` 的导出对不能编辑部署的调用方（如 `read` 令牌）开放：启动参数里的密钥和环境变量的值写成 `<redacted>`，继承自推理模板的值只有与目录里该档位当前的值相同、且调用方能读取推理模板（`templates.read`）时才保留；有内容被遮盖时 `saveable` 为 `false`。登录用户可以导出普通部署的 YAML。带附件的部署返回只读的 `yaml` 预览及 `package_base64`，导入时将后者解码成 gzip 文件。获取附件和调用 `POST /inference-templates/import` 需要 `templates.manage`。

返回 200：

```json
{
  "model_id": "allenai/olmo-2-0425-1b-instruct",
  "spec_name": "vllm-1xnvidia-h20-d12",
  "yaml": "# Saved from GPUWorks deployment \"olmo\" (id 12).\n# Verified on 1 x NVIDIA H20.\n...",
  "verified": true,
  "saveable": true,
  "checks": [{"id": "operation_reply", "operation": "openai.chat", "status": "pass", "code": "TEMPLATE_OPERATION_ANSWERED", "params": {"operation": "openai.chat", "endpoint": "/v1/chat/completions", "http_status": 200}, "message": "openai.chat answered with HTTP 200"}],
  "notes": [{"code": "verified_on", "params": {"gpu": "NVIDIA H20", "count": 1}}],
  "excluded_env": ["HF_TOKEN"],
  "evidence": "GPUWorks template test record\n..."
}
```

- `yaml` 可原样导入，开头的注释与 `notes` 说的是同一组事实；注释是英文，界面按 `notes` 的 `code` 与 `params` 本地化。
- `checks`：每个操作一项检查，`id` 都是 `operation_reply`，`operation` 指明哪个操作。chat、completions、embeddings、System One 决策各发一个与健康检查相同的最小请求：应答 2xx 为 `status: "pass"`（`TEMPLATE_OPERATION_ANSWERED`），否则为 `fail`，`code` 为 `TEMPLATE_OPERATION_HTTP_ERROR`、`TEMPLATE_OPERATION_NO_REPLICA`、`TEMPLATE_OPERATION_TIMED_OUT` 或 `TEMPLATE_OPERATION_REPLY_INCOMPLETE`，网关或引擎返回的原文只放在 `evidence`。视频、图片、语音等操作不发请求，`status: "skip"`，`code` 为 `TEMPLATE_OPERATION_NOT_PROBED`（没有声明接口地址时为 `TEMPLATE_OPERATION_NO_ENDPOINT`），并有一条 `operation_not_tested`。`params` 带 `operation`、`endpoint?`、`http_status?`，`message` 是英文 fallback。
- 有操作实测失败时 `verified`、`saveable` 都是 `false`，`yaml` 只供排查。
- 部署的命令里有密钥，或写出了未保留在模板里的部署环境变量时，这些值已脱敏，`saveable` 为 `false`，`notes` 里有 `command_redacted`（写出未保留变量时另有 `command_env_withheld`，带 `keys`）。
- `notes` 的 `code`：`verified_on`、`operation_passed`、`operation_failed`、`operation_not_tested`、`kv_bytes_per_token` 缺失时的 `kv_bytes_missing`、`model_config_missing`、`placement_omitted`（`gpu_count`、`gpu_memory_mib`）、`vram_limit`、`env_excluded`、`parameters_dropped`（没有引擎 flag 承载的设置，如 `cpu_cores`）、`container_overrides_omitted`；部署用手写命令时还有 `manual_command`、`cards_pinned`（`count`，placement 钉死为实测卡数）、`command_redacted`、`command_env_withheld`（`keys`）、`command_sets_platform_env`（`keys`，命令设置了平台为每个节点自行设置的变量）、`manual_command_port_unstated`（`flag`、`variable`）。
- `evidence` 是提交上游时附带的纯文本测试记录。

写不成模板时返回 409 `TEMPLATE_EXPORT_UNAVAILABLE`，`params.reason` 为：`not_running`（部署未运行或没有运行中的实例）、`distributed`（多机）或 `pd`（PD 分离，布局不完整时两者都附带 `params.topology_issue=topology_incomplete`）、`role_shape_mismatch`（同一 PD 角色各实例的节点数不同）、`no_gpu_facts`、`template_assets`（部署引用的原始附件缺失或校验失败）、`components`（源模板引用组件模型）、`weights_not_public`（不支持的权重来源，如 URL；本地注册模型支持 `local` 来源）、`revision_unpinned`（权重版本不是 commit）、`revisions_differ`、`template_missing`、`model_missing`、`launch_changed`（配置或运行实例已变化）、`launch_snapshot_missing`（没有完整可核验的启动记录）、`heterogeneous_gpus`（绑定了不同型号的卡）、`command_image_entry`（部署运行镜像自带的命令）、`command_full_argv`（命令是完整 argv）、`command_model_mount`（手写命令配合改过的模型挂载路径，`params.model_mount_path`）、`command_mount`（手写命令用到了额外挂载路径，`params.mount_path`）、`command_not_importable`（命令写进 spec 后目录导入会拒绝）。导出的参数或命令重建不出原命令时返回 409 `LAUNCH_NOT_EXPORTABLE`。部署不存在 404，请求体不是合法 JSON 400。生成规则见[把部署另存为推理模板](../how-to/save-deployment-as-template.md)。

本地模型另存的 YAML 使用 `weights.sources: [{local: <source_id>}]`，只引用已注册权重，不打包文件或保存主机路径。`local_weights` 说明携带 `repo_id`。缺少本地注册时，创建部署返回 400 `MODEL_SOURCE_UNAVAILABLE`，`params.reason=local_model_not_registered`；不会创建空模型。详情见[本地模型复用](../how-to/save-deployment-as-template.md)。

### 部署列表的筛选与返回字段

`q` 匹配部署名称、对外模型名、模型名。`state` 对应界面显示的状态：`running`、`starting`、`pulling`、
`pending`、`offline`、`failed`、`stopped`、`deleting`、`sleeping`、`asleep`；删除中状态优先于运行时状态。
取值必须是其中之一，否则 400 `LIST_FILTER_INVALID`（不静默匹配全部）。
`node` 按 `runtime_nodes` 的节点 UUID 筛选，多个值用逗号分隔，匹配任一所选节点；与 `q`、`state` 取交集，在排序和分页之前执行。只匹配实际运行位置，不匹配放置目标；没有实际运行节点的部署不命中。未知 UUID 返回空结果。`node=` 表示不筛选；逗号分隔值中出现空项时返回 400 `LIST_FILTER_INVALID`。分页响应另含 `node_options: [{uuid, name}]`，列出完整部署快照中的实际运行节点，按名称、UUID 排序并按 UUID 去重，不受当前筛选与分页影响；无可选节点时为 `[]`。

可排序的列为 `name`、`model`、`state`、`replicas`、`created_at`；`sort=state` 按的就是下面这个 `state`。

`state` 是每行唯一该显示的状态，`runtime_state` 不是：睡着的引擎仍在运行，`runtime_state` 一直是 `running`，
而网关已经不再向它派发请求。取值的优先级是：

- 删除中的部署算 `deleting`，优先于运行时的任何状态。
- `runtime_state` 为 `running` 时，网关因所需副本休眠而无法服务则显示 `asleep` 或 `sleeping`（详见[查询部署详情](#查询部署详情)）。
  PD 部署已有部分角色就绪，但缺少网关无法绕过的角色时显示 `partial`。其他情况沿用 `runtime_state`。
- `offline` 是 `runtime_state` 自己的取值：没有可服务的副本（在线节点上没有非 headless、且所在多机代完整的运行中实例），
  同时有运行中实例停在已离线的节点上。
- 有在线的非 headless 运行中实例，且该实例所在多机代的 follower 全部运行中时，`runtime_state` 是 `running`，
  扩容或滚动重启中正在拉取、启动的新副本不会把它改成 `starting` / `pulling`；副本全睡着时同理，`state` 仍是 `asleep`。
  headless follower 的状态不算副本存活：leader 失败，或醒着的 leader 同一代的 follower 失败时，没有别的副本在服务就是 `failed`。
  休眠 leader 按网关顺序先判睡眠，即使 follower 未就绪，`state` 仍是 `asleep` / `sleeping`，`ready_replicas` 仍为 0。
- 只有部分副本睡着的部署仍能服务，`state` 保持 `running`，睡着的副本数由 `asleep_replicas` 给出；
  这样的行同样能被 `state=running` 筛到。

成功返回 HTTP 200。外层响应中，`items` 为部署对象数组，`total` 为筛选后的总命中数（整数）；
启用分页时另有整数 `page`、`page_size`。空结果为 `items: []`，超过最后一页也返回空数组。

分页时，每个部署只返回下列列表字段；常用字段含义见[查询部署详情](#查询部署详情)，其余说明见部署路由条目：

| 字段组 | 字段 |
|---|---|
| 身份与创建时间 | `id`、`name`、`created_at` |
| 模板与模型 | `template_id`、`template_deviated`、`engine`、`image`、`image_sources_outdated`、`model_id`、`model_name`、`served_name` |
| 节点 | `node_uuid`、`node_name`、`node_names`、`runtime_nodes`、`runtime_node_names` |
| 状态与副本 | `desired_state`、`runtime_state`、`state`、`sleepable`、`asleep_replicas`、`sleep_level`、`replicas`、`ready_replicas`、`health`、`preparation` |
| 操作 | `operations` |

节点字段分两类，含义不同、不能互相替代：`node_uuid`、`node_name`、`node_names` 是**放置目标**，即部署被要求运行在的节点
（手动放置时是运维写的节点，自动放置时没有这个字段）；`runtime_nodes` 是**实际运行位置**，即实例此刻所在的节点，
取自实例行本身，与 GPU 设备页的归属同源，因此两处对同一批实例报同一台机器。
两者不一致是正常的：自动放置会改挑节点，失败重试会在别的节点重新启动，`spread` 部署的副本本就分散在多台。
`runtime_nodes` 是对象数组，一台节点一项：`node_uuid`、`node_name`、`instances`（该节点上的实例数）；
顺序稳定、按节点去重，多副本时给出全部节点而不是只给一台。没有实例行指向节点时（尚未放置，或副本都已停止）整个字段省略。
`runtime_node_names` 是同序的节点名。

`state`、`asleep_replicas`、`sleep_level` 在列表行上与详情里同名字段含义和取值都相同（见[查询部署详情](#查询部署详情)）；
只看 `runtime_state` 会漏掉睡眠——睡着的引擎仍报 `running`。
`asleep_replicas` 与 `sleep_level` 为 0 时整个字段省略，与详情一致。

分页列表的 `preparation` 是 active 部署中第一个尚未准备完成的模型文件信息，没有时省略；
完整准备情况在详情的 `model_progress` 中。

不分页时返回部署对象的其余配置字段，但仍不返回 `instances` 和 `node_requirement_labels`；
分页列表还省略启动配置、目录选择快照等详情。需要实例或完整详情时查询 `GET /api/v1/deployments/{id}`。

### 查询部署详情

`GET /api/v1/deployments/{id}` 返回一个部署的配置与当前状态，需管理鉴权。
请求无查询参数或请求体；路径中的 `id` 是正整数部署 ID，从列表的 `items[].id` 取得。

成功返回 HTTP 200，响应体直接是部署对象，外层没有 `item` 或 `items`。
找不到部署时返回 404，响应为 `{"error":"..."}`。客户端应根据 HTTP 状态处理，并显示 `error` 中的原因；该接口没有专用稳定错误码。
鉴权失败按上文[鉴权模型](#鉴权模型)处理。

下面是普通部署的关键字段示意，省略其他配置和实例字段：

```json
{
  "id": 7,
  "name": "qwen3-chat",
  "served_name": "qwen3",
  "desired_state": "active",
  "runtime_state": "running",
  "replicas": 1,
  "ready_replicas": 1
}
```

| 关键字段 | 类型 | 含义 |
|---|---|---|
| `id`、`name` | 整数、字符串 | 部署 ID 与管理界面显示名 |
| `served_name` | 字符串 | 发起推理请求时填写的 `model` 名称 |
| `model_id`、`model_name` | 整数、字符串 | 关联的已注册模型 ID 与名称 |
| `desired_state` | 字符串 | 期望状态：`active`（维持运行）、`stopped`（停止）、`deleting`（删除中） |
| `runtime_state` | 字符串 | 当前运行状态：`pending`、`pulling`、`starting`、`running`、`offline`、`failed`、`stopped`。只由实例与期望状态推出，不含睡眠：睡着的引擎仍是 `running` |
| `state` | 字符串 | 唯一该显示的状态，取值同列表筛选的 `state`。删除中优先给 `deleting`。网关因所需副本休眠而无法服务时，按引擎是否已报出休眠级别显示 `asleep` 或 `sleeping`。PD 部署部分角色就绪、但缺少网关无法绕过的角色时显示 `partial`。其他情况沿用 `runtime_state` |
| `asleep_replicas`（可选） | 整数 | 因睡眠不被网关派发的副本数，跨全部角色；与 `ready_replicas` 是同一组副本的两种计数，两者相加是网关能触达的副本数。0 时省略 |
| `sleep_level`（可选） | 整数 | 引擎上报的最深睡眠级别（1 或 2）；全部副本清醒、或睡眠指令尚未执行时省略。缺省不等于清醒，判断睡没睡看 `state` |
| `replicas`、`ready_replicas` | 整数 | 部署的副本数、当前所有 rank 均运行且清醒的副本数。PD 部署按各角色的 unit 汇总（`replicas` 为 `pd.roles[].desired` 之和，`ready_replicas` 为 `pd.roles[].ready` 之和），与列表行给出的同一对数一致；`asleep_replicas` 永不超过 `replicas` |
| `health` | 对象 | 健康检查状态与最近结果，见[健康检查](#健康检查) |
| `instances`（可选） | 对象数组 | 部署的实例；`uuid` 标识实例，`state` 表示状态，`node_uuid` 与 `gpu_indexes` 表示运行位置 |
| `runtime_nodes`（可选） | 对象数组 | 实例当前所在节点，一台一项 `{node_uuid, node_name, instances}`；与列表行的同名字段含义、取值都相同。`node_uuid`、`node_name`、`node_names` 是放置目标，与它可能不同 |
| `model_progress`（可选） | 对象数组 | 模型文件的准备状态；`state` 是文件状态，`progress` 为 0–1 的进度，`message` 为相关说明；`retry` 在下载等待向同一地址重试时出现，形状同[列表筛选与就位汇总](#列表筛选与就位汇总)里的 `retry` |
| `quick_params`、`extra_args`（可选） | 对象、字符串 | 已保存的启动配置与额外参数，见[部署启动参数来源](deployment-launch-sources.md) |
| `pd`（可选） | 对象 | PD 部署的模式、各角色副本数和状态，见 [PD 分离部署](#pd-分离部署placementpd) |
| `node_replacement` | 对象 | 节点失联重调度的等待时间 `{after_sec}`，默认 600，0 表示从不 |
| `yield_policy` | 对象 | 出让策略与参数，形状同[出让策略](#出让策略)的响应：`policy` 与适用的参数；见[出让策略](../explanation/service-levels.md) |
| `sleep_hold`（可选） | 字符串 | 由各实例的 `sleep_held` 推导的休眠副本保持情况：`all`（全部被运维或定时计划保持，请求一个也不唤醒）、`some`（部分被保持，请求只唤醒其余的）、`none`（都是平台的休眠，请求会唤醒）；没有休眠副本时省略 |
| `sleep_held` | 布尔 | 推导值：部署有休眠副本且全部被保持（`sleep_hold` 为 `all`）时为 `true`，此时请求不唤醒部署 |
| `sleep_wakes_on_request` | 布尔 | 运维的休眠不指定 `wake_on_request` 时请求能否唤醒：部署可休眠且出让策略不是 `never` 时为 `true`，否则 `false`（保持休眠）。界面的休眠确认框以它为“有请求时自动唤醒”的初值；让位唤醒对占用者用同一条规则 |
| `wake_waiting_since`（可选） | RFC3339 时间 | 该部署有唤醒在等位时出现，值为等位起点 |
| `wake_wait_limit_sec` | 整数 | 等位唤醒放弃前最多等多久（秒），目前是 1800；界面的等位提示按它写，不自带数字 |
| `yield_policy_eligible` | 对象 | 该部署能否设出让策略（`never` 以外）：`{ok}`，不行时多一个 `reason`：`SLEEP_NOT_ENABLED`（没打开可休眠）、`SLEEP_ENGINE_UNSUPPORTED`（引擎不支持休眠）或 `YIELD_POLICY_SHAPE`（多机或 PD 部署）。设置出让策略的接口就是按它拒绝的，界面据此禁用策略并显示原因 |
| `clone_eligible` | 对象 | 该部署能否克隆或「克隆并修改」：`{ok}`，不行时多一个 `reason`：`DEPLOYMENT_CLONE_MANAGED`（由市场模板或其私有派生模板创建）。列表行和 `GET /deployments/{id}/draft` 也带这个字段 |
| `health_checkable` | 布尔 | 该部署的健康检查能否开启：模型提供 chat、completions、embeddings、rerank 或 System One 决策任一接口时为 `true`。`PUT /deployments/{id}/health-check` 按同一规则拒绝开启，界面只据此决定能否打开开关 |
| `priority_scheduling` | 布尔 | 部署的引擎是否按请求优先级调度：存的是启动实际使用的值，创建与编辑只在最终有效的入口与参数允许时才存为开启，升级前存为开启而启动并不允许的部署，在升级后第一次启动时改为关闭（只做一次，每个部署记一条 `DEPLOYMENT_PRIORITY_SCHEDULING_OFF` 事件，写明原因；只在自己持有数据库的 server 启动时做，多成员控制面集群的业务代际不做这一步，与启动配置规范化相同）（见[请求优先级](../explanation/request-priority.md)） |
| `schedule_capabilities` | 对象 | 该部署的定时计划能下什么动作：`sleep`、`wake`（各是 `{ok, reason?}`，`reason` 为 `SLEEP_NOT_ENABLED` 或 `SLEEP_ENGINE_UNSUPPORTED`，引擎不能休眠的部署两者都不行，界面也不显示休眠控件），以及 `replicas[]`：`{role?, minimum, maximum, ok, reason?}`，单机部署一项（无 `role`），PD 部署按模式的角色顺序每个角色一项；`minimum`/`maximum` 是定时副本数的范围（模式允许为空的 PD 角色 `minimum` 为 0），`ok` 为 `false` 时 `reason` 是不能定的原因（例如手动放置的多机或 PD 部署是 `SCHEDULE_REPLICAS_MANUAL_PLACEMENT`）。创建定时计划的接口按同一套规则校验。部署列表不带这三个字段 |

`active` 表示期望运行，不代表已经能够服务；还需结合运行状态、就绪副本和健康检查判断。
可选字段未返回时，不能一律按 `0` 或空数组处理。以下字段用于判断放置与重试状态：

- `node_requirements` 总是出现，无条件时为 `{}`；固定节点存于 `gpuworks.ai/node`，已删除的节点仍保留在条件中，但无法匹配。
  详情额外返回 `node_requirement_labels[]`：`{key,value,display,display_code?,nodes}`。节点与网络显示名称；`nodes` 是当前匹配数量，0 不代表条件失效，而是当前没有节点匹配。列表不带这些显示字段。
- `placement_strategy` 为 `spread` 或 `binpack`。普通单机副本尚无实例时，`placement_status{unscheduled,reason,at}` 给出等待数量与最近原因：`pool_empty`、`pool_no_fit` 或 `waiting_for_yield`（等共卡的部署按出让策略让卡，见[使用调度分析](../how-to/scheduling-center.md#新部署怎样放到共用的卡上)）。
  原因参数包含各类计数、最多 3 台最接近的候选及拒绝原因；每个等待超时窗口最多记录一次。
- `placement_mode` 只在多机与 PD 部署出现：`auto` 表示节点由平台挑选（创建时按空闲卡挑，单元启动时放不下再换），`manual` 表示节点是运维写的；升级前已有的部署都是 `manual`。单机部署不带这个字段，它的放置写在节点条件里（`GET /deployments/{id}/draft` 的 `placement_mode` 与 `node_uuid`）。
- `max_replicas` 是调整副本数的上限；`restart_requested_at` 只在滚动重启进行中出现。
- `launch_config_changed_at` 是最近一次 `restart` 层编辑写入配置的时间，从未有过时省略。`outdated_instances` 是仍在运行这之前配置的实例数（创建早于它且不在退役中，已停止、等待删除的退役行也不算；睡眠中与失败未移除的实例都算），0 时省略；`instances[]` 里这样的实例带 `launch_config_outdated: true`，否则省略。用 `apply: "none"` 保存的配置要等实例被替换才生效，替换方式见[编辑部署](#编辑部署)与[重启策略](#重启策略)。
- `image_sources_outdated: true` 表示部署仍按创建时模板档位的镜像来源拉取镜像，而该档位现在声明的来源已经不同（部署所用镜像仍是档位的 `image`；档位已删除、部署换了镜像或部署正在删除时不比较）。读时由部署快照与模板当前档位比较得出，不落库；为 `false` 时省略。`POST /api/v1/deployments/{id}/image-sources/refresh` 把快照里的来源换成档位当前的，下次拉取镜像（新副本、重启、重建）时生效，不重启实例；没有可刷新的内容时返回 409 `DEPLOYMENT_IMAGE_SOURCES_CURRENT`，时间线记录 `DEPLOYMENT_IMAGE_SOURCES_REFRESHED{before,after}`。见 [ADR 0038](../adr/0038-template-image-sources.md)。
- 普通部署的 `retry_exhausted{index,failed_attempts,last_failure,last_runtime_failure}` 指出耗尽重试次数的副本，可用 `units/retry` 重试；`last_runtime_failure` 是最新一次失败尝试的结构化原因（形状同实例的 `runtime_failure`，界面按它的码显示），`last_failure` 是它的英文 fallback，旧行没有结构化原因时只有 `last_failure`；多机部署的 `units[]` 给出各副本 leader 与 `followers[]`。调整方式见[普通部署的副本调整](#普通部署的副本调整)。

请求示例见[查询一个部署的详情](api-conventions.md#3-查询一个部署的详情)。

没有实例的部署，最近调度原因仍为 `image_delivery_waiting`、且该部署的镜像正在目标准备节点上拉取或同步时，等待不会被算成调度超时失败。其他镜像或其他节点的传输不影响判断；传输完成、失败或取消，或调度原因改变后，恢复原有状态推导。列表和详情读取这些镜像事实失败时返回 500，不把未知状态显示成已失败。

### 部署的睡眠状态（`state`、`asleep_replicas`、`sleep_level`）

休眠的部署在 `runtime_state` 里看不出任何区别：引擎进程还在跑，它只是被网关拒绝派发。
回答「这个部署现在睡没睡」的是 `state`、`asleep_replicas` 与 `sleep_level` 这三个字段，部署详情与
列表行（分页列表的 `items[]`）同名同义、取值相同，`state` 筛选也按同一个 `state` 匹配。

这三个字段都是**读的时候算出来的**，不落库：唯一的持久事实是每个实例被下令的睡眠意图与自己上报的
`sleep_level`，判定条件与网关本身拒绝请求的条件是同一个。

- **`asleep_replicas`**：网关因睡眠而不予派发的副本数，跨全部角色（PD 部署按各角色的 unit 计）。
  副本按其 leader 判定：leader 在运行，且已被下令睡眠（意图尚未执行也算）或仍在上报睡眠级别，这个副本就算睡着。
  所以**指令刚发出、引擎还在换出显存的时候，副本就已经计入 `asleep_replicas`**，因为它确实已经不接收请求了。
  它与 `ready_replicas` 是同一组副本的两种计数：两者相加是网关**够得到**的副本数，因别的原因够不到的副本
  （已停止、已失败、节点失联、多机副本缺 rank）两个都不计。因别的原因挂掉的副本永远不会被算成睡着。
- **`state`**：见上文优先级。`asleep` 与 `sleeping` 只在网关**一个请求都不接**时出现——
  它需要的某个角色没有任何清醒副本，而这些拒绝它的角色**全都**是因为睡着（有睡着副本、没有清醒副本），
  不是因为挂了。只睡了一部分副本的部署照常服务，`state` 保持 `running`，醒着的副本继续接收请求，
  `asleep_replicas` 说出剩下的有多少不在服务；这样的一行既不会伪装成完全健康，也不会伪装成整体睡着。
  `deleting` 先于以上全部判断。
- **`sleeping` 与 `asleep` 的界线**：所有睡着副本的引擎都报出了被下令的级别时是 `asleep`；
  只要还有一个没到位就是 `sleeping`。改级别（例如 L1 改成 L2）也要经过清醒再睡，
  期间行显示 `sleeping` 而不是原地不动的 `asleep`，用户点下去之后能看出指令在执行。
- **`sleep_level`**：引擎上报的最深级别（1 或 2）。全部副本清醒时为 0（字段省略）；
  指令已发出、引擎还没睡下去时同样没有值——**别把缺省当成「没有睡」**，
  判断睡没睡看 `state` 与 `asleep_replicas`，`sleep_level` 只回答「睡到多深」。
- **什么都不剩的部署不算睡着**：没有任何可服务副本时（实例已停止或已失败），没有东西可唤醒，
  `state` 给出失败/停止本身的状态，`asleep_replicas` 为 0，即使实例上还留着睡眠意图。
- **PD 部署**：`pd.roles[].asleep` 是同一批副本按角色拆开的结果（`ready` + `asleep` 是该角色网关够得到的 unit 数）。
  模式允许跑空、且已整体睡着的角色（如 vLLM NIXL 的 prefill）不算拒绝服务，
  只有解码这类必须存在的角色全睡时部署才读作 `asleep`/`sleeping`。

实例级的睡眠字段（`instances[].asleep`、`instances[].sleep_level`、`instances[].desired_sleep`、
`can_sleep_alone` / `can_wake_alone`）见[实例与部署路由条目](#deployments--instances部署与实例)；
操作步骤见[操作 sleep / wake](../how-to/sleep-wake.md)。

### 候选池查询

`GET /api/v1/deployments/{id}/candidates`

部署候选池的实时情况：按「下一个副本」的视角把集群每台节点归到它没通过的第一道检查（`room` 看上去有空卡、`busy` 卡被醒着的实例占用、`unmet` 不满足节点条件、`cordoned` 已停止调度或驱逐中、`offline` 离线），`counts` 覆盖全部节点、相加等于 `nodes`，`unmet_by_key` 按首个不满足的条件键计数。节点条件满足、但没有一张卡能运行这次启动（宿主运行时不符、加速卡不支持所需功能）的节点也归 `unmet`，计在 `accelerator` 键下，条目不带 `detail`，改带结构化的 `reason`（`code` 与 `params`，由客户端按语言渲染）。

`items` 是一页明细（候选按副本尝试顺序带 `rank`，其后是不满足的与离线的），`?status=` 过滤，`?offset=`、`?limit=`（1–200，默认 50）分页，参数不合法 400 `FIELD_INVALID`。

本接口不做放置试算：「看上去有空卡」的是否真放得下以控制器的试算为准，见部署详情的 `placement_status`。

### 启动配置里的密钥

部署的环境变量、启动参数和脚本里可能有部署者写入的密钥，例如 `HF_TOKEN` 或 `--api-key` 的值。能编辑部署的调用方读到原值：角色与动作限制允许 `deployments.update`，使用平台令牌时作用域还要允许 `PUT /api/v1/deployments/{id}`（`recoverable` 与 `write`）。其他调用方，包括 `read` 令牌、AI 助手与 MCP 工具（不论令牌作用域），读到的每个环境变量值和密钥都是 `<redacted>`，变量名、参数名与其余内容不变：

- 实例（`GET /instances`、`GET /instances/{uuid}` 和部署对象的 `instances`）：`env`、`argv`、`entrypoint`、`pre_start_argv`、`pre_start_script`、`docker_args`、`model_mount_path`、`mounts`。
- 部署对象：`extra_args`、`quick_params`、`catalog_selection_snapshot`。
- 启动事实（`GET /instances/{uuid}/launch-facts`）：`intent`、`resolved` 与 `runtime_observation` 各层的环境变量、命令、脚本与 `docker_args`。密钥在这里对所有人都遮盖；不能编辑的调用方另外读不到任何环境变量值。
- 评测运行的 `target_snapshot`，以及评测报告里的启动命令。
- 编辑计划的 `changes[]`：`extra_args` 与 `quick_params.*` 的旧值或新值含密钥或环境变量值时，以及所有 `container_overrides.*`，`masked` 为 `true`，`from` 与 `to` 为空字符串。

环境变量的值不论名字与内容一律遮盖，只有空值保持为空。写在别处的值同样遮盖：`docker_args` 里的 `-e NAME=value`、`--env NAME=value`、`--env=NAME=value`、`-eNAME=value`，以及命令和脚本里给部署自己的环境变量的赋值（`export NAME=value`、`NAME=value cmd`），返回 `NAME=<redacted>`。脚本以其他方式提到这个变量（`$NAME`、`${NAME}` 引用除外），或看不出值在哪里结束时，整段脚本写成 `<redacted>`。命令和脚本给不属于该部署的变量赋值时，只按下面的密钥规则处理。

其他密钥按参数名、变量名（如以 `_TOKEN`、`_PASSWORD`、`_SECRET`、`_API_KEY` 结尾）和常见令牌的格式识别。脚本里给这样命名的变量赋值时，整段脚本写成 `<redacted>`。

诊断信息收集里的部署与实例记录对所有人都按这条密钥规则遮盖，名字看不出是密钥的环境变量保留原值；之前的版本留下的收集可能仍有原值，所以下载要求令牌作用域达到 `recoverable`。

实例日志（`GET /instances/{uuid}/logs`、`GET /logs/search`、`GET /logs/context`）和实例失败原因里引用的文字（日志行、引擎返回的错误、容器运行时的报错），由 agent 在离开节点之前遮盖，对所有调用方相同，包括能编辑部署的：

- 该实例启动配置里的密钥值（按上面的规则识别），在日志行的任何位置都写成 `<redacted>`，包括它在 JSON、Python、shell 与 URL 里转义后的写法。
- 引擎打印自己启动参数的那一行（vLLM 的 `non-default args`、SGLang 的 `server_args`、`Namespace(...)`），另按参数名遮盖，因此引擎自己生成或从文件读到的密钥在这一行里也看不到。

以下内容不遮盖：

- 短于 8 字节的值、`password` 和 `changeme` 这类常见词、`<|im_end|>` 这类特殊词元，以及与对外模型名、镜像或模型路径相同的值：它们也会出现在普通日志里。只有引擎打印启动参数的那一行仍按参数名遮盖。
- 启动配置里没有的密钥（引擎生成的、从文件或镜像自带环境变量读到的）出现在其他行时。
- agent 不知道启动配置的实例：agent 重启后、server 下发实例配置之前，以及重启后 server 不再下发的实例（失败、已停止或等待移除，而容器还在）。这时密钥值改从容器自身的环境变量与启动命令读取；容器运行时读不出来时（例如 udocker 与主机进程），只按变量名、参数名与令牌格式遮盖。
- 升级前已经入库的日志，到保留期结束才清理；未升级的 agent 送来的日志。
- Web 终端与容器内执行命令的输出，按设计保持原样。

### 编辑部署

`GET /api/v1/deployments/{id}/draft` 返回 `{"deployment": {...}, "revision": "...", "locked": [...], "template_param_keys": [...], "extra_arg_param_keys": [...], "composite_flag_params": [...], "clone_eligible": {"ok": true}}`：

- `deployment` 与 `POST /api/v1/deployments` 的请求同形。编辑时，`name` 修改部署的显示名称，省略或传空字符串会保留原名。`quick_params` 是部署保存的完整启动配置，只是不含请求里另有字段的键：未填对外模型名的部署记下的引擎名标记不写进 draft，编辑时保持；单机部署的手动放置写成 `placement_mode: "manual"` 加 `node_uuid`，厂商写在 `target_vendor`，二者不出现在 `node_requirements` 里。
- 模板部署的 `model_source.provider` 是部署挂载的权重来源，前提是模板规格声明了它。规格可以由任何就绪的同仓库副本满足，导入到存储里的模型来源是 `local`，这不是规格提供的选择：这时 draft 不写 `provider`，评估重新选出就绪副本（写了会被评估以 `ACQUISITION_CANDIDATE_STALE` 拒绝，而这个字段在编辑里不能改）。
- `revision` 标识读出 draft 时的配置，编辑时作为 `base_revision` 送回。它是 draft 内容的指纹，不是版本号：配置改回读出时的样子，旧的 revision 又与当前一致。
- 普通部署的详情与草稿都返回 `gpu_selection`。其中 `indexes` 列出每台节点配置的卡号，省略时自动选卡。`editable` 控制选卡入口，`cloneable` 表示新建副本可沿用用户所选的卡。编辑预览与保存时，同节点原样回传计划卡号会保留 `gpu_indexes` 来源，不会授予共享许可。PD 各 rank 的 `selected_gpus` 只列出手动配置的卡，`gpus` 仍保留当前分配。
- `locked` 是该部署不能编辑的请求字段：模型、模板、引擎、厂商、对外模型名、权重来源、节点数；多机与 PD 部署另有按 rank 给出的节点、副本数、各副本所在的节点（`placement.units`）、dGPU 配额等（用[普通部署的副本调整](#普通部署的副本调整)与 PD 接口修改，它们与部署的节点列表一起改写），PD 部署的 `placement` 也不可编辑。要改这些字段，克隆部署。
- `template_param_keys` 是部署的模板副本里整体保留的参数所关联的字典键。几个键共用的参数（如 vLLM 的 `--speculative-config`）不拆进 `quick_params`，原样留在模板副本里，部署带着它运行；这里列出它关联的每个键，参数值没有设置的键也在内（未配置草稿模型的 dspark 仍列出 `speculative_draft_model`）。部署页据此初始化表单，不把这些键当作要删除；请求仍可在 `quick_params_unset` 里写它们，由服务端按删除规则判断。一个键独占的参数不在其中。模板副本没有这样的参数时省略。
- `extra_arg_param_keys` 列出部署的 `extra_args` 中由同一个命令行参数承载的多个字典键。编辑或克隆时，表单保留自定义参数中的原始值。例如，手填 MTP 且未指定草稿模型时，`--speculative-config` 仍关联算法、草稿模型和 Token 数这三个键。没有匹配项时省略该字段。
- `composite_flag_params` 给出当前由自定义参数或模板参数里原样保留的复合命令行参数（如 vLLM 的 `--speculative-config` 或自定义 `--kv-transfer-config`）所控制的每个字典键，每项为 `{key, flag, value?, source}`（`source` 为 `extra_args` 或 `template_args`，同时存在时 `extra_args` 优先），供表单直接展示归属与生效值，无须在前端解析参数文本。没有匹配项时省略。

`PUT /api/v1/deployments/{id}` 请求体：

```json
{"deployment": {...}, "base_revision": "...", "expected_generated_task_args": "--runner pooling", "apply": "rolling", "start": false, "wake": false}
```

`deployment` 是改过的 draft。`locked` 字段写了就必须与 draft 一致（不写则保持），否则 400 `DEPLOYMENT_FIELD_NOT_EDITABLE`（`params.field`）。其余字段按创建的规则校验（参数字典、节点条件、健康检查、「永远放不下」检查 `DEPLOYMENT_NEVER_FITS` 等）。新建的多机部署只能有一个副本（`DISTRIBUTED_REPLICA_COUNT`），之后用[普通部署的副本调整](#普通部署的副本调整)增加；编辑这类部署时沿用它现有的副本数，不因副本数大于 1 被拒，编辑预览（`POST /evaluate` 带 `deployment_id`）同样如此。单机部署编辑后的副本数超过钉住的整卡同时放得下的数量时 400 `PINNED_GPUS_TOO_FEW`；卡、并行度、节点和 dGPU 配额都没改、副本数也没有增加的编辑（例如只减少副本数）不受这条限制。出让策略不是 `never` 时不能关掉 `sleepable`（出让就是休眠），400 `YIELD_POLICY_NEEDS_SLEEP`（`params.policy`）；先用 `PUT /deployments/{id}/yield-policy` 改回 `never`。可休眠的编辑按创建同样检查宿主内存，检查编辑后部署所在的每个节点（单机部署为钉住或运行的节点，以及各副本实例所在的节点），海光节点放不下休眠显存池时 409 `SLEEP_HOST_BACKING_INSUFFICIENT`。已开启可休眠的部署留在原节点、每张卡的份额（`gpu_memory_utilization`、`vram_limit_gib`、可用的卡）不变大时不再检查，因为它自己的引擎已占着这部分内存；换节点或份额变大照常检查。已停止的部署没有引擎占着内存，带 `start` 的编辑按 `POST /deployments/{id}/start` 同样检查。

出让策略通过 `PUT /api/v1/deployments/{id}/yield-policy` 修改。编辑或 dry run 提交 `deployment.yield_policy` 时回 400 `REQUEST_FIELD_MISPLACED`，编辑预检则在 `yield_policy` 返回这个字段错误。`params.use` 给出对应的修改接口。

启动配置从部署保存的配置出发，不重新套用模板：draft 里原样送回的值保持不变，只有改过的值才按参数字典的取值范围检查；模板在部署之后的修改不会经编辑带进部署，也不会补上部署原本没有的字典默认值。

`deployment.container_resources` 不写时保持部署现有的上限，写了就整体替换：每项 `0` 改回沿用模板与站点默认，`-1` 明确不限，正数为新的上限。这样不认识这个字段的客户端编辑时不会清掉部署的上限。上限的改动是重启类变更（`container_resources.cpu_millis`、`container_resources.memory_bytes`）。

编辑预览与保存都按合并后的启动配置检查受改动影响的参数依赖。若已有正数的 `kv_offloading_size`，开启 `kv_disk_offload` 时可以沿用它。磁盘层仍要求 `shared_kv_dir` 是非根的绝对容器路径。保留 CPU 层并关闭磁盘层时，用 `quick_params_unset` 显式清除 `kv_disk_offload` 和已保存的磁盘层配套字段。省略一个已保存的 `quick_params` 键会保留原值。

`?dry_run=1` 只返回计划，不写入：

| 字段 | 说明 |
|---|---|
| `changes[]` | 逐字段的变化 `{field, layer, from, to}`，字段名同请求（启动参数为 `quick_params.<key>`，容器参数为 `container_overrides.<key>`）。环境变量逐个列出为 `container_overrides.env.<NAME>`，只带 `masked: true`，不带取值 |
| `changes[].layer` | `live`：立即生效（部署名称、副本数、路由、健康检查、分词、启动超时、节点条件与放置策略）；`restart`：实例启动时读取（启动参数、额外参数、镜像、容器参数、并行度、休眠能力、dGPU 配额），运行中的实例在被替换前保持旧值。若只在手填与平台生成之间切换，启动参数的值不变，则 `extra_args` 属于 `live` 层 |
| `restart` | 是否有 `restart` 层的变化 |
| `outdated_instances` | 编辑之前仍在运行更早配置的实例数（同部署详情的同名字段），0 时省略 |
| `apply_options`、`default_apply` | 当前状态下可选的生效方式与默认值，见下表 |
| `can_start` | 部署已停止，可随编辑启动（`start: true`） |
| `can_wake` | 部署处于睡眠命令下，可随 `apply: "all"` 一并撤销（`wake: true`），替换出的实例醒着启动 |
| `apply_note` | 生效方式比部署状态本身允许的更少时给出原因；`partition_change` 见下 |
| `revision` | 计划所依据的配置 |
| `generated_task_args` | 平台为本次编辑生成的任务参数。没有生成时为空字符串。保存时把这个值（包括空字符串）原样传入 `expected_generated_task_args`。如果模型接口或镜像信息的变化导致生成结果不同，服务端返回 409 `DEPLOYMENT_CHANGED`，不写入，需重新预览。直接编辑时可省略该字段。 |

| 部署状态 | `apply_options` | 默认 |
|---|---|---|
| 改变分区形态（开关 dGPU、换分区后端），`apply_note` 为 `partition_change` | `all`、`none` | `all`（处于睡眠命令下为 `none`） |
| 运行中，至少两个副本且至少一个在服务 | `rolling`、`all`、`none` | `rolling` |
| 单副本，或没有副本在服务（启动中、失败） | `all`、`none` | `all` |
| 处于睡眠命令下 | `none`、`all` | `none` |
| 已停止 | `none` | `none` |

- `rolling` 同[重启策略](#重启策略)的滚动重启：逐个替换副本，失败的尝试退役、重试次数重置。
- `all` 立即替换全部实例，期间服务中断，失败的尝试同样退役。
- `none` 只写入配置，实例下次启动时生效。
- 改变分区形态时，旧实例要全部退出后新实例才能启动（dGPU 的缓存与卡上占用按实例记录，新旧两代不能同时存在），所以不能滚动替换，服务会中断到新实例就绪；只调整 dGPU 显存大小不算改变分区形态，可以滚动。
- 没有变化或只有 `live` 层变化时，若没有实例落后（`outdated_instances` 为 0），`apply` 只能省略或为 `none`。有实例仍在运行更早的配置时，按部署状态给出同上表的选项（分区形态那一行除外），但默认仍是 `none`：要替换，必须显式写 `rolling` 或 `all`，省略 `apply` 不会重启；替换的是全部副本，已经跟上的副本也一起替换，与重启接口相同。

`apply` 不在 `apply_options` 中、`start` 用于未停止的部署、`wake` 不在睡眠命令下或未配合 `all`，均 400 `DEPLOYMENT_EDIT_APPLY_INVALID`（`params.apply`、`params.options`）；没有任何变化的编辑同样按这条检查。

不带 `dry_run` 时在一个事务里写入配置、节点条件和生效方式，返回 200 `{"plan": {...}, "deployment": {...}}`，`plan.revision` 为编辑后的新 revision。没有任何变化、也不替换实例时直接返回，不写入、不记录；没有变化但替换落后实例时不记录编辑，按重启接口的方式记 `DEPLOYMENT_RESTARTED{instances}`（`all`）或 `DEPLOYMENT_ROLLING_RESTARTED{replicas}`（`rolling`）；已停止的部署带 `start: true` 时照常启动，同样不记录编辑。

冲突与限制：

- 缺少 `base_revision` 时返回 400 `FIELD_INVALID`。若 `base_revision` 与当前配置不符、写入时配置、节点条件或期望状态已变化，或提交的 `expected_generated_task_args` 与重新生成的任务参数不同，则返回 409 `DEPLOYMENT_CHANGED`。滚动重启进度、睡眠级别等控制器自己推进的状态不算冲突。
- 需要重启时与重启接口同样检查共享存储，存储不可达 409。
- 部署删除中 409 `DEPLOYMENT_DELETING`，不存在 404。

时间线记录 `DEPLOYMENT_EDITED`，含 `fields`（改动的字段，逗号分隔）、`count` 与 `apply`。带 `wake` 的编辑撤销了睡眠命令时，在同一个事务里另记 `WAKE_ORDERED`（`instances` 是之前在睡眠命令下的实例），与唤醒接口相同。

`POST /api/v1/evaluate` 可带 `deployment_id`：评估把它当作该部署的编辑，计算放置时不计入这个部署现有实例占用的显存，也不建议休眠它自己的实例。

### 修改节点条件

`PUT /api/v1/deployments/{id}/requirements`

不重新部署，替换普通单机部署的节点条件与放置策略：`{"node_requirements": {...}, "placement_strategy": "spread"}`（策略不写则保持）。只影响此后启动的副本，运行中的副本不迁移（重启副本即按新条件重新放置）。

厂商由部署镜像决定：不写则保留，写成别的厂商 400 `NODE_REQUIREMENTS_INVALID`；条件校验同创建；与创建一样做「永远放不下」检查，新条件下没有一台节点空载时放得下一个副本则 400 `DEPLOYMENT_NEVER_FITS`，原条件不变。

多机与 PD 部署逐 rank 列节点，400 `NODE_REQUIREMENTS_NOT_EDITABLE`（`params.shape` 为 `multi_node` 或 `pd`）；删除中 409 `DEPLOYMENT_DELETING`；成功返回部署详情。

### 调整显存上限

`PUT /api/v1/deployments/{id}/dgpu` 请求示例：`{"vram_limit_gib":12}`，仅适用于单机 dGPU 部署。
新实例使用新上限；运行中的实例尽量不重启、立即调整。返回 200 `{deployment,live,pending}`：

- `live`：已立即生效的实例 UUID。
- `pending`：须重启才生效的 `{instance_uuid,reason,used_bytes}`。
  `reason` 为 `backend`（后端只在启动时读取）、`in_use`（用量超过新上限）、`starting`、`asleep` 或 `no_usage`。

调用限制：

- 整卡部署：400 `DGPU_QUOTA_NOT_PARTITIONED`；多机/PD：400 `DGPU_QUOTA_NOT_EDITABLE`（`params.shape`）。
- 上限非正：400 `DGPU_QUOTA_INVALID`；新上限下无节点能放下：400 `DEPLOYMENT_NEVER_FITS`。
- 调高时所在卡扣除自身占用后仍放不下：409 `DGPU_QUOTA_NO_ROOM`（`params.node`、`gpu`、`free_gib`、`need_gib`）。
- 部署删除中：409 `DEPLOYMENT_DELETING`。

时间线记录 `DEPLOYMENT_DGPU_QUOTA_CHANGED`，含 `from_bytes`、`to_bytes`、`live`、`pending`。

### 推荐多机副本节点

`POST /api/v1/deployments/{id}/units/suggest`

为多机部署再推荐一个副本的节点，由用户在「调整副本」里确认后随列表保存（不写任何东西）：请求体 `{"units": [...]}` 是编辑器里已列出的副本（它们的 leader 不能再当 leader；部署还没有的副本按每 rank 卡数占用这些节点）。

推荐的节点共享同一计算网络与 GPU 架构、各有一个 rank 的空闲卡、可调度且在线、满足部署节点条件，每个 rank 都按部署已保存的配置试算；最多看最好的 3 组、每 rank 试 3 台。

返回 `{"unit": {"node_uuid", "followers"}, "network": {"id","name"}, "arch", "nodes": [{"uuid","name","free_gpus","model"}]}`；放不下时 `unit` 为 `null`，`reason.code` 为 `unit_none`（各类被排除的节点数与最大可组台数）或 `unit_no_fit`（第一台被拒节点及原因）。非多机部署 400 `REPLICAS_BODY_SHAPE`。

### 重启策略

`POST /api/v1/deployments/{id}/restart` 适用于所有部署形态，按当前网络与镜像重建，重置每个副本的重试次数并退役失败尝试。
请求体可省略，或提交 `{"strategy":"rolling"}` / `{"strategy":"all"}`：

- `rolling`（默认）：逐个替换副本。旧副本进入 `draining`，完成已有请求后退出，同时启动替代实例；恢复服务后再处理下一个。
  普通多机副本复用 leader 的 master 端口，须等旧一代退出后，替代实例才能在同一节点启动。
  进行中返回 `restart_requested_at`，时间线记录 `DEPLOYMENT_ROLLING_RESTARTED{replicas}`。
- `all`：立即停止全部实例再一起重建，期间服务中断；记录 `DEPLOYMENT_RESTARTED{instances}`。

未知策略返回 400 `RESTART_STRATEGY_INVALID`；非 active 部署返回 409 `DEPLOYMENT_NOT_ACTIVE`。

### 唤醒等位与让位唤醒

`POST /api/v1/deployments/{id}/wake` 与 `POST /api/v1/instances/{uuid}/wake` 的 `?wait=true` 和 `?yield=true`：

- `wait`：放得下的先醒，其余等卡腾出来，服务端容量释放后自动唤醒，等满 30 分钟放弃（时间线 `WAKE_WAIT_TIMEOUT`）。等位起点保存在实例上，部署详情的 `wake_waiting_since` 是其中最早的一个。应答 202 `waiting` 的同时，等位实例的保持休眠（实例的 `sleep_held`）就解除了：它们是要醒的，等位期间到达的请求由网关挂起、等这次唤醒（驻留仲裁也可以按出让策略为它腾地方），而不是回 503；以前保持要等唤醒落地才解除。
- `yield`：先把占着所需卡的醒着的部署休眠（`yield_level` 为 1 或 2，默认 1；1 就是出让策略的 `auto`：占用者的主机内存放不下 L1 时自动改 2，不因此拒绝），再等位。占用者的出让策略不是 `never` 时这次休眠请求能唤醒（不保持），`never` 的保持休眠（与 `sleep_wakes_on_request` 同一条规则）。占用者的休眠记 `YIELDED_FOR_WAKE`，带 `for_deployment`（为谁让位）和 `wake_on_request`，按调度记录与统计里的「让位」计数。让位给别的租户的部署时，占用者所在租户的时间线不点名它：这一条（以及驻留仲裁为别的租户抢占时记的 `AUTO_SLEEP`、抢占休眠失败的 `SCHEDULE_ACTION_FAILED`）的 `params` 去掉 `deployment` 与 `for_deployment`，带 `for_other_tenant: true`。
- 全部放得下时 200 `{"status":"waking","woken":[…],"waiting":[],"yielded":[],"yielded_held":[]}`；有的要等时 202 `{"status":"waiting",…}`，`waiting` 是在等的实例 UUID，`yielded` 是被让位休眠的部署名，`yielded_held` 是其中被保持休眠的。卡由所有租户共用，但这两个列表只点名被唤醒部署所在租户的部署；别的租户被让位休眠的部署只给个数 `yielded_other_tenants`，没有时不出现。
- 占用者不能休眠（部署不可休眠、PD 最后一个醒着的角色、平台外进程）时 409 `WAKE_YIELD_BLOCKED`（`params.occupants` 名字列表、`woken`；别的租户不能休眠的占用者不点名，只给个数 `params.other_tenants`，没有时不出现），什么都不改；`yield_level` 不是 1 或 2 时 400 `SLEEP_INVALID_LEVEL`。
- 要让卡的占用者自己的唤醒还没落地（已下令醒来、引擎仍上报休眠级别，且在 10 分钟期限之内）时 409 `SLEEP_WAKE_IN_FLIGHT`（`params.occupants`、`other_tenants` 同上，`woken`，`waited_sec` 是其中等得最久的唤醒已下达多少秒，说不出时不出现，`limit_sec` 是唤醒的期限），什么都不休眠，等它醒来后再试：这时让它睡，休眠会按唤醒之前的上报被当作已落地，卡被当作已腾出，而它的引擎正在把卡要回来。
- 不带 `yield` 时放不下的 409 `WAKE_INSUFFICIENT_GPU_MEMORY` 与 `WAKE_GPU_HELD_OUTSIDE` 同样只点名被唤醒部署所在租户的部署：`occupants`、`sleepers` 与 `shortfalls[]`、`refused[]` 里的名字都是本租户的；别的租户在这些卡上醒着或睡着的部署只给个数，答案与每个 `shortfalls[]` 条目上的 `other_tenants`、`refused[]` 条目上的 `other_tenants`（醒着的），没有时不出现。它们照样占着显存，所以 `held_by` 与 `can_yield` 把它们算在内。

不带这两个参数的唤醒行为不变。用法见[操作 sleep / wake](../how-to/sleep-wake.md#放不下时等位与让位)。

### 出让策略

`PUT /api/v1/deployments/{id}/yield-policy` 设置部署怎样与共用同一批卡的其他部署相处。出让策略是唯一要选的东西。规则见[出让策略：几个部署怎样共用一批 GPU](../explanation/service-levels.md)，操作见[使用调度分析](../how-to/scheduling-center.md#出让策略)。请求体：

```json
{"policy":"timeslice","idle_sec":30,"sleep_level":"auto","max_serve_sec":120,"unfinished":"wait","unfinished_wait_sec":30,"hold_max_sec":600}
```

除 `policy` 外的键都可省略，省略的取该策略的默认值，不适用的键被忽略（`idle_neighbours` 也是），所以响应可以原样当请求体发回。

| 字段 | 取值 | 适用于 |
|---|---|---|
| `policy` | `never` 不自动出让、`idle` 闲置自动出让、`timeslice` 按时自动出让、`anytime` 随时出让；按等级从高到低 | 总是必填 |
| `idle_sec` | 15–604800 秒：多久没有请求算闲置，闲置满这么久，有部署等它的卡就让；`timeslice` 时不得超过 `max_serve_sec` | `idle`、`timeslice`、`anytime` |
| `sleep_level` | `auto`（L1，主机内存放不下权重时退回 L2）、`l1`（严格 L1，放不下就拒绝）、`l2`；适用于平台替该部署选的每一次休眠（让卡），运维与定时计划下的休眠不受影响 | 策略不是 `never` |
| `max_serve_sec` | 30–86400 秒：与另一个 `timeslice` 部署轮流时，一次醒来最长服务多久，到了就让 | `timeslice` |
| `unfinished` | `abort` 立即中断；`wait` 等待完成，最多 `unfinished_wait_sec` 秒后中断剩下的 | `timeslice`、`anytime` |
| `unfinished_wait_sec` | 1–600 秒 | `unfinished` 为 `wait` |
| `hold_max_sec` | 10–3600 秒：网关为等该部署唤醒最多挂起一个请求多久，超时 503 并带 `Retry-After` | 策略不是 `never` |

各策略的默认值：

| 策略 | 默认值 |
|---|---|
| `never` | 无参数 |
| `idle` | `idle_sec` 60，`sleep_level` `auto`，`hold_max_sec` 300 |
| `timeslice` | `idle_sec` 30，`max_serve_sec` 120，`unfinished` `wait`、`unfinished_wait_sec` 30，`sleep_level` `auto`，`hold_max_sec` 600 |
| `anytime` | `idle_sec` 30，`unfinished` `abort`，`sleep_level` `auto`，`hold_max_sec` 3600 |

成功返回 200 和存下的策略，不适用的参数不出现。部署详情的 `yield_policy` 同样的形状。响应示例：

```json
{"policy":"never"}
{"policy":"idle","idle_sec":60,"sleep_level":"auto","hold_max_sec":300}
{"policy":"timeslice","idle_sec":30,"sleep_level":"auto","max_serve_sec":120,"unfinished":"wait","unfinished_wait_sec":30,"hold_max_sec":600}
{"policy":"anytime","idle_sec":30,"sleep_level":"auto","unfinished":"abort","hold_max_sec":3600}
```

设为 `idle`、而卡上已有另一个 `idle` 部署时仍是 200，响应多一个 `idle_neighbours`（对方的部署名数组；卡由所有租户共用，但只点名本租户的部署，别的租户的部署不出现）：两个 `idle` 部署都忙时谁也不让，一方的请求被网关挂起，直到对方闲置，或挂到 `hold_max_sec` 后得到 503；要让它们轮流，用 `timeslice`。

错误：

| 情形 | 响应 |
|---|---|
| `{}`，或只带参数不带 `policy` | 400 `YIELD_POLICY_INVALID`，`params` 为 `{"field":"policy","reason":"required"}` |
| 取值不合法 | 400 `YIELD_POLICY_INVALID`，`params.reason` 为 `invalid_value`，`params.field` 为 `policy`、`sleep_level` 或 `unfinished` |
| 数值越界 | 400 `YIELD_POLICY_INVALID`，`params.reason` 为 `out_of_range`，`params.field` 为 `idle_sec`、`max_serve_sec`、`unfinished_wait_sec` 或 `hold_max_sec`，另带 `params.minimum`、`params.maximum`；`timeslice` 的 `idle_sec` 超过 `max_serve_sec` 时，`idle_sec` 的 `maximum` 就是 `max_serve_sec` |
| 策略不是 `never`，而部署没打开可休眠 / 引擎不支持休眠 | 400 `SLEEP_NOT_ENABLED` / `SLEEP_ENGINE_UNSUPPORTED` |
| 多机或 PD 部署设了 `never` 以外的策略 | 400 `YIELD_POLICY_SHAPE` |

创建部署（`POST /api/v1/deployments`）时 `yield_policy` 取同样的请求对象，省略按 `never`；校验同上。

`GET /api/v1/scheduling/yield-policies`（JWT，只读）是策略的字典，客户端据此编辑，不另存一份默认值或范围：

```json
{
  "policies": [
    {"policy": "never", "defaults": {"policy": "never"}, "applies": []},
    {"policy": "idle", "defaults": {"policy": "idle", "idle_sec": 60, "sleep_level": "auto", "hold_max_sec": 300}, "applies": ["idle_sec", "sleep_level", "hold_max_sec"]},
    {"policy": "timeslice", "defaults": {"policy": "timeslice", "idle_sec": 30, "sleep_level": "auto", "max_serve_sec": 120, "unfinished": "wait", "unfinished_wait_sec": 30, "hold_max_sec": 600}, "applies": ["idle_sec", "sleep_level", "max_serve_sec", "unfinished", "unfinished_wait_sec", "hold_max_sec"]},
    {"policy": "anytime", "defaults": {"policy": "anytime", "idle_sec": 30, "sleep_level": "auto", "unfinished": "abort", "unfinished_wait_sec": 30, "hold_max_sec": 3600}, "applies": ["idle_sec", "sleep_level", "unfinished", "unfinished_wait_sec", "hold_max_sec"]}
  ],
  "applies_when": {"unfinished_wait_sec": {"unfinished": ["wait"]}},
  "bounds": {
    "hold_max_sec": {"minimum": 10, "maximum": 3600},
    "idle_sec": {"minimum": 15, "maximum": 604800, "at_most": "max_serve_sec"},
    "max_serve_sec": {"minimum": 30, "maximum": 86400},
    "unfinished_wait_sec": {"minimum": 1, "maximum": 600}
  },
  "sleep_levels": ["auto", "l1", "l2"],
  "unfinished": ["abort", "wait"]
}
```

| 字段 | 含义 |
|---|---|
| `policies[]` | 按等级从高到低；`defaults` 是选这个策略时填入的值（凡适用 `unfinished` 的都带 `unfinished_wait_sec`，供打开等待的客户端使用）；`applies` 是可能适用的参数名，按编辑器列出的顺序 |
| `applies_when` | 只在另一个参数取某些值时才适用的参数：`{参数: {另一个参数: [取值…]}}`，目前只有 `unfinished_wait_sec` 在 `unfinished` 为 `wait` 时适用；没有出现在这里的参数，凡在 `applies` 里就一律适用。编辑器读它，不自己写这条规则 |
| `bounds` | 各数值参数的范围，单位秒；`at_most` 指出同时适用时不得超过的另一个参数 |
| `sleep_levels`、`unfinished` | 两个枚举参数的取值 |

没有令牌 401，`POST` 等其他方法 405。

时间线事件 `AUTO_SLEEP` 的 `trigger` 为 `schedule`（定时计划）或 `preempt`（让卡，`reason` 为 `idle` / `rank` / `turn`）；`level` 总是平台实际选的级别（1 或 2）。事件码见[使用调度分析](../how-to/scheduling-center.md#时间线事件)。

### 定时计划

`/api/v1/deployments/{id}/schedule` 管理一个部署的定时计划。计划对象：

```json
{"id":3,"action":"sleep","weekdays":[1,2,3,4,5],"time":"22:00","timezone":"Asia/Shanghai","sleep_level":2,"enabled":true,"next_at":"2026-10-26T14:00:00Z"}
```

| 字段 | 含义 |
|---|---|
| `action` | `sleep`、`wake` 或 `replicas` |
| `weekdays` | 数组，0 为周日到 6 为周六，至少一个且不重复 |
| `time` | `HH:MM`，24 小时制 |
| `timezone` | IANA 时区名；空字符串用 server 所在时区 |
| `sleep_level` | `sleep` 必填，1 或 2；其他动作不接受 |
| `replicas` | `replicas` 必填，1 到 `max_replicas`（PD 角色为 1 到 32，模式允许为空的角色可为 0）；用于单机部署和自动放置的多机、PD 部署，其他动作不接受。响应里 `replicas` 动作的这个字段总会给出（包括 0），其他动作省略 |
| `role` | `replicas` 动作的 PD 角色（模式里的角色，如 `prefill`、`decode`）：PD 部署必填，其他部署和其他动作不接受（400 `SCHEDULE_INVALID`，`params.field` 为 `role`）；响应里非 PD 的计划省略 |
| `enabled` | 请求里可省略，默认 true |
| `next_at` | 响应字段，下一次执行时间；停用时省略，时区 server 不认识（新建时会被拒绝，只会出现在 server 之后丢了该时区数据时）时也省略，评估器同样不执行这样的计划，两边一致 |

每个时间点只执行一次；server 停机错过的只补最新的一次且不早于 12 小时；手动操作不被覆盖；新建或修改的计划从下一个时间点起生效。语义见[使用调度分析](../how-to/scheduling-center.md)。

### 调度看板

`GET /api/v1/scheduling/board?page=1&page_size=20&q=` 只读，响应（没有 `recent`；最近的自动化事件看[调度记录](#调度记录)）：

| 字段 | 含义 |
|---|---|
| `nodes` | 分页对象（`items`、`page`、`page_size`、`total`），节点按名称排序，`q` 匹配名称、主机名或 UUID 的一部分（不分大小写，与节点列表一致）。每个节点含 `uuid`、`name`、`online`、`gpus[]`：`index`、`name`、`memory_bytes`、`awake_bytes`、`sleeping_bytes`、`free_bytes`、`state`（卡的状态，取值同[调度总览](#调度总览)的 `states`：`offline`、`unhealthy`、`held_outside`、`awake`、`asleep`、`free`，服务端算出）、`held_outside`、`switching`（卡上有实例正在启动、休眠、唤醒或排空）与 `occupants[]`（`deployment_id`、`deployment`、`yield_policy`、`instance`、`state`：`awake` / `asleep`、`sleep_level`、`claim_bytes`、`residue_bytes`） |
| `pending` | 最近 30 分钟被调度拒绝的 active 部署：`deployment_id`、`deployment`、`reason{code,params}`、`at` |
| `waiting_wakes` | 等位中的唤醒：`deployment_id`、`deployment`、`instances`、`since` |
| `upcoming` | 未来 24 小时的计划动作：`deployment_id`、`deployment`、`schedule_id`、`action`、`sleep_level`、`replicas`（`replicas` 动作才有，含 0）、`role`（PD 角色的 `replicas` 动作）、`at` |

`?node=<uuid>` 只读这一个节点：`nodes` 是只有它的一行页（`page` 与 `page_size` 为 1，`total` 为 1，忽略 `page`、`page_size`、`q`），`pending`、`waiting_wakes`、`upcoming` 为空数组；节点不存在返回 404。控制台打开一个节点的抽屉时读它，开销与集群大小无关。`?queues=1` 相反，只回答 `pending`、`waiting_wakes`、`upcoming`，`nodes` 为空页，不读任何节点。

时间线事件码见[使用调度分析](../how-to/scheduling-center.md#时间线事件)与[节点失联重调度](../how-to/node-failover.md#时间线事件)。

### 调度总览

`GET /api/v1/scheduling/overview` 只读，一次返回全集群每个节点的每张卡，每张卡只有热力图需要的几个小整数，不含占用者的明细（明细用 `GET /scheduling/board?node=` 读）。1000 个节点、每节点 8 张卡、约 3000 个实例时，响应约 290 KB（gzip 后约 25 KB）。

```json
{
  "summary": {
    "nodes": 3, "online_nodes": 2, "cards": 6,
    "awake": 2, "asleep": 1, "free": 1, "held_outside": 1, "unhealthy": 0, "offline": 1,
    "contention": {"waiting_wakes": 1, "held_requests": 3, "yields_last_hour": 1}
  },
  "states": ["offline", "unhealthy", "held_outside", "awake", "asleep", "free"],
  "models": ["L20", "H100"],
  "deployments": [{"id": 7, "name": "qwen", "yield_policy": "never"}, {"id": 9, "name": "night", "yield_policy": "idle"}],
  "nodes": [{
    "uuid": "…", "name": "gpu-a", "online": true, "labels": {"zone": "a"}, "contention": 5,
    "cards": [[0, 0, 49152, 100, 0, 3, 0, [0]], [1, 0, 49152, 25, 4, 3, 1, [2, 1]]]
  }]
}
```

| 字段 | 含义 |
|---|---|
| `summary` | 全集群的卡数。每张卡只计入第一个成立的桶，顺序为：`offline`（节点不在线）、`unhealthy`（卡故障或因所有权、健康状态不可用）、`held_outside`（被平台外进程占用）、`awake`（有实例占着显存）、`asleep`（只有休眠者的残留）、`free`；六个桶之和等于 `cards` |
| `summary.contention` | `waiting_wakes`：有休眠实例在等位唤醒的部署数；`held_requests`：网关此刻挂起等唤醒的请求数；`yields_last_hour`：最近一小时为别的部署让位而休眠的次数。让位只有一个口径：驻留仲裁的抢占（`AUTO_SLEEP`，`trigger` 为 `preempt`）和运维的让位唤醒（`YIELDED_FOR_WAKE`）都算，时间线的 `yielded`、`yielded_to` 数的是同一批事件；让位唤醒同样记 `for_deployment` |
| `states` | 卡的状态名，按上面互斥桶的先后：`offline`、`unhealthy`、`held_outside`、`awake`、`asleep`、`free`；卡用下标引用它。一张卡属于哪个状态由服务端判定（调度看板的 `gpus[].state` 是同一份结果），客户端只负责配色和措辞，不自己再推一遍 |
| `models`、`deployments` | 卡引用的字典：GPU 型号名；占着卡的部署（`id`、`name`、`yield_policy`：`never`、`idle`、`timeslice` 或 `anytime`）。各按首次出现的顺序 |
| `nodes[]` | 按名称排序。`labels` 是运维写的节点标签（没有则省略）；`contention` 是该节点上等位的休眠实例数，加上为在该节点上休眠的部署挂起的请求数，再加上该节点上有卡的部署的让位次数（没有则省略） |
| `nodes[].cards[]` | 数组 `[index, model, memory_mib, awake_pct, sleeping_pct, state, switching, occupants]`：`index` 是卡在节点上的设备序号；`model` 是 `models` 的下标；`memory_mib` 是显存总量（MiB）；`awake_pct` / `sleeping_pct` 是醒着的实例占用、休眠者残留各占显存的百分比（0 到 100，非零不会舍入成 0，两者之和不超过 100）；`state` 是 `states` 的下标；`switching` 为 1 表示卡上有实例正在切换（启动、休眠、唤醒、排空中），否则 0（取代旧的 `flags` 位）；`occupants` 没有时整项省略（此时数组只有 7 项），否则是 `下标 × 2 + 1（休眠时）` 的整数列表，下标指 `deployments` |

`nodes[].cards[]` 只列节点自己拥有、设备序号有效的卡，与看板一致；厂商工具未列出（设备序号无效）的自有卡不出热力图格子，但仍计入 `summary`（在线且非平台外占用时归入 `unhealthy`，离线节点归入 `offline`），因此 `summary.cards` 可以大于各节点格子总数。

响应来自 server 内存里的缓存，不为每个请求重算：节点、实例、部署的事件让缓存失效，但重建最多每 2 秒一次（节点的状态上报很频繁），没有事件时每 10 秒重建一次以带上网关挂起的请求和一小时的让位数。重建时只读一次节点、一次存活实例、一次部署，再按看板同样的账本算法一次算完，不按节点逐个读。响应带 `ETag`（内容的哈希），带 `If-None-Match` 且内容没变返回 304。

### 驻留时间线

`GET /api/v1/scheduling/timeline?node=<uuid>&node=<uuid>&window=6h` 只读。它与看板分开，因为看板每隔几秒刷新，而泳道要读窗口内的事件日志；界面按被打开的节点和所选窗口读一次，约每分钟刷新。带 `node` 时窗口可选 `15m`、`1h`、`6h`、`24h`（默认 `6h`），也可以用 `since`、`until`（RFC 3339，`until` 缺省为现在，至多 7 天）读一段自定义的范围；自定义范围固定，界面只读一次、不轮询，快捷窗口每分钟刷新。`?sharing=1&window=6h` 不带 `node`：只回答全集群出让策略不是 `never` 的部署、以及窗口内参与过让位后已删除的部署的统计（`deployments[]`，`nodes` 为空数组），窗口可选 `15m`、`1h`、`6h`、`24h`（默认 `6h`），缓存约 30 秒；界面用它显示「共卡部署」表。两种读法的统计都不读事件日志：`sharing=1` 是各部署在整个集群里的值，带 `node` 只统计这些节点上的副本，响应的 `scope` 说明是哪一种；可选的窗口由响应的 `windows` 给出，界面据此显示，不另存一份。旧参数 `hours=6|24` 仍可用，等同 `window=6h|24h`。响应：

```json
{
  "scope": "node",
  "window": {"from": "2026-10-28T06:00:00Z", "to": "2026-10-28T12:00:00Z", "hours": 6, "key": "6h", "seconds": 21600, "custom": false},
  "windows": [{"key": "15m", "seconds": 900}, {"key": "1h", "seconds": 3600}, {"key": "6h", "seconds": 21600}, {"key": "24h", "seconds": 86400}],
  "nodes": [{
    "uuid": "…", "name": "host2",
    "gpus": [{
      "index": 0, "truncated": false,
      "segments": [
        {"deployment_id": 7, "deployment": "qwen", "instance": "…", "state": "awake",
         "from": "2026-10-28T06:00:00Z", "to": "2026-10-28T09:00:00Z"},
        {"deployment_id": 7, "deployment": "qwen", "instance": "…", "state": "asleep", "level": 2,
         "from": "2026-10-28T09:01:00Z", "to": "2026-10-28T12:00:00Z"}
      ]
    }]
  }],
  "deployments": [{
    "deployment_id": 7, "deployment": "qwen", "yield_policy": "timeslice",
    "awake_seconds": 10800, "awake_share": 0.5, "present_seconds": 21600,
    "switches": 3, "yielded": 1, "yielded_to": 1, "wakes": 2,
    "held_requests": 4, "wait_p50_ms": 4200, "wait_p95_ms": 31000,
    "cards": [{"node_id": 3, "node_uuid": "5f0c…", "node": "gpu3", "gpus": [0]}]
  }],
  "switches_available": true
}
```

自定义范围的 `window` 是 `{"from": "2026-10-28T08:30:00Z", "to": "2026-10-28T10:00:00Z", "hours": 1, "key": "custom", "seconds": 5400, "custom": true}`。

| 字段 | 含义 |
|---|---|
| `scope` | `deployments[]` 里的数统计的范围：带 `node` 时为 `node`（只统计部署在这些节点上的副本），`sharing=1` 时为 `fleet`（部署的全部副本）；界面据此显示「只统计本节点上的副本」的提示，不自行推断 |
| `window` | 实际回答的范围：`key`（`windows` 之一；自定义范围为 `custom`）、`custom`（是否自定义范围）、`seconds`（长度）、`hours`（整小时数，不足一小时为 0）、`from`、`to`（快捷窗口为现在，自定义范围为请求的 `until`） |
| `windows` | 这一读法可选的窗口（`key`、`seconds`），按界面显示的顺序：两种读法都是 `15m`、`1h`、`6h`、`24h`；自定义范围不在其中 |
| `switches_available` | `deployments[]` 里的 `switches`、`yielded`、`yielded_to`、`wakes` 是否已知。这四个数来自调度活动的内存，只保留最近 24 小时，所以带 `node` 的范围早于这个时间开始时为 `false`，这四个数是 0 而不是真的 0，界面显示 —；其余数不受影响。快捷窗口和 `sharing=1` 恒为 `true` |
| `nodes[].gpus[]` | 与看板同样的卡（`index`），`segments[]` 从旧到新，至多 200 段。一张卡换手次数多到放不下时，保留最近 200 段，更早的时间汇总进 `summary[]`：`summarized_before` 是汇总与逐段记录的分界（汇总覆盖窗口起点到此刻之前，`segments[]` 从此刻起），跨过分界的段在分界处切开，之前的部分进汇总、之后的部分留作逐段记录；`truncated` 为 true 表示有更早的历史没有逐段列出（`summarized_before` 出现时恒为 true）。没有汇总时不出现 `summarized_before` 与 `summary`，这张卡的形状与以前相同；不认识 `summary` 的旧客户端只读到最近的 `segments[]` 与 `truncated`，与以前一致。每张卡至多 200 段加 50 个汇总 |
| `summary[]` | 汇总的一个时间段，把窗口起点到 `summarized_before` 平均切成至多 50 段（`kind` 恒为 `summary`；逐段记录没有 `kind`）：`from`、`to`；`switches`，这段时间里这张卡换手的次数；`dominant_deployment_id`、`dominant_deployment`，这段时间里醒着最久的部署（同样长取 id 小的，这段里没有部署醒着时省略；为兼容旧客户端保留，控制台已不读它，改画每个部署自己的 `state`）；`deployments[]`，这段里占过这张卡的部署各在 `awake_seconds`（提供服务）、`asleep_seconds`（休眠，不分级别）、`switching_seconds`、`starting_seconds` 里待了多少秒，按提供服务的时长从长到短排，并带 `state`：它在这一段里待得最久的状态，取值与逐段记录的 `state` 相同（`awake`/`asleep`/`switching`/`starting`），按未取整的毫秒比较，时长一样长时按 `awake`、`switching`、`starting`、`asleep` 的先后取第一个；`state` 为 `asleep` 且这一段里休眠的分段带有级别时再带 `level`（1 或 2，与逐段记录的 `level` 同义），取休眠时间最长的级别（一样长取浅的），不知道级别的休眠不参与比较，都不知道时省略。由服务端算出，界面只按 `state` 配色。时间段数取窗口起点到分界的长度除以 1 分钟，至多 50、至少 1，每段等长；没有任何部署占过这张卡的时间段不列出。**换手**指卡上醒着的部署变成了另一个部署：按各个醒着的分段的起点顺序，相邻两个醒着分段属于不同部署就算一次，记在新的占用者开始的那个时间段里；同一个部署休眠又唤醒、同一部署的另一个实例接着醒着都不算。它是卡的换手次数，与 `deployments[]` 里的 `switches`（`yielded` + `wakes`，按部署各自的让出与唤醒计）口径不同：A 让给 B 一次，这里记 1 次，那里 A 记一次让出、B 记一次唤醒。各部署的秒数各自舍入到整秒；同一部署同一状态的重叠分段只算一次；不同部署同时占着这张卡时它们的秒数会重叠，没有部署占着时又会少于这一段的长度，所以加起来不一定等于这一段的长度 |
| `segments[]` | 一个实例在一段时间里占着这张卡：`deployment_id`、`deployment`、`instance`、`state`（`awake` / `asleep` / `switching` / `starting`）、休眠时的 `level`（1 或 2）、`from`、`to`（都落在窗口内）；多卡实例在每张卡上各出现一次 |
| `segments[].deployment_deleted`、`summary[].deployments[].deployment_deleted` | 部署已删除时为 `true`，仍存在时省略；`deployment` 保留删除记录中的名称。无论是否进入顶层共卡统计都提供此标记，客户端据此展示「（已删除）」且不提供详情链接 |
| `deployments[]` | 窗口内占过这些卡、出让策略不是 `never` 的部署（带各自的 `yield_policy`），以及窗口内让出过卡或被让过卡、此后已删除的部署（`deployment_deleted: true`，`deployment` 是它留下的名字，`yield_policy` 为空字符串，因为删除后不保留）：`awake_seconds`（至少一个副本醒着的时间）、`present_seconds`（`fleet`：部署在窗口内存在的时长，从 max(窗口起点, 部署创建时间与首个实例时间中较早者) 到 min(现在, 删除时间)，已删除的部署不保留创建时间，按它的实例在窗口内最早出现的时间算，删除时间未知时按最后一段的结束；`node`：窗口内至少一个副本在这些节点上占着卡的时长，即这些节点泳道上它各段的并集）、`awake_share`（`awake_seconds` / `present_seconds`，0 到 1，`present_seconds` 为 0 时为 0）、`switches`（`yielded` + `wakes`）、`yielded`（为别的部署让出卡而休眠，驻留仲裁的抢占与运维的让位唤醒都算，与总览的 `yields_last_hour` 同一口径）、`yielded_to`（别的部署为它让出，按事件的 `for_deployment` 计，让出者已删除也计）、`wakes`（平台唤醒它）、`held_requests`（网关为等它唤醒而挂起的请求数）、`wait_p50_ms` / `wait_p95_ms`（这些请求的等待，近似值，没有被挂起的请求或网关不保留指标时省略）、`cards`（各副本此刻所在的节点与卡，按节点：`node_id`、`node_uuid`（节点已不存在时省略）、`node`（节点显示名，节点已不存在时为空）、`gpus`；没有放置时为空数组）。`scope` 为 `fleet` 时这些数（切换计数、`awake_seconds`、`present_seconds`）是部署自身在整个集群里的值，来自[调度活动](#调度活动)的内存汇总；为 `node` 时只统计部署在这些节点上的副本：`awake_seconds` 与 `present_seconds` 由与泳道同一份分段算出，`yielded`、`yielded_to`、`wakes` 来自调度活动内存里按节点记下的计数（事件涉及的卡在这些节点上才计，同时涉及多个所列节点的事件只计一次；最近 24 小时都在内存里，不新增持久化）。带 `node` 时只列出在这些节点的卡上出现过的部署；`held_requests`、等待分位与 `cards` 两种范围相同：网关为部署而不是为某个副本挂起请求，`cards` 列出它所有副本此刻所在的节点与卡 |

自定义范围 [`since`, `until`] 的泳道这样推导：窗口内的事件只读到 `until` 为止；`until` 之后才创建的实例不出现；`until` 之后才被移除的实例仍占着卡到 `until`；每个实例在 `since` 时的状态取 `since` 之前最近的事件，与快捷窗口相同。这一读法按节点页、范围各读一次，答案在 server 内存里缓存：快捷窗口（15m / 1h / 6h / 24h）按窗口与节点页缓存约 30 秒，几个人每分钟轮询同一页共用一次读；`until` 已经过去一分钟以上的自定义范围缓存约 5 分钟；刚结束的范围每次都读。缓存最多 32 条，满了先丢过期的、再丢最旧的，元素（段加汇总）很多的答案不缓存；同一个键的并发请求等同一次读。快捷窗口的答案因此最多落后 30 秒：`window.to`（卡上还没结束的分段在这里结束）、部署此刻所在的卡（`cards`）、已发生的让出与唤醒数、节点及其 GPU 都按 30 秒前的值，页面本来就是每分钟刷新一次。汇总由同一次读出的分段算出，不多读存储；读取都是索引范围，不排序、不扫表。保留期之外的事件已被清理，更早的范围里只剩现存实例行能说明它们当时的状态。

泳道由实例记录与事件日志推导，移除实例时记录的 `INSTANCE_REMOVED` 事件（`kind` 为 `residency`，参数 `node_id`、`gpus`）说明它占过的节点与卡。语义与限制见[使用调度分析](../how-to/scheduling-center.md#驻留时间线)。

### 调度活动

`GET /api/v1/scheduling/activity?window=24h` 只读，按原因堆叠的调度活动与切换最频繁的卡。`window` 可选 `15m`、`1h`、`6h`、`24h`（默认）、`7d`，桶长依次为 1 分钟、1 分钟、5 分钟、15 分钟、1 小时；也可以用 `since`、`until`（RFC 3339，`until` 缺省为现在，晚于现在按现在算，范围至多 1825 天）给出自定义范围，服务端取能让桶数不超过约 200 的最短桶长（1、5、15、30 分钟，1、3、6、12 小时，1 天），且不短于范围开头所在那段数据的粒度：最近 24 小时按分钟，统计按小时保留期以内按小时，更早按天。响应缓存约 30 秒。

```json
{
  "from": "2026-10-30T12:00:00Z", "to": "2026-10-31T12:03:21Z", "bucket_seconds": 900,
  "reasons": [
    {"key": "idle_yield", "count": 120}, {"key": "rank_preemption", "count": 34},
    {"key": "timeslice_turn", "count": 410}, {"key": "operator_yield", "count": 2},
    {"key": "scheduled", "count": 8}, {"key": "placement", "count": 5}, {"key": "failure", "count": 3},
    {"key": "queued", "count": 17}
  ],
  "buckets": [{"start": "2026-10-30T12:00:00Z", "counts": [1, 0, 5, 0, 0, 1, 0, 0]}],
  "top_cards": [{"node_uuid": "5f0c…", "node": "gpu3", "gpu_index": 2, "switches": 61}],
  "beyond_retention": false
}
```

| 字段 | 含义 |
|---|---|
| `from`、`to`、`bucket_seconds` | 第一个桶的起点（按桶长对齐，可能略早于请求的起点；一天的桶按统计时区的日界对齐）、范围的终点、桶长（秒） |
| `reasons[]` | 全部原因，按堆叠顺序，带范围内的合计：`idle_yield`（驻留仲裁让闲置的占卡者让卡）、`rank_preemption`（排位更高的部署抢占可抢占的占卡者；没有写明原因的抢占也算在这里）、`timeslice_turn`（同级部署轮流使用，占卡者用满了它的时间片）、`operator_yield`（运维的让位唤醒，`YIELDED_FOR_WAKE`）、`scheduled`（定时计划的休眠、唤醒与改副本数）、`placement`（放置与迁移：平台把新副本放到节点上 `UNIT_PLACED`、把副本从运维排空的节点迁出 `NODE_DRAIN_MOVED`）、`failure`（副本重建、节点失联迁移及其回退与无处可迁、重试预算用尽、滚动重启停住、唤醒等位超时、自动指令失败）、`queued`（部署放不下 `DEPLOYMENT_UNSCHEDULABLE`、唤醒开始等位 `WAKE_WAITING`）。请求或恢复触发的唤醒（让位的另一半，已在让出的一侧计过，仍计入卡的切换）与运维指令不计入任何原因；节点失联后的迁移 `NODE_REPLACED` 属于 `failure` |
| `buckets[]` | 从 `from` 起每个桶一项（没有事件的桶也在），`counts` 与 `reasons` 同序 |
| `top_cards[]` | 范围内切换最频繁的至多 20 张卡，多者在前：`node_uuid`、`node`（节点显示名，节点已不存在时为空）、`gpu_index`、`switches`（卡上的让卡次数加唤醒次数，按事件涉及的实例当时所占的卡计） |
| `beyond_retention` | 范围开头早于统计按天保留期，那一段没有数据 |
| `recomputing_before_ms` | 可选（Unix 毫秒）：从旧版升级后，leader 仍在后台按天从事件日志重算调度活动历史时出现；此时间点之前的历史可能尚未重算完，完成后省略 |
| `local_merged_before_ms` | 可选（Unix 毫秒）：此时间点之前的部分更早历史来自升级前各成员本地 `stats.db` 的按项取最大合并（对应原始事件已过事件保留期），为 0 时省略 |

数据从哪来：事件写入时，store 把调度事件和实例的状态、休眠、移除事件交给内存汇总，每个事件只在它所在的那一分钟上加几个数（原因计数、所涉卡、部署的让出 / 被让 / 唤醒及其所在节点），实例状态的变化维护各部署至少一个副本醒着、以及有副本占卡的时间段，不为每个事件写库。内存保留最近约 25 小时；每个 leader 任期开始时按 `(kind, id)` 与实例索引从事件保留截止整点起回放窗口内的事件。每个整点过后，leader 将上一小时整小时幂等写入复制库的三张小时表（各原因的事件数、每张卡的切换数、每个共卡部署的醒着与存在秒数和让出 / 被让 / 唤醒），重写同一小时得到同样的行；任期结束时写入进行中的那一小时。小时表与天表按数据保留设置（`GET /api/v1/data-retention`）的 `stats_hourly_days` / `stats_daily_days` 保留（默认 31 天与 400 天），天表在一天结束后由 leader 从小时表汇总。读取时最近 24 小时只读内存，更早的部分读复制库的小时表或天表（按卡汇总走主键范围），不随事件日志的增长变慢，换主后历史连续。

### 调度记录

`GET /api/v1/scheduling/history` 只读，返回跨部署的调度事件，最新优先：

```bash
curl --fail-with-body -sS \
  "$API_URL/api/v1/scheduling/history?category=failure,manual&since=2026-10-27T00:00:00Z&limit=50" \
  -H "Authorization: Bearer $TOKEN"
```

```json
{"items":[
  {"id":812,"created_at":"2026-10-28T09:14:03Z","deployment_id":7,"deployment":"qwen","instance":"9b1e…","kind":"lifecycle",
   "code":"REPLICA_REBUILT","category":"failure",
   "params":{"replica":1,"attempt":2,"reason":"CUDA out of memory","node":"gpu-3","node_uuids":["5f0c…"]},
   "nodes":[{"uuid":"5f0c…","name":"gpu-3"}],
   "logs":{"instance":"9b1e…","from":1792919043000,"to":1792919703000}},
  {"id":810,"created_at":"2026-10-28T09:10:41Z","deployment_id":7,"deployment":"qwen","kind":"schedule",
   "code":"REPLICAS_CHANGED","category":"manual","params":{"from":1,"to":3,"actor":"alice"},"actor":"alice"}
]}
```

| 参数 | 含义 |
|---|---|
| `limit`、`before` | 同 `GET /api/v1/deployments/{id}/events`：`limit` 默认 100、上限 500；下一页传上一页最后一条的 `id` 作 `before` |
| `deployment_id` | 只看一个部署 |
| `category` | `auto`、`failure`、`manual`，可用逗号给多个；省略为全部 |
| `since`、`until` | RFC 3339 时间，含边界 |

| 响应字段 | 含义 |
|---|---|
| `id`、`created_at` | 事件 id（翻页游标）与 UTC 时间 |
| `deployment_id`、`deployment` | 部署及其名称；部署已删除时名称取自留下的记录并带 `deployment_deleted: true`，连名称都没有时省略 `deployment` |
| `instance` | 事件挂在某个实例上时的实例 UUID，否则省略 |
| `kind`、`code` | 事件类型（`schedule` / `automation`）与事件码 |
| `category` | `auto`：平台按设置或计划自己动手；`failure`：出了问题，平台在应对或已放弃；`manual`：运维下的指令 |
| `params` | 事件码的参数，同部署时间线；报告失败尝试的条目（`REPLICA_REBUILT`、`UNIT_RETRY_EXHAUSTED`）在 `failure` 带该尝试的结构化失败原因，形状同实例的 `runtime_failure` |
| `actor` | 下指令的用户名；只有 `manual` 事件、且请求带身份时才有，也在 `params.actor` 里 |
| `nodes` | 事件涉及的节点 `[{uuid?, name}]`，按顺序取第一个有结果的：事件参数里记下的节点（`node_uuids`；较早事件的 `node` 是节点 UUID 或名称，`nodes` 是名称），事件提到的实例（`instance`、`instances`，或事件所在的实例）现在所在的节点；都没有时省略整个字段。只有服务端仍认识的节点带 `uuid`（界面据此打开节点抽屉）；节点已不存在时 `name` 是 UUID 的前 8 位，较早事件只记了名称的就用这个名称。整页的节点一次查询得出 |
| `target` | 事件为之动作的部署 `{id, name?, deleted?}`，即 `params.for_deployment`（例如让卡时让给的那个部署）；没有则省略整个字段。部署已删除时带 `deleted: true`，名称取自留下的记录，连名称都没有时省略 `name`。界面据此在部署名之外再显示一个可点击的让卡对象 |

哪些事件码属于调度记录、各属哪一类，由 server 一处决定：

| 类别 | 事件码 |
|---|---|
| `auto` | `AUTO_SLEEP`、`AUTO_WAKE`、`AUTO_SCALE`、`WAKE_WAITING`、`WAKE_WAIT_TIMEOUT`、`SCHEDULE_ACTION_FAILED`、`SCHEDULE_ACTION_SKIPPED`、`YIELDED_FOR_WAKE`、`RESIDENCY_OVERLAP`、`UNIT_PLACED`、`NODE_DRAIN_MOVED` |
| `failure` | `NODE_REPLACED`、`NODE_REPLACE_REVERTED`、`NODE_REPLACE_NO_CANDIDATE`、`WAKE_NOT_LANDED`、`REPLICA_REBUILT`、`UNIT_RETRY_EXHAUSTED`、`DEPLOYMENT_UNSCHEDULABLE`、`DEPLOYMENT_ROLLING_STALLED` |
| `manual` | `REPLICAS_CHANGED`、`REPLICA_RESTARTED`、`UNIT_RETRIED`、`DEPLOYMENT_RESTARTED`、`DEPLOYMENT_ROLLING_RESTARTED`、`SLEEP_ORDERED`、`WAKE_ORDERED` |

运维通过接口下的指令会在部署时间线记一条事件并带 `params.actor`：

| 事件码 | 何时记 | 主要参数 |
|---|---|---|
| `REPLICAS_CHANGED` | `PUT /deployments/{id}/replicas` 或 `PUT /deployments/{id}/pd` 改变了副本数（数量没变不记）。与同名的 409 错误码无关 | `from`、`to`，PD 另有 `role` |
| `SLEEP_ORDERED` | 部署、PD 角色或单个副本被下达休眠 | `level`、`mode`、`scope`（`deployment` / `role` / `replica`）、`role`、`instances` |
| `WAKE_ORDERED` | 唤醒让至少一个实例开始唤醒；全部在等位的唤醒不记（有 `WAKE_WAITING`） | `instances` |
| `DEPLOYMENT_RESTARTED`、`DEPLOYMENT_ROLLING_RESTARTED`、`REPLICA_RESTARTED`、`UNIT_RETRIED` | 重启与重试 | 各自原有参数 |

平台自己的动作（控制器、自动化）不带 `actor`。

控制器在失败的副本重建时记 `REPLICA_REBUILT`（部署时间线，`kind` 为 `schedule`），每次重建一条，数量受重试预算限制（见[修复后重试](../how-to/troubleshooting.md#修复后重试)）；预算用尽时记 `UNIT_RETRY_EXHAUSTED`（`attempts`、`reason`，以及同样含义的 `failure`）：

| 参数 | 含义 |
|---|---|
| `replica` | 副本序号，从 1 起 |
| `role` | PD 部署的角色 |
| `attempt` | 这是第几次尝试 |
| `reason` | 上一次尝试失败的消息，超过 200 个字符截断；是 `failure` 的英文 fallback |
| `failure` | 上一次尝试的结构化失败原因（形状同实例的 `runtime_failure`），界面按它的码显示；它的 `message` 即上面截断到 200 个字符的 `reason`；尝试行没有结构化原因（老 agent 上报）时省略 |
| `node` | 新一次尝试的 leader 所在节点名称 |
| `node_uuids` | 同一节点的 UUID（列表） |

调度记录收录的事件在写入时带 `node_uuids`（事件涉及的节点 UUID 列表）：提到实例的事件记这些实例当时所在的节点，控制器的节点事件记它涉及的节点（迁出与迁入、失联、前后两次放置、失败尝试所在）；`DEPLOYMENT_UNSCHEDULABLE` 用已有的 `node`（节点 UUID）。对整个部署下的指令（定时休眠、改副本数、滚动重启）不带。逐码说明见[使用调度分析](../how-to/scheduling-center.md#时间线事件)。

读取走 `instance_events` 的 `(kind, id)` 索引，按事件类型各取一页再合并，不扫描整张时间线。

### 普通部署的副本调整

`PUT /api/v1/deployments/{id}/replicas` 用于调整普通部署的副本；多机与单机部署使用不同的请求体。

**手动放置的多机部署**提交期望的全部副本：`{"units":[{"node_uuid":"<leader>","followers":[{"node_uuid":"..."}]}]}`。

- 每个副本恰好有 `nnodes` 个 rank，且各在不同的已知节点，否则报 `REPLICA_UNIT_RANKS` / `REPLICA_UNIT_NODE`。
- 不能指定 GPU，否则报 `REPLICA_UNIT_GPUS`。
- 不同副本的 leader 不能在同一台节点，否则报 `REPLICA_LEADER_SHARED`；原因是 leader 监听部署的 master 端口。
- 同一节点上列出的所有 rank，不论属于哪个副本，所需 GPU 总数不能超过该节点的卡数，否则报 `REPLICA_UNIT_GPUS_INSUFFICIENT`。
- 新增或换了节点的副本还须在线（`REPLICA_UNIT_NODE_OFFLINE`）、满足部署的节点条件（`REPLICA_UNIT_REQUIREMENTS`），且各 rank 是同一 GPU 厂商（`REPLICA_UNIT_VENDOR_MISMATCH`）。已列出且节点与顺序都不变的副本原样保留，不因节点掉线或标签变化而挡住整个列表的修改。
- 换了首个副本的 leader 时，部署上存的 master 地址随之清空；每个副本在自己 leader 的参数网络地址上汇合。
- 从列表去掉的副本排空后退役；新副本各自成组，在自己的 leader 上汇合。响应的 `units` 列出当前副本及其重试情况。

**自动放置的多机部署**（`placement_mode` 为 `auto`）提交副本数：`{"replicas":N,"place_on":["<node uuid>"],"remove":["<uuid>"]}`，不带 `units`（带了 `units` 则按上面的列表原样写入）。

- 增加副本时，服务端按放置策略为新副本挑节点（同一副本内同计算网络、同 GPU 架构，每台有一个 rank 的空闲卡，leader 不与其他副本的 leader 同节点），写进该部署的副本列表；规则同[创建时挑节点](../how-to/multi-node-inference.md#创建时怎样挑节点)。
- `place_on` 可选，只在增加副本时使用：按顺序给新副本的 rank 指定节点（第一个新副本的 rank 0…N-1，再是下一个的），可以只给一部分，其余由服务端补。个数多于新增副本的 rank 总数 400 `REPLICAS_PLACE_ON_TOO_MANY`（`params.count`、`maximum`）；所写节点凑不成能放下的副本 409 `REPLICAS_PLACE_ON_REFUSED`（`params.node`、`reason` 为 `no_group`）；没有任何一组放得下 409 `UNIT_PLACEMENT_NONE`。
- `remove` 只在减少副本时使用，增加副本时带上返回 400 `REPLICAS_REMOVE_TOO_MANY`（`params.maximum` 为 0）。
- 减少副本时，`remove` 里的实例所在的副本先去掉（不属于本部署 400 `REPLICAS_REMOVE_INVALID`，多于减少的个数 400 `REPLICAS_REMOVE_TOO_MANY`），不写则去掉最后加入的；至少保留 1 个副本，否则 400 `REPLICAS_TOO_FEW`。

**单机部署**提交副本数：`{"replicas":N,"remove":["<uuid>"]}`。

- `place_on` 可选，仅增加副本时使用：节点 UUID 列表，新副本先在这些节点启动，只管第一次放置，提示保存在 server 内存里。个数多于新增的副本数 400 `REPLICAS_PLACE_ON_TOO_MANY`（`params.count`、`maximum`）；某节点不可用 409 `REPLICAS_PLACE_ON_REFUSED`（`params.node`、`reason`：`unknown`、`offline`、`cordoned`、`requirements`、`no_room`，视情况带 `detail` 或 `code` / `params`）。
- `remove` 可选，指定缩容时移除哪些实例的副本。这些副本进入 `draining`，处理完请求后退役；不指定时由服务端选择，先选未就绪的，再选最新创建的。
- 数量必须满足 1 ≤ N ≤ 部署的 `max_replicas`（当前 1024），否则报 `REPLICAS_TOO_FEW` / `REPLICAS_TOO_MANY`。
- 手动放置并用 `placement.gpus` 钉了整卡的单机部署，每个副本都要用这些卡里的 TP×PP 张；扩到这些卡同时放不下的副本数时返回 400 `PINNED_GPUS_TOO_FEW`（`params.gpus`、`per_replica`、`replicas`、`maximum`），缩容不受限制。设了 dGPU 显存上限的部署，以及节点厂商按显存份额共卡的（如 Apple），一张卡能放多个副本，不受这条限制。
- `remove` 多于减少的副本数时返回 400 `REPLICAS_REMOVE_TOO_MANY`；指定的实例没有在承担本部署的副本时返回 400 `REPLICAS_REMOVE_INVALID`。
- 副本数或指定的实例在请求期间已被改动，例如并发扩缩或实例刚失败：409 `REPLICAS_CHANGED`，不写入任何改动。

**两种请求共用的错误条件：**

- 请求体与部署形态不符（PD、手动放置的多机传数量、单机传列表、手动放置的多机带 `place_on`）：400 `REPLICAS_BODY_SHAPE`。
- 部署正在删除：409 `DEPLOYMENT_DELETING`。
- 多机部署的副本列表在请求期间已被别的写入改动（并发的调整、定时计划、节点失联后的重新放置）：409 `REPLICAS_CHANGED`，不写入任何改动，重新读取后再提交。
- 整台服务端受限（只读或锁定）时，只有单机部署减少副本照常可用：请求体是 `{"replicas":N}`（可带 `remove`），N 至少为 1 且小于现在的副本数。扩容、副本数不变、带 `place_on` 或 `units`、多机部署（PD 部署除外，见下）的任何调整，以及读不出或解码不了的请求体，都返回 403 与限制的码（`PLATFORM_READ_ONLY` / `PLATFORM_LOCKED`，或设限模块给的说明），不写入任何改动（[ADR 0091](../adr/0091-reducing-writes-under-a-platform-limit.md)）。受限时，请求体是数量的请求仍先按部署本身判断，与不受限时相同：部署不存在返回 404，正在删除返回 409 `DEPLOYMENT_DELETING`，PD 部署返回 400 `REPLICAS_BODY_SHAPE`，都不返回 403；PD 部署用 `PUT /api/v1/deployments/{id}/pd` 调整角色，受限时它按改动拒绝。

### 评估与创建的配置字段

`POST /evaluate` 与 `POST /api/v1/deployments` 共用部署配置请求；评估结果不预留资源。配置字段如下：

| 字段 | 语义 |
|---|---|
| `quick_params` | 按 `/engines` 参数字典声明的类型提交值；显式 `false` 与省略不同。引擎对外的模型名写在 `served_name`，`quick_params.served_model_name` 回 400 `REQUEST_FIELD_MISPLACED`（`params.field` 为该键的路径，`params.use` 为 `served_name`）；评估、创建与编辑同样拒绝。旧版本经编辑存下了这个键的部署，draft 里看不到它，编辑时用 `quick_params_unset: ["served_model_name"]` 去掉，引擎改按 `served_name` 对外；创建时这样写回 400。参数字典和启动配置都没有的键（拼错的键名、字典没有收录的引擎参数如 vLLM 的 `block_size`）回 400 `REQUEST_FIELD_UNKNOWN`，`params.field` 为该键在请求体里的路径（如 `quick_params.block_size`，编辑请求里是 `deployment.quick_params.block_size`），有多个时报按键名排序的第一个；评估在 `errors` 里报在同一路径上。字典没有收录的引擎参数写在 `extra_args`。旧版本存下了这类键的部署，draft 里看不到它，原样写回不受影响。编辑请求里两个码的路径写法目前不同：`REQUEST_FIELD_UNKNOWN` 报请求体里的完整路径 `deployment.quick_params.<key>`，`REQUEST_FIELD_MISPLACED` 报不带 `deployment.` 的 `quick_params.served_model_name`（`params.use` 同样不带） |
| `quick_params_unset` | 本次明确关闭或清除的参数 key 数组，从存储配置、模板与默认层移除；若同一请求又在 `quick_params` 或 `extra_args` 里给出该键，返回 400 `LAUNCH_CONFIG_UNSET_CONFLICT`；不写入持久化配置 |
| `quick_params_no_inherit` | 本次不从模板或字典默认值继承的参数 key 数组（编辑或克隆表单里原部署未设置的空白项）；若同一请求在 `quick_params` 或 `extra_args` 中显式声明了该键，则以请求声明为准，不报冲突；不写入持久化配置 |
| `placement_mode` | `auto` 由服务端选择节点，`manual` 使用显式节点；省略时，单机请求没有指定节点（`node_uuid`、PD 单元）则按 `auto`，其余按 `manual`；创建与评估同一规则。单机：只是请求里的说法，部署不存这个字段，手动放置存为节点条件 `gpuworks.ai/node: [node_uuid]`；自动放置的创建可以不带 `node_uuid`，服务端先按评估同样的规则挑一台再照常创建，没有节点放得下时返回 409 `AUTOMATIC_PLACEMENT_UNAVAILABLE`（`params.candidates` 为候选节点数，`reasons` 为各候选的原因码），带了评估选中的 `node_uuid` 则照旧复核，资源变化时返回 `AUTOMATIC_PLACEMENT_STALE`。多机与 PD：`auto` 时服务端在创建时为请求没写的 rank 或单元挑节点（见[自动放置多机与 PD 部署](#自动放置多机与-pd-部署)），部署保存为自动放置，详情的 `placement_mode` 为 `auto` |
| `target_vendor` | 评估与创建使用同一加速器厂商；存为节点条件 `gpuworks.ai/vendor`。未给时创建按落点节点的厂商补上；自动放置且 `image` 是镜像目录里能推出厂商的镜像时，未给即取该镜像的厂商，给了别的厂商（这里或 `node_requirements`）400 `NODE_REQUIREMENTS_INVALID`（ADR 0019，2026-12-04 修订） |
| `node_requirements` | 节点条件：`{"<key>": ["<value>", …]}`，同一键的多个值是「其中之一」，不同键「同时满足」。键可以是节点标签，也可以是系统标签（见上「节点标签」）；保留域里不是上表系统键的一律拒绝（拼错的键不会悄悄匹配 0 台），`gpuworks.ai/vendor` 只能有一个值，网络键的值是网络 ID 或 `management`。多机与 PD 部署逐 rank 列节点，不接受 `gpuworks.ai/node`。错误 `NODE_REQUIREMENTS_INVALID`；所选节点不满足 `NODE_REQUIREMENTS_UNMET`（`params.detail` 写明哪个键） |
| `yield_policy` | 出让策略，对象，形状同 `PUT /deployments/{id}/yield-policy` 的请求体（`policy` 加参数）；省略按 `never`。`never` 以外的策略要求 `sleepable`，策略不是 `never` 还要求单机部署，否则 400 `YIELD_POLICY_INVALID` / `SLEEP_NOT_ENABLED` / `YIELD_POLICY_SHAPE`。评估按它计算放置：按出让策略共卡的部署睡着时，对不与它共卡的部署仍按全量占用 |
| `placement_strategy` | `spread` 或 `binpack`，随部署保存；其它值 `PLACEMENT_STRATEGY_INVALID`。没写时单机是 `spread`，多机与 PD（不论自动还是手动）是 `binpack` |
| `placement.gpus`、`placement.tp`、`placement.pp` | 明确的物理 GPU 索引；TP、PP 是整个部署的并行度（每节点 TP × PP ÷ `nnodes` 张卡，必须整除）。`placement` 只接受 `gpus`、`gpu_indexes`（旧客户端回显计划用的写法，不算运维选卡）、`tp`、`pp`、`pd`、`units`，其他键（如 `placement.nnodes`）回 400 `REQUEST_FIELD_UNKNOWN`；`tp`、`pp` 必须是整数（小数或字符串回 400 `REQUEST_FIELD_TYPE`，`params.expected` 为 `integer` 或 `number`），写了就至少为 1，GPU 索引至少为 0，否则回 400 `PLACEMENT_NUMBER_INVALID`（`params.field`、`value`、`minimum`；评估挂在该字段上），不会按未给处理。同一张卡在一个列表里（`placement.gpus`、`gpu_indexes`，或多机、PD 某个单元某个 rank 的 `gpus`）写了两次，回 400 `PLACEMENT_GPU_DUPLICATE`（`params.field` 为第二次出现的路径，`params.gpu` 为卡号）；存量行里重复的卡号按一张读。手动放置写了 TP 又钉了卡时（自动放置的卡由调度器挑，不算钉卡；PD 各角色按 PD 的规则），并行度必须与钉的卡相符，否则回 400 `PLACEMENT_PARALLEL_CARDS_MISMATCH`（`params.field` 为 `placement.tp`，另有 `tp`、`pp`、`dp`（启动配置的数据并行度，未写为 1）、`gpus`（每节点钉的卡数）、`nnodes`、`required`（TP×PP×DP）、`pinned`（钉的卡总数））：多机时 TP×PP×DP 必须等于每节点钉的卡数 × `nnodes`，每张钉的卡都跑一个 rank；单机时钉的卡是各副本取卡的池，不是预留：一个副本所需的 TP×PP×DP 张不超过钉的卡数即可，可以多钉备用的卡，能放几个副本由 `PINNED_GPUS_TOO_FEW` 判断。评估、创建与改动放置或启动配置的编辑按同一条规则判断。推理模板的放置规则只接受固定的每节点卡数、而所写的卡数（TP×PP×DP ÷ `nnodes`，未写 TP 时为钉的卡数）不在其中时，创建回 400 `PLACEMENT_GPU_COUNT_REJECTED`（`params.field` 为 `placement.tp` 或 `placement.gpus`，`requested` 为每节点卡数，`accepted` 为规则在该节点这种卡上接受、且不超过 `node_gpus` 的卡数，`node_gpus` 为该节点上符合模板 GPU 要求、且与所判定的卡显存相同的卡数，`node`、`detail` 为判定的节点与规则原文；多台节点都被规则拒绝时，优先报有可接受卡数的节点，其中可一起用的卡最多的那台，与节点顺序无关）；规则接受的卡数都超过 `node_gpus` 时改回 400 `PLACEMENT_GPU_COUNT_EXCEEDS_NODE`（参数相同，`accepted` 为规则接受的全部卡数）。评估把同一个码挂在该字段上；规则不论几张卡都不接受时仍是 `DEPLOYMENT_NEVER_FITS`。TP、PP 写在 `placement` 里，`quick_params.tensor_parallel_size`、`quick_params.pipeline_parallel_size` 回 400 `REQUEST_FIELD_MISPLACED`（`params.field` 为该键的路径，`params.use` 为 `placement.tp` / `placement.pp`）。多机手动放置钉了卡而未给 TP 或 PP 时，按钉的卡推出（每节点钉的卡数 × `nnodes` 张卡）；未钉卡且未给 TP 或 PP 时，按模型和各节点当前空闲的卡试算，每节点按 1、2、4、8 张翻倍试算，再试节点的全部卡，给了 TP 时试每一个能得出该 TP 的卡数，推荐放得下的最少卡数：同样卡数优先每节点一个流水线阶段，模板有放置偏好时偏好优先，KV 估算装不下上下文的组合排在最后；没有可行组合时评估与创建都返回 `DISTRIBUTED_PARALLELISM_UNAVAILABLE`（`params.node` 为拒绝的节点，`params.reason` 为调度器原因码或 `no_layout`，`params.reason_params` 为该原因自带的参数；评估把它挂在留空的 TP 或 PP 上），不会排队等卡；模型权重大小未知时取默认值：每节点一个流水线阶段、TP 取所选节点中最少的 GPU 数。TP、PP 都给时按固定配置校验，卡暂时不够可以排队。生效值写回 placement；单机未给 TP 时由调度器按 PP 的整数倍挑卡（TP = 卡数 ÷ PP），自动放置同样按所填 TP、PP 选节点；评估在 `parallelism`（`tp`、`pp`、`nodes`、`gpus_per_node`）中返回生效值，`form_values.tp/pp` 不回显手动多机推荐的留空项；多机评估与手动放置的 `acquisition.nodes` 逐节点给出获取预估 |
| `routing_policy` | 多副本网关策略：`least_request`（默认）、`prefix_affinity` 或 `failover`；不属于引擎启动参数 |
| `tokenize_enabled` | 网关是否把 `/v1/tokenize`、`/v1/detokenize` 转给该部署（见 [OpenAI 兼容网关](openai-gateway.md#分词tokenize)）：省略为开启，`false` 关闭；与引擎无关，引擎不提供时由引擎自己回错 |
| `priority_scheduling` | 引擎是否按请求优先级调度（见[请求优先级](../explanation/request-priority.md)）：省略时，最终有效的 LLM 入口及参数允许就开启，否则关闭；显式 `true` 而不允许时创建与编辑回 400，码为拒绝原因（`PRIORITY_SCHEDULING_ENGINE_UNSUPPORTED`、`PRIORITY_SCHEDULING_LAUNCH_UNSUPPORTED`、`PRIORITY_SCHEDULING_PD_UNSUPPORTED` 或 `PRIORITY_SCHEDULING_POLICY_CONFLICT`，`params.field` 为 `priority_scheduling`）。编辑省略时保持原值（参数不再允许时关闭）；修改需要重建副本 |
| `health_check`、`health_check_threshold_sec` | 服务的健康检查（见下「健康检查」）：`health_check` 省略时，模型提供 chat、completions、embeddings、rerank 或 System One 决策就开启，否则关闭；显式 `true` 而模型都不提供时创建回 400 `FIELD_INVALID`。阈值 1–600 秒，省略或 0 为 60，越界时评估给字段错误、创建回 400，码均为 `FIELD_INVALID` |
| `start_timeout_sec` | 本部署实例的启动健康检查预算（秒）：实例启动后等引擎健康检查通过的最长时间。省略或 0 表示自动预算（集群默认 → 模板档位的 `start_timeout_sec` → 引擎等待上限抬高，见[启动等待上限](deployment-launch-sources.md#启动等待上限)），填了值则取代自动预算；须在 60–86400，越界时评估给字段错误、创建回 400，码均为 `FIELD_INVALID`。随部署保存，部署详情里有值时返回同名字段；值在实例创建时定下，修改只影响之后启动的实例 |
| `container_resources` | 本部署自己的容器上限 `{cpu_millis, memory_bytes}`：CPU 为毫核（CFS 配额，不是绑核），内存为字节；每项 `0` 沿用模板档位、再沿用站点默认，`-1` 明确不限，正数即上限，小于 `-1` 时评估给字段错误、创建与编辑回 400，码均为 `CONTAINER_LIMIT_INVALID`（`params.resource` 为 `cpu` 或 `memory`）。创建时省略即两项都沿用；编辑时省略保持部署现有的值，写了就整体替换。随部署保存，draft 里有值时返回；值在容器创建时定下，修改是重启类变更。解析规则见[容器 CPU 与内存上限](deployment-launch-sources.md#容器-cpu-与内存上限) |

`quick_params.enforce_eager` 保留三态：省略继承模板或引擎默认，`false` 明确关闭并覆盖模板开启值，`true` 明确开启；评估的 `form_values`、再次评估与创建保留这个选择。vLLM 的 eager 参数是 `--enforce-eager`，SGLang 是 `--disable-cuda-graph`。

实例及评估响应的 `start_timeout_sec`、`start_timeout_source`、`engine_start_timeout_sec` 和 `start_timeout_conflict` 报告实际预算及冲突；`start_timeout_source` 是决定它的那一步：`cluster`、`template`、`engine` 或 `deployment`（见[启动等待上限](deployment-launch-sources.md#启动等待上限)），旧实例未记录来源时省略。`startup_estimate` 仅提供基础公式的粗略估算：`method=weight_reference` 时，`estimated_seconds = weight_bytes / (reference_mib_per_sec × 1024 × 1024) + initialization_seconds`，参考加载速率为 `512 MiB/s`；综合初始化余量按有效引擎/模式选择：SGLang `240 秒`、普通 vLLM `300 秒`、最终命令明确含 `--omni` 的 vLLM `420 秒`。这些是项目的粗略参考档，不是论文系数或节点实测；不按运行时、GPU 数或 eager 配置推断额外加减项。缺少权重时 `method=missing_weight`，不支持的配置为 `unsupported`；未知时省略数值估算及参考参数，不返回零来表示未知。估算不调整启动预算。实例 `measured` 中可选的 `StartupSeconds`、`StartupTimeoutSeconds`、`ModelLoadingSeconds`、`CompilationSeconds`、`GraphCaptureSeconds` 分别是成功健康等待、未就绪下界及日志明确耗时，彼此不能直接相加。

### 健康检查

开启后，服务端每分钟经网关发送一个最小请求，按网关策略选副本并等待至阈值。
模型同时声明 chat 和 rerank 时，健康检查优先使用 rerank，因为重排模型的对话模板可能要求同时提供查询和文档。
其他组合按 chat、completions、embeddings、System One 决策、rerank 的顺序选择第一个已声明的操作。

chat 和 completions 输入 `1`，设置 `max_tokens:1`。embeddings 输入 `1`。System One 对状态 `1` 问一个是非问题。
rerank 向声明的 `/v1/rerank` 或 `/rerank` 发送 `{"query":"1","documents":["1"]}`，网关补上 `model`。

- 只报告结果，不重启或摘除副本；没有醒着且运行中的副本时不发送。
- 并发上限按每次派发批次计算：常规轮次与恢复探测的批次各最多同时执行 32 个检查，两个批次可以重叠。同一部署跨批次最多有一个已排队或在途检查，不会重复派发。
- 网关不计入请求数、token、TTFT/TPOT，不保存请求记录，也不刷新最近请求时间。
  引擎自己的指标仍可能计入这些请求。
- 仅在内存保留最近 10 次结果；重启服务端后一分钟内重新产生结果。

部署详情、列表与监控服务页的 `health` 字段如下：

| 字段 | 语义 |
|---|---|
| `status` | `ok`（阈值内回复）、`timeout`（阈值内没回复）、`failed`（回复了错误，或网关连不上副本）、`off`（未开启）、`no_replica`（没有可检查的副本，未发送；最近一次检查回复正常、但现在已没有就绪副本时也是它，那次检查仍在 `last`）、`pending`（已开启、还没检查过；或上次检查在没有就绪副本时得到 `no_replica` 或 `failed`、现在已有就绪副本：检查器约每 10 秒运行恢复轮次；如果该部署已有排队或在途检查，会去重并留待后续轮次处理。结果出来前是它，那次检查仍在 `last`） |
| `threshold_sec` | 阈值 |
| `last` | 最近一次检查 `{at_ms, seq?, member_id?, status, latency_ms, http_status?, instance_uuid?, message?}`：`seq` 是本检查器生命周期内该部署严格递增的检查序号（墙上时钟跳回时仍可区分新旧），`member_id` 是执行检查的集群成员 ID（单机模式省略），`instance_uuid` 是回复它的副本，`message` 是错误回复的开头或没有回复的原因；超时的 `latency_ms` 记为阈值；没有时为 `null` |
| `recent` | 最近至多 10 次检查，旧的在前 |
| `recent_mean_ms`、`recent_ok` | 其中阈值内回复的平均耗时与次数；没有时为 `null`、`0` |

### 自动放置多机与 PD 部署

多机和 PD 的创建、评估请求写 `placement_mode: "auto"`，由服务端为请求没写的 rank 或单元挑节点；省略或写 `manual` 时节点由请求给出（省略按 `auto` 只适用于单机）。

多机请求（`nnodes` > 1）：

```json
{
  "model_id": 3, "nnodes": 2, "placement_mode": "auto",
  "placement": {"tp": 8, "pp": 2},
  "node_uuids": ["<node uuid of rank 0, optional>"]
}
```

- 必须有 `placement.tp`，否则 400 `AUTO_PLACEMENT_TP_REQUIRED`；每台节点需要的空闲卡数是 TP × PP ÷ `nnodes`。
- `node_uuids` 可省略，也可以只给前几个 rank 的节点（多于 `nnodes` 个 400 `DISTRIBUTED_NODE_COUNT`），其余在这些节点所在的计算网络、GPU 架构里补；给的节点不在同一计算网络、同一架构里时按没有一组放得下处理（409 `UNIT_PLACEMENT_NONE`）。
- 多机仍只支持 1 个副本（`replicas` 为 1），其后用 `PUT /replicas` 按副本数扩容（见[普通部署的副本调整](#普通部署的副本调整)）。

PD 请求（`placement.pd`）：单元可以不写 `node_uuid`，写了的单元留在原处，平台只补没写的；自动补的单元不钉卡（`gpus` 由调度器启动时挑）；已经写了节点的单元要用的卡，在为其他单元挑节点时先扣掉。某个角色没写节点的单元带 `followers` 时 400 `AUTO_PLACEMENT_PD_MULTI_NODE`（`params.role`）：自动放置的单元必须一台节点放得下。`PUT /deployments/{id}/pd` 增加单元同理，新单元可以不写节点。

挑选规则（多机以一个副本为单位，PD 以整个部署为单位；只在在线、可调度、满足节点条件且有空闲卡的节点里挑）：

1. 一个副本内（PD 是整个部署内）的节点同一张计算网络、同一种 GPU 架构；PD 已有单元时，新单元加入它们所在的网络和架构。
2. 组之间：RDMA 网络（主机 RDMA、加速器 RDMA）优先于以太网，再看已有模型文件的节点多的组。
3. 组内：已有模型的节点优先，再按 `placement_strategy`（没写时多机与 PD 是 `binpack`）：`binpack` 取空闲卡最少但够用的，`spread` 取最多的，最后按节点编号定。PD 在 `binpack` 下，一台节点放得下全部单元就都放这一台；`spread` 下 prefill 与 decode 尽量不在同一台。

没有一组放得下返回 409 `UNIT_PLACEMENT_NONE`，`params` 为 `nodes`（节点总数）、`unmet`（不满足节点条件）、`cordoned`、`offline`、`busy`（空闲卡不够）、`no_network`（没有可用的计算网络）、`no_peer_memory`（PD 模式经 RDMA 传 KV 而节点未加载 peer memory 模块）、`largest`（最大的一组有几台）；PD 模式经 UCX 传 KV、参数网络不是主机 RDMA、且有节点内核会让 UCX 卡住（见节点的 `ucx_netlink_hang`）而被跳过时另有 `ucx_netlink_hang`（个数）与 `ucx_netlink_nodes`（前几个节点名），否则没有这两个字段。PD 模式经 RDMA 传 KV、且有节点因未加载 peer memory 模块被排除时，改为 409 `PD_PEER_MEMORY_NONE`（`params`：`mode`、`nodes`、`no_peer_memory`、`module`、`fix` 修复命令）；手动放置到这样的节点返回 `PD_PEER_MEMORY_MISSING`（`mode`、`role`、`node`、`module`、`fix`、`state`）。评估对这些失败不返回 HTTP 错误，而是 `ok=false`、`errors[]` 里 `field` 为 `placement_mode`，响应带 `auto_placed: true`。

评估成功时响应带 `auto_placed: true`，预览按此刻挑中的节点算；创建时重新挑一次，所以两次的节点可能不同；创建不提交评估选中的节点，也就没有单机自动放置那样的 `AUTOMATIC_PLACEMENT_STALE`，资源在评估后被占走时，由单元启动时的重新挑选处理。部署保存的是挑中的节点（写在多机的 `node_uuids` 或 PD 的单元里），详情的 `placement_mode` 为 `auto`。

单元启动时，控制器按当前空闲卡试算它的节点：节点都在线且放得下就启动；节点已停止调度、不满足节点条件或会被调度拒绝（卡被其他部署占了）时，只把这些 rank 换到别的节点并记 `UNIT_PLACED`（`params`：`unit`（从 1 起）、`role`、`from`、`to`（按 rank 的节点名）、`reason`）；没有地方可去时保留节点继续等待，约每分钟重试。离线节点归换节点，被驱逐的节点归驱逐，与放置方式无关。手动放置的单元不做这件事，钉住的卡（PD 单元或单机副本）被其他部署占着时调度原因是 `pinned_gpus_unavailable`（`params`：`node`、`gpus`、`holders`，`holders` 每项是 `deployment` 与实例状态 `state`，只点名本部署所在租户的占卡者；别的租户的按部署计数在 `other_tenants`，没有时不出现）。

`PUT /deployments/{id}/placement-mode` 在自动与手动之间切换；已有部署都是手动。

Mooncake RDMA 的节点约束

| 错误码 | 参数 | 含义 |
|---|---|---|
| `PD_MOONCAKE_RUNTIME` | mode, node, runtimes | 节点运行时不支持该模式 |
| `PD_RDMA_ENDPOINT` | node, network | 所有 Mooncake RDMA 模式都要求节点在所选网络上有可路由地址和 HCA |

### 评估请求与获取预估

部署请求不选择镜像或模型从哪里来（[ADR 0048](../adr/0048-pull-settings.md)）：`model_source` 只有 `{storage_id, provider}`，前者是节点取模型时保存到的存储，后者是运行模板的哪家权重来源（`huggingface` / `modelscope`）。`acquisition.nodes[]` 对请求指定的节点（手动放置或多机，按 rank 顺序）给出预估，只是预估，节点启动时会重新判断：

| 字段 | 语义 |
|---|---|
| `image_plan` | `present` 节点已有；`copy` 同步组内的 `image_copy_from` 节点复制；`pull` 从 `image_pull_refs` 拉取：前 `image_pull_fixed` 个是来源规则的替代地址，按顺序先试，其余是镜像自己的副本（`image_pull_ranked` 为真时由节点按探测延迟决定先后）；规则让该节点无处可拉时带 `image_pull_error`（`{code, params, message}`，code 一般为 `IMAGE_SOURCE_FORBIDDEN`，params 含 `node`、`route`） |
| `weights_plan` | `present` 已有；`copy` 从 `weights_copy_from` 节点复制；`storage` 从共享存储 `weights_storage` 读取或缓存；`download` 从 `weights_provider` 下载 |
| `image_cached`、`image_cache_reason`、`weights_present` | 镜像是否已缓存（未知时带原因）与模型是否已在节点上 |

单机自动放置在调度器选出节点之前不逐节点预估，调度后由选中的节点自己获取。多机与 PD 的自动放置在评估里先按此刻挑中的节点处理，与这些节点是手动写出的一样。

`acquisition.components[]` 对模板里主模型以外的每个组件（单独发布的文本编码器、投机解码草稿模型等）给出目标节点的获取预估，创建部署按同一份规划行事（[ADR 0062](../adr/0062-template-components-follow-the-primary-storage.md)）：

| 字段 | 语义 |
|---|---|
| `name`、`role`、`model`、`size_bytes` | 组件名、角色、模型（仓库 ID）与模板声明的大小；[按 rank 拆分](inference-catalog-spec.md#按-rank-拆分的权重)的组件每个 rank 一项，`model` 带该 rank 的子目录（如 `org/repo/rank1`），`size_bytes` 是一个 rank 的大小，`nodes` 只计该 rank 的节点 |
| `plan` | `ready` 目标节点都已有；`shared_download` 创建时由一个节点下载一份到共享存储 `storage`（`storage_id`），目标节点读这一份，`follows_primary` 为真表示请求没选「保存到」、这是主模型所在的共享存储；`node_download` 缺它的节点各自下载到自己的存储 |
| `nodes`、`ready_nodes` | 目标节点数与已经读得到它的节点数 |

创建部署真正发起组件写入时，时间线记 `DEPLOYMENT_COMPONENT_DOWNLOAD`，含 `component`、`model`、`bytes`、`storage`、`node`（写入节点）、`follows_primary`。

硬件能力不满足时，装配返回 `ACCELERATOR_FEATURE_UNSUPPORTED`（`vendor`、`feature`）；AMD 最终放置未分配设备时返回 `ACCELERATOR_DEVICE_SELECTION_REQUIRED`。自动放置在选卡尚未完成时不触发后者。候选节点的硬件或运行时限制以结构化拒绝返回；混合厂商节点按模板匹配后的候选卡判断。

### 评估的字段错误（`errors[]`）与 `ok=false` 语义

当 vLLM 的最终命令带有 `--omni` 时，评估按所选镜像返回 `warnings[]`。目录明确声明缺少扩展时，提示为 `VLLM_OMNI_MISSING`（`severity: "error"`）；声明未知时为 `VLLM_OMNI_UNVERIFIED`（`severity: "warning"`）。两项提示都通过 `params.image` 标识镜像，单独出现时 `ok` 仍为 `true`，可以提交所选镜像。

`POST /evaluate` 是交互端点：
可归因到请求字段的校验失败返回 HTTP 200、`ok=false`，错误进入响应的
`errors[]`（每项 `{field, code, params?}`，`code` 是稳定 ProductError 码、与 create
对应 400 路径的错误码一一对应，`params` 为客户端 locale 插值参数）。表单保留草稿并把
错误显示在对应控件旁；`POST /api/v1/deployments`（create）保持 400/409 不变。无法归因到字段的
失败（鉴权、模板解析失败、服务端错误）仍按原状态码。

请求层的独立校验会合并报告；请求层有字段错误时不继续启动试算，响应仍提供已经确定的模板、可选节点，以及能够解析的健康检查信息。模型 ID 在模型解析阶段找不到时，归到 `model_id` 字段；尚未解析到模型时，健康检查能力可以缺省。自动多机放置缺少 TP、并行度无法均分或没有可用节点组时，返回已确定的模板匹配、节点资格和表单值。缺少 TP（`AUTO_PLACEMENT_TP_REQUIRED`）或没有可用节点组（`UNIT_PLACEMENT_NONE`）的错误归到 `placement_mode`，`DISTRIBUTED_PARALLEL_INDIVISIBLE` 归到待调整的并行度字段。未选出节点组时省略 `preflight` 与逐 rank 的启动预览。由硬件自动匹配规格时，节点资格根据节点条件、运行时、显式镜像的驱动要求及符合请求筛选条件的候选规格判定，`chip_mismatch` 的 `candidate_specs` 参数列出候选规格名。启动命令和模板表单值在选出节点组并确定规格后生成。无法解析的模板 ID、显式规格或规格筛选仍返回 HTTP 400，错误码为 `INFERENCE_TEMPLATE_NOT_FOUND`（`template_id`）、`INFERENCE_SPEC_NOT_FOUND`（`source`、`name`）或 `INFERENCE_SPECS_NO_MATCH`（`source`、`engine`、`scenario`）。读取模板失败返回服务端错误。自动 PD 放置失败仍在放置阶段返回字段错误。字段路径约定：

- 快捷参数直接使用字典 key（即表单字段名），如 `max_model_len`、`gpu_memory_utilization`；
- 请求级字段使用请求 JSON 中的名称：`replicas`、`nnodes`、`engine`、`target_vendor`、`extra_args`、
  `quick_params_unset`、`quick_params_no_inherit`、`master_port`、`placement`、`placement.gpus`、`placement.tp`、`placement.pp`、`node_requirements`、
  `placement_strategy`、`partition_backend`、`start_timeout_sec`、`health_check_threshold_sec`、`container_resources`；
- `node_uuids`（多机节点列表）在表单里对应 `distributed_nodes` 控件；自动放置的多机请求在挑不出节点或缺 `placement.tp` 时，错误归到 `placement_mode`；
- 额外挂载行统一归到 `container_mount_rows`（请求只携带用户新增的挂载，不含行号）；
- `container_overrides` 里接口没声明的键、类型不对的值和写了两次的键（`REQUEST_FIELD_UNKNOWN`/`REQUEST_FIELD_TYPE`/`REQUEST_FIELD_DUPLICATE`），以及认得出的放错位置的挂载键（`REQUEST_FIELD_MISPLACED`），`field` 与 `params.field` 都是它在请求里的完整路径，例如 `container_overrides.extra_mounts[0].readonly`；创建与编辑对同一请求回 400 和同样的码与路径；
- `env` 和 `env_unset` 的同名冲突归到 `container_env_rows`，每个冲突变量返回一条错误；
- docker 参数错误归到 `container_docker_args`，共享内存大小错误归到 `container_shm_gib`；
- **`field` 为空串的错误不归属任何控件**：启动装配/放置试算等与单个参数无关的失败
  （如没有可用运行时镜像）以此承载，客户端应将其合并进页面级
  提示，不得挂在参数控件旁。

涉及的规则：副本形状（`REPLICAS_NEGATIVE`/`REPLICAS_TOO_MANY`/`DISTRIBUTED_REPLICA_COUNT`，以及钉住的整卡放不下所要的副本数 `PINNED_GPUS_TOO_FEW`，归到 `replicas`）、
节点条件（`NODE_REQUIREMENTS_INVALID`/`NODE_REQUIREMENTS_UNMET`）、放置策略（`PLACEMENT_STRATEGY_INVALID`）、
指定的卡（`PLACEMENT_GPU_NOT_ON_NODE`：`placement.gpus` 写了所选节点没有的序号，`params.node`/`gpu_index`/`node_gpus`）、
厂商（`TARGET_VENDOR_INVALID`）、引擎（`ENGINE_INVALID`）、
extra_args 解析（`EXTRA_ARGS_INVALID`）、命令与 entrypoint 覆盖的文本解析（`FIELD_INVALID`，`params.field` 为 `container_overrides.cmd_display` 或 `container_overrides.entrypoint_display`，归到 `container_cmd`/`container_entrypoint`；这两类解析失败都带 `params.reason`：`unterminated_quote` 引号没有闭合、`trailing_escape` 末尾的反斜杠后面没有字符、`json_array_invalid` 以 `[` 开头的文本不是字符串组成的 JSON 数组、`empty` 命令框为空（只用于命令与 entrypoint），`params.detail` 是英文原文，只作回退；创建与编辑的 400 带同样的参数）、挂载（`MOUNT_CONTAINER_PATH`/`MOUNT_HOST_PATH`/
`MOUNT_TARGET_DUPLICATE`/`MOUNT_TARGET_NESTED`/`MOUNT_VOLUME_INVALID`）、json 型参数（`QUICK_PARAM_JSON_INVALID`）、
容器路径型参数（`QUICK_PARAM_PATH_INVALID`）、同名环境变量同时设置和删除（`CONTAINER_ENV_SET_AND_UNSET`，`params.key` 为变量名）、docker 参数与平台托管项或正式字段重复
（`DOCKER_ARG_PLATFORM_MANAGED`/`DOCKER_ARG_USE_SHM_FIELD`/`DOCKER_ARG_USE_ENV_FIELD`/
`DOCKER_ARG_USE_MOUNT_FIELD`/`DOCKER_ARG_USE_ENTRYPOINT_FIELD`/`DOCKER_ARG_USE_RESOURCE_FIELD`）、既不是选项、也不是选项的值的 docker 参数（`DOCKER_ARG_NOT_AN_OPTION`，`params.arg`/`argument`，见[docker 参数里不允许的项](deployment-launch-sources.md#docker-参数里不允许的项)）、写在一层最后而缺了值的取值选项（`DOCKER_ARG_VALUE_MISSING`，`params.arg`/`option`，见同一节）、安全设置 `container_host_access` 关闭时部署自己写的取得宿主访问的 docker 参数与挂载（`DOCKER_ARG_HOST_ACCESS_REFUSED`，`params.arg`/`option`；`MOUNT_HOST_PATH_HOST_ACCESS_REFUSED`，`params.host_path`/`protected`，见[取得宿主访问的项](deployment-launch-sources.md#取得宿主访问的项)；创建、编辑与克隆回 400）、部署自己的环境变量里打开的厂商设备开关（同一安全设置关闭时，`ENV_HOST_ACCESS_REFUSED`）与平台自管的键（不论设置，`ENV_PLATFORM_OWNED_REFUSED`），`params.key`，见[厂商运行时读取的环境变量](deployment-launch-sources.md#厂商运行时读取的环境变量)、默认租户之外的部署写的宿主访问项、宿主路径与命名卷（不论设置，`DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED`/`MOUNT_HOST_PATH_TENANT_REFUSED`/`MOUNT_VOLUME_TENANT_REFUSED`/`ENV_HOST_ACCESS_TENANT_REFUSED`，见[取得宿主访问的项](deployment-launch-sources.md#取得宿主访问的项)）、共享内存大小与 `--ipc=host` 同时设置
（`SHM_SIZE_WITH_HOST_IPC`）、共享内存大小小于 CPU 内存层（`SHM_BELOW_KV_CPU_TIER`）、参数冲突（`LAUNCH_CONFIG_CONFLICT`/
`LAUNCH_CONFIG_UNSET_CONFLICT`/`LAUNCH_CONFIG_TEMPLATE_CONFLICT`）与数值界
（`FIELD_INVALID`，`detail` 为英文兜底文本）。响应另带契约版本 `schema_version`（当前 1）。

除 `errors[]` 外，评估响应还按需携带以下字段：

| 字段 | 语义 |
|---|---|
| `form_values` | 表单应显示的完整值：生效配置（含字典默认与模板投影）及已将可识别参数转入结构化字段后的 `extra_args` 文本 |
| `composite_flag_params` | 由 `extra_args` 或模板参数里原样保留的复合命令行参数（如 `--speculative-config`、自定义 `--kv-transfer-config`）所控制的字典键列表，每项为 `{key, flag, value?, source}`（`extra_args` 与 `template_args` 同时给出同一 flag 时前者生效）；若请求同时在 `quick_params`（或编辑保留的已存配置）里声明了该 flag 关联的有效键，来自 `extra_args` 时返回 `LAUNCH_CONFIG_CONFLICT`、来自模板参数时返回 `LAUNCH_CONFIG_TEMPLATE_CONFLICT`。没有匹配项时省略 |
| `defaults` | 表单默认值：`model_mount`（`/model`）、`master_port`（29500）、`engine`（默认引擎） |
| `breakdown` | 每卡显存估算（PD 按实例放在 `pd.roles[].units[]`）。`tp`、`pp` 是估算所用的并行度，`tensor_parallel` 是权重分片数（TP × PP）。`cpu_offload_bytes_per_gpu` 是已从每卡权重中扣除的、放在主机内存的权重，`weight_padding_bytes_per_gpu` 是引擎补齐专家维度给每卡权重增加的量，`weight_bytes` 仍是完整权重。`offload_uncounted: true` 表示有权重放在主机内存但没有扣除，估算可能偏高 |
| `resources` | 这份草稿的启动解析出的容器上限 `{cpu_millis, memory_bytes, cpu_source, memory_source}`：值为 0 表示该项不限，来源是决定它的那一层（`deployment`、`template`、`site_default`，都没给时为 `none`）；来源为 `site_default` 时值已按这次草稿的卡数算好。两项都不限时不出现 |
| `eligible_nodes` | 每个节点按本草稿的节点条件（含厂商；手动选的那台节点本身不算条件，下拉正是用来选它的）/模板 GPU 谓词/在线状态判定，`eligible=false` 时 `reasons[]` 给原因（`node_offline`、`node_requirements_unmet`、`vendor_mismatch`、`chip_mismatch`；节点条件本身无效时每个节点都是 `node_requirements_invalid`，不会全部显示为合格）；没有显存限制的单机草稿里，空载也放不下一个副本的节点同样 `eligible=false`：卡数或单卡显存放不下时原因是调度器的 `no_fit`（带需要与可用的显存），所给的卡上启动命令解析不出来时是 `placement_rejected`（`params.detail` 为创建选它时返回的错误文本），模型比该节点上存储的缓存上限还大时是 `model_exceeds_cache_limit`。这个判定与放置模式、草稿当前选了哪台节点无关，只看节点本身，不看当前占用（卡被占、离线、磁盘满都不会因此标为不合格）。同一硬件规格且适用存储与缓存上限相同的节点合并判定一次，每次评估最多判定 16 种，超出的种类不判定、保持合格；某一种判定出错时该种节点同样保持合格。带显存限制的草稿、多机与 PD 草稿不做这项判定，所以 `eligible=true` 不保证创建一定成功；节点下拉只渲染此列表。`selectable` 是当前模式下节点下拉和可选节点计数共用的判定。手动模式下，若仅因整卡启动显存估算超出预算而不合格，则返回 `manual_gpu_selection: true` 和建议选定的卡数 `manual_gpu_count`。手选整组独占卡时，评估和创建都可能成功并返回 `PLANNING_MANUAL_GPU_STARTUP` 警告，参数包含 `required_gib`、`available_gib`，多机和 PD 另有 `node`、`rank`，PD 另有 `role`，同一角色有多个副本时还带从 0 开始的 `unit`。`breakdown.fits` 仍反映估算结果，`breakdown.hide_fit_summary: true` 表示只显示该警告和显存明细 |
| `gpu_candidates` | 仅手动单机评估返回 `{node_uuid, items}`；每张卡包含 `index`、`available`，不可用时含结构化 `reason`。表示当前资源可用性，不表示单卡能承载模型，也不禁止选择资源不可用的卡；UI 仍按节点卡片的 `schedulable` 控制新增选择。字段缺失表示未评估，模型/多卡/拓扑可行性继续由 `plan` 判断。 |
| `weight_sources` | 模板 spec 声明的权重来源（`provider`/`repo_id`/`revision`/`subfolder`）+ `suggested`（服务端建议）与 `registered`（本集群已有登记行，按 repo id 身份判定）；选定后仍由客户端调注册 API |
| `preflight` | 仅 `nnodes>1`：请求级预检 `{ok, checks}`。`checks` 列出查过的每一项（通过的也列出）：`id` 为 `node_count`、`node_list`、`port_range`、`node_online`（每个节点一项，`params.node` 为节点）或 `shared_network`；`status` 只取 `pass`/`warn`/`fail`/`skip`/`na`；`code` 与 `params` 给出结果，`message` 为英文 fallback；因前面的检查失败而未执行的项为 `skip`、`code` 为 `PREFLIGHT_BLOCKED`，`blocked_by` 给出挡住它的检查 id；`evidence` 只在没有码能说明原因时带原始错误。没有 `fail` 时 `ok` 为 true。深度网络探测仍在独立预检 RPC（CLI 保留），前端不再编排 |
| `diagnostics` | 模型获取的检查说明 `{checks, truncated?}`（创建被拒时也在错误体里）：每项 `id`、`status`（只取 `pass`/`warn`/`fail`/`skip`/`na`；`warn` 为副本或传输仍在进行、启动时要填缓存；`skip` 为没查或没观测到，被前面的检查挡住时带 `blocked_by`；`na` 为不适用）、`message`（`{code, params, message}`，`params.reason` 为具体原因，`params.observer` 为证据来源），最多 128 项、64 KiB，超出时 `truncated` 为 true |
| `eviction` | 当前显存不足但可通过休眠醒着的部署腾出空间时返回候选，只有调用方租户的部署（别的租户的实例既不列出，也不算进腾出的空间）；每项含 `instance_uuid`、`deployment_id`、`deployment`、`gpu_indexes` 和 `frees_gib` |

服务端按当前引擎字典填充参数默认值（含引擎专用默认），依赖未启用的参数不填默认。
`/engines` 的 `layout`（`quick`、`expert`、`hidden`，空串按 `expert`）与 `order` 供客户端安排参数表单。

`quick_params_unset` 只能包含当前引擎字典里的 key。若同一请求又在
`quick_params` 或 `extra_args` 为该 key 提供值，返回清除冲突；原有 `null`
语义保持不变，不能用 `null` 替代明确清除。复合引擎参数只有在适配器能无损识别、
且完整关闭对应配置时才能从模板移除；未知 connector 或混合配置返回冲突，避免误删其他能力。

自动模式评估返回 `selected_node`、逐节点 `candidates` 与选中节点的 `plan`。放不下时 `plan` 和各候选的 `reason` 说的与控制器一致：占卡者让卡后就能放下时是 `waiting_for_yield`，只因休眠者留着卡放不下时是 `reserved_for_sleepers`（按草稿的出让策略算），不再一律是放不下。占卡的部署都睡下就能放下、但出让策略让草稿等不到它们时，评估另外说明：草稿不自动出让时是 `does_not_wait_for_yield`，有占卡者不自动出让时是 `held_by_non_yielding`，参数 `node`、`gpus`、`holders`、`blockers`，只点名调用方租户的部署，别的租户占卡的部署只给个数 `other_tenants`（没有时不出现；见[新部署怎样放到共用的卡上](../how-to/scheduling-center.md#新部署怎样放到共用的卡上)）；这两个原因只出现在评估里。

评估响应另有 `yield_policy_eligible`（`{ok, reason?}`，形状同部署详情的同名字段，`reason` 为 `SLEEP_NOT_ENABLED`、`SLEEP_ENGINE_UNSUPPORTED` 或 `YIELD_POLICY_SHAPE`），按草稿的可休眠、引擎、节点数与是否 PD 算出，就是创建时会做的那个检查，部署表单据此决定能不能选出让策略；草稿的引擎还未确定时不出现。创建部署时表单把选定的出让策略原样发来，不满足时由服务端拒绝（`SLEEP_NOT_ENABLED` / `SLEEP_ENGINE_UNSUPPORTED` / `YIELD_POLICY_SHAPE`）。评估响应另有 `health_checkable`（布尔）：按这份草稿创建出的部署能否开健康检查，规则与创建时相同，并且按部署将得到的接口判断——模板草稿里，模型的接口还是空时取模板声明的接口；部署表单据此决定健康检查开关能否打开，模型还未解析出来时不出现。评估响应另有 `priority_scheduling`（`{ok, refusal?, fix_args?}`）：按引擎最终收到的参数判断这份草稿能否开启请求优先级调度，规则与创建时相同；`refusal` 是 `{code, params}`，`code` 为上表 `priority_scheduling` 列出的拒绝原因；冲突来自推理模板的参数时，`fix_args` 给出加进自定义参数即可消除冲突的参数（如 `["--schedule-policy","fcfs"]`）。草稿的引擎还未确定时不出现。
创建时提交 `selected_node.uuid` 作为 `node_uuid`，同时提交 `plan.plan.gpus`
和 `plan.plan.tp`，并保留标签等原约束。创建会重新校验，原节点、GPU 或约束失效时
返回冲突，要求重新评估。这套「评估后提交所选节点」的确认只适用于单节点、单副本；多机与 PD 的自动放置
不走它（见[自动放置多机与 PD 部署](#自动放置多机与-pd-部署)）。显式节点与旧请求的多副本
评估仍为 `plan_scope=per_replica`，不能据此推断整个副本组都能分配成功。

模板详情及评估响应中的 `engine_decides_param_keys` 是当前有效启动不替用户填默认值、
交给引擎决定的字典 key：启动入口或镜像里的引擎版本可能不认这个 flag（规则见
[启动配置](../explanation/launch-config.md)）。只列有字典默认值的 key；表单把它们显示为
「自动」，用户仍可显式打开或关闭，显式陈述的值照常发射，不会被拒绝。判断由引擎适配器做，
不能通过模板有没有写某个 flag 推断。新部署的用户入口覆盖优先于模板入口；手工命令不解释为
结构化引擎参数。

`sleepable` 写在部署请求顶层，`env_unset` 写在 `container_overrides.env_unset`。任一键写到 `quick_params` 下时，预检定位到该键，创建和编辑回 400 `REQUEST_FIELD_MISPLACED`，`params.use` 指出正确的请求字段。

**按所选引擎的字典提交参数。** 请求在
`quick_params` 里显式给某个 key 值，而所选引擎的字典没有这个 key 的 flag（或该 key 是
只对其它引擎生效的平台参数）时，该值会被拒绝（`invalid quick_params: <key> is not supported by <engine>`）。
评估返回 HTTP 200、`ok=false` 与字段错误；创建部署及克隆的配置差异计算返回 400。唯一例外是该 key 的**中性默认值**——它与"没写"等价，例如 SGLang 的
`performance_mode=balanced`。

不支持的显式组合包括：

- SGLang：`enable_chunked_prefill`（两种极性）、`rope_scaling`、多模态 json 键
  （`limit_mm_per_prompt`、`mm_processor_kwargs`、`media_io_kwargs`、`allowed_local_media_path`）、
  `shared_kv_dir`、`kv_offload_read_threads`/`kv_offload_write_threads`、`kv_disk_limit_gib`、
  `async_scheduling=true`，以及 `performance_advanced` 组里所有 vLLM 专属键。
- vLLM：`log_level`（除 `info`，该引擎的日志级别由 env 承担）、`enable_metrics=true`、
  `speculative_num_steps`、`speculative_eagle_top_k`。
- callable：不发布 `param_specs`，除中性值外不接受任何字典参数。

脚本或第三方客户端不能直接把 vLLM 的参数复用到 SGLang。`engine_decides_param_keys`
（按入口与引擎版本只撤默认值）与这条规则互补：前者不拒绝任何值，后者按**引擎**拒绝它表达不了的值。

### PD 分离部署（`placement.pd`）

```json
{"placement": {"pd": {
  "mode": "vllm-nixl-ucx",
  "roles": {
    "prefill": {"tp": 1, "units": [{"node_uuid": "n1", "gpus": [0]}]},
    "decode":  {"tp": 2, "pp": 1, "units": [{"node_uuid": "n2", "followers": [{"node_uuid": "n3"}]}]}
  },
  "kv_load_failure": "fail",
  "fallback": "decode"
}}}
```

- `mode`：使用引擎档位 `pd_modes` 中的模式，模式清单见 [PD 分离部署](../how-to/pd-disaggregation.md)。已有客户端仍可提交旧模式名。未知字段一律拒绝。
- 每个 `unit` 是一个副本；`gpus` 可省略。`followers` 使该副本跨多台节点（rank 1…N），此时角色必须写 `tp`，
  每个 rank 运行 `tp × pp ÷ rank 数` 张卡。
- `fallback` 与 `kv_load_failure` 的可选值和默认值按模式定：`vllm-nixl-ucx`、`vllm-ascend-mooncake-hccl`、`vllm-mooncake` 的 `fallback`
  为 `decode`（默认）或 `fail`，`kv_load_failure` 为 `fail`（默认）或 `recompute`；`sglang-nvidia-nixl-ucx`、`sglang-hygon-mooncake-rdma`、`sglang-nvidia-mooncake-rdma`、`sglang-ppu-mooncake-ipc`、`sglang-ppu-mooncake-rdma`、
  `vllm-ppu-mooncake-rdma` 的 `fallback` 只有 `fail`，也没有 `kv_load_failure`。模式不允许的值返回 `PD_FALLBACK_INVALID` /
  `PD_KV_LOAD_FAILURE_INVALID`。`PD_FALLBACK_INVALID` 的 `params` 包含 `mode`、`value` 和 `allowed`（逗号分隔的可选值字符串）。
- `GET /api/v1/engines` 每个引擎的 `pd_modes[]` 给出这些规则：`name`、`vendors`、`roles`、`scalable_to_zero`（运行中可缩到 0
  的角色）、`tp_rule`、`max_units_per_role`、`fallbacks`、`kv_load_failures`（首项为默认值）、`unverified`。
- 与 `nnodes`、`node_uuids`、`replicas > 1` 同时给出时返回 `PD_SHAPE_CONFLICT`。自动放置用 `placement_mode: "auto"` 且单元不写 `node_uuid`（见[自动放置多机与 PD 部署](#自动放置多机与-pd-部署)）。
- 镜像明确不支持所选同机 IPC 模式时，评估返回 `PD_IMAGE_UNSUPPORTED`，`errors[].field` 为 `image`，参数为 `image` 和 `mode`。直接创建或编辑部署切换到不支持的镜像时也返回该错误（HTTP 400），原部署保持不变。
- 评估响应中，`PD_SPEC_MODE_MISMATCH`、`PD_MODE_UNKNOWN` 和 `PD_MODE_ENGINE_MISMATCH` 的 `errors[].field` 为 `placement.pd.mode`。
  `PD_FALLBACK_INVALID` 的字段为 `placement.pd.fallback`。数字和 GPU 校验错误使用 `params.field` 中的实际路径，例如
  `placement.pd.roles.prefill.units[0].gpus[0]`。其余没有指定字段的 PD 校验错误归到 `placement.pd`。
- 可休眠（`sleepable`）且 KV 经 UCX 走主机 RDMA 网络时，创建与评估返回
  `PD_SLEEP_RDMA_UNSUPPORTED`（`params`：`mode`、`network`）。
  **手动指定**的放置里有节点的内核会让 UCX 卡住（见上文节点的 `ucx_netlink_hang`）而模式经 UCX 传 KV 时（自动放置直接跳过这些节点）：都不拒绝，创建照常，评估给警告：参数网络是以太网（含管理网）为
  `PD_UCX_NETLINK_HANG`（引擎很可能一直起不来，需先关闭 IPv6），主机 RDMA 网络上为较弱的 `PD_UCX_NETLINK_HANG_RDMA`；
  两者的 `params` 相同：`mode`、`network`、`nodes`（`[{node_uuid, node_name, kernel}]`，只含受影响的节点）、`names`（节点名，逗号分隔）、
  `fixes`（`[{code, commands[]}]`，与节点的 `fixes` 相同）、`fix`（第一条修复命令）。
- 部署详情的 `pd` 字段：`mode`、`fallback`、`kv_load_failure`、`state`（`not_ready|partial|running`）、`short`、
  `roles[]`（`role`、`tp`、`pp`、`desired`、`ready`、`may_be_empty`（模式允许该角色为空，即可以单独休眠）、`units[]`，含 `followers[]`）；实例带 `role`。
  每个 unit 另有 `failed_attempts`、`last_failure`、`last_runtime_failure`（最新失败的结构化原因，形状同实例的 `runtime_failure`；`last_failure` 是其英文 fallback）与 `retry_exhausted`（控制器已放弃重建，可用上面的 retry 接口重试）。
- `POST /api/v1/evaluate` 的响应另有 `pd.roles[].units[]`：每个副本的 leader（及其 `followers[]`）的放置、地址、显存拆分与命令。

## Benchmarks（评测）

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/benchmarks` | 评测任务列表，最新优先，总是返回分页结构 `{items,page,page_size,total}`：不带 `page`、`page_size` 时是第 1 页、每页 50 条（`page_size` 为 1–200），`total` 是符合筛选的全部任务数，读全部历史要逐页读。`state` 为评测字典 `statuses` 里的状态之一，多个值以逗号分隔；非法值返回 400 `LIST_FILTER_INVALID`，分页参数不合法返回 400 `LIST_PAGE_INVALID`；不支持 `q`，带 `q` 同样返回 400 `LIST_FILTER_INVALID`。列表项不含 `points`。排队、准入与可执行的操作见[评测冲突与排队](#评测冲突与排队) | JWT |
| GET | `/api/v1/benchmarks/meta` | 评测字典（数据集/指标元信息）；另含 `queue_max_wait_s`（站点允许的最长排队秒数）与 `conflict_kinds`（冲突种类及各语言的名称与说明），`statuses` 含 `queued`；调用方只能从服务端发起评测时带 `server_origin_only: true` | JWT |
| POST | `/api/v1/benchmarks` | 创建评测任务；可选 `priority_class`：每个请求向网关请求的请求优先级类（不区分大小写），只有从 server 发压测托管部署时可以指定，否则 400 `BENCHMARK_PRIORITY_CLASS_GATEWAY`，类不存在 400 `PRIORITY_CLASS_NOT_FOUND`，非管理员指定 403；任务对象原样返回它（未指定时省略），逐请求明细的 `priority_class` 是网关实际使用的类；`tokenizer_ref` 指向文件时，从 server 发压只能是 `tokenizers/import` 返回的 `artifact://` 引用（本成员还没有这个文件时从持有它的集群成员取回）或本 server 评测物料目录里已有的上传文件，从节点发压只能是该节点上的绝对路径，否则 400 `BENCHMARK_TOKENIZER_NOT_MANAGED`；从节点发压用 `artifact://` 引用回 400 `BENCHMARK_TOKENIZER_NOT_ON_NODE`（参数均为 `tokenizer_ref`）；`search` 没有 `request_rates`（按并发发压）却设了只对按到达率发压生效的 `burstiness`、`max_in_flight` 或 `point_duration_s` 时 400 `BENCHMARK_LOAD_FIELD_NOT_APPLICABLE`（参数 `field`、`load_model`），什么都不写；与未结束的评测冲突时按 `conflict_policy` 处理，见[评测冲突与排队](#评测冲突与排队)；默认租户之外的账号只能从服务端发压，见[发压位置](#发压位置) | JWT |
| POST | `/api/v1/benchmarks/probe` | 探测外部评测目标（连通性/鉴权），由 `node_uuid` 指定的节点发出；默认租户之外的账号由服务端发出，见[发压位置](#发压位置) | JWT |
| POST | `/api/v1/benchmarks/models` | 列出可评测模型；`node_uuid` 为 `server`、`auto` 或不写时由服务端读取，见[发压位置](#发压位置) | JWT |
| POST | `/api/v1/benchmarks/datasets/import` | 导入评测数据集（JSONL，最大 5 MiB）。每行可以是纯文本、`{"prompt":...}`、消息数组或 `{"messages":...}`，都转成消息格式返回；返回的数据集原样放进创建评测的 `dataset`（创建评测的请求体上限 15 MiB）。返回会超过 15 MiB 减 256 KiB 时不返回数据集，回 400 `BENCHMARK_DATASET_TOO_LARGE`（`params.bytes` 为转换后的字节数，`limit` 为上限，`samples` 为样本数），保证导入成功的数据集一定能创建评测 | JWT |
| POST | `/api/v1/benchmarks/tokenizers/import` | 导入评测 tokenizer（`tokenizer.json` 或 tiktoken 词表，最大 20 MiB）；按内容命名保存，返回 `{"tokenizer_ref":"artifact://<name>","name":"<name>"}`，同样的内容得到同样的名字 | JWT |
| GET | `/api/v1/benchmarks/{id}` | 评测任务详情 | JWT |
| GET | `/api/v1/benchmarks/{id}/curve` | 评测负载曲线数据 | JWT |
| GET | `/api/v1/benchmarks/{id}/report` | 下载评测报告 | JWT |
| DELETE | `/api/v1/benchmarks/{id}` | 删除评测任务；排队、等待开始或运行中的评测回 409 `BENCHMARK_ACTIVE`，先取消 | JWT |
| GET | `/api/v1/benchmarks/{id}/points/{seq}/detail` | 下载某负载点的明细数据（完整的 gzip JSONL）；没有明细或明细不是完整的 gzip 流时 404 | JWT |
| GET | `/api/v1/benchmarks/{id}/points/{seq}/timeline` | 读取点位请求时间线（有界、脱敏的计时与请求身份）；`status` 为 `complete`、`disabled`、`unavailable`、`truncated` 或 `incomplete`（评测已结束而没有完整明细） | JWT |
| POST | `/api/v1/benchmarks/{id}/cancel` | 取消未结束的评测；排队中的评测立即变为 `canceled` 并回 200，不需要停止执行 | JWT |

### 发压位置

创建评测的 `load_origin` 与 `probe`、`models` 的 `node_uuid` 指明请求从哪里发出。默认租户之外的账号只能用服务端：`auto` 与不写都按 `server` 处理；指名节点，或创建时用 `instance_uuid` 指名单个实例（它只能从所在的节点测量），回 403 `BENCHMARK_NODE_ORIGIN_NOT_ALLOWED`。节点存不存在答案都一样，也不会调用节点。

### 评测冲突与排队

两个评测从同一处发压、测量同一个部署，或测量的部署在同一节点上，就会冲突（种类见字典的 `conflict_kinds`）。创建时与未结束的评测冲突，按请求体的 `conflict_policy` 处理：

| `conflict_policy` | 行为 |
|---|---|
| `refuse`（省略时的默认） | 回 409 `BENCHMARK_RUN_CONFLICT`，`params` 含最早挡住它的运行（`run_id`、`run_name`）、冲突种类 `kind`、冲突的运行数 `count`，以及排队时会排到的位置 `queue_position`；两个都从 server 发压的评测回 409 `BENCHMARK_SERVER_ACTIVE`，`params` 含 `run_id`、`run_name`、`queue_position`。冲突检查读所有租户未结束的运行；挡住它的运行属于另一个租户时，`params` 不含 `run_id`、`run_name`，其余照常 |
| `queue` | 回 202，`state` 为 `queued`；冲突的运行之间按创建先后准入，挡住它的运行都结束后才开始 |
| `start` | 立即开始，运行记警告 `BENCHMARK_CONFLICT_OVERRIDDEN` |

`allow_conflict: true` 等同于 `start`；同时给出 `allow_conflict` 与一个不是 `start` 的 `conflict_policy` 回 400 `BENCHMARK_CONFLICT_POLICY_AMBIGUOUS`，取值不认识回 400 `BENCHMARK_PARAMETER_INVALID`（`params.field` 为 `conflict_policy`）。

评测对象里与排队和结束有关的字段，都由 server 算出：

| 字段 | 含义 |
|---|---|
| `queue` | 只在 `queued` 时出现：`position`（在与它冲突的排队运行中的位置，1 表示下一个）、`blockers[]`（每种冲突最早挡住它的运行：`run_id`、`run_name`、`kind`；另一个租户的运行 `run_id` 为 0、`run_name` 为空）、`expires_at`（到这个时刻仍未准入就结束） |
| `admitted_at` | server 准入它的时刻（server 的时钟）；尚未准入或准入记录之前的运行省略 |
| `queue_wait_ms` | 观测到的排队等待，`admitted_at − created_at`；未准入或准入记录之前的运行为 `null`，表示未知而不是 0 |
| `can_cancel`、`can_delete` | 现在能否取消、能否删除 |
| `ended` | 运行是否已结束（`done`、`failed` 或 `canceled`），结束后点位与结论不再变化 |

排队的运行准入时会重新检查目标：部署、所测实例或发压节点已被删除时运行失败，码 `BENCHMARK_TARGET_GONE`（`params.what` 为 `deployment`、`instance` 或 `node`，`params.id` 为它的标识）；节点只是离线不算删除。经网关发压的运行（托管实例、发压点 server）准入时还检查创建时存下的网关凭据：网关此刻会拒绝它时运行失败，码 `BENCHMARK_CREDENTIAL_EXPIRED`，`params.reason` 说明原因：`token_expired`（会话令牌过期）、`token_invalid`（会话令牌验证不过）、`session_ended`（登录会话已退出、超时，或因账号停用、锁定而结束）、`platform_token_invalid`（平台令牌过期或被删除）、`account_disabled`（账号已停用）、`account_locked`（账号已锁定）；凭据暂时查不了时运行留在队列里，下一轮再查。租户已停用时，每个排队的运行（不论经不经网关）都在准入时以 `BENCHMARK_CREDENTIAL_EXPIRED` 失败，`params.reason` 为 `tenant_disabled`；租户状态暂时读不出时运行留在队列里。准入时重新取目标快照写进 `target_snapshot`，镜像、启动参数、资源上限或所用的卡与创建时不同时记警告 `BENCHMARK_TARGET_CHANGED_WHILE_QUEUED`。排队超过站点设置 `benchmark_queue` 的 `max_wait_s`（默认 86400，取值 60 到 604800）的运行变为 `canceled`，码 `BENCHMARK_QUEUE_EXPIRED`（`params.waited_s`），`failure` 给出码与参数；用户取消的运行没有 `failure`。从 server 发压的评测由 leader 执行，执行它的 server 停止（重启或换主）时运行失败，码 `BENCHMARK_SERVER_RESTARTED`，已完成的点位保留。

## Profiles / GPUs（估算校准与 GPU 清单）

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/gpus` | 集群 GPU 清单及最新指标，至多 20 秒的快照；实例、部署或节点（卡健康、停用卡、上下线）变化后，过 2 秒刷新下限即重建。支持 `page`/`page_size`、`q`、`node`、`vendor`、`model`；`allocation_state` 为 `available/partial/allocated/unusable/unknown`，与健康等级不同。`q` 匹配节点名/UUID、卡型号、GPU UUID、PCIe 地址子串，其余筛选可用逗号分隔。`unusable` 原因见 `schedulable/health_status/ownership/foreign_processes/runtime_refusal`。`sort` 为 `node/model/vendor/allocation_state/occupants/utilization/memory/temperature/power/fan/bdf/numa`；分页含全量 `overview`、`facets`。见[GPU 筛选与分配状态](#gpu-筛选与分配状态) | JWT |
| GET | `/api/v1/dgpus` | dGPU 实例清单 | JWT |

### GPU 筛选与分配状态

不带分页参数返回全部；带 `page` 或 `page_size` 返回 `{items,page,page_size,total,overview,facets}`。
`overview` 与 `facets{nodes[{uuid,name}],models,vendors}` 覆盖全部 GPU，不受筛选影响。

- `q`：节点名/UUID、卡型号、GPU UUID、PCIe 地址的子串。
- `node`（节点 UUID）、`vendor`、`model`、`allocation_state`：多个值以逗号分隔。
- `sort`：`node`、`model`、`vendor`、`allocation_state`、`occupants`、`utilization`、`memory`、`temperature`、`power`、`fan`、`bdf`、`numa`；无读数的排在前。

`allocation_state` 表示卡的分配状态，不能当作健康等级：

- `available`、`partial`、`allocated`：按占用程度区分。
- `unusable`：完全不接任务，原因见卡的 `schedulable`、`health_status`、`ownership`、`foreign_processes`、`runtime_refusal`。
- `unknown`：节点未在线，读数是上次上报值；`available_bytes` 为 0，不计入可分配数量，已有分配与硬件健康信息仍保留。

显存按台账分为 `allocated_bytes`（运行中实例占用）、`sleeping_bytes`（休眠实例的残留）、`foreign_bytes`（计入的平台外进程占用，用量未知时为 0）与 `available_bytes`（还能分配）。四者之和小于 `memory_total_bytes` 时，差额是因其它原因扣留的显存：节点在线的卡上是为平台外进程预留的余量（部署策略的 `foreign_headroom_pct` 与 `foreign_headroom_min_bytes`，都为 0 时没有差额），平台外进程用量未知或节点未在线时是整卡。

`overview.health` 按 `ok`、`warning`、`error` 统计健康等级。告警卡仍可能服务；被直通或被平台外进程占用的卡也可能健康为 `ok`。
状态随 20 秒快照刷新。

## API Keys（网关密钥）

新建的推理令牌属于当前登录用户，所属用户不由请求体指定。普通用户只能列出、修改调用范围或吊销自己的令牌；管理员保留全部令牌的管理权限。列表中的 `user_id` 是记录的所属用户，`0` 明确表示未记录用户归属的历史令牌，不会自动归到管理员名下。

历史令牌可继续按原调用范围推理，并只能读取由原令牌创建的历史零用户批处理资源。需要个人令牌时，使用现有创建操作重新发放，再由管理员显式吊销旧令牌；旧批次不会随重发自动转移，管理员仍可在控制台管理它们。部署调用范围只限制推理执行；同用户批处理历史的可见性遵循[批处理的用户归属](../how-to/batch-api.md#范围与限制)。

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/apikeys` | API key 列表（管理员可见本租户的全部 key，普通用户仅自己拥有的 key；别的租户的 key 在这组接口里都不存在，按前缀访问回 404），每项含只读数字 `id`，供用量筛选关联；不含明文、secret 或 hash，含已吊销的 key：已吊销的带 `revoked_at`（UTC 时间），未吊销的不出现该字段。`all_deployments` 为 true 时可调用全部模型服务；为 false 时只能调用 `deployments`（`[{id,name,served_name}]`）中的部署，这些部署全被删除后列表为空、key 什么都调用不了。`priority` 是 key 的请求优先级绑定 `{class, ceiling, policy}`：`class` 为空表示使用默认优先级，`ceiling` 为空表示上限等于自身优先级，`policy` 为 `within_ceiling`（默认）、`fixed` 或 `down_only`，见[请求优先级](../explanation/request-priority.md) | JWT |
| POST | `/api/v1/apikeys` | 创建 API key；`name` 去除首尾空白后不能为空，否则返回 400 `API_KEY_NAME_REQUIRED`；明文仅创建响应中返回一次。可选 `all_deployments` 与 `deployment_ids` 限定可调用的部署：省略 `all_deployments` 时，`deployment_ids` 为空即全部部署、非空即仅这些部署；`all_deployments` 与 `deployment_ids` 矛盾（true 且非空，或 false 且为空）返回 400 `API_KEY_SCOPE_INVALID`，不存在的部署（别的租户的部署同样算不存在）返回 400 `API_KEY_DEPLOYMENT_UNKNOWN`（`params.ids`）。可选 `priority`（形状同列表项）同时绑定请求优先级，优先级是平台数据，只有默认租户的管理员可以带，其他用户带上返回 403（成员 `ADMINISTRATOR_REQUIRED`，默认租户之外的账号 `ACTION_NOT_ALLOWED`）；优先级不存在返回 400 `PRIORITY_CLASS_INVALID`，策略未知返回 400 `PRIORITY_POLICY_INVALID`，此时不创建 key | JWT |
| PUT | `/api/v1/apikeys/{prefix}/scope` | 修改未吊销 key 的可调用范围，`{"all_deployments":bool,"deployment_ids":[...]}`，`all_deployments` 必填，校验同创建；返回更新后的 key（同列表项）。下一次请求起生效；未知或已吊销的前缀返回 404 `API_KEY_NOT_FOUND` | JWT |
| PUT | `/api/v1/apikeys/{prefix}/priority` | 绑定未吊销 key 的请求优先级，`{"class":"gold","ceiling":"","policy":"fixed"}`（形状同列表项的 `priority`）；仅默认租户的管理员，其他用户 403（同创建）。`ceiling_policies` 以外的策略会去掉 `ceiling`；上限低于 key 自身的优先级（未绑定时为默认优先级）400 `PRIORITY_CLASS_INVALID`。返回更新后的 key。下一次请求起生效；优先级不存在 400 `PRIORITY_CLASS_INVALID`，策略未知 400 `PRIORITY_POLICY_INVALID`，未知或已吊销的前缀 404 `API_KEY_NOT_FOUND` | JWT（管理员） |
| DELETE | `/api/v1/apikeys/{prefix}` | 按列表中的 12 字符 `prefix`（完整 key 的前 12 个字符，不是完整密钥）吊销 API key：吊销完成后的新请求不能再以该 key 认证，记录保留（名字留给它的历史用量），前缀不复用；成功返回 `{"status":"revoked"}`。未知前缀返回 404 `API_KEY_NOT_FOUND`；重复吊销已吊销的前缀仍返回 200，不改动原 `revoked_at`。所有 key 都吊销后网关**不**回到匿名访问：`/v1` 仍要求 key，会拒绝所有请求，直到再创建一个 key，或管理员打开安全设置里的 `inference_open_access`（见[OpenAI 兼容网关的认证](openai-gateway.md#认证)） | JWT |

## Priority Classes（请求优先级）

优先级类决定网关给请求的优先级，见[请求优先级](../explanation/request-priority.md)。

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/priority-classes` | 优先级列表，按数值从大到小：`items[]`（`name`、`display_name`、`description`、`value`、`builtin`、`default`、`deletable`（能否删除：非内置、非默认且没有未吊销 key 绑定）、`created_at`），以及 `min_value`/`max_value`（数值范围，-100 到 100）、`policies`（key 可用的策略，界面按此展示）、`default_policy`、`ceiling_policies`（有上限的策略） | JWT |
| POST | `/api/v1/priority-classes` | 新建优先级 `{"name":"gold","display_name":"Gold","description":"","value":30}`：`name` 为小写字母、数字和连字符并以字母开头、最多 32 个字符，`value` 必填且在范围内，否则 400 `PRIORITY_CLASS_INVALID`（`params.field`）；同名 409 `PRIORITY_CLASS_EXISTS`。返回 201 与新的优先级 | JWT（管理员） |
| PUT | `/api/v1/priority-classes/{name}` | 修改 `display_name`、`description`、`value`（省略的不变）；内置优先级改数值 409 `PRIORITY_CLASS_BUILTIN`，不存在 404 `PRIORITY_CLASS_NOT_FOUND` | JWT（管理员） |
| DELETE | `/api/v1/priority-classes/{name}` | 删除优先级，成功 204；内置优先级 409 `PRIORITY_CLASS_BUILTIN`，默认优先级、仍有未吊销 key 绑定（作为优先级或上限）或有未结束的批处理、评测使用 409 `PRIORITY_CLASS_IN_USE`（`is_default`、`api_key_count`、`batch_count`、`benchmark_count`），不存在 404 `PRIORITY_CLASS_NOT_FOUND` | JWT（管理员） |
| PUT | `/api/v1/priority-classes/{name}/default` | 设为默认优先级（没有绑定优先级的 key、试验场、无需 key 的请求使用它），返回整个列表；不存在 404 `PRIORITY_CLASS_NOT_FOUND` | JWT（管理员） |

## 计数上限

编译进 server 的扩展可以按租户推计数上限（推送表 `count_limits`，[ADR 0102](../adr/0102-count-limits-and-resource-scope.md)）：租户最多能占多少张卡（可按卡型）、多少 MiB 显存、多少个部署。核心自己数用量：创建、克隆、扩容、启动部署与随编辑启动或加副本超出时回 409 `LIMIT_EXCEEDED`（`params`：`dimension`、`level`、`limit`、`used`、`asked`，按卡型另有 `gpu_model`，推送方带了通知时另有 `notice`），副本的启动超出时以调度原因 `count_limit_reached` 等待；调低上限从不停止运行中的实例。没有上限时这些都不会出现。

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/limits` | 调用方租户的每个上限：`limits[]`（`dimension`：`cards`、`gpu_memory_mib` 或 `deployments`；`gpu_model`（只在按卡型的 `cards` 上）；`level`（今天总是 `tenant`）；`limit`；`used`（已用，含已放行、还没读到的启动）；`available`（还能要多少，超出时为 0）；`over_by`（调低上限后已用超出多少，否则为 0）；`notice`（推送方的通知码 `code` 与 `params`，没有时省略）），按维度、卡型排序；没有上限时 `{"limits":[]}`。上限刚生效、用量还没数过（或数用量一直失败）时 503 `COUNT_LIMITS_NOT_READ`，带 `Retry-After: 1`；server 启动时已有的上限在接请求之前就数过。控制面集群里 follower 把这个读转给 leader，回答的是判断写入与启动的同一份计数。成员、租户管理员与平台令牌看到的相同 | JWT |

一个调低到已用之下的卡数上限与一个部署数上限：

```json
{"limits":[{"dimension":"cards","level":"tenant","limit":4,"used":5,"available":0,"over_by":1,"notice":{"code":"ACME_SHARE","params":{"plan":"basic"}}},{"dimension":"deployments","level":"tenant","limit":3,"used":1,"available":2,"over_by":0}]}
```

## Platform Tokens（平台 API 令牌）

平台 API 令牌代替登录会话调用管理 API 与 MCP，与上面的网关密钥（只用于 `/v1`）是两种东西。明文 `gwp_` 开头，只在创建响应里出现一次，服务端只存 SHA-256。每个用户只看得到、管得了自己的令牌，且只能在登录会话里操作。

名称去除首尾空白后必须为 1–128 个 UTF-8 字节（不是字符数），否则返回 400 `PLATFORM_TOKEN_NAME_INVALID`。

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/platform-tokens` | 当前用户的令牌：`{items:[{id,name,prefix,scope,created_at,expires_at,last_used_at}], total}`；`last_used_at` 每分钟最多更新一次 | JWT（登录会话） |
| POST | `/api/v1/platform-tokens` | 创建令牌：`{name, scope?: read\|recoverable\|write（默认 read；分别对应读操作、可恢复操作、所有操作）, expires_in_days?: 0–3650（0 不过期）}`，返回 201 `{token, item}`；`scope` 非法回 400 `PLATFORM_TOKEN_SCOPE_INVALID` | JWT（登录会话） |
| DELETE | `/api/v1/platform-tokens/{id}` | 吊销（删除）自己的令牌，立即生效，返回 204；不存在或属于别人回 404 | JWT（登录会话） |

## Plugins（插件）

已安装的签名插件包（`.gwpkg`）的管理接口，见[扩展点](../dev/extensions.md#管理接口)。这些是核心路由：不受功能门控，插件全部掉线或被卸载时照常可用；AI 助手与 MCP 读不到；每次调用都记一条审计日志。server 没有运行插件宿主时，每条路由回 503 `PLUGINS_UNAVAILABLE`。

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/plugins` | 已安装的包：`{items:[{id, version, publisher, trust, enabled, state, message?, since?, restarts, parts, isolation, roles, permissions, approve_hash, previous?, on_demand, pending?, features, actions}], check}`，按 `id` 排序；`actions` 是 server 判定的可用操作，控制面集群的成员上不含 `upgrade`；`check` 是诊断检查 `plugins`：`{id, status, message:{code, params, message}}`，什么都没装时缺省；`permissions` 是 `[{name, risk}]`，按 `name` 排序，`risk` 为 server 给出的 `low`、`elevated` 或 `high`（[权限](plugin-protocol.md#权限)） | `JWT(admin)` |
| POST | `/api/v1/plugins/install?approve=<批准值>&enable=<bool>` | 请求体是 `.gwpkg` 本身（`application/octet-stream`）。没带或带错 `approve` 时回 409 `PLUGIN_APPROVAL_REQUIRED`，`params` 给出 `id`、`version`、`approve_hash` 以及它涵盖的 `permissions`、`roles`（逗号分隔），另有它与当前已装版本相比的差异（首次安装时相对于空）：`from_version`，`permissions_added`/`permissions_removed`（`权限=风险等级`），`roles_*`、`capabilities_*`（`名称@版本`）、`features_*`、`routes_*`（`方法 路径 访问级别`）、`host_setup_*`（`类型 vendor_id:product_id`）、`devices_*` 各一对 `_added`/`_removed`，以及 `ui_mode`、`isolation`（变了才是 `旧->新`），每个键都在、没有内容时为空串；什么都不装；带对了返回 `{plugin, previous?, unchanged}`。`enable` 缺省为 `false`；装在已启用的版本之上时保持启用。控制面集群上回 409 `PLUGIN_CLUSTER_UNSUPPORTED`（`params` 为 `{action:"install", id:""}`），不读请求体、什么都不装（[ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) 的修订（2026-12-09）） | 管理会话，admin |
| POST | `/api/v1/plugins/{id}/enable` | 启用并启动服务端部分，返回该包；不再通过校验的包回 409 `PLUGIN_BROKEN` | 管理会话，admin |
| POST | `/api/v1/plugins/{id}/disable` | 停止并不再启动，返回该包；它推送的表照常执行，并按掉线计算宽限 | 管理会话，admin |
| POST | `/api/v1/plugins/{id}/restart` | 停止服务端部分并作为新实例重新启动，崩溃历史与退避从头算；按需启动的包回到 `idle`，等下一次调用。返回该包；已停用的包回 409 `PLUGIN_DISABLED{id}`，不再通过校验或被吊销的包回 409 `PLUGIN_BROKEN`，没有服务端部分的包回 422 `PLUGIN_UNAVAILABLE` | 管理会话，admin |
| POST | `/api/v1/plugins/{id}/upgrade?approve=<批准值>` | 请求体是新版本的 `.gwpkg`。没带或带错 `approve` 时回 409 `PLUGIN_APPROVAL_REQUIRED`，`params` 与安装相同，另带与已安装版本的差异 `from_version`、`permissions_added`/`_removed`（`权限=风险`）以及角色、能力、功能、路由、主机步骤、设备各一对 `_added`/`_removed` 和 `ui_mode`、`isolation`（变了时为 `旧->新`），什么都不变；批准值未变且站点设了 `plugins.policy.auto_approve_unchanged` 时不需要 `approve`。批准后停止旧版本、快照数据、启动新版本，新版本在线满 60 秒后返回 `{plugin, previous, auto_approved, unchanged}`；没通过时自动回滚，回 422 `PLUGIN_UPGRADE_ROLLED_BACK{id, version, previous, cause_code}`（`cause_code` 是失败的码，被停用、卸载或 server 停止提前结束时为 `PLUGIN_UPGRADE_CANCELLED`）。同步返回，最长约 80 秒。控制面集群上回 409 `PLUGIN_CLUSTER_UNSUPPORTED{action:"upgrade", id}`，不读请求体、什么都不改 | 管理会话，admin |
| POST | `/api/v1/plugins/{id}/rollback?restore_state=<bool>` | 回到上一版本（列表的 `previous`）并在启用时启动它，返回该包。`restore_state=true` 同时从该版本的快照恢复数据与数据标记 | 管理会话，admin |
| DELETE | `/api/v1/plugins/{id}?purge=<bool>&confirm=<影响摘要>` | 停止并卸载，删掉它推送的全部内容并重新应用保持，返回 204；`purge=true` 连数据目录（含快照）一起移到 `.trash/`，并删掉数据标记。`confirm` 必须是此刻卸载影响（`GET …/impact`）的 `confirm`：没带、带错，或预览之后影响变了（插件又推送了、换了版本），都回 409 `PLUGIN_UNINSTALL_CONFIRM_REQUIRED`，`params` 为 `{id, confirm, held_nodes, users_affected, caps_lifted, features_locked, banners, overrides}`（除 `id`、`confirm` 外都是计数），应答体另带 `impact`（与 `GET …/impact` 相同），什么都不删。不带 purge 卸载后包目录与数据仍在，此时再带 `purge=true` 卸载即清除它们。删除推送内容时本服务器的 leader 任期结束，回 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN`，`refused_code` 为 `PLUGIN_STATE_TERM_ENDED`：插件可能已停止、已部分移除，先读插件列表，再向当前的 leader 重新卸载（[ADR 0147](../adr/0147-one-cluster-refusal-and-console-reconnect.md) 决策 2） | 管理会话，admin |
| GET | `/api/v1/plugins/{id}/impact` | 此刻卸载它会改变什么，只读内存、什么都不改：`{id, version?, confirm, tables:[{kind, entries}], nodes, features, caps, banners, overrides, users_affected}`。`tables` 是要删的表；`nodes` 是释放保持的节点 id（只有它保持的节点，以及没有上限剩下时为容量保持的节点；另一个上限仍在但放宽时，它会释放的节点不计入，`caps` 列出该上限）；`features` 是将变为 `locked` 的功能键；`caps` 是被取消或放宽的集群上限（`max_nodes_with_cards`、`max_cards`）；`banners` 是它此刻显示给管理员的横幅数；`overrides` 是随它删除的覆盖 id；`users_affected` 是它推送的角色或映射涉及的用户数（schema 1 没有这类表，为 0）；`confirm` 是这一切加上各表代数与摘要、包版本的摘要。包已卸载但推送行还在（卸载中途失败），或卸载时保留了数据目录，同样回答 | `JWT(admin)` |
| GET | `/api/v1/plugins/{id}/state` | 推送状态里它的部分，读内存：`{id, installed, verified, now, down_since?, grace_s, clamp_at?, tables:[{kind, schema, generation, digest, entries, pushed_at, next_step?}], overrides}`。时刻都按插件时钟（extclock）；`down_since` 与 `clamp_at`（授予在此刻收窄）只在掉线时出现；`next_step` 是该表某条时间线下一步的时刻；`overrides` 同覆盖列表。包已卸载但行还在时 `installed` 为 `false` | `JWT(admin)` |
| GET | `/api/v1/plugins/{id}/logs` | SSE 流：先发保留的全部内容（最近 256 条监管事件，每条一个 `state` 帧 `{seq, at, state, message?, truncated?}`；最近 1 MiB 的 stderr，一个 `stderr` 帧 `{offset, text, truncated?}`），之后每有新事件或输出就再发。`truncated` 表示这之前有内容已被丢弃。登录失效或失去管理员角色时流结束；助手读不到 | 管理会话，admin |
| GET | `/api/v1/plugins/catalog` | 已导入的包索引与已安装的包合并：`{items:[{id, publisher?, installed?, best_version?, min_core_hint?, installable, reason?, refused:[{version, min_core_hint?, message}]}], errors:[{publisher, message}]}`，按 `id` 排序。`best_version` 是本 server 能装的最新构建；`installable` 表示它还没装上；`refused` 是比它新但本 server 不装的构建（如 `PLUGIN_NEEDS_NEWER_CORE`、`PLUGIN_PACKAGE_REVOKED`、`PLUGIN_BELOW_FLOOR`），由新到旧；没有可装的更新时 `reason` 是其中最新一个的拒绝原因；控制面集群的成员上 `installable` 一律为 `false`，`reason` 是 `PLUGIN_CLUSTER_UNSUPPORTED`（`action` 为 `install`，已安装的为 `upgrade` 并带 `id`）；`errors` 是不再通过校验、被略过的索引 | `JWT(admin)` |
| GET | `/api/v1/metrics/plugins` | 已安装插件的 `gpuworks_plugin_*` 指标，Prometheus 文本格式（`text/plain; version=0.0.4`），供外部 Prometheus 抓取，不写入内置时序库或历史指标目录；指标见[扩展点](../dev/extensions.md#健康横幅诊断检查与指标) | `JWT(admin)` |
| GET | `/api/v1/plugins/overrides` | 生效中的覆盖：`{items:[{id, owner, kind, entry, generation, action, value?, by_user, at, reason}]}`，按 `id` 排序 | `JWT(admin)` |
| POST | `/api/v1/plugins/overrides` | 请求体 `{owner, kind, entry, action, value?, reason}`：放松插件 `owner` 推送的一条限制，返回 201 与覆盖本身。`kind` 为 `node_holds`（`entry` 是十进制节点 id，`action` 只能是 `delete`）或 `fleet_capacity`（`entry` 是 `max_nodes_with_cards` 或 `max_cards`，`action` 为 `delete`，或带调高后上限 `value` 的 `loosen`）；`reason` 必填，最多 1024 字节。字段缺失或格式不对回 400 `FIELD_INVALID`；不满足覆盖规则回 422 `PLUGIN_OVERRIDE_REJECTED`（`params.rule`：`not_restrict`、`no_entry`、`action`、`not_looser`，`reason` 超过 1024 字节为 `reason`，提交前插件又推送改了这一条为 `superseded`）；本服务器的 leader 任期在提交前结束时回 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN`，`refused_code` 为 `PLUGIN_STATE_TERM_ENDED`：覆盖可能已保存也可能没有，先读覆盖列表，没有再向当前的 leader 提交（[ADR 0147](../adr/0147-one-cluster-refusal-and-console-reconnect.md) 决策 2） | 管理会话，admin |
| DELETE | `/api/v1/plugins/overrides/{oid}` | 撤回覆盖，所有者最后推送的限制重新生效，返回 204；不存在回 404 `PLUGIN_OVERRIDE_NOT_FOUND`；本服务器的 leader 任期在提交前结束时回 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN`，`refused_code` 为 `PLUGIN_STATE_TERM_ENDED`：覆盖可能已撤回也可能仍生效，先读覆盖列表，仍在再向当前的 leader 撤回（[ADR 0147](../adr/0147-one-cluster-refusal-and-console-reconnect.md) 决策 2） | 管理会话，admin |

字段：

- `trust`：`project`（项目根认证）或 `host`（`server.yaml` 信任的签发者认证）；包不再通过校验时缺省。
- `state`：服务端部分不能运行时是 `disabled`、`installed`（没有服务端部分）、`broken`（不再通过校验）、`revoked`（构建或证书被吊销）或 `needs_host_setup`（已启用，但 root 还没在本机应用它声明的主机步骤，或应用的是别的步骤；`message` 是 `PLUGIN_HOST_SETUP_REQUIRED{id, command}`，`command` 是要执行的命令）；其余是进程状态 `starting`、`running`、`degraded`、`backoff`、`crashloop`、`stopping`、`stopped`、`failed`，按需启动的服务端部分没有运行时是 `idle`。`message` 是原因的码与参数（如 `PLUGIN_CRASHLOOP`、`PLUGIN_HANDSHAKE_REFUSED`、`PLUGIN_FILE_MISMATCH`；没有自己 cgroup 的插件因内存超限被重启时是 `PLUGIN_MEMORY_EXCEEDED`，参数 `id`、`rss_mib`、`limit_mib`），没有可说的就缺省。 插件停止读取请求体被重启时为 `PLUGIN_STALLED{id, stalled_s}`，见[扩展点](../dev/extensions.md#监管)。
- `since`：进入当前进程状态的时间，未受监管时缺省；`restarts`：第一次之后又启动了几个进程。
- `parts`：包含的部分 `server`、`node`、`ui`、`store`；`isolation`：`landlock` 或 `none`。
- `previous`：比当前版本旧的最新已解包版本，留作回滚，没有时缺省；`on_demand`：服务端部分按需启动；`pending`：已导入的索引提供的更新构建 `{version}`，没有时缺省；`features`：包声明的功能键 `[{key, availability}]`，按 `key` 排序，`availability` 为此刻的 `full`、`read_only` 或 `locked`。
- `actions`：服务端算出的当前可做的动作 `enable`、`disable`、`restart`、`uninstall`、`purge`（带 `purge=true` 的卸载）、`upgrade`（每个已安装的包）与 `rollback`（有 `previous` 时）。
- `check`：`message` 是检查结果的码与参数；`status` 为 `fail`（`CHECK_PLUGINS_FAILING`：有已启用的包处于崩溃循环、`failed`、`broken`、被吊销或 `needs_host_setup`）、`warn`（`CHECK_PLUGINS_INCOMPATIBLE`：有已启用的包需要此服务器不提供的能力）或 `pass`（`CHECK_PLUGINS_OK`）；`message.params.ids` 是以逗号分隔的包 id。
- 覆盖的 `generation`：建立覆盖时所有者该种类的代数；`by_user`：建立它的管理员的用户 id；`value`：`loosen` 调高后的上限，`delete` 时缺省。所有者之后的推送改了这一条时，覆盖被取代并删除，管理员看到 24 小时的横幅 `PLUGIN_OVERRIDE_SUPERSEDED`。

调用插件失败时的码（`PLUGIN_UNAVAILABLE`、`PLUGIN_BUSY`、`PLUGIN_TIMEOUT`、`PLUGIN_ROUTE_FAILED`）见[扩展点](../dev/extensions.md#调用与路由表)。其中 `PLUGIN_UNAVAILABLE` 在调用到达插件之前被拒绝时回 503，可重试（`Retry-After: 5`）；调用（不论方法）在宿主已占用连接、请求头尚未写出时失败，回 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN`，`refused_code` 为 `PLUGIN_UNAVAILABLE`；`PLUGIN_BUSY` 回 503，`Retry-After: 1`；插件自己以 503 作答时原样转给客户端（[ADR 0147](../adr/0147-one-cluster-refusal-and-console-reconnect.md) 决策 2）。

已安装的包声明的路由挂在 `/api/v1/x/<id><pattern>`，鉴权按路由的 `access`（`admin`、`admin_session`、`member`，`public` 不鉴权、按客户端地址限流），见[扩展点](../dev/extensions.md#插件路由)。除上面四个码（分别回 503 带 `Retry-After: 5`、503 带 `Retry-After: 1`、504、502）外：路径不是规范形式 400 `PLUGIN_ROUTE_PATH_INVALID`；插件返回了不予转发的应答（未声明 `html` 的 HTML、不合法的产品错误）502 `PLUGIN_ROUTE_RESPONSE_INVALID{id}`；请求体超过路由上限 413 `REQUEST_TOO_LARGE{max_bytes}`；公开路由超出速率 429 `TOO_MANY_REQUESTS`；没有匹配的路由是核心的 404 或 405。

错误：未安装 404 `PLUGIN_NOT_INSTALLED`；需要批准、包已损坏、同版本不同内容（`PLUGIN_VERSION_CONFLICT`）、声明的功能键已由编译模块或另一个已安装的包提供（`PLUGIN_FEATURE_TAKEN{id, feature, owner}`，在要求批准之前检查）、包 id 与编译进 server 的模块同名（`PLUGIN_ID_TAKEN{id}`，同样在要求批准之前检查）、插件数据比该构建新（`PLUGIN_STATE_TOO_NEW`）、重启已停用的包（`PLUGIN_DISABLED`）、卸载没带对影响摘要（`PLUGIN_UNINSTALL_CONFIRM_REQUIRED`）、升级进行中再安装同一 id（`PLUGIN_UPGRADE_IN_PROGRESS{id}`）、没有可回滚的上一版本（`PLUGIN_NO_PREVIOUS_VERSION{id}`）或 `restore_state` 时没有该版本的快照（`PLUGIN_SNAPSHOT_MISSING{id, version}`）409；升级的包 id 与路径不符 422 `PLUGIN_UPGRADE_ID_MISMATCH{id, package_id}`；升级前无法快照数据 500 `PLUGIN_SNAPSHOT_FAILED{id}`；在 Linux 以外的平台上安装声明了主机步骤的包 422 `PLUGIN_HOST_SETUP_UNSUPPORTED{id}`；包过大 413 `PLUGIN_PACKAGE_TOO_LARGE`；其余被拒的包 422，码见[插件协议与线上格式](plugin-protocol.md)；`enable`、`purge`、`restore_state` 不是布尔值 400 `FIELD_INVALID`。

插件进程调用的宿主接口不在 `/api/v1` 之下，它的错误码（如 `PLUGIN_ROLE_REQUIRED`、`PLUGIN_HOST_NOT_PERMITTED`、`PLUGIN_HOST_ARGUMENT_INVALID`）见[宿主接口的时钟、就绪、自有状态与派生密钥](plugin-protocol.md#宿主接口的时钟就绪自有状态与派生密钥)。

## Providers（云厂商租机）

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/providers/kinds` | 支持的云厂商种类，含各自的凭据字段（`credential_fields[].default_value` 为可选的非敏感字段创建默认值，`placeholder` 仅为提示）、默认 `server_dial` 监听地址，以及 `server_dial_supported`（AutoDL 为 false：Pro 实例只开放 HTTP 端口）与 `server_dial_auto_port`（Vast、RunPod 为 true：驱动按平台的端口映射自选监听端口与接入地址），以及 `resources`：该类型能接入的资源 `[{type,product?}]`，`type` 为 `vm`（虚拟机）、`container`（容器实例）、`host`（物理机）、`kubernetes` 或 `slurm`，`product` 是厂商自己的产品名（如 `ECS`、`ACK`、`E-HPC`），实例类在前、Kubernetes 次之、Slurm 在最后；`slurm` 只有驱动能列出账号下的 HPC 集群（`can_list_hpc_clusters`）的类型才有（阿里云的 E-HPC），`kubernetes` 同理对应 `can_list_clusters`；`category` 是该类型的账号所属的平台类型（`public_cloud`、`private_cloud`），供客户端分组。响应为 `{items,total,categories}`：`categories` 是按控制台展示顺序排列的平台类型，每项 `{id,kinds,resources?,kube_cluster?}`，`kinds` 是归入该类型的 `kind`（顺序同 `items`）；厂商类平台类型只在有 kind 归入时出现，没有声明平台类型的 kind 归入 `other`；`kubernetes` 与 `slurm` 两项总在最后（`kubernetes` 在前）：`kubernetes` 的 `kube_cluster` 为 true、`resources` 为 `[{type:"kubernetes"}]`，`slurm` 的 `cluster_kind` 为 `slurm`、`resources` 为 `[{type:"slurm"}]`，两者的 `kinds` 都是空数组，表示以集群条目（`POST /kube/clusters`、`POST /slurm/clusters`）添加，而不是添加厂商账号；`states` 是 `GET /providers` 的 `state` 筛选接受的值，按外部平台页给出的顺序：云账号自身的状态在前，集群条目的接入状态在后 | JWT |
| GET | `/api/v1/providers` | 已配置的云厂商账号列表；可按 `state`（`valid`、`invalid`，以及集群条目的接入状态 `active`、`pending`、`stalled`、`revoked`：账号自身处于其中某个状态，或它接入的集群条目处于其中某个状态时列出，与外部平台页显示的行一致）与 `category`（`public_cloud`、`private_cloud`）筛选，逗号分隔的几个值任一满足即可，其他值回 400 `LIST_FILTER_INVALID`；带 `state` 时响应另有 `standalone_entries`（见[需要关注](#需要关注)）；每项的 `category` 是该类型所属的平台类型（ZStack Cloud 为 `private_cloud`，公有云厂商为 `public_cloud`），由 `kind` 推导，不单独保存；`resources` 同 `/providers/kinds`；`instance_count` 是上次同步到的实例数（不含托管 Kubernetes 集群的节点和 HPC 集群的计算节点：集群接入后它们是集群的节点，不当实例数）；`node_count` 是经该账号接入的计算节点数（它的实例上的节点加它的集群的节点，同一台机器只计一次），与 `GET /nodes?source=provider:<id>` 列出的节点同口径；`synced_at` 是上次成功列出该账号实例的时间（RFC 3339），从未同步过时省略，同步失败不改它 | JWT |
| POST | `/api/v1/providers` | 新增云厂商账号 | JWT |
| GET | `/api/v1/providers/{id}` | 编辑回读：已保存的 endpoint/public_key 及字典声明的非 secret extra；不回填厂商默认值，不返回密钥。读取凭据失败返回 500，列表仍可用 | 登录会话（平台令牌及 AI/MCP 不可读） |
| PUT | `/api/v1/providers/{id}` | 更新云厂商账号 | JWT |
| DELETE | `/api/v1/providers/{id}` | 删除云厂商账号，连同它的实例记录及该账号的 Cloud 主机发现快照缓存（同一事务，失败回滚）；不释放云上的实例和集群，已接入的节点保留；从它接入的集群条目保留，`source` 去掉、`pool_ids` 不变，此后按独立接入的集群处理（`can_apply`、`can_remove` 为 false，`operation_blocked` 为 `no_source`）；账号仍有关联的节点或未确认释放的资源租约时回 409 `PROVIDER_IN_USE`（`reason` 为 `linked_nodes` 或 `unreleased_leases`） | JWT |
| POST | `/api/v1/providers/{id}/sync` | 同步该账号下的实例：列出的实例写入/更新，云端已不存在的实例行移除（关联节点保留，带外恢复置 `stopped`）；返回的 `count` 与 `instances` 同实例列表，不含托管 Kubernetes 集群的节点和 HPC 集群的计算节点；成功时把当前时间记为账号的 `synced_at`；列举失败返回 424、不改动实例行和 `synced_at` | JWT |
| POST | `/api/v1/providers/test` | 测试一组尚未保存的凭据：`{kind, endpoint?, api_key?, public_key?, private_key?, extra?}`；以 SSE 逐项返回检查结果，测试失败仍是 200，见[云平台连接测试](#云平台连接测试)；`kind` 未注册返回 400 `PROVIDER_KIND_UNKNOWN`（`kind`） | JWT |
| POST | `/api/v1/providers/{id}/test` | 测试已保存的账号；请求体可省略，给出时为 `{endpoint?, api_key?, public_key?, private_key?, extra?}`，非空字段只在本次测试里覆盖已保存的值（留空的密钥沿用已保存的值，规则同更新账号），不落库、不返回已保存的密钥；响应同上，见[云平台连接测试](#云平台连接测试)；账号不存在返回 404 | JWT |
| GET | `/api/v1/providers/{id}/clusters` | 该账号下的托管 Kubernetes 集群，实时向云厂商读取、不落库：`{items:[{external_id,name,region,version,type?,type_label?,state,running,public_api,gpu_pools:[{id,name,gpu_model,gpu_count,nodes,vendor,in_entry}],entry?:{uuid,name},connectable,agent_image_source}],total}`；`connectable` 说明能否由它新建条目：集群运行中、有 GPU 节点池且还没有条目；`type` 是集群属于厂商的哪种产品（`ack_managed`、`ack_dedicated`、`ack_edge`、`ack_lingjun`、`ack_registered`、`doks`），`type_label` 是它的中英文名称，驱动分辨不出时两者都不出现；Pod 运行在虚拟节点上的集群（ACK Serverless、ACS）没有能运行 agent 的节点，不列出；`agent_image_source` 是由它建条目时默认的 agent 镜像仓库（按地域）；`entry` 是已由它建的集群条目，`in_entry` 说明该节点池是否已在条目里（DaemonSet 在它的节点上运行）；驱动没有集群能力回 501，云厂商报错回 424 | JWT |
| GET | `/api/v1/providers/{id}/hpc-clusters` | 该账号下的 HPC 集群（阿里云 E-HPC），向云厂商读取、不落库：要逐个地域询问，连接冷时要几秒，所以 server 在内存里留着上一次读到的列表（最长 24 小时），请求立刻拿到它，`listed_at` 是那次读取的时间；列表超过 15 秒时同时在后台重新读取（每个账号同一时刻只读一次），最多等 1 秒，读完就返回新的，否则返回旧的并带 `refreshing: true`，控制台过 2 秒再取一次；还没有读过时等这次读取；`?fresh=1` 等新的读取完成（同步之后用）。与托管 Kubernetes 集群的列表（`/clusters`）并列而不合并：两者是不同的云产品，权限、字段和失败各自独立，一个读不到不影响另一个。先问 E-HPC 在哪些地域有服务（`ehpc:ListRegions`；密钥没有这个权限或调用失败时，改为逐个询问账号的每个地域），再逐个地域只在它自己的 E-HPC 地址读取 `ehpc:ListClusters`（分页读完；不借用别的地域或中心地址的答案，因为响应里没有地域，借来的集群会被记到被问的地域名下），同一个集群只列一次，每个地域各自成败，一个失败不拖垮别的：没有 E-HPC 服务的地域、账号在该地域没有开通 E-HPC 的（代码属 `NotActivated`/`NotOpen`/`NotEnabled` 一类）跳过，没有集群；个别地域失败（限流、该地域的 RAM 策略不放行、网络等）时返回其余地域的集群并标 `partial`；所有地域都失败时才整体失败。`{items:[{external_id,name,region,scheduler,scheduler_version,state,state_tone,vendor_state,running,compute_nodes?,gpu_nodes?,connectable,can_apply,unsupported_reason?,not_connectable_reason?,entry?:{uuid,name}}],total,access,permission?,code?,partial,failed_regions:[{region,code,message,permission?}]}`（地域、ID 升序）：`access` 为 `ok`、`permission_missing`（没有任何地域读得动，且都是 RAM 拒绝：`permission` 是缺的动作 `ehpc:ListClusters`，`items` 为空，不是错误）或 `not_activated`（没有任何地域读得动，账号都没开通 E-HPC：`code` 是云厂商的原话，`items` 为空）；`partial` 为 true 表示有地域没读到，它们在 `failed_regions`（`code`、`message` 是云厂商的，因 RAM 拒绝时带 `permission`），这些地域里的集群可能不在 `items` 里：集群里一个 GPU 节点都还没有、或还没同步过，照样列出；`name` 云厂商没给时是 `external_id`；`scheduler` 为小写的调度器（`slurm`、`pbs`…），`scheduler_version` 是云厂商报的版本；`state` 是集群状态的稳定代码（`uninit`、`creating`、`initing`、`pending`、`running`、`exception`、`stopping`、`stopped`、`releasing`，云厂商文档以外的词是 `unknown`），文字由客户端按语言写；`state_tone` 是状态的颜色语义（`success`、`info`、`neutral`、`danger`），`vendor_state` 是云厂商的原话，`running` 为它报告可用；`compute_nodes` 是云厂商此刻列出的该集群计算节点数（任何状态：创建中、运行中、异常；E-HPC 的 `ListClusters` `Nodes` 三项计数之和，同一次实时读取，列表没给计数时没有这个字段：数量未知，不是 0），云厂商不说其中哪些带 GPU，所以它不是 GPU 节点数；`gpu_nodes` 是上次实例同步里该集群带 GPU 的计算节点数，只在没有 `compute_nodes` 时给出（同步可能是很久以前的，实时计数优先；还没有同步列出过该集群时也没有这个字段）；`connectable` 说明能否由它新建 Slurm 条目：集群运行中、调度器是 Slurm 且还没有条目；`can_apply` 说明建好后平台能否经云账号在 Slurm 管控节点上执行 setup（驱动能在 Slurm 管控节点执行命令；集群的地域和调度器来自上次同步里它的节点，没有节点时来自这次读到的列表，整个响应只读一次云厂商，不是每个集群读一次）；`unsupported_reason` 是没有条目的集群根本不能接入的原因，现在只有 `scheduler_not_slurm`（调度器不是 Slurm），客户端据此写提示，不自己比较调度器（集群还在创建、云厂商还没给出调度器时不算）；`not_connectable_reason` 是 Slurm 集群没有条目、因为状态暂时不能接入的原因，`cluster_starting`（创建或初始化中，运行后可接入）、`cluster_pending`（待配置）、`cluster_exception`（异常，要先在 E-HPC 控制台处理）、`cluster_stopped`（已停止或停止中，要先在控制台启动）、`cluster_releasing`（释放中）或 `cluster_state_unknown`，与 `unsupported_reason` 至多给一个，调度器的原因优先；`entry` 是已由它建的 Slurm 条目。驱动没有 HPC 集群能力回 501，所有地域都失败（不是 RAM 拒绝或未开通）回 424 | JWT |
| POST | `/api/v1/providers/{id}/instances` | 租用新实例；云厂商报错返回 424（不支持返回 501） | JWT |
| GET | `/api/v1/providers/{id}/instances` | 该账号自己的实例列表；账号下托管 Kubernetes 集群的节点（云厂商也把它们列为实例）不在其中，它们随集群接入，对其开关机、释放或调整规格返回 409 `PROVIDER_INSTANCE_IN_CLUSTER`；HPC 集群（阿里云 E-HPC）的计算节点同样不在其中，它们随 Slurm 集群条目接入，由 `GET /providers/{id}/hpc-clusters` 以集群列出，对其开关机、释放、调整规格或安装返回 409 `PROVIDER_INSTANCE_IN_HPC_CLUSTER`；`actions` 是实例现在允许的操作（`power_on`、`power_off`、`install`、`delete` 中的若干个），客户端按它展示、不自行推断 | JWT |
| DELETE | `/api/v1/providers/{id}/instances/{externalID}` | 释放/删除实例；云厂商确认后移除该实例行；云厂商报错返回 424（不支持返回 501），实例行不变；托管集群的节点回 409 `PROVIDER_INSTANCE_IN_CLUSTER`（`cluster`），HPC 集群的计算节点回 409 `PROVIDER_INSTANCE_IN_HPC_CLUSTER`（`cluster`），都不调用云厂商 | JWT |
| POST | `/api/v1/providers/{id}/instances/{externalID}/power` | 开关机；云厂商报错返回 424（不支持返回 501）；托管集群的节点回 409 `PROVIDER_INSTANCE_IN_CLUSTER`，HPC 集群的计算节点回 409 `PROVIDER_INSTANCE_IN_HPC_CLUSTER` | JWT |
| POST | `/api/v1/providers/{id}/instances/{externalID}/resize` | 变更实例规格；云厂商报错返回 424（不支持返回 501）；托管集群的节点回 409 `PROVIDER_INSTANCE_IN_CLUSTER`，HPC 集群的计算节点回 409 `PROVIDER_INSTANCE_IN_HPC_CLUSTER` | JWT |
| POST | `/api/v1/providers/{id}/install` | 在已租实例上安装 agent；连接参数同创建节点。需要重启 Pod 时先返回 409，显式允许后才修改；见[云实例安装与重启确认](#云实例安装与重启确认)；实例是托管 Kubernetes 集群的节点时回 409 `PROVIDER_INSTANCE_IN_CLUSTER`（`cluster`）；是 HPC 集群的计算节点时回 409 `PROVIDER_INSTANCE_IN_HPC_CLUSTER`（`cluster`；它们随集群条目接入，不逐台安装） | JWT |

云厂商相关接口里，云厂商 API 或实例 SSH 出错一律返回 424 Failed Dependency，正文 `{error}` 是原因。不用 502/504：Cloudflare 等 CDN/隧道会把源站 502/504 的正文换成它自己的错误页，原因就丢了。

### 云平台连接测试

`POST /api/v1/providers/test` 与 `POST /api/v1/providers/{id}/test` 的响应是 SSE（`Content-Type: text/event-stream`）。
请求本身有误（JSON 无法解析、`kind` 未注册、账号不存在）在开始推送前按普通错误返回；一旦开始推送，HTTP 状态恒为 200，测试结果在事件里。

每完成一项检查推送一个 `check` 事件，全部结束后推送一个 `done` 事件：

```text
event: check
data: {"seq":4,"name":"tcp_connect","status":"failed","duration_ms":12,"code":"PROVIDER_TCP_REFUSED","hint":"tcp_refused"}

event: done
data: {"ok":false,"failed":["tcp_connect"]}
```

- `check`：`{seq, name, status, duration_ms, code?, detail?, hint?}`。`status` 为 `ok`、`failed` 或 `skipped`；`code` 只在 `failed` 时出现，是稳定的错误码；`hint` 是给客户端选取说明文字的键；`detail` 的键随检查项而不同（见下表）。云厂商返回的原文、凭据与代理变量的值都不会出现在事件里，失败原因写入 server 日志（凭据值已替换）。
- `done`：`{"ok":true}`；有检查失败时为 `{"ok":false,"failed":[...]}`，`failed` 按推送顺序列出失败的检查项；测试无法跑完（已保存的配置读不出、该类型的驱动未注册，或整次测试超过 2 分钟）时为 `{"ok":false,"code":"PROVIDER_TEST_UNAVAILABLE"}`。
- 客户端断开连接即取消测试，不再推送后续事件。

检查项按下表顺序执行。一项失败时，依赖它的检查项为 `skipped`，`hint` 为 `depends_failed`，`detail.depends` 是它所依赖的那一项；其余检查项照常执行。

| `name` | 检查内容 | 通过时的 `detail` | 失败的 `code`（`hint`；`detail`） |
|---|---|---|---|
| `endpoint_format` | endpoint 是不带用户名、查询串的 http(s) 地址；留空时用该类型的默认地址 | `scheme`、`host` | `PROVIDER_ENDPOINT_INVALID`（`endpoint_empty`、`endpoint_shape`） |
| `credentials_shape` | 该类型的必填凭据字段都已填写 | `fields`（必填字段数） | `PROVIDER_CREDENTIAL_MISSING`（`credential_missing`；`field`） |
| `dns_resolve` | server 能解析 endpoint 的主机名 | `ips`，endpoint 本身是 IP 时另有 `literal: true` | `PROVIDER_DNS_FAILED`（`dns`；`host`） |
| `tcp_connect` | server 能连上 endpoint 的端口 | `address`、`rtt_ms` | `PROVIDER_TCP_REFUSED`（`tcp_refused`）、`PROVIDER_TCP_UNREACHABLE`（`tcp_unreachable`）、`PROVIDER_TCP_TIMEOUT`（`tcp_timeout`） |
| `tls_handshake` | https 的 TLS 握手与证书校验 | `server_name`、`cert_days_left`；http 为 `mode: "plain_http"` | `PROVIDER_TLS_FAILED`（`tls`） |
| `proxy_detect` | server 进程的代理环境变量，以及访问 endpoint 是否经过代理 | `proxy: "none"`，或 `proxy: "env"`、`variables`（已设置的变量名，按字典序）、`used` | `PROVIDER_PROXY_FAILED`（`proxy`）：代理设置无法使用 |
| `clock_skew` | endpoint 响应的 `Date` 与 server 时钟相差不超过 5 分钟 | `skew_seconds`；没有或无法解析 `Date` 时为 `date_header: "absent"` 或 `"unparseable"` | `PROVIDER_CLOCK_SKEW`（`clock_skew`；`skew_seconds`）、`PROVIDER_HTTP_UNREACHABLE`（`http`） |
| `auth_request` | 用这组凭据向云厂商发一次校验请求 | 无；ZStack 为 `auth`、`hosts` | `PROVIDER_AUTH_FAILED`（`auth`）；ZStack 为 `ZSTACK_*` 错误码 |

访问 endpoint 要经过代理时，server 需要连上的是代理：`dns_resolve` 与 `tcp_connect` 改为检查代理的地址，通过时 `detail` 为 `target: "proxy"`（`tcp_connect` 另有 `rtt_ms`），失败时为 `PROVIDER_PROXY_FAILED`（`proxy`；`target: "proxy"`）；`tls_handshake` 为 `skipped`、`hint` 为 `via_proxy`；代理拒绝连接 endpoint 时 `clock_skew` 以 `PROVIDER_PROXY_FAILED` 失败。

没有 endpoint 的类型（阿里云，由驱动按地域选择地址）：`endpoint_format` 与 `dns_resolve` 到 `clock_skew` 各项为 `skipped`、`hint` 为 `not_applicable`，这种跳过不影响后面的检查项，`auth_request` 照常执行。

ZStack Cloud 在 `auth_request` 之后还有四项，失败时为 `ZSTACK_*` 错误码：

| `name` | 检查内容 | `detail` |
|---|---|---|
| `protocol_shape` | Cloud 的 GPU 查询协议属于哪一代 | `shape`（`modern`、`intermediate`、`legacy`、`gpu_query`，失败时 `unsupported`）、`allocation_field`（`present`、`absent`、`unobserved`）、`cpu_reservation_config`（`bound`、`unbound`、`unprobed`、`error`）；失败时另有 `missing` |
| `api_endpoints` | 产品要用的只读接口是否存在 | `absent`、`denied`、`gpu_query: "pci_fallback"`（各自有才出现）；失败时为 `missing` 或 `endpoint` |
| `read_permissions` | 产品实际会发的只读查询是否被允许 | `queries: "all"`；失败时为 `denied`（`hint` 为 `zstack_permission`）或 `query` |
| `resource_summary` | 读到的资源数量 | `hosts`、`gpus`、`gpus_free` |

### 云实例安装与重启确认

`POST /api/v1/providers/{id}/install` 在已租实例安装 agent，`server_url` 的要求及错误码同[创建节点](#创建节点的连接参数)。

`install_dir` 省略为 `/opt/gpuworks`；显式填写时必须是以 `/` 开头、非根目录的绝对路径，不展开 `~`，否则在创建节点前返回 400 `INSTALL_DIR_INVALID`（`dir`）。填写的目录不可写时安装失败、不回退；实际安装目录会记录到节点，供带外重启、重装使用。

`no_systemd: true` 让 Linux agent 用 nohup，不注册 `gpuworks-agent.service`，规则同[SSH 检查与安装](#ssh-检查与安装)。

- Vast、RunPod 的 `server_dial_auto_port=true`：使用 `connect_mode=server_dial` 且 `server_dial_address` 留空时，自动选已映射且无人监听的 TCP 端口，并保存监听端口与公网接入地址。
  显式给 `server_dial_listen` 时优先用其端口，但该端口必须已经映射。
- AutoDL 的 `server_dial_supported=false`，不支持此模式。
- 阿里云云助手不处理 `server_dial`，自动选择时改用 SSH；云助手在线时，经 SSH 安装前会把平台公钥加入 root 的 `authorized_keys`。

RunPod 需要开放端口或补平台公钥时，先返回 409 `INSTANCE_RESTART_REQUIRED`，此时尚未修改 Pod。
`params.need` 为 `port`、`ssh_key` 或 `ssh_key_port`；`agent_dial` 也可能需要补公钥。
确认后带 `allow_instance_restart:true` 重试，才会修改并重启 Pod，**全部端口会重新编号**。
安装失败返回 424 `{error}`，内容为 SSH 登录、实例授权等需要处理的原因。

## Web Terminal

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/nodes/{uuid}/terminal` | 打开 Web 终端会话（WS upgrade；host 或 container target）。客户端可发 `{"type":"ping"}` 保活，服务端回 `{"type":"pong"}`（不刷新空闲超时）。会话结束时服务端发 `{"type":"exit","code":…}`；不是 Shell 自己退出时另带 `cause`（`{code, message}`，`message` 为英文 fallback）：`TERMINAL_AGENT_DISCONNECTED`（与节点 agent 的连接被切断）、`TERMINAL_INPUT_FAILED`（节点上的 Shell 不再接收输入，连接本身没断）、`TERMINAL_ACCESS_ENDED`（会话期间调用方的登录或终端权限失效）、`TERMINAL_ACCESS_UNCHECKED`（服务端一时无法复核调用方的权限，不是拒绝）；空闲超时带 `reason`。没有 exit 就断开的连接是与控制面的连接中断 | 管理员登录会话（平台令牌一律 403 `PLATFORM_TOKEN_NOT_ALLOWED`，`write` 令牌也不行） |
| GET | `/api/v1/nodes/{uuid}/terminal/settings` | 该节点终端能力与限制（kill switch、并发上限等） | JWT(admin) |
| GET | `/api/v1/terminal/sessions` | 终端会话审计记录（仅元数据，不留终端内容） | JWT(admin) |

## Networks

见[配置节点网络](../how-to/configure-networks.md)。

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/networks` | 网络列表（含加载关系、解析节点数、有提示的节点数）与角色/类型字典（`types`：`host_ethernet` / `host_rdma` / `accelerator_rdma` / `accelerator_hccs` / `accelerator_ub`；`type_roles`：每种类型可承担的角色）；第一项是管理网（`id` 0、`builtin: true`），其 `carried_roles` 列出至少一个节点由管理网承担的角色，没有时为 `[]` | JWT |
| POST | `/api/v1/networks` | 新建网络（名称、角色、类型、CIDR、网卡名通配）。加速器 RDMA、HCCS 和 UB 只能承担参数角色，否则返回 `NETWORK_TYPE_ROLE_INVALID` | JWT(admin) |
| GET | `/api/v1/networks/{id}` | 网络详情：加载关系、解析到的节点（网卡/IP/HCA/提示，以及节点的用户标签 `labels`）、最近一次内部测试；`id` 0 是管理网，`carried_roles` 与列表一致，节点带 `roles_off`；不能修改、删除、加载（返回 404），可以发起内部测试 | JWT |
| GET | `/api/v1/networks/{id}/search` | 搜索当前网络解析到的节点（`kind=nodes`）或配置的加载对象（`kind=attachments`）。可选的 `q` 按子串匹配，忽略大小写。查询节点时，可重复传入 `role` 和 `source`。同类条件匹配任一值，角色、来源和关键词同时生效。返回 `{"ids":[...]}`，元素分别为节点 UUID 或字符串形式的加载项 ID。未设置关键词和筛选条件时返回所选范围内全部 ID。 | JWT |
| PATCH | `/api/v1/nodes/management-roles` | 批量修改管理网角色：`{"node_uuids":[...],"allow":[...],"deny":[...]}`，只改列出的角色，所有节点同一事务，返回 `{"updated":N}`（实际有变化的节点数）；节点不存在返回 404 `MANAGEMENT_ROLES_NODE_NOT_FOUND` | JWT(admin) |
| PUT | `/api/v1/nodes/{uuid}/management-roles` | 设置该节点管理网不承担的角色（`{"roles_off":[...]}`），返回该节点的网络视图；只对新实例生效 | JWT(admin) |
| PUT | `/api/v1/networks/{id}` | 修改网络 | JWT(admin) |
| DELETE | `/api/v1/networks/{id}` | 删除网络及其加载关系与测试记录（运行中的实例不受影响） | JWT(admin) |
| POST | `/api/v1/networks/{id}/attachments` | 加载到一个节点（可带网卡/IP/HCA 覆盖）或一个节点标签 | JWT(admin) |
| PUT | `/api/v1/networks/{id}/attachments/{attachmentID}` | 修改节点加载的覆盖值 | JWT(admin) |
| PUT | `/api/v1/networks/{id}/attachments/{attachmentID}/label` | 修改标签加载项的 `label_key` 与 `label_value`，保留加载项 ID 和加载时间。更新直接节点加载项返回 400，加载项不存在或属于其他网络返回 404，同一网络已加载该标签选择器返回 409 | JWT(admin) |
| DELETE | `/api/v1/networks/{id}/attachments/{attachmentID}` | 移除加载 | JWT(admin) |
| POST | `/api/v1/networks/{id}/tests/estimate` | 同一个请求体，不发起测试：返回解析出的节点数与节点对数；卡测试另返回 `card`（`rounds`、`probes`、最长耗时 `seconds`、上限 `max_seconds`）。发起会被拒绝的请求在这里以同样的错误被拒绝 | JWT(admin) |
| POST | `/api/v1/networks/{id}/tests` | 发起内部测试（`kind`：tcp / rdma_tool / card_ping / card_matrix；rdma_tool 需主机 RDMA 网络，card_ping（同号加速卡互 ping）与 card_matrix（全卡矩阵）需加速器网络。UB 通过两端 EID 使用 `-ub_ping`，HCCS 网络使用 `hccn_tool -hccs_ping`，RoCE 网络使用 `-ping`；轮数 × 3 秒超过 10 分钟时返回 `NETWORK_TEST_TOO_LONG`；`scope`：all / nodes / label；`id` 0 测管理网，只支持 tcp），返回 202 与运行记录（`node_uuids` 是被测节点，发起时固定，运行中尚无 `pairs` 时已给出）；由 controller 执行 | JWT(admin) |

网络详情的 `attachments[].unresolved` 为 `true` 时，该直接加载项指定的节点未出现在本网络的有效节点中。

最近一次内部测试 `latest_test.failed_count` 统计结果为失败的节点对，部分通过的节点对计入 `partial_count`。每个节点对的 `rails[].passed` 表示该链路是否通过，`rail_count` 和 `rail_passed_count` 分别是链路总数和通过数（零时省略）。加速卡测试只计入实际探测的卡对。主机 RDMA 使用通过链路的实测平均带宽 `avg_rail_gbps`，仅保存汇总带宽的历史记录没有此字段。全通节点对的带宽读数低于本次测试最快有效读数的十分之一时，服务端返回 `slow: true`。

## Settings / Network Presets

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/updates` | 检查 server、镜像目录和模板目录的更新；`refresh=true` 强制重查，未强制且 `auto_check=false` 时只读上次结果。返回 `update_available`，server 另有 `self_upgrade`、`self_upgrade_blocker`。无可用源仍返回 200、`available=false`，`unavailable_reason` 为 `unpublished/invalid/unreachable`；版本类型没有在线渠道时为 `no_channel`，不查询任何源。见[更新检查结果](#更新检查结果) | JWT(admin) |
| POST | `/api/v1/updates/prefetch` | 登录页请 server 在后台开始检查更新：不需登录，总是 204 空响应、不透露任何结果；已有新鲜的检查（成功 1 小时、失败 5 分钟内）或已有检查在跑、自动检测已关闭、或版本类型没有在线渠道时什么也不做，所以无论调用多频繁，server 对外的检查次数不变 | 无 |
| PUT | `/api/v1/updates/channel` | 切换更新渠道 `{"channel":"release"\|"nightly"}`：写入 `server.yaml` 的 `update_channel` 并立即生效，返回 `{channel}`；没有 server.yaml 时 409 `UPDATE_CHANNEL_READ_ONLY`，其他值 400 `UPDATE_CHANNEL_INVALID`，版本类型没有在线渠道时 409 `UPDATE_NO_CHANNEL` | JWT(admin) |
| PUT | `/api/v1/updates/auto-check` | 开关自动检测新版本 `{"enabled":true\|false}`：写入 `server.yaml` 的 `auto_check_updates`（开启时删除该键）并立即生效，返回 `{enabled}`；关闭后 `prefetch` 不再检查，也不拉取通知。自动检查附带安装标识与版本，节点数与 GPU 型号只在 `usage_report` 开启时附带（见[配置](configuration.md#镜像目录与镜像拉取)）。没有 server.yaml 时 409 `UPDATE_AUTO_CHECK_READ_ONLY`，缺少、为 null 或请求体不是合法 JSON 时 400 `UPDATE_AUTO_CHECK_INVALID`，不是布尔值时 400 `REQUEST_FIELD_TYPE`（`params.field` 为 `enabled`） | JWT(admin) |
| GET | `/api/v1/usage-report` | 用户体验改进计划状态 `{enabled, editable, last_day?, last_attempt?: {at, day, ok, error?}, next_due_at?}`：是否加入（`server.yaml` 的 `usage_report`）、能否在控制台修改、最近一份送达的报告覆盖的 UTC 日、本进程最近一次投递、下一份报告的预计时间（[用户体验改进计划](usage-report.md)） | JWT(admin) |
| PUT | `/api/v1/usage-report/enabled` | 加入或退出 `{"enabled":true\|false}`：写入 `server.yaml` 的 `usage_report`（加入时删除该键）并立即生效，返回状态。没有 server.yaml 时 409 `USAGE_REPORT_READ_ONLY`，缺少、为 null 或请求体不是合法 JSON 时 400 `USAGE_REPORT_INVALID`，不是布尔值时 400 `REQUEST_FIELD_TYPE`（`params.field` 为 `enabled`） | JWT(admin) |
| GET | `/api/v1/usage-report/preview` | 下一份报告的原文（`application/json`，与实际发送的字节相同，不取走进程内计数）；未接入改进计划的服务端 404 `USAGE_REPORT_UNAVAILABLE` | JWT(admin) |
| GET | `/api/v1/diagnostics/debug-session` | 当前调试采集（或上一次）`{session, limits}`：`session` 为 `{id, started_by, started_at, until, max_bytes, deployment_ids, nodes: [{uuid, name, state, reason?}], open, ended?, ended_at?, server_log_bytes, request_bytes, requests}`，从未开过时为 `null`；`limits` 是时长与大小的默认值和上限。节点 `state` 为 `collecting`、`skipped`（`reason` 为 `offline` 或 `unsupported`）或 `failed`；`ended` 为 `deadline`、`size_limit`、`stopped`、`leader_change`（随它所在的 leader 任期结束，集群换主时）或 `server_stopped`（单机服务停止）；集群上换主后，新 leader 显示上一次采集的记录，采集的文件留在原成员 | JWT(admin) |
| POST | `/api/v1/diagnostics/debug-session` | 开始调试采集 `{duration_seconds?, max_bytes?, deployment_ids?, node_uuids?}`（省略取默认值 600 秒、10 GiB），返回 201 与状态。时长不在 60–3600 秒或大小不在 1 MiB–50 GiB 时 400 `DEBUG_SESSION_INVALID`（`params.field`、`params.max`），部署或节点不存在 400 `DIAGNOSTICS_SCOPE_UNKNOWN`，已有采集 409 `DEBUG_SESSION_OPEN`，服务端未启用诊断 404 `DIAGNOSTICS_UNAVAILABLE` | JWT(admin) |
| DELETE | `/api/v1/diagnostics/debug-session` | 停止调试采集，返回状态；没有进行中的采集时返回上一次的状态 | JWT(admin) |
| GET | `/api/v1/diagnostics/bundles` | 保留中的诊断信息收集 `{bundles, limits, suggested_scope?}`，新的在前；`suggested_scope` 只在带 `include=suggested_scope` 时返回，是新收集的建议范围 `{window_seconds, deployment_ids, failed_deployment_ids, node_uuids}`：最近 24 小时有失败的部署，没有失败时为活跃的部署，加上它们所在的节点和其他近期活跃的节点，`deployment_ids` 的实例合计不超过 `limits.max_instances`，`failed_deployment_ids` 是全部有失败的部署，含放不下的；每项为 `{id, requested_by, created_at, finished_at?, from, to, deployment_ids, instance_uuids, node_uuids, doctor, state, code?, error?, size_bytes, items: [{id, path, status, code?, params?, message?, evidence?, bytes}]}`，`state` 为 `running`、`ready` 或 `failed`。失败的收集在已知原因时带 `code`，`error` 是它的英文原文：`DIAGNOSTICS_COLLECTION_TERM_ENDED`（收集所在的领导任期结束了，换主或服务器停止，收集被停下，需重新发起），`DIAGNOSTICS_COLLECTION_INTERRUPTED`（运行它的服务器进程在完成前停止了）；没有 `code` 的失败只有 `error` 原文。每个 item 是一项检查：`path` 是它在压缩包里的位置，`id` 是内容类别（`server_log`、`server_host_identity`、`node_agent_log`、`node_dmesg_hardware`、`node_accelerator_links`、`node`、`records`、`summary`，控制面集群上还有 `member`、`member_file`、`member_index`、`members`，以及成员表读不出来时放在 `server/` 下的 `server_member`、`server_role_events`、`server_leader_changes`、`server_cluster_status` 等）；`status` 为 `pass`（完整收集）、`warn`（达到大小上限只保留部分，`DIAGNOSTICS_ITEM_TRUNCATED`；`path` 为 `nodes` 时表示已删除实例所在的节点超过 64 个的上限，只收集了一部分）、`skip`（未读取：节点离线 `DIAGNOSTICS_NODE_OFFLINE`，或 agent 版本不支持 `DIAGNOSTICS_AGENT_UNSUPPORTED`）或 `fail`（`DIAGNOSTICS_ITEM_READ_FAILED`、`DIAGNOSTICS_ITEM_STAGE_FAILED`，读取的错误原文在 `evidence`；控制面集群的某个成员没交出它的部分为 `DIAGNOSTICS_MEMBER_UNAVAILABLE`，`path` 是 `members/<成员>`，`evidence` 以 `unreachable`、`timeout`、`refused`、`unsupported`、`busy` 或 `failed` 开头，收集本身仍为 `ready`：有这样一项的收集缺了那个成员的部分；`path` 为 `members` 的 `DIAGNOSTICS_ITEM_READ_FAILED` 表示本成员的集群成员表读不出来，其他成员都没有被询问）；旧版 server 写下的收集照常列出。控制面集群上每个成员保存自己发起的收集，不复制给其他成员（ADR 0120 决策 3）：列表经成员通道询问每个成员后合并，每项多一个 `member`（保存它的成员，以数据库地址命名）；没有应答的成员列在 `unavailable_members` 并带 `partial: true`，它上面的收集不在列表里（每个成员都应答时、以及单机上没有这两个字段）；成员的应答放不下全部内容清单时，最早的收集带 `items_omitted: true`、`items` 为空，压缩包里内容齐全 | JWT(admin) |
| POST | `/api/v1/diagnostics/bundles` | 开始收集 `{from?, to?, deployment_ids?, instance_uuids?, node_uuids?, startup?, doctor?}`（RFC 3339；都省略为最近 24 小时；`doctor` 默认 `true`；`startup` 为 `true` 时由 server 选实例和省略的时间范围、节点，覆盖所选部署这次启动以来：从最早一个现有实例（没有实例时为部署）创建前 10 分钟到现在，1 小时到 7 天，含期间已删除的实例（每个部署最近 32 个）和正在准备镜像、模型的节点），返回 202 与 `state: "running"` 的收集。时间范围无效或超过 7 天、节点或实例超过 64 个时 400 `DIAGNOSTICS_BUNDLE_INVALID`，部署或节点不存在 400 `DIAGNOSTICS_SCOPE_UNKNOWN`，已有收集在进行 409 `DIAGNOSTICS_BUNDLE_RUNNING`，本服务器此刻不在领导任期内（换主进行中或正在停止）503 `DIAGNOSTICS_COLLECTION_TERM_ENDED`。收集在发起时的领导任期内运行，不随请求结束 | JWT(admin) |
| GET | `/api/v1/diagnostics/bundles/{id}` | 一次收集的状态（控制面集群上带 `member`，可以是其他成员保存的）；不存在时 404 `DIAGNOSTICS_BUNDLE_NOT_FOUND`；本成员没有、且有成员没有应答时 503 `DIAGNOSTICS_BUNDLE_MEMBER_UNAVAILABLE`（`params.member` 为没有应答的成员，多个时以 `, ` 连接），可以等它恢复后重试 | JWT(admin) |
| GET | `/api/v1/diagnostics/bundles/{id}/download` | 下载已完成的收集（`application/gzip`，`gpuworks-diagnostics-<id>.tar.gz`）；控制面集群上其他成员保存的收集经成员通道从它那里流式转发；`read` 令牌返回 `403 PLATFORM_TOKEN_READ_ONLY`（见[启动配置里的密钥](#启动配置里的密钥)）；不存在或未完成时 404 `DIAGNOSTICS_BUNDLE_NOT_FOUND`；保存它的成员（或可能保存它的成员）不可达时 503 `DIAGNOSTICS_BUNDLE_MEMBER_UNAVAILABLE`，参数同上 | JWT(admin) |
| GET | `/api/v1/experience` | 功能体验模式状态 `{enabled, ready, port, user, password?, error?}`：体验环境是否在运行、控制台是否已应答、端口（控制台端口 +10）、账号，运行时附密码；自行退出时 `error` 为原因。体验环境是独立进程与数据目录，只含模拟数据；体验环境自身的控制台与无数据目录的服务端 404 `EXPERIENCE_UNAVAILABLE`；控制面集群上本行与下面三个体验接口都回 409 `EXPERIENCE_CLUSTER_MEMBER`（`params.reason` 为 `cluster_member`），集群上不提供体验环境 | JWT(admin) |
| PUT | `/api/v1/experience/enabled` | 开关体验环境 `{"enabled":true\|false}`：开启时清空上次数据、生成新密码并启动，已在运行则不变；关闭时停止进程。返回状态；缺少、为 null 或请求体不是合法 JSON 时 400 `EXPERIENCE_INVALID`，不是布尔值时 400 `REQUEST_FIELD_TYPE`（`params.field` 为 `enabled`），端口被其他程序占用时 409 `EXPERIENCE_PORT_IN_USE`（`params.port`），其他启动失败 409 `EXPERIENCE_FAILED`（`params.reason`）；集群上 409 `EXPERIENCE_CLUSTER_MEMBER` | JWT(admin) |
| POST | `/api/v1/experience/reset` | 清空运行中体验环境的数据并重新启动，密码不变；未运行时 409 `EXPERIENCE_FAILED`，集群上 409 `EXPERIENCE_CLUSTER_MEMBER` | JWT(admin) |
| POST | `/api/v1/experience/password` | 为运行中的体验环境生成新密码，旧密码的会话随即失效；未运行时 409 `EXPERIENCE_FAILED`，集群上 409 `EXPERIENCE_CLUSTER_MEMBER` | JWT(admin) |
| GET | `/api/v1/notices` | 页头通知铃铛 `{notices: [{id, severity, kind, title?, body?, url?, published_at, read}], unread}`：发布方签名发布的、适用于本安装的通知（`kind` 为 `security` / `release` / `event`，`title`/`body` 按语言给出纯文本）；按紧急程度、再按时间排序，`read` 与 `unread` 按调用者计算 | JWT |
| POST | `/api/v1/notices/read` | 把通知标为已读 `{"ids": [...]}`（1–128 个，每个 ≤64 字节，否则 400 `NOTICE_IDS_INVALID`）；只记调用者自己的已读，重复标记无副作用，204 | JWT |
| GET | `/api/v1/console/manifest` | 控制台外壳在自身页面之外显示的内容 `{edition, features, nav, banners, actions}`，全部由 server 决定，控制台只负责渲染，见[控制台清单与扩展路由](#控制台清单与扩展路由)。社区版服务端返回 `{"edition":"community","features":[],"nav":[],"banners":[],"actions":[...]}`，`actions` 是调用方的角色上限 | JWT |
| GET | `/api/v1/updates/server/versions` | 传入当前保存的 `channel`，返回已验证的服务端版本、当前主机平台、各版本的 Git 提交号（如有）、包摘要与不可安装原因。清单按发布顺序排列，同渠道与跨渠道都只保留当前版本和更新的构建，当前构建不是该渠道发布的版本（`server.unpublished_build`）时列出渠道的全部版本；`latest` 标识渠道索引的最新构建。所选版本缺少本机数据库已执行的迁移时带 `downgrades_schema: true`（索引带完整迁移列表时逐个比对；只带最大迁移编号的旧索引按编号更小判断），见[服务端升级限制](#服务端升级限制)。`reason` 是不可安装原因：`installed`（当前版本）、`arch`（没有本平台的包）、`data`（本机数据需要更新的版本，安装会被 `SERVER_RELEASE_TOO_OLD_FOR_DATA` 拒绝）。 | JWT(admin) |
| GET | `/api/v1/updates/server/result` | 传入本次升级的 `attempt` 或已接受响应的 `backup`，核对下载、等待重启、失败或已确认回滚。无匹配证据时返回 `unknown`。 | JWT(admin) |
| POST | `/api/v1/updates/server` | 可传入 `{channel,version,sha256,attempt}` 精确选择包。无选择时沿用渠道最新版本。下载发布包，备份并替换服务端后重启；接受返回 202 `{from,to,backup}`，下一次启动确认或回滚；见[服务端升级限制](#服务端升级限制) | JWT(admin) |
| POST | `/api/v1/updates/server/upload` | 同上，但请求体是上传的发布压缩包（上限 512 MiB）；不是可用的发布包时 400 `SERVER_UPGRADE_ARCHIVE_INVALID`；包里的版本不支持所需的控制台升级协议时 400 `SERVER_UPGRADE_CONSOLE_PROTOCOL_TOO_OLD`（`release`、`required`：控制台升级之前的版本不会确认或回滚自己的启动，要求 1；主库是单成员副本库时要求 2，因为新版本要在第一次启动时补全副本库快照），提示改用 `gpuworks upgrade --archive` | JWT(admin) |
| GET | `/api/v1/settings` | 全部设置项当前值（不含 `telemetry_export` 与 `branding`，它们只经各自的专用接口读写；也不含调度围栏的三个内部键）。某项存的值读不出（不是 JSON，或不是该键的类型、超出该键的取值范围；来自旧版本、恢复的备份或直接改库）时，该键的值换成 `{"error":{"code":"SETTING_JSON_INVALID","params":{"setting":"<键>"},"message":"…"}}`，其余设置照常列出；经 `PUT` 写入合法值即修复（`security` 经 `PATCH /api/v1/security/settings`） | JWT |
| PUT | `/api/v1/settings/{key}` | 修改单个设置项；调度围栏使用的三个内部键 `scheduling.generation`、`scheduling.owner`、`scheduling.confirmation` 不能经此接口写入，回 403（其他 `scheduling.*` 键不受影响）；`telemetry_export`、`branding`、`security` 回 400 `SETTING_HAS_OWN_ROUTE`（`security` 走 `PATCH /api/v1/security/settings`，整体替换会静默清掉请求体没提到的开关）。`deployment`（待调度超时、实例启动超时、事件保留）只有管理员可改（否则 403 `ADMINISTRATOR_REQUIRED`）：请求体叠加在当前值上，只改其中出现的键，叠加后越界回 400 `FIELD_INVALID` 且不写入；读不出当前值时不写入，与数据库的连接断开回 503、其他数据库错误回 500。请求体必须是一个 JSON 值（空请求体也拒绝）；服务器自己读取的键还要是该键的类型：`orphan_cleanup`、`mcp.enabled` 为 JSON 布尔值，`storage_policy` 为对象且 `reserve_free_bytes` 不为负，`container_resources` 为对象且 `cpu_per_card_millis`、`memory_per_card_bytes` 为不为负的整数，`control_plane` 为带 `id` 的对象，`usage_report_last_day` 为字符串，`official_catalogs` 为对象，`benchmark_queue` 为对象且 `max_wait_s` 为 60 到 604800 的整数。不满足时回 400 `SETTING_JSON_INVALID`（`params.setting` 是该键）且不写入；合法值去掉空白后存储 | JWT(admin) |
| GET | `/api/v1/security/settings` | 安全开关：`playground_preview_network`（试验场 HTML 预览是否允许发起网络请求，默认 `false`）与 `inference_open_access`（是否接受不带 API key 的 `/v1` 请求，默认 `false`；打开后不带 key 的请求被匿名放行，带了 key 的仍照常校验，网关读不到设置按关闭处理），见[OpenAI 兼容网关的认证](openai-gateway.md#认证)；`container_host_access`（部署自己写的 docker 参数与挂载能否取得宿主访问，默认 `false`；关闭时这些项被拒绝，见[推理容器的宿主访问](security.md#推理容器的宿主访问)）；设置读取失败时接口返回 500 `SECURITY_SETTINGS_UNAVAILABLE`，不返回伪造的默认值 | JWT |
| PATCH | `/api/v1/security/settings` | 修改上述开关，只改 body 里出现的字段；读取现有策略失败时返回 500 `SECURITY_SETTINGS_UNAVAILABLE` 且不写入；成功响应为已提交的策略 | admin |
| GET | `/api/v1/branding` | 品牌外观：`product_name`、`console_title`、`login_description`、`logo`（base64 `data:` URL，PNG/JPEG/WebP/SVG），四个字段总是出现，空串表示用内置默认值（默认文案由客户端按界面语言渲染）。读不出已存的品牌外观时回 503 `BRANDING_UNAVAILABLE`（不带原因），不回空值，登录页这时用默认外观。登录页在登录前就要显示，所以不需登录 | 无 |
| PATCH | `/api/v1/branding` | 修改品牌外观，只改 body 里出现的字段，空串恢复该项默认；文字去掉首尾空白后 `product_name` 最多 32 字、`console_title` 最多 64 字、`login_description` 最多 200 字（只有它允许换行），不得含控制字符；`logo` 解码后最多 128 KiB。不合法时 400 `FIELD_INVALID`（`field`、`detail`）且不写入；读不出已存的值时不写入，与数据库的连接断开回 503、其他数据库错误回 500；返回保存后的完整值 | admin |
| GET | `/api/v1/telemetry/export` | 网关 trace 的 OTLP 导出配置与状态：`enabled/endpoint/headers/sample_ratio/trace_link`，header 仅返回名称。`status` 含自 server 启动累计的 `exported/dropped/failed`、当前 `queued`、最近错误 `last_error` 和配置错误 `setting_error`。见[Trace 导出设置与状态](#trace-导出设置与状态) | JWT |
| PUT | `/api/v1/telemetry/export` | 整体保存配置并立即生效；未列出的 header 删除，缺少或为 `null` 的 header 值沿用已存值。字段与错误见[Trace 导出设置与状态](#trace-导出设置与状态) | JWT(admin) |
| POST | `/api/v1/telemetry/export/test` | 用请求体里的草稿设置（同 PUT，不保存、不要求 `enabled`）发一个名为 `gpuworks test span` 的测试 span，只发一次不重试：200 `{ok, trace_id, traces_url, error}`，`ok=false` 时 `error` 是 Collector 的答复或连接错误；草稿本身不合法时同 PUT 的 400 | JWT(admin) |
| GET | `/api/v1/pull/source-rules` | 来源规则列表（按生效顺序）：`{id, position, kind, match, endpoints[], allow_upstream, control_plane, note, node_requirements, matched_nodes}`；`kind` 由 `match` 推出：带 `http://`/`https://` 的是站点规则 `url`（模型站点，如 `https://huggingface.co`），否则是镜像规则 `image`；`control_plane` 为管理节点取模型元数据时也按此规则找地址（只有站点规则可设） | JWT |
| POST | `/api/v1/pull/source-rules` | 新建来源规则；`allow_upstream` 必填，`control_plane` 默认 `false`。站点规则的 `match` 是站点根地址（不带路径），端点是 http(s) 地址、可带路径；规则不合法 400 `PULL_SETTING_INVALID`（`field`：`match`、`endpoints`、`control_plane`、`note`、`requirements`） | JWT(admin) |
| PUT | `/api/v1/pull/source-rules/{id}` | 整体替换一条规则 | JWT(admin) |
| PUT | `/api/v1/pull/source-rules/order` | 重排：`{"ids":[...]}` 列出全部规则各一次 | JWT(admin) |
| DELETE | `/api/v1/pull/source-rules/{id}` | 删除规则 | JWT(admin) |
| POST | `/api/v1/pull/source-rules/test` | 用草稿 `{match,endpoints,allow_upstream,node_uuid,repo}` 测试站点规则，不保存；`repo` 默认 `Qwen/Qwen3-0.6B`，返回各地址的状态与耗时；见[来源规则连通测试](#来源规则连通测试) | JWT(admin) |
| GET | `/api/v1/pull/sync-groups` | 同步组列表：`{id, name, node_requirements, rate_limit_kib_s, matched_nodes}` | JWT |
| POST | `/api/v1/pull/sync-groups` | 新建同步组（节点条件选择成员，限速可选） | JWT(admin) |
| PUT | `/api/v1/pull/sync-groups/{id}` | 整体替换同步组 | JWT(admin) |
| DELETE | `/api/v1/pull/sync-groups/{id}` | 删除同步组 | JWT(admin) |
| GET | `/api/v1/pull/metadata-sources` | `?source=` 取 `huggingface` 或 `modelscope`：控制台浏览器读取模型元数据的地址，即勾选了「用于管理节点获取模型元数据」的站点规则给出的候选（按顺序，最后是原站，除非规则关闭回源）：`{source, bases[]}`；规则禁止该站点所有地址时 `bases` 为空。其他 `source` 400 `FIELD_INVALID` | JWT |
| GET | `/api/v1/pull/proxies` | 代理条目列表（按匹配顺序，节点用首个选中它的条目）：`{id, position, http_proxy, https_proxy, no_proxy, username, has_password, control_plane, note, node_requirements, matched_nodes}`；地址不含登录信息，密码从不返回；`control_plane` 为管理节点出站请求也走此代理（取首个勾选的条目） | JWT |
| POST | `/api/v1/pull/proxies` | 新建代理条目：`{http_proxy, https_proxy, no_proxy, username, password, control_plane, note, node_requirements}`，至少一个代理地址；地址写成 scheme://host:port（`http`/`https`/`socks5`/`socks5h`，省略时为 `http`），登录信息写进地址 400；`no_proxy` 与 NO_PROXY 环境变量同一写法。密码加密存储。不合法 400 `PULL_SETTING_INVALID`；保存后在线节点各收到一次只含网络部分的更新 | JWT(admin) |
| PUT | `/api/v1/pull/proxies/{id}` | 整体替换一条代理条目；不给 `password` 保持已存的值，给空串清除 | JWT(admin) |
| PUT | `/api/v1/pull/proxies/order` | 重排：`{"ids":[...]}` 列出全部条目各一次 | JWT(admin) |
| DELETE | `/api/v1/pull/proxies/{id}` | 删除代理条目 | JWT(admin) |
| GET | `/api/v1/pull/credentials` | 凭据列表（每个 host 一条）：`{id, host, username, has_secret}`；镜像仓库是用户名加密码，模型站点只有令牌（`username` 为空，下载与取元数据时作为 `Authorization: Bearer` 发送）；密码或令牌从不返回 | JWT(admin) |
| POST | `/api/v1/pull/credentials` | 新建凭据（`host`、`username`、`secret`），加密存储；`host` 规范为不带协议与路径的 host（Docker Hub 的各种写法归为 `docker.io`），每个 host 一条 | JWT(admin) |
| PUT | `/api/v1/pull/credentials/{id}` | 替换凭据；`secret` 为空保持已存的值 | JWT(admin) |
| DELETE | `/api/v1/pull/credentials/{id}` | 删除凭据 | JWT(admin) |
| POST | `/api/v1/pull/credentials/{id}/test` | 从管理节点（经它的出站代理）试用凭据：有用户名的按镜像仓库登录 `/v2/`，只有令牌的按 Hugging Face 的 `GET /api/whoami-v2` 校验；200 `{ok, message}`，被拒 422 `CREDENTIAL_LOGIN_REJECTED`（`host`），连不上 502 `CREDENTIAL_LOGIN_FAILED`（`host`、`detail`） | JWT(admin) |
| GET | `/api/v1/pull/registry-credentials` | 已删除：本路由及其 `POST`、`PUT/DELETE {id}`、`POST {id}/test` 回 410 `SETTING_REMOVED`（`route` 为 `/api/v1/pull/credentials`） | JWT(admin) |
| GET | `/api/v1/server/listen` | server 的监听地址：已保存的 `console`/`agent`/`gateway` 地址、当前实际打开的 `running` 套接字、`restart_pending`（保存的地址要重启才生效）、`config_path`，以及 `editable`/`overridden`（未用 server.yaml 启动或被 `--addr` 覆盖时不可编辑） | JWT(admin) |
| PUT | `/api/v1/server/listen` | 保存监听地址 `{console, agent, gateway}` 到 server.yaml，重启后生效，返回同 GET。不合法 400 `SERVER_LISTEN_INVALID`，不是本机地址 400 `SERVER_LISTEN_NOT_LOCAL`，保存后本次请求所用的地址不再提供控制台 400 `SERVER_LISTEN_LOCKOUT`，没有 server.yaml 或被 `--addr` 覆盖 409 `SERVER_LISTEN_READ_ONLY`。控制面集群的成员上 409 `SERVER_SETTING_PER_MEMBER`（`setting` 为 `listen`，`config_path` 为本成员的 server.yaml）：监听地址是每个成员自己的，请求落在哪个成员由集群决定，所以在该成员主机上改它的 server.yaml，再逐台重启成员；什么都不改 | JWT(admin) |
| POST | `/api/v1/server/restart` | 让服务管理器重启 server，202 `{"status":"restarting"}`；没有服务管理器时 409 `SERVER_RESTART_MANUAL`（`command`）。控制面集群的成员上 409 `SERVER_SETTING_PER_MEMBER`（`setting` 为 `restart`，`config_path`）：成员经自己的服务单元逐台重启，不重启任何成员 | JWT(admin) |
| GET | `/api/v1/server/template-repository` | 读取模板市场来源、受信 Hub 标识、离线目录和设置版本。仅返回配置摘要 | JWT(admin) |
| PUT | `/api/v1/server/template-repository` | 按 `revision` 选择 `flitai`、`private` 或 `offline`。使用 JSON 保存设置，或使用 multipart 的 `config` 和 `catalog` 上传签名离线目录 ZIP。私有源只允许内网直连，禁止公网回退 | JWT(admin) |
| GET | `/api/v1/server/outbound-policy` | 出站私网访问策略：原始 `restrict_private_hosts`（默认 false）、`allow_private_hosts`、`editable` 与仅基于策略值的 `revision`；不返回配置文件其他字段 | JWT(admin) |
| PUT | `/api/v1/server/outbound-policy` | 原子保存全部必填的 `restrict_private_hosts`、`allow_private_hosts` 与 `revision`，返回更新后的策略；写入 server.yaml 后立即生效。400 `SERVER_OUTBOUND_POLICY_INVALID`，409 `SERVER_OUTBOUND_POLICY_CONFLICT` / `SERVER_OUTBOUND_POLICY_READ_ONLY`，500 `SERVER_OUTBOUND_POLICY_UNAVAILABLE`；保留其他配置及注释，不支持安全编辑的文件保持原样 | JWT(admin) |
| POST | `/api/v1/server/outbound-policy/check` | 只读检查 `{hosts:[]}` 中的纯主机名或 IP，返回 `{items:[{host,status}],total}`，状态为 `allowed` / `needs_allow` / `blocked` / `unresolved`。最多 32 项、每项 253 字节、请求体 16 KiB，总超时 10 秒；拒绝 URL、端口、CIDR 和嵌入凭据。只做 DNS 与当前出站策略检查，不连接上游、不写白名单，也不证明来源可达。非法请求返回 400 `SERVER_OUTBOUND_POLICY_INVALID`；不返回 DNS 地址或解析细节 | JWT(admin) |
| GET | `/api/v1/access-address` | 读取平台访问地址设置（ADR 0153）：`url`、5 秒缓存的逐项核对结果 `check`、VIP 持有者 `holder`、钉扎公钥数与最近变化时间、agent 收敛进度 `convergence`（`known`/`total` 与按状态分桶）以及 Kubernetes/Slurm 条目状态 `entries` | JWT(admin) |
| POST | `/api/v1/access-address/check` | 只核对、不保存 `{url}`：执行 7 步核对（格式、解析、成员版本、非成员监听、三次入口证明、就绪、持有者），返回 `{ok,url,checked_at,holder,items}` | JWT(admin) |
| PUT | `/api/v1/access-address` | 重新执行 7 步核对，不通过回 409 与逐项结果且不保存；通过后在同一事务内保存 `access_address` 并改写 Kubernetes/Slurm 条目地址（`https` 条目永不降为 `http`），触发 agent 自动收敛 | JWT(admin) |
| DELETE | `/api/v1/access-address` | 清除平台访问地址设置（204）；agent 与条目保留各自当前地址 | JWT(admin) |
| POST | `/api/v1/access-address/retry` | 批量重试已退回（`reverted`）节点的访问地址收敛：接受 `{node_uuids}` 或 `{filter:"reverted",expected_total}`，逐节点返回结果码 | JWT(admin) |

同步组创建和改名的名称按 trim 后精确文本唯一（区分大小写，最多 64 个 UTF-8 字节）。重复名为 400 `PULL_SETTING_INVALID`，`params.field=name`、`params.reason=name_duplicate`。校验错误提供稳定 `reason` 和参数（如 `max`），英文 `detail` 保留供旧客户端和诊断；界面按 `reason` 本地化。

### 更新检查结果

`GET /api/v1/updates` 同时查询发布源，使用第一个验签通过的索引。同一渠道的结果复用 1 小时，`refresh=true` 立即重查。

- `channel`、`channel_editable`：当前渠道及是否允许切换。
- `has_channel`：服务端的版本类型有没有在线渠道。为 `false` 时不查询任何源、不发送报告，`channel_editable` 为 `false`，`unavailable_reason` 为 `no_channel`；服务端与两份目录只能上传文件更新（或在主机上执行 `gpuworks upgrade --archive`）。
- `auto_check`：自动检测开关。为 `false` 时仅返回上次手动检查的结果；从未检查则为空答复，没有 `sources` 或 `unavailable_reason`。强制刷新仍会检查。
- 来源信息：胜出源，以及已答复来源的 `{url,ok,latency_ms,error}`；尚未答复的慢源不列出，界面不展示来源详情。
- `server`、`image_catalog`、`template_catalog`：各含 `current`、`latest`、`update_available`。`image_catalog` 在当前目录是手工上传的时另有 `uploaded: true`，此时 `update_available` 恒为 `false`；渠道目录与它不同时还有 `replaces_upload: true`，表示应用渠道目录会替换上传的目录。模板另有 `compatible`；server 另有 `installable`、`self_upgrade`、`self_upgrade_blocker`、`install_dir`（`server.yaml` 所在安装目录，无目录时省略）、`upgrade_command`（server 不能自升级、但能在主机上用命令行升级时给出的完整命令：一般是 `sudo gpuworks upgrade`，`shared_root` 时是 `sudo <install_dir>/gpuworks upgrade`；没有在线渠道时加 `--archive <file>`。能自升级、`cluster_member`、以及有安装目录的 `no_service_manager`（应先交给服务管理器）都不给。控制台原样显示和复制，不自己拼命令，没有这个字段就不提供命令）、`supervise_host_command` 与 `supervise_container_command`（只在有安装目录的 `no_service_manager` 时给出，把它交给服务管理器的两条命令：主机上执行 `<install_dir>/gpuworks restart --dir <install_dir>`，容器里把启动命令改为 `<install_dir>/gpuworks serve --supervise --config <install_dir>/server.yaml`；与有无在线渠道无关，控制台原样显示和复制，不自己拼）。
- `image_catalog.current_date` 和 `image_catalog.latest_date` 是可选的目录日期（`YYYY-MM-DD`），分别来自已导入的渠道目录和本次渠道索引。缺少日期时省略。日期只用于展示，不参与 `update_available` 或上传替换判定。

server 只有渠道版本更新时才标记 `update_available`。两份目录还须与当前内容不同，且发布不早于当前构建，避免把旧目录标成更新。

`server.unpublished_build: true` 表示当前构建按该渠道构建、构建时间晚于渠道最新版本，却不在渠道的版本清单里（分支构建或本地构建）。构建时间不能说明它与渠道版本谁新：此时 `server.update_available` 为 `false`，界面显示「非渠道发布的构建」而不是「已是最新」，两份目录只要与当前内容不同就标记 `update_available`。
无可用源仍返回 200、`available=false`，由 `unavailable_reason` 区分：

- `unpublished`：源可达，但该渠道没有索引。
- `invalid`：内容无法验签或解析，例如被登录网关拦截。
- `unreachable`：无源答复，例如网络、代理、DNS、超时或服务端错误。
- `no_channel`：服务端的版本类型没有在线渠道，没有查询任何源。

### 服务端升级限制

`POST /api/v1/updates/server` 下载本平台发布包，按签名索引校验，备份替换后重启。返回 202 `{from,to,backup}`，下次启动确认或回滚。

在线更新检查、候选列表与安装请求使用同一排序规则，不因跨渠道而放行旧版本。两边都是正式版本号 `vX.Y.Z` 时比较版本号，否则比较构建时间；时间无法解析时沿用原有更新检测行为，将不同版本视为可更新。签名索引中的数据库迁移编号与迁移列表不作为在线安装门槛；它只在候选版本上作为事实给出（`downgrades_schema`）。安装一个数据库结构比本机旧的版本时，它无法在这份数据库上启动（启动时报「数据库结构比本版本支持的更新」），连续启动 3 次仍未起来后，启动守卫恢复升级前的快照（数据库、`server.yaml`、主密钥与旧二进制）并记下这次升级失败。分支构建的数据库可能包含渠道版本没有的迁移，所以这条在从 `unpublished_build` 的构建换回渠道版本时最常见。上传发布包保持原有验证方式，不受这项在线排序限制。当前构建不是该渠道发布的版本（`server.unpublished_build`）时没有可比的顺序：候选列表列出渠道的全部版本，安装请求指明 `version` 即可安装其中任意一个，不指明版本的请求仍按下面的 409 拒绝。

- 400 `SERVER_UPGRADE_CONSOLE_PROTOCOL_TOO_OLD`：目标版本不支持所需的控制台升级协议 `required`（SQLite 主库要求 1，单成员副本库要求 2），什么都没改；改用主机上的 `gpuworks upgrade --archive`。
- 400 `SERVER_UPGRADE_START_PREFLIGHT_FAILED`：目标版本支持协议 3，但用本服务端的启动参数和配置预检启动时没有走到启动守卫（参数不认识、配置被拒绝、初始化出错等）。`release` 是目标版本，`detail` 是它的退出状态和 stderr 的开头与结尾；什么都没改，服务继续运行。
- 409 `SERVER_UPGRADE_UNAVAILABLE`：不能自升级，`reason` 为 `no_service_manager`、`not_installed`、`not_installed_binary`、`cluster_member`（控制面集群的成员不在控制台升级）、`shared_root`（装在 agent 的共享根目录 `/opt/gpuworks`，见[安装布局](install-layout.md#控制面装在-agent-共享根目录时)；`GET /api/v1/updates` 同时给出 `install_dir` 与 `upgrade_command`）或 `not_writable`（其他安装目录服务账户写不进）。
- 409 `SERVER_ALREADY_AT_RELEASE`：已是目标版本；409 `SERVER_NEWER_THAN_RELEASE`：目标构建不比当前版本更新。
- 409 `SERVER_RELEASE_TOO_OLD_FOR_DATA`：存在过第二个租户（数据库的 `tenancy` 标记 `version` 为 2 及以上）之后，目标早于 `needs`（v26.12.0）：这样的版本不读核心版本标记，会把各租户的账号当成一个租户服务。数据库保留审计事件（`audit` 标记 `version` 为 1 及以上）之后，同样拒绝早于 v26.12.0 的目标，不论有几个租户，此时 `marker` 为 `audit`，`needs` 是第一个认识这个标记的版本；两个标记都不允许目标版本时也这样回答。没有版本号的构建按构建时间判断，早于 v26.12.0 打标签的提交（2026-11-26）即为更早。参数 `release`、`needs`、`marker`、`version`；在备份之前拒绝，什么都没改。读不出数据库的标记时也不放行这些版本（500）。
- 404 `UPDATE_NOT_PUBLISHED`：渠道没有本平台的包。
- 409 `UPDATE_NO_CHANNEL`：版本类型没有在线渠道，改用上传升级包或 `gpuworks upgrade --archive`；`GET /api/v1/updates/server/versions` 同样返回这个错误。
- 502 `UPDATE_DOWNLOAD_FAILED`：无来源能提供与索引大小、SHA-256 一致的包。`file` 指出文件，`detail` 给出各源原因；不会替换运行中的服务。

### Trace 导出设置与状态

`GET /api/v1/telemetry/export`

网关请求 trace 的 OTLP 导出设置与运行状态：`enabled`、`endpoint`（Collector 的 OTLP/HTTP 地址）、`headers`（只列 `{name}`，值从不返回）、`sample_ratio`（网关自起 trace 的采样比例，0..1，从未设置时为 1）、`trace_link`（含 `{trace_id}` 的外部追踪系统链接，可空）。

`status`：`active`、`traces_url`（实际发往的地址）、自 server 启动以来的 `exported`/`dropped`（队列满丢弃）/`failed`（被拒或送达失败）、`queued`、`last_error` 与 `last_error_at`、`last_export_at`（Unix 毫秒，没有时 `null`）、`setting_error`（已存设置无法应用的原因，如解密失败）。

`PUT /api/v1/telemetry/export`：整体保存设置并立即生效：`{enabled, endpoint, headers:[{name, value}], sample_ratio, trace_link}`；header 不给 `value`（或为 `null`）时沿用已存的同名值，没列出的已存 header 删除；`sample_ratio` 不给为 1。header 值加密存储。

地址无效 400 `TELEMETRY_ENDPOINT_INVALID`，header 名非法、重复或是导出器自设的 400 `TELEMETRY_HEADER_INVALID`（`name`），新 header 没给值 400 `TELEMETRY_HEADER_VALUE_REQUIRED`（`name`），比例越界 400 `TELEMETRY_SAMPLE_RATIO_INVALID`，链接不是含 `{trace_id}` 的 http(s) 地址 400 `TELEMETRY_TRACE_LINK_INVALID`；未知字段 400。

### 来源规则连通测试

`POST /api/v1/pull/source-rules/test` 接收 `{match,endpoints,allow_upstream,node_uuid,repo}`，测试草稿但不保存。
一次针对一台节点；控制台选 1–5 台时分别并行调用。`repo` 默认 `Qwen/Qwen3-0.6B`。

探测沿用实际下载的代理、`no_proxy` 和凭据，并行访问各地址，每项超时 10 秒：

- Hugging Face 类站点：先取 `/api/models/<repo>/revision/main`，再读 `/<repo>/resolve/main/config.json` 的首字节；门禁仓库可能只在文件请求时拒绝。
- `modelscope.cn`：访问 `/api/v1/models/<repo>`。

返回 `{source,repo,node_uuid,node_name,outcomes:[{base,status,code,latency_ms,error}]}`。
`status` 为 `ok`、`auth_required`（401/403，需凭据）、`http_error` 或 `unreachable`。
草稿非法返回 400 `PULL_SETTING_INVALID`；节点不存在 404、离线 409 `NODE_OFFLINE`；
节点无法执行返回 502 `SOURCE_PROBE_FAILED`（`detail`），例如 agent 版本过旧。

### 已移除的设置接口

`PUT /api/v1/settings/image_registry_rewrites`、`image_registry_mirrors` 及镜像加速预设设置回 410 `SETTING_REMOVED`，镜像来源改由 `/pull/source-rules`（本节上表）表达。`PUT /api/v1/settings/network` 与 `network:<节点 id>` 同样回 410 `SETTING_REMOVED`（`route` 为 `/api/v1/pull/proxies`）：代理改为按节点标签的代理条目，URL 改写改为站点规则；升级时旧的全局与节点设置自动转换（全局改写为不限节点、用于管理节点的站点规则，节点覆盖为限定该节点、排在前面的规则与代理条目，节点生效的代理不变）。网络加速预设（`GET /api/v1/network/presets`）已删除。

## Metrics / Logs

### 日志、指标与事件时间线

日志与事件时间线使用游标查询更早的记录，指标使用时间范围，不能套用上面的 `page` 分页：

| 接口 | 查询与翻页方式 |
|---|---|
| `GET /api/v1/logs/search` | `limit` 默认 200、上限 5000；下一页传上一页的 `cursor`（`cursor_ts` 与 `cursor_id` 是从某一行起读的旧写法）；`with_total=1` 时附总命中数 |
| `GET /api/v1/metrics/query` | `range` 为查询时长、`step` 为采样步长，均使用 Go duration 字符串，默认分别为 `6h`、`1m`；可用 `node`、`gpu`、`gpu_uuid`、`instance`、`benchmark`、`point` 等标签条件筛选 |

`GET /api/v1/instances/{uuid}/events` 和 `GET /api/v1/deployments/{id}/events` 返回历史事件时间线，
按最新优先排列，响应为 `{"items": [...]}`。`limit` 默认 100、上限 500；下一页传
`before=<上一页最后一条的 id>`。非法游标返回 `400 EVENT_CURSOR_INVALID`，非法页大小返回 `400 EVENT_LIMIT_INVALID`。
部署时间线另可带 `since`、`until`（RFC 3339，可带小数秒，含边界），只返回在这个时间窗口内写入的记录，游标在窗口内翻页；不带时返回最新一页，与原来相同。服务监控的日志流用它读取与日志同一时间范围的事件。时间格式不对，或 `until` 早于 `since`，返回 `400 FIELD_INVALID`，`params.field` 指明是哪个参数。

时间线会在**读取时合并连续重复事件**：同一实例内，`kind`、`code`、`state`、`phase` 都相同的连续记录，
只返回最新的一条（带时间窗口时，取窗口内最新的一条）。因此，旧库里大量重复的进度上报会呈现为较少的状态里程碑。
每条记录用 `instance_uuid` 标明所属实例（部署时间线混合各副本的记录时靠它区分），并用 `node_uuid`、`node_name` 标明该实例所在的节点（`node_name` 只用于显示，节点已删除时取删除时的名字）。节点在写入记录时一并保存，实例删除后仍可查到；保存节点之前写入的旧记录，在实例仍存在时按实例当前所在节点补出，实例已删除的则不带节点。部署自身的记录（如实例创建之前的调度结果）这三个字段都没有。带 `code` 的记录用 `params` 承载详细值，不再重复下发 `data` 原文；早于 code 机制的历史记录仍带 `data`。进入 `failed` 的记录在 `params.failure` 带结构化失败原因（形状同实例的 `runtime_failure`），`params.detail` 仍是英文 fallback。


| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/metrics/query` | 时序指标查询（`metric`、`range`、`step`、`node`/`gpu`/`gpu_uuid`/`instance`/`benchmark`/`point`/`iface`/`hca`/`role` matcher）。返回 `{"items": [{"labels": {…}, "points": [[unix_ms, value], …]}], "total"}`，每个 label 组合一条序列。控制面集群上每个成员只保存自己接收的样本（ADR 0120 决策 4.2）：查询经成员通道问每个成员后合并，规则见[控制面集群上的监控读取](#控制面集群上的监控读取)；有成员没有应答时多出 `"partial": true` 与 `"unavailable_members": [成员]`（成员以数据库地址命名；`partial` 而没有成员名表示读不到成员表，只含本成员的样本），它的那一段是缺口而不是零；每个成员都应答时、以及单机上没有这两个字段。没有数据且指标名不在指标目录（`GET /api/v1/monitor/metrics`）里时回 400 `METRIC_UNKNOWN`（有成员没有应答时不回这个码），`params.similar` 给出最接近的已登记名；目录里有但窗口内没有数据时正常返回空 | JWT |
| GET | `/api/v1/logs/search` | 日志检索/tail（`q`、`instance`（完整的实例 UUID 按相等匹配，更短的按前缀匹配、不分大小写）、`instances`（逗号分隔 uuid 精确匹配集合，最多 64 个，与 `instance` 互斥）、`node`、`level`、`source`、`from`/`to`、`cursor`、`cursor_ts`/`cursor_id`、`limit`、`with_total`；按每行日志自带的时间倒序分页，同一毫秒内按行号倒序：断线后补发的行排在它自己的时间处，时钟不准的节点按它记下的时间排；带 `q` 的全文检索例外，同一天（UTC）内按 server 收到的先后倒序；未指定时间边界表示该方向不限制，均未指定时查询所有尚未清理的日志；列表与总数使用同一范围，页面默认显式传最近 24h）。返回 `{"items": [{"id", "instance", "node", "level", "source", "time_ms", "line", "member"}], "total", "total_capped", "truncated", "cursor", "partial", "unavailable_members"}`（`items` 之外按需出现）。下一页传上一页的 `cursor`，没有 `cursor` 表示没有下一页；`cursor_ts`/`cursor_id` 从某一行的时间与行号起读（按这一页的顺序读它之后的行），`cursor` 优先，不是某一页给出的 `cursor` 回 400 `LOGS_CURSOR_INVALID`。控制面集群上每个成员只保存自己接收的日志（ADR 0120 决策 4.2）：检索经成员通道问每个成员，按时间合并，`member` 是保存这一行的成员（以数据库地址命名；`id` 是这一行在该成员上的行号，单机上没有 `member`）；`cursor` 记着每个成员各自读到的位置，一页可能少于 `limit` 行而仍有下一页；有成员没有应答时这一页带 `partial: true` 与 `unavailable_members`，它的位置原样留在 `cursor` 里，恢复后下一页从那里接上；`total` 是应答成员的总和；成员的单次应答受成员通道 64 KiB 的限制，超长的一行截到开头 8 KiB 并以 `…` 结尾 | JWT |
| GET | `/api/v1/logs/context` | 单条命中的上下文窗口（`instance`、`ts`、`id`、`before`/`after` 取值 0–1000，控制面集群上加 `member`：检索结果里这一行的 `member`），等价 grep -C。返回 `{"items": [日志行], "match_index"}`；窗口从保存这一行的成员读，它没有应答时 `items` 为空、`match_index` 为 `-1` 并带 `partial` 与 `unavailable_members`；`match_index` 是锚点行在 `items` 中的下标，锚点行不在该分区时（已被保留策略清理，或 `ts` 与 `id` 不同天）为 `-1`，此时 `items` 仍是该位置附近真实存在的行，接口仍返回 200。调用方必须判 `match_index >= 0` 再取值，或只用它做比较 | JWT |
| GET | `/api/v1/logs/histogram` | 时间桶 × 级别计数（同 search 过滤参数，含 `instances`，+ `bucket` 毫秒，1s–24h）。返回 `{"items": [{"start_ms", "counts": {"error": N, …}}], "total"}`；桶按 UTC 对齐。控制面集群上是每个成员计数之和，有成员没有应答时带 `partial` 与 `unavailable_members`，它的计数不在内（不是零） | JWT |
| GET | `/api/v1/monitor/overview` | 监控中枢集群层快照（`range` ∈ `15m\|1h\|6h\|24h\|168h`，默认 `1h`，或自选时间段 `from`+`to`（见下文）；信号行（只报事实：数值、明细与近期走势，不带严重程度）、服务表（每行带 `placement`（见[服务监控返回值](#服务监控返回值)）与该部署的 `health` 健康检查，按健康状况排序：失败、超时、无可用副本、检查中、正常、未开启，同档按名称）、`state_counts`（按服务状态计数：每种状态各一项、含 0，顺序即状态摘要的顺序）、显存条、集群 tok/s、容量事件） | JWT |
| GET | `/api/v1/monitor/deployments/{id}` | 服务监控快照；`range` 为 `15m/1h/6h/24h/168h`（默认 `1h`），也可使用 `from`+`to`。含请求、延迟、副本、`health`、供日志查询的 `log_instances`、指标来源 `sources`（engine/gateway）；PD 另有 `pd` 的降级、Prefill 统计与 `kv_transfer`。未知部署 404；已删除的部署 404 `MONITOR_DEPLOYMENT_DELETED`，`params` 含 `deployment_id`、`name`、`served_name`。见[服务监控返回值](#服务监控返回值) | JWT |
| GET | `/api/v1/monitor/deployments/{id}/requests` | 逐请求视图：`view=live`（默认）或 `history`；`limit` 1–500（实时默认 50），可按 `key`、`instance` 筛选，历史还可按 `priority_class` 筛选。历史另支持 `range` 或成对 `from`+`to`（Unix 毫秒）、`cursor`、`min_ms/max_ms`；`results` 为 `completed/length/client_closed/interrupted/error`，多个值用逗号分隔。记录含 `result/segments/pd/trace_id`，以及 `priority_class`（网关给请求的优先级，启用前的记录和进行中的请求为空）；用 `next_cursor` 翻页。见[逐请求查询](#逐请求查询) | JWT |
| GET | `/api/v1/monitor/requests/lookup` | 跨部署查已结束请求；`trace_id`（32 位十六进制）或 `request_id` 必须二选一。可成对传 `from`+`to`（Unix 毫秒，最多 24 小时），`limit` 1–500（默认 100）；返回 `requests/deployments/window`。未传时间时按网关 trace 时间定位或查最近 1 小时；抽样丢弃的请求查不到。见[跨部署查找请求](#跨部署查找请求) | JWT |
| GET | `/api/v1/monitor/deployments/{id}/latency` | `range` 内完整回复的端到端延迟、阶段耗时与生成速度：`requests` 为数量，`end_to_end`、`segments` 含 `mean_ms/p50_ms/p95_ms`；`speeds` 含 `prefill_tok_s/thinking_tok_s/answering_tok_s/decode_tok_s`。不受日志抽样影响。见[延迟汇总口径](#延迟汇总口径) | JWT |
| GET | `/api/v1/monitor/deployments/{id}/signals` | 部署详情指标面板的序列：`from`（Unix 毫秒，必填）、`to`（默认现在）、`step`（如 `30s`，可省略）。兼容旧别名 `start`/`end`，可混用；同一边界同时传新旧名称时必须是相同的正数 Unix 毫秒值，否则拒绝。窗口不限于监控中枢的固定范围；窗口内点数超过 600 时 `step` 会被调大，实际值在 `step_ms`。返回 `{start_ms,end_ms,step_ms,sources,concurrency,kv,throughput}`，三组序列的 `labels.metric` 分别为 `running`/`waiting`、`usage_pct`、`prompt_tok_s`/`generation_tok_s`；`running`、`prompt_tokens`、`generation_tokens` 各自取引擎值，引擎没有数据时取网关值，`sources` 给出各取自谁，口径与服务监控的 `sources` 相同。引擎的序列带 `instance` 标签；网关按部署统计、不分实例，取自网关的序列不带该标签。`waiting` 与 `usage_pct` 只能由引擎提供。不缓存。`from`、`to`、旧别名或 `step` 非法时 400 `MONITOR_RANGE_INVALID`（`detail` 指明可接受的参数名）；未知或已删除的部署同服务监控 | JWT |
| GET | `/api/v1/monitor/distributions` | `range` 内结束的请求分布：`input_output`（输入档 × 输出档）与 `uncached_ttft`（非缓存输入档 × 首 token 时间档）两个网格的 `{x, y, n}`，档位下界 `token_buckets` 与首 token 档上界 `ttft_bounds_ms`，`coverage` 给总请求数、带 usage 的数与报了缓存命中的数；`deployment` 可选，缺省为全集群，未知部署 404 | JWT |
| GET | `/api/v1/monitor/metrics` | 指标目录，返回 `{items:[{series,name,source,kind,unit,quantiles,labels,description}],total}`。`source` 为 `engine`、`gateway`、`gpu`、`dgpu`、`node`、`network`、`kv_disk` 或 `benchmark`；推理直方图展开为分位数 gauge（`quantiles:true`）及 `_sum`、`_count`。字段口径见[推理指标词表](inference-metrics.md) | JWT |
| GET | `/api/v1/monitor/series` | 指标浏览器（`metric` 必填，`range` ∈ `15m\|1h\|6h\|24h\|168h`，默认 `1h`，或 `from`+`to`（`step` 默认约 240 个点、取 10 秒整数倍）；`by` ∈ `node\|deployment\|instance\|gpu`，`fn` ∈ `avg\|sum\|max\|rate`，默认 `avg`；`step` 默认按 `range` 推导，且不会低于该推导值；窗口内没有数据点的序列（如已删除或早已停报的部署、实例）不返回，也不计入上限；结果超过序列/点数上限时返回 400；成员全部应答时，没有数据且不在当前指标目录中的指标返回 400 `MONITOR_METRIC_INVALID`，`params.metric` 为请求值，`params.allowed` 为目录名排序去重后以逗号分隔的可选值；已登记但无数据返回空列表；实际存在的序列即使不在目录中也可查询）。带 `node` 标签的序列另带只用于显示的 `node_name`，带 `deployment` 标签的另带 `deployment_name`；节点或部署已删除时取删除时的名字，并带 `node_deleted` / `deployment_deleted` 为 `"true"`，两边都不认识的保持原样 | JWT |

监控图表的自选时间段：`overview`、`deployments/{id}`、`deployments/{id}/latency`、`distributions`、`series` 都接受 `from`+`to`（Unix 毫秒，成对给出，与 `range` 互斥），跨度 1 分钟到 30 天、`to` 不能在未来，否则 400 `MONITOR_RANGE_INVALID`（`detail`）。此时图表、分布、延迟拆解与信号按截至 `to` 的这段时间计算，不缓存；服务列表、副本、健康检查等当前状态仍是现在的。

### 控制面集群上的监控读取

控制面集群上每个成员只保存自己接收的指标样本与自己网关结束的请求记录（ADR 0120 决策 4.2），监控接口经成员通道问每个成员后合并，所以换主之后前一个主节点收下的历史照样读得到：

- 覆盖：`overview`、`deployments/{id}`、`deployments/{id}/signals`、`deployments/{id}/requests`（`history`）、`deployments/{id}/latency`、`distributions`、`requests/lookup`、`series` 与 `/metrics/query` 在有成员没有应答时带 `"partial": true` 与 `"unavailable_members": [成员]`（成员以数据库地址命名；`partial` 而没有成员名表示读不到成员表，只含本成员的数据）。缺的那一段是缺口：计数与分布只是应答成员之和，序列在那里没有点，不画成零。每个成员都应答时、以及单机上没有这两个字段。
- 序列：同一 label 组合是一条序列。同一个时间桶有两个成员都有样本时（agent 换连新主节点的那一步），取其中一个成员的真实样本，不取较大值、不相加：先取持有该序列下一个桶的成员（换过去的那个），没有下一个桶时取不持有上一个桶的成员，再相同时取成员 ID 小的；计数器因此跨换主仍单调，速率与求和在合并之后计算。server 自己的序列（`node` 为 `server`，每个成员的网关各写各的）不合并，按写它的成员加 `member` 标签分开，速率逐个网关计算再相加。
- 最新值：每条序列取各成员中最新的样本；没有应答的成员上的最新值算未知，不算零。
- 请求记录：`history` 按接收时间合并各成员的记录，`next_cursor` 记着每个成员各自读到的位置，一页可能少于 `limit` 条而仍有下一页；有成员没有应答时它的位置原样留在游标里，恢复后从那里接上；不是某一页给出的游标回 400。`requests/lookup` 由每个成员按调用方租户在自己的数据库副本里取范围后各自查找，合并后按接收时间倒序取 `limit` 条。`range_total`、`distributions` 的 `coverage` 与 `latency` 是应答成员之和。

### 服务监控返回值

`GET /api/v1/monitor/deployments/{id}` 返回请求对账、首 token 拆分、图表与副本信息。
`range` 支持 `15m`、`1h`（默认）、`6h`、`24h`、`168h`，也可使用成对的 `from`+`to`；未知部署返回 404，已删除的部署返回 404 `MONITOR_DEPLOYMENT_DELETED`（`params`：`deployment_id`、`name`、`served_name`）。

- `deployment.placement`（监控中枢服务表每行的 `placement` 同形）：部署放在哪里，只报事实、不带显示文案，由界面按语言格式化。`nodes` 是节点名，按节点 rank 排序（副本逐个列出，各副本 leader 在前，每个节点只出现一次）；`nnodes` 是最宽那个副本占的节点数，单机为 1；`gpus_per_node` 是单个实例占的最多卡数；`tensor_parallel` 仅当引擎的启动命令写明张量并行度时出现（vLLM、SGLang 的 `--tensor-parallel-size`、`--tp` 等），callable 配方的并行方式平台不知道，各实例写的度数不一致（例如 PD 各角色）时同样省略，不用卡数或节点数推算。尚无实例时 `nodes` 为 `[]`，两个计数为 0。
- `deployment.no_ready_replica`：部署应在服务（期望副本数大于 0，且列表状态既不是休眠也不是停止）却没有就绪副本时为 `true`；服务监控页据此显示「当前没有可接收请求的就绪副本」提示。
- `log_instances`：存活及窗口内近期停止的副本 UUID，最多 64 个，可用于 `/logs/search?instances=...`。
- `live_instances`：部署当前存在的实例 UUID，即部署页能打开的实例；`log_instances` 中不在这里的是已删除、只剩日志的副本，界面不为它们提供实例链接。总是列表，可能为空。
- `sources`：`ttft`、`e2e`、`prompt_tokens`、`generation_tokens`、`running`、`tpot`、`queue_time`、`prefill_time`、`decode_time`、`kv_hit_rate`（前缀缓存命中率，网关值只统计报了缓存命中数的请求，见[网关缓存命中率](inference-metrics.md#网关缓存命中率)）各取自 `engine` 还是 `gateway`，没有数据的信号省略。口径见[推理指标](inference-metrics.md#网关指标)。
- `health`：同部署详情的[健康检查](#健康检查)。

部署详情的指标面板不读这个接口，而是读 `GET /api/v1/monitor/deployments/{id}/signals`（见上表），逐信号取来源，因此引擎只上报部分指标（例如有运行/等待请求数和缓存使用率、没有 token 计数）时，面板的 token 吞吐来自网关，与这里的 `charts` 一致。单个实例的面板（实例详情的指标页）只显示该实例引擎自己的序列：网关不按实例统计，不会把整个部署的网关数值当作某个实例的。

PD 部署另返回 `pd`：

- `effectiveness_pct`、`fallback_rate_pct`、`fallbacks`（降级原因对应次数）、`prefill_waiting_avg`、`avg_prompt_tokens`。
- `prefill_stage_avg_ms`、`prefill_stage_p95_ms`：网关等待 prefill 的平均时间与 P95，均取近 5 分钟；P95 来自请求分段直方图。
- `kv_transfer.exposed`：引擎是否导出 KV 传输指标；`vllm-ascend-mooncake-hccl` 与 `vllm-mooncake` 为 `false`，其余传输字段均为 `null`。
- `kv_transfer` 的其他字段：每次传输的 `avg_ms`、`p95_ms`、`avg_mb`，传输速度 `mb_per_s`，窗口内的 `failed`（decode 拉取失败）和 `expired`（prefill KV 租约到期未被拉走）次数。没有数据为 `null`。

### 跨部署查找请求

`GET /api/v1/monitor/requests/lookup` 的 `trace_id`、`request_id` 必须二选一。
trace id 为 32 位十六进制、不区分大小写，查询该 trace 的全部请求；请求 ID 查询对应请求。
只查调用方租户的请求：租户的部署（含已删除的）上的请求，以及没有选到部署就被拒绝、用租户的 API key 发出的请求（默认租户另含不带 key 的请求）；别的租户的请求查不到。
`limit` 为 1–500，默认 100；时间范围按以下顺序确定：

1. 给出 `from`、`to` 时，按接收时间查询，两者须成对提供（Unix 毫秒，间隔不超过 24 小时）。
2. 未指定范围且 trace 由网关生成时，先查 trace 时间前 10 分钟至后 1 分钟，未命中再查最近 1 小时。
3. 其他情况查最近 1 小时。

返回 `{as_of,from_ms,to_ms,window,requests,deployments}`。
`window` 标明窗口来源：`requested`、`trace_time` 或 `default`。
`requests` 与逐请求视图同形，按接收时间倒序；`deployments` 为所属部署的 `{id,name,deleted}`：`name` 是对外模型名；已删除的部署取删除时的名字，`deleted` 为 `true`；删除时还没有保存名字的旧部署名称为空。
超出每秒日志预算、被抽样丢弃的正常请求无法查到。参数非法返回 400。

### 逐请求查询

`GET /api/v1/monitor/deployments/{id}/requests` 通过 `view` 选择：

- `live`（默认）：进行中的请求，按等首字最久、思考中、输出中排序。`counts` 统计全部在途请求的 `waiting`、`thinking`、`answering` 数。
- `history`：已结束请求倒序返回，下一页把 `next_cursor` 作为 `cursor` 传入。
  用 `range` 查询截至现在的时段，或成对传 `from`、`to`（Unix 毫秒）。
  响应的 `from_ms`、`to_ms` 是实际范围；`range_total` 是范围内网关结束的全部请求数，按 5 分钟档统计，不受筛选和日志抽样影响。

两种视图都可用 `limit`（1–500，实时默认 50）、`key`（单个 API key）、`instance`（单个副本）。
历史还支持端到端耗时 `min_ms`、`max_ms`，首个 token 时间 `min_ttft_ms`、`max_ttft_ms`（只保留出过首个 token 的流式回复），以及逗号分隔的 `results`：
`completed` 正常完成、`length` 长度截断、`client_closed` 客户端退出、`interrupted` 连接中断、`error` 出错。
未知部署返回 404，非法参数或游标返回 400。

每条记录的关键含义如下：

- `result` 是请求结果；`segments[{kind,ms,stage}]` 是阶段耗时，合计等于端到端时间或在途时长；`stage` 是该段所属的部分：`first_token`（首个 token 之前，合计等于 `ttft_ms`）、`decode` 或 `tail`；非流式回复、以及没出过 token 就结束的流式请求为空。
- `source` 是 `api`、`playground`、`batch` 或 `evaluation`（从 server 发压的评测）。
- `ttft_ms` 是收到请求到首个生成内容（含思考）的时间，非流式、仍在等首字或没出过 token 就结束时为 `null`；`tpot_ms`、`prefill_tok_s`、`decode_tok_s` 是 Decode 阶段每个输出 token 的时间与 Prefill / Decode 速度（引擎上报了 decode 耗时就用它除以输出 token 数，否则用首个到最后一个 token 的时间除以首个之后的 token 数），缺少所需数据或请求进行中时为 `null`。
  阶段名称、边界与计算方式见[请求阶段](request-timeline.md#2-阶段)。
- `pd` 仅 PD 请求有值，其余为 `null`。包含 `prefill_instance_uuid`、`prefill_ms`、`prefill_queue_ms`、`prefill_compute_ms` 和 `fallback`；
  降级时 prefill 实例为空，未报告的时长为 `null`。并发交接的 `prefill_ms` 为 `null`；顺序交接的请求仍在 prefill 时也为 `null`，转发给 decode 后即使请求尚未结束，也可返回该阶段耗时。
  仍在 prefill 的请求可在实时视图查到，`dispatch_ms` 为 `null`。含义见[PD 请求](request-timeline.md#6-pd-分离部署)。
- `trace_id` 是 32 位十六进制 W3C trace id：继承调用方的有效 `traceparent`，否则由网关生成。`deployment_id` 标识部署，`weight` 是抽样权重。
- `received_ms` 是 Unix 毫秒绝对时间，其余时间点相对网关收到请求计时；未发生或未观察到的值为 `null`。详见[时间点定义](request-timeline.md#1-记录了哪些时间点)。

### 延迟汇总口径

`GET /api/v1/monitor/deployments/{id}/latency` 统计 `range` 内完整回复（正常完成或长度截断）：

- `requests`：完整回复数；`end_to_end{mean_ms,p50_ms,p95_ms}`：端到端耗时，无请求时为 `null`。
- `segments[]`：按阶段排序，每项含 `kind`、`mean_ms`、`requests`、`p50_ms`、`p95_ms`。
  平均值包含全部完整回复，无该阶段按 0 计，各段均值之和等于端到端均值；次数与分位数只计算有该阶段的请求，分位数采用四分之一倍频程分档。
- `speeds`：`prefill_tok_s`、`thinking_tok_s`、`answering_tok_s`、`decode_tok_s`，按符合条件的 token 总数除以时长总和，无数据为 `null`。

统计不受日志抽样影响；各项纳入条件见[延迟与速度的计算口径](request-timeline.md#4-汇总端到端延迟拆解与速度)。
未知部署返回 404，非法 `range` 返回 400。

## Analytics（用量分析）

长期统计与数据保留，见 [ADR 0055](../adr/0055-long-term-statistics.md)。

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/data-retention` | 数据保留设置：`{value, limits, server_time_zone}`。`value` 的字段：`metrics_hours`、`logs_hours`（指标原始样本、容器日志）、`request_log_days`、`request_log_max_mb`（逐请求记录 ux.db，天数与容量哪个先到按哪个清理，当天不清）、`usage_hourly_days`、`usage_daily_days`（Token 用量，主库）、`stats_hourly_days`、`stats_daily_days`（服务质量、GPU 利用、卡时与调度活动，stats.db）、开关 `quality`、`gpu`、`gpu_time`（调度活动始终统计，没有开关；`gpu_time` 只管 stats.db 里分析用的卡时，主库里计量的卡时 `card_time_hourly` 不受它影响，始终记录，见 [ADR 0103](../adr/0103-metering-facts.md)）、统计时区 `time_zone`（IANA 名）。`limits` 是每个数值字段的 `{min, max}` | JWT |
| PUT | `/api/v1/data-retention` | 整体替换设置并立即生效（ux.db 的上限立即改，清理与按天汇总立即跑一轮）。body 必须给全 `value` 的每个字段，缺字段 400 `FIELD_INVALID`，多余字段 400 `REQUEST_FIELD_UNKNOWN`（`field`）；超出 `limits`、按天保留短于按小时、时区不存在时 400 `FIELD_INVALID`（`field`、`detail`）且不写入。改短的部分在后台分批删除。返回同 GET。`PUT /settings/data_retention` 回 400 `SETTING_HAS_OWN_ROUTE`，`GET /settings` 不含它 | admin |
| GET | `/api/v1/data-retention/status` | 各类数据现在的情况：`stores[]`（`kind` ∈ `metrics`/`logs`/`requests`/`usage`/`quality`/`gpu`/`gpu_time`/`scheduling`，`file` 所在文件（`main` 是主库），`file_bytes` 文件大小（主库为 `null`；`quality`/`gpu`/`gpu_time`/`scheduling` 同在 stats.db，报同一个数），`hourly_rows`/`daily_rows`（长期统计的行数，原始数据为 `null`），`earliest_ms` 最早还能查到的时间）、`live_since_ms`（开始实时累加的时间，之前的数据来自升级时的一次性补算）、`backfill`（`usage_done`/`usage_through_ms`/`quality_done`/`quality_through_ms`：补算进行到哪）、`retain`/`rollup`（最近一次清理、按天汇总的 `at_ms` 与 `error`）、`usage_flush`（最近一次 Token 用量写入的 `at_ms`、`rows`、`ms`、`error`，以及 `late_rows`：本进程启动以来，属于已关闭计量周期、改记到第一个开着的小时的 token 用量行与卡时行数，卡时只由调度主节点写；`unresolved_writes`：本进程结果未知、还没判断是否已提交的 token 写出数，`unresolved_since_ms`：其中最早一次的时刻，一次写出成功后两者归零，没有时为 0；每个进程每分钟写一次 token 用量，没有新请求也写）、`metering`（计量周期现在的位置：`first_period_ms` 第一个计量周期的起点，升级或新装之后的第一个整点，之前的小时既不采样也不关闭；`closed_through_ms` 最后一个已关闭小时的起点，还没有关闭的为 0；`hour_ms` 按服务器时钟现在所在小时的起点；`card_samples` 调度主节点在这一小时里已采样并写完卡时的分钟数，这一小时还没有采样、或在 `first_period_ms` 之前时为 0；`partial_samples` 这一小时里开始写、没有写完的分钟数：被打断的一分钟只记了一部分部署的卡时（换主或写出失败，不重写），另包括此刻正在写的那一分钟；没有一行卡时的分钟数多于这一小时的 `card_samples` 与 `partial_samples` 之和，两者都不含的分钟没有记下任何卡时；`minute_key_lead_ms` 这一小时最后一个分钟键领先 server 时钟多少毫秒（前一个调度主节点的时钟快了），不领先时为 0，超过 5 分钟时 server 日志另有警告。关闭停滞时 `closed_through_ms` 落后，采样停滞时 `card_samples` 落后于这一小时已过的分钟数；`dropped_pending_rows` 写出者因判断不了是否已提交而丢掉的 token 用量行数，按记下丢弃的周期累计，token 用量比实际少这些行；`dropped_latest_recorded_hour_ms` 最近一次记下丢弃的周期的起点，是记下丢弃的那个小时，不是丢掉的用量所属的小时（那些用量属于这一小时或更早的小时）；没有时两者为 0，见 [ADR 0103](../adr/0103-metering-facts.md) 的细化 8.8） | JWT |

`data-retention/status` 响应里 `usage_flush` 与 `metering` 两项的示例（其余字段从略）：

```json
{"usage_flush":{"at_ms":1765353660000,"rows":12,"ms":3,"late_rows":0,"unresolved_writes":0,"unresolved_since_ms":0},"metering":{"first_period_ms":1765162800000,"closed_through_ms":1765346400000,"hour_ms":1765353600000,"card_samples":1,"partial_samples":0,"minute_key_lead_ms":0,"dropped_pending_rows":0,"dropped_latest_recorded_hour_ms":0}}
```

统计查询（JWT）。以下时间范围参数与响应中的 `range` 字段适用于 `usage`、`quality`、`gpus`、`gpu-time`。`key-usage` 固定统计今天与近 7 天，无需 `from`、`to`，也不返回 `range`。上述四个按时间范围查询的接口使用以下公共参数：`from`、`to`（Unix 毫秒，必填）、`granularity`（`hour` / `day`，不填时跨度不超过 2 天按小时、否则按天；按小时最多 7 天，按天最多 1825 天）。按天时范围扩展到统计时区的整天；已汇总的天读按天数据，没汇总的天（今天，或 server 停机时跨过的天）由它的小时数据现算。这四个接口的响应都带 `range`：`from_ms`、`to_ms`、`granularity`、`time_zone`、`earliest_ms`（这一粒度最早还有数据的桶）、`live_since_ms`（之前的桶来自升级时的一次性补算：抽样行按权重计，当时网关不识别 usage 的 `/v1/messages`、`/v1/responses` 请求没有 token）、`buckets`（各桶起点，`series` 与它一一对应）。参数不合法 400 `ANALYTICS_RANGE_INVALID` / `ANALYTICS_RANGE_TOO_LONG` / `ANALYTICS_VALUE_INVALID`（`field`、`detail`）。

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/analytics/usage` | Token 用量。筛选：`deployment`（部署 id）、`key`（API key id，`none` 为没有 key 的请求）、`source`（`api` / `playground` / `batch` / `evaluation`，`batch` 是批处理任务发出的请求，`evaluation` 是从 server 发压的评测）。`totals` 与 `series[]` 是计数：`requests`、`no_usage`（没拿到 usage 的请求）、`prompt_tokens`（总输入）、`completion_tokens`、`reasoning_tokens`（`reasoning_reported` 个请求报了）、`cached_tokens`（`cache_reported` 个请求报了缓存命中，命中率 = `cached_tokens` ÷ `cache_reported_prompt`）；`rows[]` 每个「key × 用户 × 部署 × 来源」一行，带 `api_key_name`/`api_key_prefix`/`api_key_revoked`/`api_key_deleted`（吊销改为保留前就删掉的 key）、`user_name`、`deployment_name`/`served_name`/`deployment_deleted`、`source`、`first_ms`/`last_ms`（用到的第一个、最后一个桶） | JWT |
| GET | `/api/v1/analytics/quality` | 服务质量，`deployment` 可选。`totals`、`series[]`、`rows[]`（按部署）：各结果数（`completed`、`length`、`client_closed`、`interrupted`、`error`）、`ttft_p50_ms`/`ttft_p95_ms`（流式完整回复的首 token）、`e2e_p50_ms`/`e2e_p95_ms`（完整回复的端到端）、`output_tokens_per_sec`；`classes[]` 按请求优先级拆分总数（`priority_class` 加同样的数字，请求数多的在前，`priority_class` 为空的是启用优先级之前记录的请求，类未知）；分位数由四分之一倍频程分档还原，误差约 10%，没有数据为 `null` | JWT |
| GET | `/api/v1/analytics/gpus` | GPU 利用。`group_by` ∈ `model`（默认）/ `node` / `gpu`（表格与热力图的行），`metric` ∈ `util`（默认）/ `power` / `temp` / `mem`（热力图的值，桶内均值），筛选 `label=键=值`（可重复，同节点列表：按节点当前的书写标签与系统标签匹配，已删除的节点不再匹配）、`model`（卡型）。`card_count` 与 `by_model[]{model, cards}` 是筛选覆盖的当前卡数。覆盖不超过 256 张卡时 `detail: true`，`cards[]` 每张卡一行：`node_name`、`node_deleted`（节点已删除，`node_name` 是删除时的名字）、`gpu_index`、`gpu_uuid`、`gpu_model`、`present`（现在仍在库存中，节点离线也算）、`deployments`（现在占用它的部署）、`util_avg`/`util_max`、`mem_used_avg_bytes`/`mem_used_max_bytes`/`mem_total_bytes`、`power_avg_watts`、`temp_avg_celsius`/`temp_max_celsius`；超过时 `detail: false`、`cards` 为空。逐卡列出时也包括时间范围内删除的节点的卡。`groups[]`（按型号或节点时）每组一行：`key`、`label`、`node_deleted`（按节点时，已删除的节点；它的 `cards`、`nodes` 为 0）、`cards`、`nodes`、`models[]`、`deployments[]{name, cards}`、`unassigned`（无部署占用的卡数）与同上的统计值，取自按节点、按型号的统计。`heat[]`：`{key, label, node_deleted, values[]}`；按节点且超过 100 个节点时只含该指标最高与最低的各 50 个，`heat_total` 是全部行数。按卡分组而覆盖超过 256 张时 400 `ANALYTICS_TOO_MANY_CARDS` | JWT |
| GET | `/api/v1/analytics/gpu-time` | 卡时，`deployment` 可选。`rows[]` 每个「部署 × 卡型」一行：`gpu_hours`（dGPU 按显存份额折算）、`whole_gpu_hours`、`avg_instances`（到现在为止的平均副本数）、`max_instances`、该部署同一时段的 `prompt_tokens`/`completion_tokens`、`gpu_hours_per_million_output`/`gpu_hours_per_million_tokens`（没有 token 为 `null`）；`series[]` 每个部署各桶的卡时；`capacity[]` 每种卡型的 `total_gpu_hours`（在线节点上平台可用的卡）、`schedulable_gpu_hours`、`allocated_gpu_hours` | JWT |
| GET | `/api/v1/analytics/key-usage` | 每个有用量的 API key 今天与近 7 天（含今天）的计数：`{items:[{prefix, today, last_7_days}], time_zone}`，供 API 令牌页 | JWT |

`key-usage` 只列调用方租户的 API key，只计这个租户的用量；别的租户的 key 与用量不出现，即使 key id 相同。`usage` 与 `gpu-time` 的 token 是整台安装的视图，计所有租户的用量。

## AI Helper（AI 助手）

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/ai/configs` | AI 助手 LLM 接入配置列表。每行含 `proxy_mode`（`management` 管理节点出站代理 / `direct` 直连 / `custom` 自定义代理）、`proxy_url`（仅 `custom`，登录信息打码）与 `image_input`（模型是否接受图片），不含密钥 | JWT |
| GET | `/api/v1/ai/presets` | 预设字典：`presets[]{name, base_url, model, image_input}` 按控制台的顺序排列、以 `custom` 结尾，`proxy_modes` 是可选的代理方式。`image_input` 只是新建服务时开关的初值 | JWT |
| POST | `/api/v1/ai/configs` | 新增 LLM 接入配置。`base_url` 只填到 `/v1` 为止：末尾多余的 `/` 与误粘贴的 `/chat/completions` 会被裁掉后再存，非 http(s) 或没有主机名的地址 400 `FIELD_INVALID`（`params.field` 为 `base_url`）。不填 `base_url` 时若给了已知 `preset` 用预设地址，两者都没有也照存（AI 助手会报配置不可用）。`proxy_mode` 缺省为 `management`；`custom` 必须带 `proxy_url`（http、https、socks5 或 socks5h，可含登录信息，加密存储），其他方式带 `proxy_url` 400 `FIELD_INVALID`。不传 `image_input` 时取预设的值（模型也取自预设时），否则为 `false` | JWT |
| PATCH | `/api/v1/ai/configs/{id}` | 部分更新 LLM 接入配置：只改请求里出现的 `name`/`preset`/`base_url`/`model`/`is_default`/`proxy_mode`/`proxy_url`/`image_input`；`api_key` 不出现或为空字符串时保留已存的密钥（旧版明文存储的也原样保留），非空则重新加密存。`proxy_url` 同理：仍为 `custom` 时为空保留已存代理，改成其他方式时清掉已存代理。只改 `preset`（不带 `model`、`image_input`）时，图片开关随预设一起改。设为默认会同时清掉其他配置的默认。返回与列表同一行（不含密钥）。配置不存在 404，取值不合法 400 `FIELD_INVALID` | JWT |
| DELETE | `/api/v1/ai/configs/{id}` | 删除 LLM 接入配置 | JWT |
| POST | `/api/v1/ai/configs/test` | 用表单里尚未保存的 `base_url`/`api_key`/`model` 试连一次，不落库。10 秒超时，走与 AI 助手相同的出站策略。返回 `{outcome, status, detail, base_url, latency_ms}`，`outcome` 区分 `ok`、`connection`（DNS/连接/超时）、`blocked`（被出站策略拒绝）、`auth`（401/403 鉴权失败）、`path`（404 且未提到模型，地址不对）、`model`（服务端没有该模型）、`http`（其他状态或不是补全响应）。`detail` 是服务端的原话（截短、隐去密钥）。编辑弹窗带 `id` 且 `api_key` 为空时复用已存密钥，仅当 `base_url` 与已存地址一致。请求按 `proxy_mode`/`proxy_url` 走代理，`custom` 且 `proxy_url` 为空时用已存代理。带 `check_image: true` 且文字调用成功时再发一张小图，返回 `image`：`accepted`（回答认出了图片的颜色）、`ignored`（应答了但没有看到图片，如上游静默丢弃图片）、`rejected`（因图片被拒，400/415/422 且未提到模型）、`unknown`（无法判断），以及 `image_status`、`image_detail` | JWT |
| GET | `/api/v1/ai/available` | AI 助手是否可用（是否已配置 LLM）：`{available, image_input, images?, permission_modes, default_permission_mode}`。当前使用的 AI 服务开了「支持图片输入」时 `image_input` 为 `true`，并带 `images:{per_message, per_request, max_bytes, max_side}`（每条消息、每次请求的图片数上限，单张字节上限，控制台缩图的最长边）。`permission_modes` 是提问可用的权限模式（按控制台的顺序：`read_only`、`confirm`、`auto_recoverable`、`auto_all`），`default_permission_mode` 是控制台的初始模式（`confirm`） | JWT |
| POST | `/api/v1/ai/ask` | 让 AI 助手执行任务，支持普通响应和 SSE；完整字段与条件见[AI 提问的请求与响应](#ai-提问的请求与响应) | JWT |
| GET | `/api/v1/ai/instances/{uuid}/findings` | 失败实例的已知引擎故障：`{items:[{code, evidence:[{line}]}], total}`，`code` 为 `pkg/enginelog` 的 UPPER_SNAKE 失败码、文案由前端渲染。实例带结构化失败原因时取 agent 上报的 `causes`，不再匹配日志；老 agent 的实例才对其日志做匹配。不需要 LLM；实例不存在 404 | JWT |
| GET | `/api/v1/ai/models/{id}/fit` | 模型在在线集群各类加速卡上的物理适配，不代表当前空闲资源。返回 `weight_bytes`、`dtype` 与各卡型的 `rows`：`cards/unusable`（可用/故障卡数）、`dtype_supported`、`fast_link_cards`（NVLink 等高速互联组最大卡数）、`fits`、最小 `tp` 和余量 `headroom_bytes`；不需要 LLM，模型不存在 404。见[模型适配结果](#模型适配结果) | JWT |

### 模型适配结果

`GET /api/v1/ai/models/{id}/fit` 评估在线集群各卡型的物理能力，不代表当前空闲资源；不需要 LLM，模型不存在返回 404。
返回模型的 `model_id`、`weight_bytes`、`dtype`、`gpu_memory_utilization`，以及 `rows[]`：

- 卡型与容量：`vendor`、`name`、`memory_bytes`、`nodes`、`cards`（可用卡数）、`unusable`（按界面健康等级判定的故障卡数）、`max_cards_per_node`。
- 精度与互联：`dtype_supported` 表示该卡能否计算模型精度，`dtype_note` 为可选说明；`fast_link_cards` 是单节点内高速互联组的最大卡数，1 表示只有 PCIe、0 表示未知，每种卡型最多抽样 8 个节点。
- 放置估算：`fits`、`tp`、`per_gpu_bytes`、`usable_bytes`、`headroom_bytes`。
  `tp` 是单节点内放下权重与引擎预留所需的最小 2 的幂；放不下时 `fits:false`、`tp:0`。

### AI 提问的请求与响应

`POST /api/v1/ai/ask` 让 AI 助手执行一个任务。`task` 的取值与对象字段如下：

| `task` | 请求中指定的对象 |
|---|---|
| `instance.diagnose` | `instance_uuid` |
| `model.fit` | `model_id` |
| `deployment.unscheduled` | `deployment_id` |
| `node.health` | `node_uuid` |
| `ask` | 必须带 `question` 或 `images`，可选附带上述某一个对象 |

对象按引用指定，由 server 组装上下文；`question` 可选，但 `ask` 任务必须提供（或只发图片）。追问时带 `history:[{role:user|assistant,content,images?}]`，最多保留最近 10 轮。

`images` 是随问题发送的图片，每张为 `data:image/(png|jpeg|webp|gif);base64,…`；`history` 里的用户轮次可以带各自的 `images`，助手轮次不能带。图片按 OpenAI 的多段 `content`（文本加 `image_url`）发给 AI 服务。上限见 `GET /api/v1/ai/available`：每条消息 4 张、每次请求合计 8 张、单张解码后不超过 2 MiB，内容必须与声明的类型一致。只有当前 AI 服务开了「支持图片输入」才接受图片。

server 组装上下文后运行带工具的 agent 循环。工具以提问用户的身份在进程内调用本 API：`call_api` 读 GET 接口并运行预演，`change_api` 做修改，见[使用 AI 助手](../how-to/use-ai-helper.md)。普通响应为 `{answer, steps:[{tool,args,ms,error?}], calls, usage:{prompt_tokens,completion_tokens}, pending?}`。

`permission_mode` 决定助手能否自己修改平台，取 `read_only`（不带时的默认，不提供 `change_api`）、`confirm`（每个修改都等确认）、`auto_recoverable`（可恢复的修改直接执行，不可恢复的等确认）或 `auto_all`（都直接执行）；各接口的影响等级见 [ADR 0133](../adr/0133-assistant-and-token-changes-by-effect.md)。等确认的修改不执行，列在普通响应的 `pending:[{method,path,body?,effect,reason?}]` 里（SSE 为 `action` 事件），回答随之结束。用户确认后，在同一线程的追问里带上 `confirm_actions:[{method,path,body?,reason?}]`（最多 5 项，`question` 可省略）：server 重新判定每一项，按顺序以提问者身份执行，某项失败则停下、其余记为未执行，再把结果交给模型继续。客户端带的 `effect` 被忽略。凭据、账号、插件、平台安全与对外发送数据的设置、SSH 与节点连接等接口不经助手执行，这样的修改以工具失败返回给模型。

请求头带 `Accept: text/event-stream` 时改为 SSE 流式返回：

- `step`：`{id,tool,args,status:running|done|error,ms,error?}`，每次工具调用开始与结束各一条。
- `text` / `reasoning`：`{delta}`。
- `action`：`{id,method,path,body?,effect,reason?}`，一项等用户确认的修改，`id` 在本次回答内从 1 编号；出现在 `done` 之前，尚未执行。
- 最后一条为 `done`（`{calls,usage,first_text_ms,total_ms}`）或 `error`（`{error, code?}`；带图片的提问被 AI 服务因图片拒绝时 `code` 为 `AI_IMAGE_REJECTED`；AI 服务连续 5 分钟没有返回任何内容时为 `AI_UPSTREAM_STALLED`）。一次回答没有总时长上限，客户端断开即取消。
- 空闲时每 10s 发送一条 `: ping` 注释。

在调用模型之前就失败的情况，例如未配置 LLM 或对象不存在，仍以 HTTP 状态码返回。错误条件如下：

| 条件 | 响应 |
|---|---|
| 未配置 LLM | 503 `AI_ENDPOINT_NOT_CONFIGURED` |
| `task` 非法 | 400 `AI_TASK_INVALID` |
| 缺对象或同时给了多个对象 | 400 `AI_TARGET_REQUIRED` |
| 同一用户已有 2 个提问在处理 | 429 `AI_ASK_BUSY`，`params.limit` 给出限制 |
| `permission_mode` 不是上述四种之一 | 400 `AI_PERMISSION_MODE_INVALID`，`params.mode` |
| `confirm_actions` 不可用：模式为 `read_only`、超过 5 项、方法不是 POST/PUT/PATCH/DELETE、路径不以 `/api/v1/` 开头或 `body` 不是 JSON | 400 `AI_CONFIRM_ACTIONS_INVALID`，`params.reason` 为 `read_only`/`too_many`/`method`/`path`/`body`（`too_many` 带 `limit`） |
| 图片不可用：格式不对、内容与类型不符、过大、数量超限或放在助手轮次 | 400 `AI_IMAGE_INVALID`，`params.reason` 为 `format`/`too_large`/`too_many`/`role`，`params.where` 为 `question`/`history`/`request` |
| 请求体超过全部图片上限加文本 | 413 |
| 当前 AI 服务未开「支持图片输入」却带了图片 | 409 `AI_IMAGE_INPUT_OFF`，不会调用 AI 服务 |
| AI 服务因图片拒绝（400/415/422 且未提到模型） | 422 `AI_IMAGE_REJECTED` |
| 实例、模型、部署或节点不存在；部署或实例是别的租户的，回答与不存在的相同 | 404 |
| AI 服务连续 5 分钟没有返回任何内容 | 504 `AI_UPSTREAM_STALLED` |
| LLM 端点失败 | 502 |

### MCP

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| POST | `/api/v1/mcp` | MCP 服务（Streamable HTTP，只返回 JSON，不开 SSE；`GET` 回 405）。JSON-RPC 2.0，单条消息，支持 `initialize`、`ping`、`tools/list`、`tools/call` 与各类通知（回 202）。工具即 AI 助手的工具集，以调用者身份调用本 API，同样脱敏、整形；令牌范围为 `recoverable` 或 `write`（或用登录会话）时另列 `change_api`（注解 `readOnlyHint: false, destructiveHint: true`），它发出的每个请求都按令牌范围检查；工具失败以 `isError: true` 的结果返回，同一用户同时最多 4 个工具调用。服务关闭时回 403 `MCP_DISABLED`。接入方式见 [通过 MCP 接入](../how-to/use-mcp.md) | JWT 或平台令牌（`read` 即可） |
| GET | `/api/v1/mcp/status` | MCP 服务状态：`{enabled, path, protocol_version, tools}`，`tools` 是调用者能拿到的工具 | JWT |
| PUT | `/api/v1/mcp/settings` | 开关 MCP 服务：`{enabled}`，返回新的状态；默认关闭 | JWT(admin) |

未配置 LLM 时确定性估算器产出仍完整可用；`ai/ask` 仅在配置了 LLM 后可用；MCP 不需要 LLM。

## Playground

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/playground/models` | 可在 Playground 调用的本租户已部署模型列表，不包含全局设置中的 AI 助手外部模型；同名档位按可服务的副本确定可用输入，处于 drain 的副本不参与，副本全处于 drain 的部署从列表隐藏；`input_modalities` 缺省表示输入模态未声明，`[]` 表示没有共同支持的输入模态；每项模型有 `request_priority`（为 true 时请求可带 `X-GPUWorks-Priority-Class` 指定任意请求优先级类，不带时用默认类，响应头写明实际使用的类）和 `priority_scheduling`（部署是否开启优先级调度；关闭时类只记录、不影响排队）；`html_preview.allow_network` 是 HTML 预览的网络策略（来自安全设置）；每项模型有 `sleeping`（布尔），休眠中且请求能唤醒它（部署可休眠、有一个休眠实例不是运维或定时计划下的保持休眠）时另有 `wakes_on_request: true`（否则省略）：这样的模型收到请求会由网关挂起、唤醒后放行，没有它的休眠模型请求回 503，须先唤醒；试验场据此提示 | JWT |
| GET | `/api/v1/playground/openapi.json` | Playground 代理的 OpenAPI 描述 | JWT |
| ANY | `/api/v1/playground/v1/*` | Playground 内部代理（管理 JWT 保护，非 `/v1` 网关 key） | JWT |

Playground 与 `/v1` 网关的边界、外部模型命名 `external:<config-id>:<model>` 见
[`openai-gateway.md`](openai-gateway.md)。

## Batches（批处理任务）

批处理任务把一个 JSONL 文件里的请求异步交给网关执行，结果写成输出文件和错误文件。它有两组接口：

- 控制台用的管理接口 `/api/v1/batches`，鉴权同本文其他路由。
- OpenAI 兼容接口 `/v1/files` 与 `/v1/batches`，默认要求推理 API key（server 没有 key 时也照旧拒绝，除非管理员打开 `inference_open_access`），官方 SDK 可直接使用。

操作步骤、结果文件格式和重试规则见[运行批处理任务](../how-to/batch-api.md)。

### 控制台接口 `/api/v1/batches`

| Method | Path | 说明 | 鉴权 |
|---|---|---|---|
| GET | `/api/v1/batches` | 批处理任务列表，最新优先，返回分页结构 `{items,page,page_size,total}`。`state` 为 8 种状态之一，多个值以逗号分隔；非法值返回 400 `LIST_FILTER_INVALID`；不支持 `q`，带 `q` 同样返回 400 `LIST_FILTER_INVALID`。管理员看到所有用户的任务，其他用户只看到自己的。列表项不含 `input_filename` | JWT |
| GET | `/api/v1/batches/dictionary` | 创建批处理任务可用的字典：`priority_class`（不选类的任务使用的请求优先级类，即 `batch`）、`endpoints`、`completion_window_hours`（`min`/`max`/`default`）、`max_file_bytes`、`max_file_lines`、`statuses`（列表筛选顺序）、`output_retention_days`，以及 `models`：未在删除的部署（含已停止的）的对外模型名、状态和支持的端点 `{name, state, ready, endpoints}`。`ready` 由服务端计算，仅运行或请求可自动唤醒时为 true；控制台默认显示这些模型，用户显式开启等待选项后可选择其他状态。`state` 与部署列表一致，按能否尽快服务依次为 `running`（有副本醒着）、`asleep`（休眠，请求会唤醒）、`starting`（放置、拉取或启动中）、`asleep_held`（手动或定时休眠，请求不会唤醒）、`offline`（副本所在节点断开）、`failed`（启动失败）、`stopped`（已停止），列表按这个顺序再按名称排；`endpoints` 是模型推理接口声明里开放的批处理端点（网关按同一份声明放行请求）。与创建时的模型校验同一判定，同一个名字有多个部署时状态取其中最好的、端点取并集。控制台创建对话框的选项都来自这里，客户端不自行推断 | JWT |
| GET | `/api/v1/batches/{id}` | 批处理任务详情，含 `input_filename`；不存在或不是自己的任务（管理员除外）返回 404 `BATCH_NOT_FOUND` | JWT |
| GET | `/api/v1/batches/{id}/files/{kind}` | 下载任务的文件，`kind` 为 `input`、`output`、`error`，响应是 JSON Lines（`application/x-ndjson`，带附件文件名）；`kind` 非法返回 400 `BATCH_REQUEST_INVALID`，文件不存在或已删除返回 404 `BATCH_NOT_FOUND` | JWT |
| POST | `/api/v1/batches` | 创建批处理任务：`multipart/form-data`，字段 `file`（JSONL），可选 `endpoint`（不传时取文件各行共同的 `url`；各行 `url` 不同则返回 400 `BATCH_FILE_INVALID`，`reason` 为 `mixed_endpoints`，`line` 是第一处与首行不同的行）、`completion_window`（`1h` 到 `72h` 的整小时，默认 `24h`，不合法返回 400 `BATCH_REQUEST_INVALID`，`params.field` 为 `completion_window`）和 `model`（指定后每个请求的 `body.model` 都改成它，必须是某个未在删除的部署的对外模型名，否则 400 `BATCH_MODEL_UNKNOWN`；它的部署不支持任务的端点时 400 `BATCH_MODEL_ENDPOINT`）和 `priority_class`（任务的请求使用的请求优先级类，不区分大小写，不传时用字典的 `priority_class`；不存在返回 400 `PRIORITY_CLASS_NOT_FOUND`；请求优先级类是平台的，指定它还需要 `priority_classes.assign`，没有的调用方（默认租户之外的管理员都没有）不论类存不存在都得到 403 `ACTION_NOT_ALLOWED`，`params.action` 为 `priority_classes.assign`，不创建任务）；上传时逐行校验，成功返回 201 和任务对象，所选模型（未指定 `model` 时是文件里各行的模型）需要有人处理时响应带 `warnings`：手动休眠（请求不会唤醒）是 `BATCH_MODEL_SLEEP_HELD` 或 `BATCH_FILE_MODELS_SLEEP_HELD`，节点离线、启动失败、已停止是 `BATCH_MODEL_WAITS` 或 `BATCH_FILE_MODELS_WAIT`。未指定 `model` 时，文件里有模型没有部署使用，返回 400 `BATCH_FILE_MODELS_UNKNOWN`（`params` 为 `{models, more}`），有模型不支持任务的端点，返回 400 `BATCH_FILE_MODELS_ENDPOINT`（`params` 为 `{models, more, endpoint}`），都不创建任务。任务属于当前登录用户 | JWT(admin) |
| POST | `/api/v1/batches/{id}/cancel` | 取消任务，返回带 `cancelling` 状态的任务对象；只有 `validating` 和 `in_progress` 的任务可以取消（对象的 `cancellable` 为 `true`），已结束的或正在 `finalizing`（写结果文件）的任务返回 409 `BATCH_NOT_CANCELLABLE` | JWT(admin) |

读取（GET）使用 `read` 平台令牌即可；写入需要管理员角色（否则 403 `ADMINISTRATOR_REQUIRED`）和范围够的平台令牌：创建任务要 `recoverable`，取消任务要 `write`（否则 403 `PLATFORM_TOKEN_READ_ONLY` 或 `PLATFORM_TOKEN_RECOVERABLE_ONLY`）。

任务对象（RFC3339 时间；到达之前的时间字段不出现，`output_file_id`、`error_file_id`、`failure` 同理）：

| 字段 | 含义 |
|---|---|
| `id`、`endpoint`、`status` | 任务 ID、接口（`/v1/chat/completions`、`/v1/completions`、`/v1/embeddings` 之一）、状态 |
| `status` | `validating`、`in_progress`、`finalizing`、`completed`、`failed`、`expired`、`cancelling`、`cancelled` |
| `cancellable` | 取消接口此刻会不会接受：`validating` 或 `in_progress` 时为 `true`，由 server 判定，客户端据此显示取消按钮，不自己按状态推断 |
| `input_file_id`、`input_filename` | 输入文件 ID；文件名只在详情、创建和取消的响应里出现 |
| `output_file_id`、`error_file_id` | 输出、错误文件 ID，文件存在后才有 |
| `completion_window` | 创建时选的完成时限，`1h` 到 `72h` 的整小时，默认 `24h` |
| `model` | 创建时指定的模型：每个请求发往它，行里自己的 `body.model` 被替换；没有指定时不出现，各行用自己的模型 |
| `request_counts` | `{total, completed, failed}`，约每 5 秒更新一次；重试中的请求两者都不计 |
| `metadata` | 字符串到字符串的对象，没有时为 `{}` |
| `failure` | `{code, message}`，仅 `failed` 状态有 |
| `output_expires_at` | 输出文件和错误文件被删除的时间（任务结束时间加保留期，默认 30 天，保留天数见字典的 `output_retention_days`）；任务还在运行或没有写出这两个文件时不出现，早于现在表示文件已删除 |
| `warnings` | 创建时不阻止任务的提示，只在创建的响应里出现，形如 `[{"code":"BATCH_MODEL_SLEEP_HELD","params":{"model":"qwen3-offline"}}]`：指定的模型的部署被人工或定时计划休眠，请求不会唤醒它；没有指定模型时，文件里有这样的模型则是 `BATCH_FILE_MODELS_SLEEP_HELD`，`params` 为 `{models, more}`。模型节点离线、启动失败或已停止时是 `BATCH_MODEL_WAITS`（`params` 为 `{model, state}`）或 `BATCH_FILE_MODELS_WAIT`（`{models, more, state}`），`state` 取字典里模型的状态值，请求一直重试到模型恢复服务或任务过期 |
| `waiting` | 只在单个任务（`GET`）上、且有请求在等重试时出现：每个模型一项 `{model, state, status, detail, since, requests}`，`state` 是模型此刻的状态（取值同字典，没有部署了则省略），`status`、`detail` 是网关最近一次应答的 HTTP 状态和原文（没收到应答时 `status` 为 0），`since` 是这些请求开始等的时间，`requests` 是此刻在等的请求数。只在执行器内存里，server 重启后随下一次重试重新出现 |
| `user_id`、`api_key_id` | 创建者；从控制台创建时没有 `api_key_id` |
| `created_at`、`expires_at` | 创建时间与过期时间（创建时间加完成时限） |
| `in_progress_at`、`finalizing_at`、`completed_at`、`failed_at`、`expired_at`、`cancelling_at`、`cancelled_at` | 各阶段到达的时间 |

```json
{"id":"batch_5a1e9d03c7b24f6e8d2a4b19","endpoint":"/v1/chat/completions","status":"in_progress","input_file_id":"file-3f9c2a7e1b6d4c8a90e5d721","input_filename":"requests.jsonl","completion_window":"24h","request_counts":{"total":1000,"completed":410,"failed":3},"metadata":{},"user_id":3,"created_at":"2026-10-28T09:00:00Z","expires_at":"2026-10-29T09:00:00Z","in_progress_at":"2026-10-28T09:00:02Z"}
```

产品错误码：

| 错误码 | 状态 | 含义 |
|---|---|---|
| `BATCH_NOT_FOUND` | 404 | 任务或文件不存在，或不属于调用者 |
| `BATCH_NOT_CANCELLABLE` | 409 | 任务已结束，或正在 `finalizing` 写结果文件，不再接受取消 |
| `BATCH_FILE_INVALID` | 400 | 输入文件无效；`params` 为 `{line, reason, detail}`，`line` 为 0 表示整个文件，`reason` 是下文的校验错误码 |
| `BATCH_FILE_TOO_LARGE` | 413 | 文件超过上限；`params` 为 `{limit_mb}` |
| `BATCH_MODEL_UNKNOWN` | 400 | 创建时指定的 `model` 没有部署使用，`params` 为 `{model}`。删除中、已删除的部署不算 |
| `BATCH_MODEL_ENDPOINT` | 400 | 创建时指定的 `model` 的部署不支持任务的端点，`params` 为 `{model, endpoint}` |
| `BATCH_FILE_MODELS_UNKNOWN` | 400 | 没有指定 `model` 时，输入文件各行的模型里有的没有部署使用；`params` 为 `{models, more}`，`models` 是前 5 个模型名的列表，`more` 是还有几个（查找在发现几十个未知模型后停止，可能是下限），名字由客户端按界面语言拼接。对应的警告码是 `BATCH_FILE_MODELS_SLEEP_HELD`，`params` 同形 |
| `BATCH_FILE_MODELS_ENDPOINT` | 400 | 没有指定 `model` 时，输入文件各行的模型里有的部署不支持任务的端点；`params` 为 `{models, more, endpoint}` |
| `BATCH_REQUEST_INVALID` | 400 | 请求的某个字段无效；`params` 为 `{field, reason}`，例如不是 multipart、缺少 `file`、`endpoint` 不被支持、传了的 `endpoint` 与文件内的 `url` 不一致 |
| `BATCH_FILE_NOT_REPLICATED` | 503 | 控制面集群上，上传的文件没能及时复制到多数成员，没有记录文件或任务。`POST /v1/files` 回 503 与这个码，可以重发；控制台创建任务（`POST /api/v1/batches`）回 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN`，`params.refused_code` 为这个码：字节可能已送到部分成员，先刷新确认，再重新上传（[ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) 文末修订（2026-12-11）） |
| `BATCH_FILE_MEMBER_UNAVAILABLE` | 503 | 控制面集群上，持有文件内容的成员都不应答，字节仍在它们那里，可以重试；`params` 为 `{file_id, members_tried}`，`members_tried` 是尝试过的成员数 |
| `BATCH_FILE_LOST` | 404 | 控制面集群上，没有成员持有这个文件的内容（集群记录文件内容摘要之前写下、持有它的成员已经没有它）；`params` 为 `{file_id}` |

文件保存在 server 数据目录的 `batch-files/` 下；控制面集群上按内容摘要复制到多数成员，`/v1` 接口在上述情况下用同样的码（`error.code`）与 `params` 回答（[ADR 0120](../adr/0120-member-local-data-in-a-cluster.md) 决策 1）。

### OpenAI 兼容的 Files 与 Batches 接口

这些路由与 `/v1/chat/completions` 等网关接口一起挂在 `/v1` 下，默认用推理 API key（`Authorization: Bearer <key>`）鉴权，server 一个推理令牌都没有时也一样；只有管理员在安全设置里打开 `inference_open_access` 后才接受不带令牌的请求（见[OpenAI 兼容网关的认证](openai-gateway.md#认证)）。鉴权失败返回 401，错误码 `invalid_api_key`。文件和任务属于创建它们的 API key 所属用户：同一用户的任意 key 都能访问，其他用户得到 404。

| Method | Path | 说明 |
|---|---|---|
| POST | `/v1/files` | 上传输入文件，`multipart/form-data`，字段 `file` 和 `purpose`（只能是 `batch`），成功返回 200 和文件对象 |
| GET | `/v1/files` | 文件列表；`purpose` 为 `batch` 或 `batch_output`，`limit` 默认且最大 10000，`after` 为上一页最后一个文件 ID，只支持 `order=desc`（最新优先） |
| GET | `/v1/files/{id}` | 文件对象 |
| GET | `/v1/files/{id}/content` | 文件内容，`application/jsonl` |
| DELETE | `/v1/files/{id}` | 删除文件，返回 `{"id","object":"file","deleted":true}`；仍有未结束的任务在读它时返回 409 `file_in_use` |
| POST | `/v1/batches` | 创建任务，成功返回 200 和任务对象 |
| GET | `/v1/batches` | 任务列表，最新优先；`limit` 默认 20、最大 100，`after` 为上一页最后一个任务 ID |
| GET | `/v1/batches/{id}` | 任务对象 |
| POST | `/v1/batches/{id}/cancel` | 取消任务，返回状态为 `cancelling` 的任务对象；已结束的任务返回 409 `batch_not_cancellable` |

列表响应是 `{"object":"list","data":[...],"first_id","last_id","has_more"}`；`data` 为空时 `first_id`、`last_id` 为 `null`。

文件对象：

```json
{"id":"file-3f9c2a7e1b6d4c8a90e5d721","object":"file","bytes":412,"created_at":1790000000,"filename":"requests.jsonl","purpose":"batch","status":"processed"}
```

`id` 是 `file-` 加 24 位十六进制；`purpose` 为 `batch`（输入）或 `batch_output`（输出文件与错误文件）；`created_at` 是 Unix 秒。

创建任务的请求体：

| 字段 | 要求 |
|---|---|
| `input_file_id` | 必填。`purpose` 为 `batch`、调用者可见的文件，否则 400 `file_not_found`（`param` 为 `input_file_id`） |
| `endpoint` | 必填，`/v1/chat/completions`、`/v1/completions`、`/v1/embeddings` 之一，且等于文件内每一行的 `url`，否则 400 `endpoint_mismatch` |
| `completion_window` | 必填，`"24h"`（OpenAI 的取值）或 `"1h"` 到 `"72h"` 的整小时（gpuworks 扩展，不带前导零），否则 400 `invalid_completion_window`（`param` 为 `completion_window`）。`expires_at` 是 `created_at` 加这段时间 |
| `metadata` | 可选，字符串到字符串的对象，最多 16 个键，键 1–64 个字符，值至多 512 个字符，否则 400 `invalid_metadata` |
| `model` | gpuworks 扩展，可选。对外模型名，每个请求发往它，行里自己的 `body.model` 被替换；省略则各行用自己的模型。必须是某个未在删除的部署（含已停止的）的对外模型名，否则 400 `model_not_found`（`param` 为 `model`）；它的部署不支持任务的端点时 400 `model_endpoint_unsupported`。该部署被人工或定时计划休眠（请求不会唤醒）、节点离线、启动失败或已停止时仍然接受，创建的响应带 `warnings`，请求一直重试到模型恢复服务或任务过期。省略 `model` 时，平台在创建时读一遍输入文件，其中有模型没有部署使用（删除中或已删除的不算），返回 400 `model_not_found`，`param` 为 `input_file_id`，不创建任务，文件保留可重用；错误体如下，模型名最多列 5 个，更多以 `, ...` 结尾：`{"error":{"message":"The input file names models that no deployment serves: A, B. Set a model to send every request to, or deploy these models first","type":"invalid_request_error","param":"input_file_id","code":"model_not_found"}}`；有模型不支持任务的端点时同样 400，`code` 为 `model_endpoint_unsupported`。指定了 `model` 时不检查文件里的模型（未知的 `model` 仍是 400 `model_not_found`，`param` 为 `model`）；创建之后才删除的模型在运行时逐个请求失败，才停止的模型的请求等它重新启动 |

任务对象的时间都是 Unix 秒，还没到达的为 `null`：

```json
{"id":"batch_5a1e9d03c7b24f6e8d2a4b19","object":"batch","endpoint":"/v1/chat/completions","errors":null,"input_file_id":"file-3f9c2a7e1b6d4c8a90e5d721","completion_window":"24h","status":"in_progress","output_file_id":null,"error_file_id":null,"created_at":1790000010,"in_progress_at":1790000012,"expires_at":1790086410,"finalizing_at":null,"completed_at":null,"failed_at":null,"expired_at":null,"cancelling_at":null,"cancelled_at":null,"request_counts":{"total":1000,"completed":410,"failed":3},"metadata":null}
```

- 指定了 `model` 的任务对象多一个 `model` 字段（没指定时不出现）；创建的响应在需要时多一个 `warnings` 数组 `[{"code":"model_sleep_held","message":"…","param":"model"}]`（没有指定 `model`、文件里的模型被保持休眠时，`param` 为 `input_file_id`，消息列出这些模型；节点离线、启动失败或已停止的模型是 `model_waits`，每种状态一条），其他读取不带。这两个字段是 gpuworks 扩展，官方 SDK 会忽略它们。
- `id` 是 `batch_` 加 24 位十六进制；没有 `metadata` 时为 `null`；`errors` 平时为 `null`，`failed` 状态下是 `{"object":"list","data":[{"code","message","param":null,"line":null}]}`。
- `status` 取值：`validating`（排队等执行名额，全 server 同时最多执行 32 个任务）、`in_progress`、`finalizing`、`completed`、`failed`（只因平台故障，例如输入文件消失）、`expired`（超过完成时限，没有结果的请求写入错误文件，错误码 `batch_expired`）、`cancelling`、`cancelled`。
- 取消：不再发送新请求，在途请求最多再等 2 分钟，之后任务以 `cancelled` 结束，已有结果留在输出文件和错误文件里。

**输入文件校验**：上传时边收边校验，第一处错误即拒绝，错误带 `line`，`message` 以 `Line N: ` 开头，被拒绝的上传不留下任何文件。

| 项目 | 限制 |
|---|---|
| 文件大小 | 200 MB，超过返回 413 `file_too_large` |
| 请求数 | 非空行最多 50000，超过返回 400 `too_many_requests` |
| 单行长度 | 16 MiB，超过返回 400 `line_too_long` |
| 空文件 | 400 `empty_file` |

每个非空行必须是 JSON 对象，校验失败的错误码如下：

| 错误码 | 含义 |
|---|---|
| `invalid_json_line` | 该行不是 JSON 对象 |
| `missing_custom_id` | `custom_id` 缺失或不是非空字符串 |
| `duplicate_custom_id` | `custom_id` 在文件内重复 |
| `invalid_method` | `method` 不是 `POST` |
| `invalid_url` | `url` 不是三个受支持的接口之一 |
| `missing_body` | `body` 缺失或不是对象 |
| `missing_model` | `body.model` 缺失或不是非空字符串 |
| `streaming_not_supported` | `body.stream` 为 `true` |

上传请求本身的错误：`invalid_content_type`、`invalid_multipart`、`invalid_purpose`（`purpose` 不是 `batch`）、`missing_required_parameter`（缺 `file` 或 `purpose`），都是 400。

**结果文件**：任务结束后，`output_file_id` 指向成功请求的输出文件，`error_file_id` 指向最终失败请求的错误文件，都是 `purpose` 为 `batch_output` 的 JSON Lines，每个 `custom_id` 一行、按完成顺序排列。输出文件的行是 `{"id":"batch_req_<hex>","custom_id","response":{"status_code":200,"request_id","body":{...}},"error":null}`，错误文件的行是 `{"id","custom_id","response":null|{"status_code","request_id","body"},"error":{"code","message"}}`。输出文件只在至少一个请求成功时存在，错误文件只在至少一个请求失败时存在。两者在任务结束 30 天后删除，之后读取返回 404 `file_not_found`；任务保留计数。输入文件保留到用户删除。

**哪些请求会重试**：应答为 HTTP 200 但某个 choice 的 `finish_reason` 为 `abort`、503、429、408、其他 5xx 或传输错误时，请求以指数退避（2 秒起翻倍，60 秒封顶，遵守 `Retry-After`，带抖动）重试到任务过期，不计入失败；其他 4xx 是最终失败。

**错误格式**：这些路由按 OpenAI 的格式返回错误，文件校验错误另带 `line`：

```json
{"error":{"message":"Line 2: custom_id must be a non-empty string","type":"invalid_request_error","param":null,"code":"missing_custom_id","line":2}}
```

| 状态 | `code` | 场景 |
|---|---|---|
| 400 | `invalid_json`、`invalid_limit`、`invalid_order`、`invalid_endpoint`、`invalid_completion_window`、`invalid_metadata`、`endpoint_mismatch`、`file_not_found`、`invalid_purpose`、`model_not_found`、`model_endpoint_unsupported` | 创建任务或列表参数不合法；输入文件校验的错误码见上 |
| 401 | `invalid_api_key` | 缺少或无效的 API key；`/v1` 默认要求 key，不带 key 的请求只有在管理员打开 `inference_open_access` 后才放行 |
| 403 | `user_disabled` | key 有效，但它所属的账号已停用；管理员重新启用后照常可用 |
| 403 | `tenant_disabled` | key 有效，但它所属的账号的租户已停用；平台管理员重新启用租户后照常可用 |
| 403 | `ACTION_NOT_ALLOWED` | key 所属的账号不能做这条路由的动作（读为 `batches.read`，写为 `batches.submit`）：扩展推的[动作收紧](#路由的动作)没有放行它；另带 `params.action`，例如 `{"error":{"message":"this API key's account may not take action batches.submit","type":"permission_error","param":null,"code":"ACTION_NOT_ALLOWED","params":{"action":"batches.submit"}}}`。没有收紧时不会出现 |
| 404 | `file_not_found`、`batch_not_found`、`not_found` | 对象不存在或不属于调用者；未知路径 |
| 405 | `method_not_allowed` | 方法不被该路径支持 |
| 409 | `file_in_use`、`batch_not_cancellable`、`tenant_disabled` | 删除正被未结束任务读取的文件；取消已结束的任务；key 检查之后租户被停用，创建任务被拒（已创建的任务照常跑完） |
| 413 | `file_too_large` | 上传超过 200 MB |
| 503 | `service_unavailable` | 带了 key，但 server 此刻读不到 key 的记录（如控制面数据库正在换 leader），无法校验；带 `Retry-After: 2`，key 不用换，重发即可 |

**执行方式与限制**：任务的请求走与客户端请求相同的网关路径（按 `body.model` 路由、休眠部署的按需唤醒、用量计数、请求记录归到创建任务的 API key 和用户）。每个任务同时 8 个请求，所有任务合计 64 个在途请求；进度约每 5 秒保存一次，server 重启后未结束的任务从最近的检查点继续，不重发已有结果的请求。

## 路由的动作

每条核心管理路由声明它做的动作（[ADR 0101](../adr/0101-action-authorization.md)）。动作的范围是它作用的数据：`租户`（租户的数据）、`目录`（所有租户共用的平台目录，只用于模型、镜像与模板的读）或`平台`（平台数据或整台安装）；级别是调用方要不要管理员：管理员级的动作对成员回 `403 ADMINISTRATOR_REQUIRED`，即表里「鉴权」列的 `JWT(admin)`。同一个动作的所有路由级别相同。

调用方能做哪些动作由角色上限决定：默认租户里的管理员能做全部动作，默认租户的成员能做全部成员级的动作（含平台范围的）；非默认租户的管理员只能做租户与目录范围的动作，成员只能做其中成员级的。缺的只是级别时回 `403 ADMINISTRATOR_REQUIRED`；动作的范围不在调用方的租户之内时回 `403 ACTION_NOT_ALLOWED`，`params.action` 是动作名。只有默认租户、也没有动作收紧时只会出现前一种。

编译进 server 的扩展可以推动作收紧（推送表 `actions.restrictions`），按租户与账号在角色上限之内再收紧：一个账号的有效动作是上限 ∩ 它所在租户的行 ∩ 它自己的行，没有行就是上限，多个扩展对同一行取交集。被收紧的动作回 `403 ACTION_NOT_ALLOWED`（扩展路由另带 `params.extension`）；缺级别仍先回 `ADMINISTRATOR_REQUIRED`。平台管理员与本地管理员不受收紧约束。收紧对会话、平台令牌、助手与 MCP 的读、`/v1` 批处理路由的 API key 一样生效；控制台清单的 `actions` 是调用方此刻能做的核心动作。

不带动作的路由是一份封闭清单：不经管理认证的路由（登录与登录选项、`readyz`、`GET /api/v1/branding`、按接入令牌访问的 kube 与 slurm 路由、agent 连接、安装脚本、`/v1/*` 的推理接口与控制台文件）、账号自己的路由（`auth/me`、`auth/activity`、`auth/password`、`auth/display-name`、`auth/mfa` 及其绑定与解绑、`notices` 的读与标记已读、`console/manifest`、`healthz`、`events`）与静态字典（`engines`、`accelerator-vendors`）。方法为 `*` 的路由对每个方法挂载。`/v1` 批处理路由按 API key 所属的账号执行同样的动作。另有几个动作不对应路由，由处理器在请求的一部分上检查：`batches.read_all`（看所有人的批处理）、`apikeys.manage_all`（看与管理所有人的 key），建 key 时绑优先级与基准测试选优先级要 `priority_classes.assign`，本地导入镜像要 `images.manage`。

<!-- route-actions:begin (make api-docs) -->

| Method | Path | 动作 | 范围 | 级别 |
|---|---|---|---|---|
| DELETE | `/api/v1/access-address` | `server.configure` | 平台 | 管理员 |
| GET | `/api/v1/access-address` | `server.configure` | 平台 | 管理员 |
| PUT | `/api/v1/access-address` | `server.configure` | 平台 | 管理员 |
| POST | `/api/v1/access-address/check` | `server.configure` | 平台 | 管理员 |
| POST | `/api/v1/access-address/retry` | `server.configure` | 平台 | 管理员 |
| GET | `/api/v1/agent-upgrades` | `agent_upgrades.read` | 平台 | 成员 |
| POST | `/api/v1/agent-upgrades` | `agent_upgrades.manage` | 平台 | 管理员 |
| POST | `/api/v1/agent-upgrades/preview` | `agent_upgrades.manage` | 平台 | 管理员 |
| GET | `/api/v1/agent-upgrades/summary` | `agent_upgrades.read` | 平台 | 成员 |
| GET | `/api/v1/agent-upgrades/{id}` | `agent_upgrades.read` | 平台 | 成员 |
| POST | `/api/v1/agent-upgrades/{id}/continue-preview` | `agent_upgrades.manage` | 平台 | 管理员 |
| GET | `/api/v1/agent-upgrades/{id}/items` | `agent_upgrades.read` | 平台 | 成员 |
| POST | `/api/v1/agent-upgrades/{id}/items/{uuid}/release` | `agent_upgrades.manage` | 平台 | 管理员 |
| POST | `/api/v1/agent-upgrades/{id}/stop` | `agent_upgrades.manage` | 平台 | 管理员 |
| GET | `/api/v1/agent/rejects` | `nodes.read` | 平台 | 成员 |
| GET | `/api/v1/agent/upgrade-errors` | `agent_upgrades.read` | 平台 | 成员 |
| POST | `/api/v1/ai/ask` | `ai.ask` | 租户 | 成员 |
| GET | `/api/v1/ai/available` | `ai.ask` | 租户 | 成员 |
| GET | `/api/v1/ai/configs` | `ai.configure` | 平台 | 成员 |
| POST | `/api/v1/ai/configs` | `ai.configure` | 平台 | 成员 |
| POST | `/api/v1/ai/configs/test` | `ai.configure` | 平台 | 成员 |
| DELETE | `/api/v1/ai/configs/{id}` | `ai.configure` | 平台 | 成员 |
| PATCH | `/api/v1/ai/configs/{id}` | `ai.configure` | 平台 | 成员 |
| GET | `/api/v1/ai/instances/{uuid}/findings` | `ai.ask` | 租户 | 成员 |
| GET | `/api/v1/ai/models/{id}/fit` | `ai.ask` | 租户 | 成员 |
| GET | `/api/v1/ai/presets` | `ai.configure` | 平台 | 成员 |
| GET | `/api/v1/analytics/gpu-time` | `usage.read` | 租户 | 成员 |
| GET | `/api/v1/analytics/gpus` | `fleet.read` | 平台 | 成员 |
| GET | `/api/v1/analytics/key-usage` | `usage.read_keys` | 租户 | 成员 |
| GET | `/api/v1/analytics/quality` | `usage.read` | 租户 | 成员 |
| GET | `/api/v1/analytics/usage` | `usage.read` | 租户 | 成员 |
| GET | `/api/v1/apikeys` | `apikeys.read` | 租户 | 成员 |
| POST | `/api/v1/apikeys` | `apikeys.manage` | 租户 | 成员 |
| DELETE | `/api/v1/apikeys/{prefix}` | `apikeys.manage` | 租户 | 成员 |
| PUT | `/api/v1/apikeys/{prefix}/priority` | `priority_classes.assign` | 平台 | 管理员 |
| PUT | `/api/v1/apikeys/{prefix}/scope` | `apikeys.manage` | 租户 | 成员 |
| GET | `/api/v1/batches` | `batches.read` | 租户 | 成员 |
| POST | `/api/v1/batches` | `batches.create` | 租户 | 管理员 |
| GET | `/api/v1/batches/dictionary` | `batches.read` | 租户 | 成员 |
| GET | `/api/v1/batches/{id}` | `batches.read` | 租户 | 成员 |
| POST | `/api/v1/batches/{id}/cancel` | `batches.cancel` | 租户 | 管理员 |
| GET | `/api/v1/batches/{id}/files/{kind}` | `batches.read` | 租户 | 成员 |
| GET | `/api/v1/benchmarks` | `benchmarks.read` | 租户 | 成员 |
| POST | `/api/v1/benchmarks` | `benchmarks.run` | 租户 | 成员 |
| POST | `/api/v1/benchmarks/datasets/import` | `benchmarks.run` | 租户 | 成员 |
| GET | `/api/v1/benchmarks/meta` | `benchmarks.read` | 租户 | 成员 |
| POST | `/api/v1/benchmarks/models` | `benchmarks.run` | 租户 | 成员 |
| POST | `/api/v1/benchmarks/probe` | `benchmarks.run` | 租户 | 成员 |
| POST | `/api/v1/benchmarks/tokenizers/import` | `benchmarks.run` | 租户 | 成员 |
| DELETE | `/api/v1/benchmarks/{id}` | `benchmarks.delete` | 租户 | 成员 |
| GET | `/api/v1/benchmarks/{id}` | `benchmarks.read` | 租户 | 成员 |
| POST | `/api/v1/benchmarks/{id}/cancel` | `benchmarks.run` | 租户 | 成员 |
| GET | `/api/v1/benchmarks/{id}/curve` | `benchmarks.read` | 租户 | 成员 |
| GET | `/api/v1/benchmarks/{id}/points/{seq}/detail` | `benchmarks.read` | 租户 | 成员 |
| GET | `/api/v1/benchmarks/{id}/points/{seq}/timeline` | `benchmarks.read` | 租户 | 成员 |
| GET | `/api/v1/benchmarks/{id}/report` | `benchmarks.read` | 租户 | 成员 |
| PATCH | `/api/v1/branding` | `settings.manage` | 平台 | 管理员 |
| GET | `/api/v1/community/copies` | `templates.read` | 目录 | 成员 |
| DELETE | `/api/v1/community/copies/{id}` | `templates.manage` | 平台 | 管理员 |
| POST | `/api/v1/community/copies/{id}/clone` | `templates.manage` | 平台 | 管理员 |
| POST | `/api/v1/community/imports` | `templates.manage` | 平台 | 管理员 |
| POST | `/api/v1/community/imports/preview` | `templates.manage` | 平台 | 管理员 |
| POST | `/api/v1/community/imports/resolve-link` | `templates.read` | 目录 | 成员 |
| GET | `/api/v1/community/plans` | `templates.read` | 目录 | 成员 |
| GET | `/api/v1/community/plans/{plan_id}` | `templates.read` | 目录 | 成员 |
| DELETE | `/api/v1/community/stages/{id}` | `templates.manage` | 平台 | 管理员 |
| GET | `/api/v1/dashboard/attention` | `fleet.read` | 平台 | 成员 |
| GET | `/api/v1/dashboard/summary` | `fleet.read` | 平台 | 成员 |
| GET | `/api/v1/data-retention` | `settings.read` | 平台 | 成员 |
| PUT | `/api/v1/data-retention` | `settings.manage` | 平台 | 管理员 |
| GET | `/api/v1/data-retention/status` | `settings.read` | 平台 | 成员 |
| GET | `/api/v1/deployments` | `deployments.read` | 租户 | 成员 |
| POST | `/api/v1/deployments` | `deployments.create` | 租户 | 成员 |
| POST | `/api/v1/deployments/preflight` | `deployments.create` | 租户 | 成员 |
| DELETE | `/api/v1/deployments/{id}` | `deployments.delete` | 租户 | 成员 |
| GET | `/api/v1/deployments/{id}` | `deployments.read` | 租户 | 成员 |
| PUT | `/api/v1/deployments/{id}` | `deployments.update` | 租户 | 成员 |
| GET | `/api/v1/deployments/{id}/candidates` | `deployments.read` | 租户 | 成员 |
| POST | `/api/v1/deployments/{id}/catalog-template` | `deployments.read` | 租户 | 成员 |
| POST | `/api/v1/deployments/{id}/clone` | `deployments.create` | 租户 | 成员 |
| PUT | `/api/v1/deployments/{id}/dgpu` | `deployments.update` | 租户 | 成员 |
| GET | `/api/v1/deployments/{id}/draft` | `deployments.update` | 租户 | 成员 |
| GET | `/api/v1/deployments/{id}/events` | `deployments.read` | 租户 | 成员 |
| GET | `/api/v1/deployments/{id}/example` | `deployments.read` | 租户 | 成员 |
| PUT | `/api/v1/deployments/{id}/health-check` | `deployments.update` | 租户 | 成员 |
| POST | `/api/v1/deployments/{id}/image-sources/refresh` | `deployments.update` | 租户 | 成员 |
| PUT | `/api/v1/deployments/{id}/node-replacement` | `deployments.update` | 租户 | 成员 |
| PUT | `/api/v1/deployments/{id}/pd` | `deployments.update` | 租户 | 成员 |
| PUT | `/api/v1/deployments/{id}/placement-mode` | `deployments.update` | 租户 | 成员 |
| PUT | `/api/v1/deployments/{id}/replicas` | `deployments.operate` | 租户 | 成员 |
| PUT | `/api/v1/deployments/{id}/requirements` | `deployments.update` | 租户 | 成员 |
| POST | `/api/v1/deployments/{id}/restart` | `deployments.operate` | 租户 | 成员 |
| PUT | `/api/v1/deployments/{id}/routing` | `deployments.update` | 租户 | 成员 |
| GET | `/api/v1/deployments/{id}/schedule` | `deployments.read` | 租户 | 成员 |
| POST | `/api/v1/deployments/{id}/schedule` | `deployments.update` | 租户 | 成员 |
| DELETE | `/api/v1/deployments/{id}/schedule/{sid}` | `deployments.update` | 租户 | 成员 |
| PUT | `/api/v1/deployments/{id}/schedule/{sid}` | `deployments.update` | 租户 | 成员 |
| POST | `/api/v1/deployments/{id}/sleep` | `deployments.operate` | 租户 | 成员 |
| POST | `/api/v1/deployments/{id}/start` | `deployments.operate` | 租户 | 成员 |
| POST | `/api/v1/deployments/{id}/stop` | `deployments.operate` | 租户 | 成员 |
| PUT | `/api/v1/deployments/{id}/tokenize` | `deployments.update` | 租户 | 成员 |
| POST | `/api/v1/deployments/{id}/units/retry` | `deployments.operate` | 租户 | 成员 |
| POST | `/api/v1/deployments/{id}/units/suggest` | `deployments.read` | 租户 | 成员 |
| POST | `/api/v1/deployments/{id}/wake` | `deployments.operate` | 租户 | 成员 |
| POST | `/api/v1/deployments/{id}/wake-on-request` | `deployments.operate` | 租户 | 成员 |
| DELETE | `/api/v1/deployments/{id}/wake-waiting` | `deployments.operate` | 租户 | 成员 |
| PUT | `/api/v1/deployments/{id}/yield-policy` | `deployments.update` | 租户 | 成员 |
| GET | `/api/v1/dgpus` | `fleet.read` | 平台 | 成员 |
| GET | `/api/v1/diagnostics/bundles` | `diagnostics.manage` | 平台 | 管理员 |
| POST | `/api/v1/diagnostics/bundles` | `diagnostics.manage` | 平台 | 管理员 |
| GET | `/api/v1/diagnostics/bundles/{id}` | `diagnostics.manage` | 平台 | 管理员 |
| GET | `/api/v1/diagnostics/bundles/{id}/download` | `diagnostics.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/diagnostics/debug-session` | `diagnostics.manage` | 平台 | 管理员 |
| GET | `/api/v1/diagnostics/debug-session` | `diagnostics.manage` | 平台 | 管理员 |
| POST | `/api/v1/diagnostics/debug-session` | `diagnostics.manage` | 平台 | 管理员 |
| POST | `/api/v1/evaluate` | `deployments.create` | 租户 | 成员 |
| GET | `/api/v1/experience` | `server.configure` | 平台 | 管理员 |
| PUT | `/api/v1/experience/enabled` | `server.configure` | 平台 | 管理员 |
| POST | `/api/v1/experience/password` | `server.configure` | 平台 | 管理员 |
| POST | `/api/v1/experience/reset` | `server.configure` | 平台 | 管理员 |
| GET | `/api/v1/gpus` | `fleet.read` | 平台 | 成员 |
| DELETE | `/api/v1/image-series/{id}` | `images.manage` | 平台 | 管理员 |
| GET | `/api/v1/images` | `images.read` | 目录 | 成员 |
| GET | `/api/v1/images/community/browse` | `images.read` | 目录 | 成员 |
| GET | `/api/v1/images/community/repos` | `images.read` | 目录 | 成员 |
| GET | `/api/v1/images/engines` | `images.read` | 目录 | 成员 |
| POST | `/api/v1/images/import` | `images.manage` | 平台 | 管理员 |
| POST | `/api/v1/images/nodes/{uuid}/preview-archive-path` | `images.manage` | 平台 | 管理员 |
| GET | `/api/v1/images/nodes/{uuid}/runtime-images` | `images.manage` | 平台 | 管理员 |
| POST | `/api/v1/images/nodes/{uuid}/runtime-images/inspect` | `images.manage` | 平台 | 管理员 |
| POST | `/api/v1/images/preview-archive-url` | `images.manage` | 平台 | 管理员 |
| POST | `/api/v1/images/sync` | `images.manage` | 平台 | 管理员 |
| GET | `/api/v1/images/versions` | `images.read` | 目录 | 成员 |
| PATCH | `/api/v1/images/versions/{id}` | `images.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/images/{id}` | `images.manage` | 平台 | 管理员 |
| GET | `/api/v1/images/{id}` | `images.read` | 目录 | 成员 |
| PATCH | `/api/v1/images/{id}` | `images.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/images/{id}/nodes/{uuid}` | `images.manage` | 平台 | 管理员 |
| POST | `/api/v1/images/{id}/nodes/{uuid}/cancel` | `images.distribute` | 平台 | 成员 |
| POST | `/api/v1/images/{id}/nodes/{uuid}/inspect` | `images.manage` | 平台 | 管理员 |
| POST | `/api/v1/images/{id}/nodes/{uuid}/sync` | `images.distribute` | 平台 | 成员 |
| POST | `/api/v1/images/{id}/nodes/{uuid}/sync/probe` | `images.distribute` | 平台 | 成员 |
| POST | `/api/v1/images/{id}/nodes/{uuid}/sync/retry` | `images.distribute` | 平台 | 成员 |
| DELETE | `/api/v1/inference-templates` | `templates.manage` | 平台 | 管理员 |
| GET | `/api/v1/inference-templates` | `templates.read` | 目录 | 成员 |
| GET | `/api/v1/inference-templates/channels` | `templates.read` | 目录 | 成员 |
| GET | `/api/v1/inference-templates/channels/{channel}` | `templates.read` | 目录 | 成员 |
| POST | `/api/v1/inference-templates/channels/{channel}` | `templates.manage` | 平台 | 管理员 |
| GET | `/api/v1/inference-templates/channels/{channel}/spec` | `templates.read` | 目录 | 成员 |
| GET | `/api/v1/inference-templates/chips` | `templates.read` | 目录 | 成员 |
| GET | `/api/v1/inference-templates/chips/resolve` | `templates.read` | 目录 | 成员 |
| POST | `/api/v1/inference-templates/clone` | `templates.manage` | 平台 | 管理员 |
| POST | `/api/v1/inference-templates/evaluate` | `templates.manage` | 平台 | 管理员 |
| GET | `/api/v1/inference-templates/export` | `templates.manage` | 平台 | 管理员 |
| GET | `/api/v1/inference-templates/export/{digest}` | `templates.manage` | 平台 | 管理员 |
| POST | `/api/v1/inference-templates/import` | `templates.manage` | 平台 | 管理员 |
| GET | `/api/v1/inference-templates/index` | `templates.read` | 目录 | 成员 |
| GET | `/api/v1/inference-templates/model/*` | `templates.read` | 目录 | 成员 |
| GET | `/api/v1/inference-templates/my-chips` | `templates.read` | 目录 | 成员 |
| POST | `/api/v1/inference-templates/official` | `templates.manage` | 平台 | 管理员 |
| GET | `/api/v1/inference-templates/organizations` | `templates.read` | 目录 | 成员 |
| GET | `/api/v1/inference-templates/schema` | `templates.read` | 目录 | 成员 |
| DELETE | `/api/v1/inference-templates/spec` | `templates.manage` | 平台 | 管理员 |
| GET | `/api/v1/inference-templates/summary` | `templates.read` | 目录 | 成员 |
| POST | `/api/v1/inference-templates/sync` | `templates.manage` | 平台 | 管理员 |
| GET | `/api/v1/inference-templates/weight-models` | `templates.read` | 目录 | 成员 |
| GET | `/api/v1/inference-templates/weight-source-probe` | `templates.read` | 目录 | 成员 |
| GET | `/api/v1/inference-templates/yaml` | `templates.read` | 目录 | 成员 |
| GET | `/api/v1/instances` | `instances.read` | 租户 | 成员 |
| GET | `/api/v1/instances/{uuid}` | `instances.read` | 租户 | 成员 |
| GET | `/api/v1/instances/{uuid}/events` | `instances.read` | 租户 | 成员 |
| GET | `/api/v1/instances/{uuid}/launch-facts` | `instances.read` | 租户 | 成员 |
| GET | `/api/v1/instances/{uuid}/logs` | `logs.read` | 租户 | 成员 |
| POST | `/api/v1/instances/{uuid}/restart` | `instances.operate` | 租户 | 成员 |
| POST | `/api/v1/instances/{uuid}/sleep` | `instances.operate` | 租户 | 成员 |
| POST | `/api/v1/instances/{uuid}/wake` | `instances.operate` | 租户 | 成员 |
| GET | `/api/v1/kube/clusters` | `clusters.read` | 平台 | 成员 |
| POST | `/api/v1/kube/clusters` | `clusters.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/kube/clusters/{uuid}` | `clusters.manage` | 平台 | 管理员 |
| PUT | `/api/v1/kube/clusters/{uuid}` | `clusters.manage` | 平台 | 管理员 |
| POST | `/api/v1/kube/clusters/{uuid}/apply` | `clusters.manage` | 平台 | 管理员 |
| GET | `/api/v1/kube/clusters/{uuid}/manifest` | `clusters.manage` | 平台 | 管理员 |
| PUT | `/api/v1/kube/clusters/{uuid}/pools` | `clusters.manage` | 平台 | 管理员 |
| POST | `/api/v1/kube/clusters/{uuid}/remove` | `clusters.manage` | 平台 | 管理员 |
| POST | `/api/v1/kube/clusters/{uuid}/revoke` | `clusters.manage` | 平台 | 管理员 |
| GET | `/api/v1/kube/clusters/{uuid}/rollout` | `clusters.manage` | 平台 | 管理员 |
| GET | `/api/v1/kube/defaults` | `clusters.read` | 平台 | 成员 |
| POST | `/api/v1/kube/precheck` | `clusters.manage` | 平台 | 管理员 |
| GET | `/api/v1/limits` | `limits.read` | 租户 | 成员 |
| GET | `/api/v1/logs/context` | `logs.read` | 租户 | 成员 |
| GET | `/api/v1/logs/histogram` | `logs.read` | 租户 | 成员 |
| GET | `/api/v1/logs/search` | `logs.read` | 租户 | 成员 |
| POST | `/api/v1/mcp` | `mcp.call` | 租户 | 成员 |
| PUT | `/api/v1/mcp/settings` | `mcp.configure` | 平台 | 管理员 |
| GET | `/api/v1/mcp/status` | `mcp.call` | 租户 | 成员 |
| GET | `/api/v1/metrics/plugins` | `plugins.read` | 平台 | 管理员 |
| GET | `/api/v1/metrics/query` | `fleet.read` | 平台 | 成员 |
| GET | `/api/v1/models` | `models.read` | 目录 | 成员 |
| POST | `/api/v1/models` | `models.create` | 平台 | 成员 |
| POST | `/api/v1/models/batch-delete` | `models.delete` | 平台 | 管理员 |
| GET | `/api/v1/models/catalog` | `models.read` | 目录 | 成员 |
| POST | `/api/v1/models/local` | `models.create` | 平台 | 成员 |
| POST | `/api/v1/models/local/preview` | `models.create` | 平台 | 成员 |
| GET | `/api/v1/models/presence` | `models.read` | 目录 | 成员 |
| POST | `/api/v1/models/preview-url` | `models.create` | 平台 | 成员 |
| POST | `/api/v1/models/quick-register` | `models.create` | 平台 | 成员 |
| POST | `/api/v1/models/register-url` | `models.create` | 平台 | 成员 |
| DELETE | `/api/v1/models/{id}` | `models.delete` | 平台 | 管理员 |
| GET | `/api/v1/models/{id}` | `models.read` | 目录 | 成员 |
| PATCH | `/api/v1/models/{id}` | `models.update` | 平台 | 成员 |
| POST | `/api/v1/models/{id}/copy` | `models.distribute` | 平台 | 成员 |
| POST | `/api/v1/models/{id}/download` | `models.distribute` | 平台 | 成员 |
| POST | `/api/v1/models/{id}/download/cancel` | `models.distribute` | 平台 | 成员 |
| PATCH | `/api/v1/models/{id}/inference-config` | `models.update` | 平台 | 成员 |
| GET | `/api/v1/models/{id}/logo` | `models.read` | 目录 | 成员 |
| POST | `/api/v1/models/{id}/metadata/refresh` | `models.update` | 平台 | 成员 |
| DELETE | `/api/v1/models/{id}/nodes/{uuid}` | `models.delete` | 平台 | 管理员 |
| POST | `/api/v1/models/{id}/nodes/{uuid}/cache/retry` | `models.distribute` | 平台 | 成员 |
| POST | `/api/v1/models/{id}/nodes/{uuid}/sync` | `models.distribute` | 平台 | 成员 |
| POST | `/api/v1/models/{id}/nodes/{uuid}/sync/cancel` | `models.distribute` | 平台 | 成员 |
| POST | `/api/v1/models/{id}/nodes/{uuid}/sync/probe` | `models.distribute` | 平台 | 成员 |
| POST | `/api/v1/models/{id}/register-path` | `models.distribute` | 平台 | 成员 |
| DELETE | `/api/v1/models/{id}/storages/{storage_id}` | `models.delete` | 平台 | 管理员 |
| GET | `/api/v1/monitor/deployments/{id}` | `monitor.read` | 租户 | 成员 |
| GET | `/api/v1/monitor/deployments/{id}/latency` | `monitor.read` | 租户 | 成员 |
| GET | `/api/v1/monitor/deployments/{id}/requests` | `monitor.read` | 租户 | 成员 |
| GET | `/api/v1/monitor/deployments/{id}/signals` | `monitor.read` | 租户 | 成员 |
| GET | `/api/v1/monitor/distributions` | `monitor.read` | 租户 | 成员 |
| GET | `/api/v1/monitor/metrics` | `monitor.read` | 租户 | 成员 |
| GET | `/api/v1/monitor/overview` | `fleet.read` | 平台 | 成员 |
| GET | `/api/v1/monitor/requests/lookup` | `monitor.read` | 租户 | 成员 |
| GET | `/api/v1/monitor/series` | `monitor.read` | 租户 | 成员 |
| GET | `/api/v1/networks` | `networks.read` | 平台 | 成员 |
| POST | `/api/v1/networks` | `networks.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/networks/{id}` | `networks.manage` | 平台 | 管理员 |
| GET | `/api/v1/networks/{id}` | `networks.read` | 平台 | 成员 |
| PUT | `/api/v1/networks/{id}` | `networks.manage` | 平台 | 管理员 |
| POST | `/api/v1/networks/{id}/attachments` | `networks.manage` | 平台 | 管理员 |
| POST | `/api/v1/networks/{id}/attachments/batch` | `networks.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/networks/{id}/attachments/{attachmentID}` | `networks.manage` | 平台 | 管理员 |
| PUT | `/api/v1/networks/{id}/attachments/{attachmentID}` | `networks.manage` | 平台 | 管理员 |
| PUT | `/api/v1/networks/{id}/attachments/{attachmentID}/label` | `networks.manage` | 平台 | 管理员 |
| POST | `/api/v1/networks/{id}/hcas` | `networks.manage` | 平台 | 管理员 |
| GET | `/api/v1/networks/{id}/search` | `networks.read` | 平台 | 成员 |
| POST | `/api/v1/networks/{id}/tests` | `networks.test` | 平台 | 管理员 |
| POST | `/api/v1/networks/{id}/tests/estimate` | `networks.test` | 平台 | 管理员 |
| GET | `/api/v1/nodes` | `nodes.read` | 平台 | 成员 |
| POST | `/api/v1/nodes` | `nodes.enroll` | 平台 | 管理员 |
| GET | `/api/v1/nodes/facets` | `nodes.read` | 平台 | 成员 |
| POST | `/api/v1/nodes/install` | `nodes.enroll` | 平台 | 管理员 |
| PATCH | `/api/v1/nodes/management-roles` | `networks.manage` | 平台 | 管理员 |
| POST | `/api/v1/nodes/precheck` | `nodes.enroll` | 平台 | 管理员 |
| DELETE | `/api/v1/nodes/{uuid}` | `nodes.delete` | 平台 | 成员 |
| GET | `/api/v1/nodes/{uuid}` | `nodes.read` | 平台 | 成员 |
| PATCH | `/api/v1/nodes/{uuid}/accelerator` | `nodes.update` | 平台 | 成员 |
| POST | `/api/v1/nodes/{uuid}/connection-diagnostics` | `nodes.access` | 平台 | 管理员 |
| POST | `/api/v1/nodes/{uuid}/doctor` | `nodes.operate` | 平台 | 成员 |
| POST | `/api/v1/nodes/{uuid}/evict` | `nodes.operate` | 平台 | 成员 |
| GET | `/api/v1/nodes/{uuid}/fs` | `nodes.read` | 平台 | 成员 |
| POST | `/api/v1/nodes/{uuid}/gpus/recheck` | `nodes.operate` | 平台 | 成员 |
| PUT | `/api/v1/nodes/{uuid}/gpus/scheduling` | `nodes.operate` | 平台 | 成员 |
| GET | `/api/v1/nodes/{uuid}/health-checks` | `nodes.read` | 平台 | 成员 |
| GET | `/api/v1/nodes/{uuid}/health-checks/detail` | `nodes.read` | 平台 | 成员 |
| GET | `/api/v1/nodes/{uuid}/health-records` | `nodes.read` | 平台 | 成员 |
| PUT | `/api/v1/nodes/{uuid}/labels` | `nodes.update` | 平台 | 成员 |
| PUT | `/api/v1/nodes/{uuid}/management-roles` | `networks.manage` | 平台 | 管理员 |
| PATCH | `/api/v1/nodes/{uuid}/name` | `nodes.update` | 平台 | 成员 |
| GET | `/api/v1/nodes/{uuid}/network` | `nodes.read` | 平台 | 成员 |
| PUT | `/api/v1/nodes/{uuid}/network` | `networks.manage` | 平台 | 管理员 |
| GET | `/api/v1/nodes/{uuid}/networks` | `networks.read` | 平台 | 成员 |
| GET | `/api/v1/nodes/{uuid}/pull-proxy` | `pull.read` | 平台 | 成员 |
| POST | `/api/v1/nodes/{uuid}/recovery/probe` | `nodes.access` | 平台 | 管理员 |
| GET | `/api/v1/nodes/{uuid}/replicas` | `nodes.read` | 平台 | 成员 |
| PATCH | `/api/v1/nodes/{uuid}/runtime` | `nodes.update` | 平台 | 成员 |
| POST | `/api/v1/nodes/{uuid}/runtime/restart` | `pull.manage` | 平台 | 管理员 |
| PUT | `/api/v1/nodes/{uuid}/scheduling` | `nodes.operate` | 平台 | 成员 |
| PUT | `/api/v1/nodes/{uuid}/server-dial-address` | `nodes.access` | 平台 | 管理员 |
| PUT | `/api/v1/nodes/{uuid}/server-url` | `nodes.access` | 平台 | 管理员 |
| DELETE | `/api/v1/nodes/{uuid}/ssh` | `nodes.access` | 平台 | 管理员 |
| GET | `/api/v1/nodes/{uuid}/ssh` | `nodes.read` | 平台 | 成员 |
| PUT | `/api/v1/nodes/{uuid}/ssh` | `nodes.access` | 平台 | 管理员 |
| GET | `/api/v1/nodes/{uuid}/terminal` | `nodes.terminal` | 平台 | 管理员 |
| GET | `/api/v1/nodes/{uuid}/terminal/settings` | `nodes.terminal` | 平台 | 管理员 |
| POST | `/api/v1/nodes/{uuid}/token/regenerate` | `nodes.access` | 平台 | 管理员 |
| POST | `/api/v1/nodes/{uuid}/upgrade` | `nodes.operate` | 平台 | 成员 |
| GET | `/api/v1/peer-transfers` | `fleet.read` | 平台 | 成员 |
| GET | `/api/v1/platform-tokens` | `platform_tokens.manage` | 租户 | 成员 |
| POST | `/api/v1/platform-tokens` | `platform_tokens.manage` | 租户 | 成员 |
| DELETE | `/api/v1/platform-tokens/{id}` | `platform_tokens.manage` | 租户 | 成员 |
| GET | `/api/v1/playground/models` | `playground.use` | 租户 | 成员 |
| GET | `/api/v1/playground/openapi.json` | `playground.use` | 租户 | 成员 |
| * | `/api/v1/playground/v1/*` | `playground.use` | 租户 | 成员 |
| GET | `/api/v1/plugins` | `plugins.read` | 平台 | 管理员 |
| GET | `/api/v1/plugins/catalog` | `plugins.read` | 平台 | 管理员 |
| POST | `/api/v1/plugins/install` | `plugins.manage` | 平台 | 管理员 |
| GET | `/api/v1/plugins/overrides` | `plugins.read` | 平台 | 管理员 |
| POST | `/api/v1/plugins/overrides` | `plugins.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/plugins/overrides/{oid}` | `plugins.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/plugins/{id}` | `plugins.manage` | 平台 | 管理员 |
| POST | `/api/v1/plugins/{id}/disable` | `plugins.manage` | 平台 | 管理员 |
| POST | `/api/v1/plugins/{id}/enable` | `plugins.manage` | 平台 | 管理员 |
| GET | `/api/v1/plugins/{id}/impact` | `plugins.read` | 平台 | 管理员 |
| GET | `/api/v1/plugins/{id}/logs` | `plugins.read` | 平台 | 管理员 |
| POST | `/api/v1/plugins/{id}/restart` | `plugins.manage` | 平台 | 管理员 |
| POST | `/api/v1/plugins/{id}/rollback` | `plugins.manage` | 平台 | 管理员 |
| GET | `/api/v1/plugins/{id}/state` | `plugins.read` | 平台 | 管理员 |
| POST | `/api/v1/plugins/{id}/upgrade` | `plugins.manage` | 平台 | 管理员 |
| GET | `/api/v1/priority-classes` | `priority_classes.read` | 平台 | 成员 |
| POST | `/api/v1/priority-classes` | `priority_classes.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/priority-classes/{name}` | `priority_classes.manage` | 平台 | 管理员 |
| PUT | `/api/v1/priority-classes/{name}` | `priority_classes.manage` | 平台 | 管理员 |
| PUT | `/api/v1/priority-classes/{name}/default` | `priority_classes.manage` | 平台 | 管理员 |
| GET | `/api/v1/providers` | `providers.read` | 平台 | 成员 |
| POST | `/api/v1/providers` | `providers.manage` | 平台 | 成员 |
| GET | `/api/v1/providers/kinds` | `providers.read` | 平台 | 成员 |
| POST | `/api/v1/providers/test` | `providers.manage` | 平台 | 成员 |
| DELETE | `/api/v1/providers/{id}` | `providers.manage` | 平台 | 成员 |
| GET | `/api/v1/providers/{id}` | `providers.read` | 平台 | 成员 |
| PUT | `/api/v1/providers/{id}` | `providers.manage` | 平台 | 成员 |
| GET | `/api/v1/providers/{id}/clusters` | `providers.read` | 平台 | 成员 |
| GET | `/api/v1/providers/{id}/hpc-clusters` | `providers.read` | 平台 | 成员 |
| POST | `/api/v1/providers/{id}/install` | `providers.instances` | 平台 | 成员 |
| GET | `/api/v1/providers/{id}/instances` | `providers.read` | 平台 | 成员 |
| POST | `/api/v1/providers/{id}/instances` | `providers.instances` | 平台 | 成员 |
| DELETE | `/api/v1/providers/{id}/instances/{externalID}` | `providers.instances` | 平台 | 成员 |
| POST | `/api/v1/providers/{id}/instances/{externalID}/power` | `providers.instances` | 平台 | 成员 |
| POST | `/api/v1/providers/{id}/instances/{externalID}/resize` | `providers.instances` | 平台 | 成员 |
| POST | `/api/v1/providers/{id}/sync` | `providers.manage` | 平台 | 成员 |
| POST | `/api/v1/providers/{id}/test` | `providers.manage` | 平台 | 成员 |
| GET | `/api/v1/pull/credentials` | `pull_credentials.manage` | 平台 | 管理员 |
| POST | `/api/v1/pull/credentials` | `pull_credentials.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/pull/credentials/{id}` | `pull_credentials.manage` | 平台 | 管理员 |
| PUT | `/api/v1/pull/credentials/{id}` | `pull_credentials.manage` | 平台 | 管理员 |
| POST | `/api/v1/pull/credentials/{id}/test` | `pull_credentials.manage` | 平台 | 管理员 |
| GET | `/api/v1/pull/metadata-sources` | `pull.read` | 平台 | 成员 |
| GET | `/api/v1/pull/proxies` | `pull.read` | 平台 | 成员 |
| POST | `/api/v1/pull/proxies` | `pull.manage` | 平台 | 管理员 |
| PUT | `/api/v1/pull/proxies/order` | `pull.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/pull/proxies/{id}` | `pull.manage` | 平台 | 管理员 |
| PUT | `/api/v1/pull/proxies/{id}` | `pull.manage` | 平台 | 管理员 |
| GET | `/api/v1/pull/registry-credentials` | `pull_credentials.manage` | 平台 | 管理员 |
| POST | `/api/v1/pull/registry-credentials` | `pull_credentials.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/pull/registry-credentials/{id}` | `pull_credentials.manage` | 平台 | 管理员 |
| PUT | `/api/v1/pull/registry-credentials/{id}` | `pull_credentials.manage` | 平台 | 管理员 |
| POST | `/api/v1/pull/registry-credentials/{id}/test` | `pull_credentials.manage` | 平台 | 管理员 |
| GET | `/api/v1/pull/source-rules` | `pull.read` | 平台 | 成员 |
| POST | `/api/v1/pull/source-rules` | `pull.manage` | 平台 | 管理员 |
| PUT | `/api/v1/pull/source-rules/order` | `pull.manage` | 平台 | 管理员 |
| POST | `/api/v1/pull/source-rules/test` | `pull.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/pull/source-rules/{id}` | `pull.manage` | 平台 | 管理员 |
| PUT | `/api/v1/pull/source-rules/{id}` | `pull.manage` | 平台 | 管理员 |
| GET | `/api/v1/pull/sync-groups` | `pull.read` | 平台 | 成员 |
| POST | `/api/v1/pull/sync-groups` | `pull.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/pull/sync-groups/{id}` | `pull.manage` | 平台 | 管理员 |
| PUT | `/api/v1/pull/sync-groups/{id}` | `pull.manage` | 平台 | 管理员 |
| GET | `/api/v1/routing-policies` | `deployments.read` | 租户 | 成员 |
| GET | `/api/v1/scheduling/activity` | `fleet.read` | 平台 | 成员 |
| GET | `/api/v1/scheduling/board` | `fleet.read` | 平台 | 成员 |
| GET | `/api/v1/scheduling/history` | `fleet.read` | 平台 | 成员 |
| GET | `/api/v1/scheduling/overview` | `fleet.read` | 平台 | 成员 |
| GET | `/api/v1/scheduling/timeline` | `fleet.read` | 平台 | 成员 |
| GET | `/api/v1/scheduling/yield-policies` | `deployments.read` | 租户 | 成员 |
| GET | `/api/v1/security/settings` | `settings.read` | 平台 | 成员 |
| PATCH | `/api/v1/security/settings` | `settings.manage` | 平台 | 管理员 |
| GET | `/api/v1/server/listen` | `server.configure` | 平台 | 管理员 |
| PUT | `/api/v1/server/listen` | `server.configure` | 平台 | 管理员 |
| GET | `/api/v1/server/outbound-policy` | `server.configure` | 平台 | 管理员 |
| PUT | `/api/v1/server/outbound-policy` | `server.configure` | 平台 | 管理员 |
| POST | `/api/v1/server/outbound-policy/check` | `server.configure` | 平台 | 管理员 |
| POST | `/api/v1/server/restart` | `server.configure` | 平台 | 管理员 |
| GET | `/api/v1/server/template-repository` | `server.configure` | 平台 | 管理员 |
| PUT | `/api/v1/server/template-repository` | `server.configure` | 平台 | 管理员 |
| GET | `/api/v1/settings` | `settings.read` | 平台 | 成员 |
| PUT | `/api/v1/settings/{key}` | `settings.manage` | 平台 | 管理员 |
| GET | `/api/v1/slurm/clusters` | `clusters.read` | 平台 | 成员 |
| POST | `/api/v1/slurm/clusters` | `clusters.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/slurm/clusters/{uuid}` | `clusters.manage` | 平台 | 管理员 |
| PUT | `/api/v1/slurm/clusters/{uuid}` | `clusters.manage` | 平台 | 管理员 |
| POST | `/api/v1/slurm/clusters/{uuid}/apply` | `clusters.manage` | 平台 | 管理员 |
| POST | `/api/v1/slurm/clusters/{uuid}/remove` | `clusters.manage` | 平台 | 管理员 |
| POST | `/api/v1/slurm/clusters/{uuid}/revoke` | `clusters.manage` | 平台 | 管理员 |
| GET | `/api/v1/slurm/clusters/{uuid}/script` | `clusters.manage` | 平台 | 管理员 |
| GET | `/api/v1/slurm/clusters/{uuid}/setup` | `clusters.manage` | 平台 | 管理员 |
| GET | `/api/v1/slurm/defaults` | `clusters.read` | 平台 | 成员 |
| GET | `/api/v1/ssh-key` | `nodes.read` | 平台 | 成员 |
| PUT | `/api/v1/ssh-key` | `nodes.access` | 平台 | 管理员 |
| POST | `/api/v1/ssh-key/rotate` | `nodes.access` | 平台 | 管理员 |
| GET | `/api/v1/storages` | `storages.read` | 平台 | 成员 |
| POST | `/api/v1/storages` | `storages.manage` | 平台 | 管理员 |
| POST | `/api/v1/storages/probe` | `storages.manage` | 平台 | 管理员 |
| GET | `/api/v1/storages/settings` | `storages.read` | 平台 | 成员 |
| PATCH | `/api/v1/storages/settings` | `storages.manage` | 平台 | 管理员 |
| GET | `/api/v1/storages/usage` | `storages.read` | 平台 | 成员 |
| DELETE | `/api/v1/storages/{id}` | `storages.manage` | 平台 | 管理员 |
| GET | `/api/v1/storages/{id}` | `storages.read` | 平台 | 成员 |
| PATCH | `/api/v1/storages/{id}` | `storages.manage` | 平台 | 管理员 |
| DELETE | `/api/v1/storages/{id}/cache` | `storages.manage` | 平台 | 管理员 |
| POST | `/api/v1/storages/{id}/cache/reconcile` | `storages.manage` | 平台 | 管理员 |
| GET | `/api/v1/storages/{id}/control-planes` | `storages.read` | 平台 | 成员 |
| DELETE | `/api/v1/storages/{id}/files` | `storages.files` | 平台 | 管理员 |
| GET | `/api/v1/storages/{id}/files` | `storages.files` | 平台 | 管理员 |
| GET | `/api/v1/storages/{id}/files/download` | `storages.files` | 平台 | 管理员 |
| POST | `/api/v1/storages/{id}/files/mkdir` | `storages.files` | 平台 | 管理员 |
| POST | `/api/v1/storages/{id}/files/rename` | `storages.files` | 平台 | 管理员 |
| PUT | `/api/v1/storages/{id}/files/upload` | `storages.files` | 平台 | 管理员 |
| POST | `/api/v1/storages/{id}/import` | `storages.manage` | 平台 | 管理员 |
| GET | `/api/v1/storages/{id}/model-files` | `storages.read` | 平台 | 成员 |
| PATCH | `/api/v1/storages/{id}/node-overrides` | `storages.manage` | 平台 | 管理员 |
| POST | `/api/v1/storages/{id}/remount` | `storages.manage` | 平台 | 管理员 |
| POST | `/api/v1/storages/{id}/scan` | `storages.manage` | 平台 | 管理员 |
| GET | `/api/v1/telemetry/export` | `settings.read` | 平台 | 成员 |
| PUT | `/api/v1/telemetry/export` | `settings.manage` | 平台 | 管理员 |
| POST | `/api/v1/telemetry/export/test` | `settings.manage` | 平台 | 管理员 |
| GET | `/api/v1/tenants` | `tenants.manage` | 平台 | 管理员 |
| POST | `/api/v1/tenants` | `tenants.manage` | 平台 | 管理员 |
| GET | `/api/v1/tenants/{id}` | `tenants.manage` | 平台 | 管理员 |
| PATCH | `/api/v1/tenants/{id}` | `tenants.manage` | 平台 | 管理员 |
| POST | `/api/v1/tenants/{id}/disable` | `tenants.manage` | 平台 | 管理员 |
| POST | `/api/v1/tenants/{id}/enable` | `tenants.manage` | 平台 | 管理员 |
| GET | `/api/v1/terminal/sessions` | `nodes.terminal` | 平台 | 管理员 |
| GET | `/api/v1/updates` | `server.upgrade` | 平台 | 管理员 |
| PUT | `/api/v1/updates/auto-check` | `server.upgrade` | 平台 | 管理员 |
| PUT | `/api/v1/updates/channel` | `server.upgrade` | 平台 | 管理员 |
| POST | `/api/v1/updates/server` | `server.upgrade` | 平台 | 管理员 |
| GET | `/api/v1/updates/server/result` | `server.upgrade` | 平台 | 管理员 |
| POST | `/api/v1/updates/server/upload` | `server.upgrade` | 平台 | 管理员 |
| GET | `/api/v1/updates/server/versions` | `server.upgrade` | 平台 | 管理员 |
| GET | `/api/v1/usage-report` | `server.configure` | 平台 | 管理员 |
| PUT | `/api/v1/usage-report/enabled` | `server.configure` | 平台 | 管理员 |
| GET | `/api/v1/usage-report/preview` | `server.configure` | 平台 | 管理员 |
| GET | `/api/v1/users` | `users.read` | 租户 | 管理员 |
| POST | `/api/v1/users` | `users.manage` | 租户 | 管理员 |
| POST | `/api/v1/users/{id}/disable` | `users.manage` | 租户 | 管理员 |
| PUT | `/api/v1/users/{id}/display-name` | `users.manage` | 租户 | 管理员 |
| POST | `/api/v1/users/{id}/enable` | `users.manage` | 租户 | 管理员 |
| POST | `/api/v1/users/{id}/grant-admin` | `users.manage` | 租户 | 管理员 |
| GET | `/api/v1/users/{id}/identities` | `users.read` | 租户 | 管理员 |
| POST | `/api/v1/users/{id}/identities` | `users.manage` | 租户 | 管理员 |
| DELETE | `/api/v1/users/{id}/identities/{identityID}` | `users.manage` | 租户 | 管理员 |
| POST | `/api/v1/users/{id}/lock` | `users.manage` | 租户 | 管理员 |
| POST | `/api/v1/users/{id}/mfa/reset` | `users.manage` | 租户 | 管理员 |
| POST | `/api/v1/users/{id}/password` | `users.manage` | 租户 | 管理员 |
| POST | `/api/v1/users/{id}/revoke-admin` | `users.manage` | 租户 | 管理员 |
| POST | `/api/v1/users/{id}/revoke-api-keys` | `users.manage` | 租户 | 管理员 |
| POST | `/api/v1/users/{id}/unlock` | `users.manage` | 租户 | 管理员 |
| GET | `/v1/batches` | `batches.read` | 租户 | 成员 |
| POST | `/v1/batches` | `batches.submit` | 租户 | 成员 |
| GET | `/v1/batches/{id}` | `batches.read` | 租户 | 成员 |
| POST | `/v1/batches/{id}/cancel` | `batches.submit` | 租户 | 成员 |
| GET | `/v1/files` | `batches.read` | 租户 | 成员 |
| POST | `/v1/files` | `batches.submit` | 租户 | 成员 |
| DELETE | `/v1/files/{id}` | `batches.submit` | 租户 | 成员 |
| GET | `/v1/files/{id}` | `batches.read` | 租户 | 成员 |
| GET | `/v1/files/{id}/content` | `batches.read` | 租户 | 成员 |

<!-- route-actions:end -->

## 未覆盖内容

- 数据面 `/v1/*`（chat/embeddings/rerank/audio/image/video/realtime 等 OpenAI 兼容 endpoint）见
  [`openai-gateway.md`](openai-gateway.md)，不在本文重复；其中 `/v1/files` 与 `/v1/batches` 见 [Batches](#batches批处理任务)。
- agent 侧 yamux 子协议（`ctrl`/`telemetry`/`logtail`/`tunnel`/`model.read`/`model.write`/
  `image.read`/`image.write`/`terminal` 等，完整列表与所属通道见 `proto.LaneFor`）不是 HTTP 路由，属于 `internal/proto` 控制面协议，不在本文范围。

## 路由与契约维护

以下约定用于维护接口清单，不是调用 API 的前置条件：

- 管理路由由 `internal/server/api.Router` 注册，使用 chi router。
  `internal/server/api/router_inventory_test.go` 中的 `TestRouterInventoryMatchesCompleteContract` 逐条断言实际路由树，
  新增或删除路由时必须同步更新该测试。
- 管理鉴权由 `internal/server/api/auth.go` 的 `managementAuth` 校验；之后每条路由经过它的动作的检查（`action_check.go`），
  由 `internal/server/auth` 的 `RoleCeiling` 回答。
  每条核心路由的动作写在 `internal/server/api/route_actions_table.go`，不带动作的路由在 `route_actions.go` 的封闭清单里；
  注册路由时按表把检查绑在路由上，两处都没有的核心路由在构建路由器时失败。[路由的动作](#路由的动作)一节由 `make api-docs` 从这张表生成，不手改。
  `testdata/route_answers.golden` 记着每条路由对默认租户管理员与成员的状态与码，改动角色检查时它必须不变。
  产品错误使用 `messages.ProductError`；130+ 个稳定错误码定义在 `internal/server/api/errors*.go`，本文不逐一罗列。
- `make check-api-conventions` 从类型上检查字段命名和列表结构，详见 [API 规范](api-conventions.md)。
- `internal/server/app` 在生产装配时始终为 `/v1/*`、`/v1/models`、`/api/v1/playground/v1/*` 注入非空
  `ProxyV1`、`ProxyModels`、`PlaygroundV1` handler。路由清单测试给出每一个按条件挂载的 handler（agent 连接、安装脚本、
  这几个网关路由与 SPA fallback `/*`），所以它们都在断言列表内。

### 控制台清单与扩展路由

另行构建的服务端可以在 `/api/v1/x/<名称>/` 下挂载自己的管理路由（`api.Deps.Extensions`）。社区版不挂载任何扩展路由，路由清单与没有扩展时完全相同。

- **命名空间与冲突**：扩展名须符合 `[a-z][a-z0-9_]{1,31}`；路由（相对 `/api/v1`）须为 `/x/<名称>` 或以 `/x/<名称>/` 开头。核心不在 `/api/v1/x/` 下注册任何路由，所以扩展名可以与核心路径段同名（如 `nodes`），`/api/v1/nodes` 仍是核心路由。命名空间越界、同一方法与路径重复注册，`Router` 都会在启动时直接 panic。
- **鉴权**：扩展路由与核心路由走同一套管理鉴权（含会话的来源检查与续期）。按声明分四档：`read`（任何已登录用户与平台令牌，读令牌只能 GET/HEAD/OPTIONS）、`admin`（另需管理员，否则 `403 ADMINISTRATOR_REQUIRED`）、`admin-session`（管理员且只接受登录会话，平台令牌返回 `403 PLATFORM_TOKEN_NOT_ALLOWED`）、`public`（不认证；这条链路不读取、也不续期会话，处理函数拿不到调用方；按客户端地址限流，默认每分钟 60 次、突发 30，超出回 `429 TOO_MANY_REQUESTS` 与 `Retry-After`；不能对 AI 助手可读）。除 `public` 外，路由的动作按它声明的范围判断（[ADR 0101](../adr/0101-action-authorization.md) 决策 7）。未声明时是平台范围：默认租户之外的账号不论管理员还是成员，都返回 `403 ACTION_NOT_ALLOWED`，`params` 为路由的 `action` 与 `extension`。租户范围的路由（编译模块的 `RouteScopeTenant`，插件清单 schema 2 的 `scope: tenant`）对每个租户的账号按上面的级别开放，只给调用方自己租户的数据。缺的只是级别时在功能门控之前回 `403 ADMINISTRATOR_REQUIRED`，范围的拒绝在功能门控之后，所以隐藏功能的路由先回 404。插件清单 schema 2 的 `access: role` 路由在还没有包授予角色时只对平台管理员开放，其余调用方在功能门控之后回 `403 ACTION_NOT_ALLOWED`。
- **功能可用性**：每条扩展路由要么属于一个功能（feature），要么明确标为社区路由，二者必居其一。功能的可用性为 `full`、`read_only`、`locked` 或 `hidden`，在 server 端执行：`read_only` 时只放行读请求（以及声明为只读时可写的路由），写请求返回 `403 FEATURE_READ_ONLY`；`locked` 时返回 `403 FEATURE_UNAVAILABLE`；`hidden` 时返回 `404 FEATURE_UNAVAILABLE`；没有组件回答可用性时按不可用处理，返回 `FEATURE_PROVIDER_ABSENT`。错误的 `params.feature` 是功能名。
- **整台服务端的可用性**：另行构建的服务端可以把整台服务端设为 `read_only` 或 `locked`。`read_only` 时读请求、`/v1/*` 和 `/api/v1/playground/v1/*` 照常，改动返回 `403 PLATFORM_READ_ONLY`；`locked` 时读请求照常，登录、健康检查、控制台清单、已接入机器的连接、插件包管理、服务端升级、诊断包、只收回权限的账号操作（停用账号、删除账号的外部身份链接；启用账号与新增链接仍按改动拒绝）以及设置该限制的扩展自己的路由也可用，改动和 `/v1/*` 返回 `403 PLATFORM_LOCKED`。只缩减占用的写入在只读和锁定时都可用：停止部署、删除部署、单机部署减少副本、删除节点、节点设为 `cordoned` 或 `draining`、卡设为 `stopped`；取决于请求体的按请求体判断，读不出或不是缩减就按改动拒绝；创建、启动、扩容、添加节点与恢复调度仍拒绝（[ADR 0091](../adr/0091-reducing-writes-under-a-platform-limit.md)）。维护写入只在只读时可用、锁定时返回 `403 PLATFORM_LOCKED`：唤醒部署或副本、`wake-on-request`、撤回等卡的唤醒，所有设置写入（`/settings/{key}`、`/security/settings`、`/branding`、`/data-retention`、`/telemetry/export` 及其测试、`/mcp/settings`、`/storages/settings`、`/pull/source-rules` 与 `/pull/proxies`），以及 API key 的创建、删除、范围与优先级（ADR 0091 2026-12-04 修订）。扩展里不需要登录的路由按方法分类：读照常，改动在只读和锁定时直接返回 403 与限制的码，不先鉴权；只有扩展声明为登录流程的路由在任何限制下可用。`/api/v1` 下的请求先鉴权再拒绝，未登录的请求得到的仍是 401；`/v1/*` 的拒绝是网关的错误形状，码相同。安装和升级插件包按改动拒绝。另行构建的服务端也可以在完整可用时只拒绝增长写入（[ADR 0131](../adr/0131-growth-refused-platform-limit.md)）：新建、克隆、启动、重启部署与副本，重试单元，驱逐节点，扩容、调大副本数或每副本卡数、换节点、带 `start` 或会重新放置副本的编辑，PD 角色的单元或卡变多，恢复节点或卡的调度，添加节点与接入集群、云主机（含改配），发放接入材料，以及 Slurm 集群不带 `dry_run: true` 的 apply，都返回 403 与该服务端给的码；其余请求照常。整台服务端受限时，定时计划里增加副本的动作跳过，锁定时定时唤醒也跳过，跳过记 `SCHEDULE_ACTION_SKIPPED`。受限时 `GET /api/v1/console/manifest` 带 `platform`（`access` 为 `read_only`、`locked` 或 `growth_refused`，`message`，以及只给管理员的 `link`）；社区版从不受限，清单里没有这个字段。
- **AI 助手与 MCP**：扩展的 GET 路由默认不对 AI 助手和 MCP 开放，只有显式标记的才会出现在可读路由列表里并能被读取。
- **路由清单**：`api.RouteInventory` 每行一条路由；核心路由附带 `[action=…]`（不带动作的路由没有）；扩展路由附带 `[access=…] [action=…] [feature=…]`（社区路由为 `[community]`），登录路由在行末再加 `[sign-in]`；既不属于功能也未标为社区路由的扩展路由会使清单失败。

`GET /api/v1/console/manifest` 的字段：

| 字段 | 说明 |
|---|---|
| `edition` | 构建名称，仅用于展示 |
| `features[]` | 已声明功能（编译模块声明的与当前已安装插件包声明的合在一起，安装或卸载插件后立即变化）的当前可用性，按 `key` 排序：`{key, access, presentation, link?, message?, limits}`。`access` 为 `full` / `read_only` / `locked` / `hidden`；`presentation` 为 `promote`（不可用时显示为锁定并给出 `link`）或 `hidden`（不可用时完全隐藏，此时锁定按 `hidden` 返回）；`message` 是说明当前可用性的产品消息 `{code, params?, message}`；`limits` 为 `[{dim, max}]`，`max` 为 `null` 表示不限 |
| `nav[]` | 扩展加入控制台菜单的入口 `{id, group, label_key, icon?, route, feature?}`；所属功能为 `hidden` 的入口不返回；默认租户之外的调用方为空 |
| `actions[]` | 调用方此刻能做的核心[动作](#路由的动作)，按词汇的顺序：它的角色上限减去扩展推的动作收紧；平台管理员的是全部动作。供控制台隐藏不能做的入口而不另写规则，控制台今天还没有读它 |
| `banners[]` | 显示在每个页面顶部的通知 `{id, severity, message, link?, ack_key?}`，`severity` 为 `info` / `warning` / `danger`（其他值按 `info` 返回），`message` 为产品消息 `{code, params?, message}`；带 `ack_key` 的通知可以由用户确认，控制台按用户记住确认过的键、不再显示带同一个键的通知，来源换了键就重新显示（`ack_key` 为字母、数字与 `._:-`，至多 128 个字符，不符合的不返回） |
| `experience_available` | 布尔（`false` 时省略）；为 `true` 表示当前服务端提供功能体验环境；集群成员或未装配体验启动器时为 `false`，控制台据此隐藏设置页体验卡片而不发起 `/api/v1/experience` 请求 |
| `tenants_available` | 布尔（`false` 时省略）；调用方有 `tenants.manage`，并且此刻能建租户或已有默认租户之外的租户时为 `true`。控制台据此提供租户菜单与租户页；没有扩展设定租户容量、只有默认租户时省略 |
| `tenant_shown` | 布尔（`false` 时省略）；调用方不在默认租户，或者此刻能建租户，或者已有默认租户之外的租户时为 `true`，不看角色。控制台据此在账号菜单显示调用方所在的租户（`/auth/me` 的 `tenant`）；没有扩展设定租户容量、只有默认租户时省略 |
| `leader_change_notice` | 布尔（`false` 时省略）；控制面集群最近一次换主是计划外的、且不超过 24 小时（按服务端时钟）时，对平台管理员为 `true`；单机始终省略。控制台只在它为 `true` 时为换主提示打开 `GET /api/v1/events`，换主的内容在首帧的 `leader_change` 里 |

### GPU 容量是否已知

节点 GPU 与 `/api/v1/gpus` 的物理卡 DTO 均返回 `memory_capacity_known`（布尔）。它从库存容量派生，不持久化；为 false 时，`memory_total_bytes` 不应渲染成已知的 0 GB。真实测得的零占用仍是有效指标。旧 API 缺少该字段时，客户端兼容层才使用历史的容量零值约定。

自定义命令的功能无法确认且目标声明了启动功能限制时，评估/创建返回 `LAUNCH_FEATURES_UNKNOWN`（参数 `vendor`），调度拒绝使用 `launch_features_unknown`。提供可识别的引擎入口与结构化参数后重新评估。
