# HTTP API 规范

`/api/v1` 下的接口都遵守本文的约定。新增或修改接口时照此执行，`make check-api-conventions`
（`scripts/apiconv`）会对能从类型上读出来的部分做检查。逐个接口的说明见 [api.md](api.md)。

## 示例：登录并查询推理服务列表

GPUWorks 把推理服务的配置和运行实例归在“部署”下。查询部署列表使用 `GET /api/v1/deployments`，
返回结果也包括准备中、已停止或失败的部署；它与供推理客户端选择模型的 [`GET /v1/models`](openai-gateway.md) 不同。

以下示例在能访问控制台的机器上执行，需要 **Bash、curl 7.76 或更新版本、jq**，以及可登录控制台的账户。
命令使用登录返回的 JWT（管理会话令牌），不使用推理令牌（例如 `gw-…`）。

### 1. 设置地址并登录

将示例地址替换为实际**控制台地址**，保留协议和端口，去掉 `/dashboard` 等页面路径以及末尾 `/`。
默认安装端口为 `8800`；使用自定义监听地址或反向代理时，以浏览器访问控制台的地址为准。

```bash
API_URL='http://192.0.2.10:8800'
USERNAME='admin'
read -r -s -p 'GPUWorks 密码：' PASSWORD
printf '\n'

TOKEN=''
LOGIN_RESPONSE=$(jq -n --arg username "$USERNAME" --arg password "$PASSWORD" \
  '{username: $username, password: $password}' |
  curl --fail-with-body -sS "$API_URL/api/v1/auth/login" \
    -H 'Content-Type: application/json' --data-binary @-) &&
TOKEN=$(printf '%s' "$LOGIN_RESPONSE" | jq -er '.token')
unset PASSWORD
```

`USERNAME` 填控制台用户名。登录成功返回 `token` 和 `user`，命令将 `token` 存入变量供后续请求使用。
登录失败时，执行 `printf '%s\n' "$LOGIN_RESPONSE"` 查看 `error`、`code`（见[错误](#错误)），处理后再查询。

### 2. 查询部署列表

登录成功后，在同一终端中执行：

```bash
curl --fail-with-body -sS \
  "$API_URL/api/v1/deployments?page=1&page_size=20" \
  -H "Authorization: Bearer $TOKEN"
```

成功响应为 HTTP `200`。下面是关键字段示意，实际响应还包含模型、节点、健康状态等字段：

```json
{
  "items": [
    {
      "id": 7,
      "name": "qwen3-chat",
      "served_name": "qwen3",
      "desired_state": "active",
      "runtime_state": "running",
      "replicas": 1,
      "ready_replicas": 1
    }
  ],
  "page": 1,
  "page_size": 20,
  "total": 1
}
```

| 字段 | 如何读取 |
|---|---|
| `items` | 本页部署记录；`[]` 表示当前页没有记录 |
| `page` / `page_size` / `total` | 当前页、每页条数、匹配的部署总数。`page × page_size < total` 时还有下一页 |
| `id` | 部署 ID，用于查询 `GET /api/v1/deployments/{id}` 等管理接口 |
| `name` / `served_name` | `name` 是管理界面显示名；`served_name` 是发起推理请求时填写的 `model` 名称 |
| `desired_state` / `runtime_state` | 分别是期望状态和当前运行状态；判断能否服务时还要结合就绪副本，不能仅凭 `active` |
| `replicas` / `ready_replicas` | 部署的副本数和就绪副本数。预填充/解码分离（PD）部署按各角色的 unit 汇总，与列表行同名同值；详情里另有 `pd.roles` 给出按角色拆开的同一组数；不能把缺省当作 `0` |

`page` 从 `1` 开始，`page_size` 为 `1`–`200`。不带分页参数时返回全部匹配部署，单条记录也比分页列表更完整。
空列表同样返回 HTTP `200`；请求失败时返回错误对象，不能把它当作空列表处理。

### 3. 查询一个部署的详情

将 `7` 替换为上一步 `items` 中实际的 `id`：

```bash
curl --fail-with-body -sS "$API_URL/api/v1/deployments/7" \
  -H "Authorization: Bearer $TOKEN"
```

详情响应直接是部署对象，不套在 `items` 中，包含该部署的配置和实例信息。需要调用模型时，使用
`served_name` 并按 [OpenAI 兼容网关](openai-gateway.md) 的鉴权与请求格式调用。

## 字段命名

- JSON 字段名一律 snake_case：`node_uuid`、`memory_total_bytes`、`time_ms`。Go 结构体字段必须带
  `json` tag，不能依赖字段名的默认编码（那样会得到 `TimeMS`、`Entries`）。
- map 的键如果是数据（标签名、环境变量名、指标 label），不受此限。
- 带单位的数值把单位写进字段名：`_bytes`、`_gib`、`_ms`、`_seconds`、`_pct`。
- 时间点用 `_at`（RFC 3339 字符串）或 `_ms`（Unix 毫秒）结尾。同一个接口内不混用两种写法表示同一类时间。

## 集合

返回一组同类对象的接口，响应是一个对象，元素放在 `items` 里，**不返回裸数组**：

```json
{"items": [{"uuid": "…", "name": "gpu3"}], "total": 1}
```

- `total` 是命中总数。不分页时等于 `items` 的长度；分页时是筛选后的全部命中数，不只是这一页。
- 分页（`page`/`page_size`）另带 `page`、`page_size`，对应 `dto.ListPage`。不分页对应 `dto.List`。
- 游标分页（事件时间线、日志检索）不一定能给出 `total`，可以只给 `items`，以及翻页所需的游标字段或说明。
- 和整个集合相关、但不属于某个元素的信息（汇总、筛选选项）作为 `items` 的兄弟字段，例如
  `GET /api/v1/gpus` 的 `overview`、`GET /api/v1/nodes?page=1` 的 `labels`。
- 空集合是 `"items": []`，不是 `null`，也不省略。
- 筛选与排序参数不论是否分页都生效，**不得被静默忽略**：接口不支持的筛选值回 400（`LIST_FILTER_INVALID`），
  而不是返回未筛选的全集。
- 判断标准是「这个接口返回的主体是不是一组同类对象」。对象自身属性里的数组（一条曲线的 `points`、
  一个节点的 `gpus`）是对象的一部分，不受此限。

## 不透明字段

响应中类型为 `any`、`map[string]any` 或 `json.RawMessage` 的字段，检查脚本看不到里面的字段名。
这类字段只用于原样透出的整体快照（例如部署的 `catalog_selection_snapshot`），并且快照本身也要遵守 snake_case。
新接口优先定义具名 DTO。现有数量由 `scripts/arch-constraints.txt` 的 `api_opaque_response_fields` 预算约束，只降不升。

## 请求体

管理 API 的写接口（`POST`、`PUT`、`PATCH`）的 JSON 请求体按同一套规则读（取舍与理由见 [ADR 0114](../adr/0114-management-request-body-contract.md)）：

- 请求体是一个 JSON 值，不超过接口的上限（通用上限 1 MiB）。不是合法 JSON、拼接了多个值，或者接口要求请求体却没给，
  回 400 `FIELD_INVALID`，`params.field` 为 `body`；超过上限回 413，码相同。个别接口对这种请求体回自己的码
  （例如开关类接口的 `EXPERIENCE_INVALID`、`USAGE_REPORT_INVALID`），以 [API 参考](api.md) 中该接口的说明为准；
  字段层面的问题（未知键、类型不对、重复键）仍按下面的码回答。
- **不接受未知字段**：请求里有接口没有声明的键，回 400 `REQUEST_FIELD_UNKNOWN`，`params.field` 是这个键在请求体里的路径，
  对象键用 `.` 连接，数组元素写成 `[i]`，例如 `deployment.wake_on_request`、`roles.prefill.units[0].node`。
  键名大小写不敏感，和解码时一样。不会静默丢掉，也不会当成请求体不是 JSON。一个请求里有多个未知字段时，
  只报按键名排序后的第一个。
- **类型不对的字段**同样带上路径：回 400 `REQUEST_FIELD_TYPE`，`params.field` 是路径，`params.expected` 是该处应有的 JSON 类型
  （`string`、`number`、`boolean`、`array`、`object`）；要整数的地方给了小数时为 `integer`。
- **同一个键写两次**同样拒收，不取后一个值：回 400 `REQUEST_FIELD_DUPLICATE`，`params.field` 是第二次出现的路径，
  任意层级都查。接口声明的字段按解码时的大小写不敏感规则比较（`tp` 与 `TP` 是同一个字段）；map 的键（如
  `container_overrides.env` 的变量名）与开放字段里的键按原样比较。agent 发来的请求体（见下）不查。
- 有具名类型的子对象逐层按同样的规则读，例如部署的 `placement`：`placement.nnodes` 报 `REQUEST_FIELD_UNKNOWN`，
  `placement.pd.roles.decode.replicas` 同样带完整路径。
- 类型为 `any`、`map[string]any` 或 `json.RawMessage` 的字段是开放的（如部署的 `quick_params`、`container_overrides`），
  里面的键由接口按自己的规则判断。放错地方的键回 400 `REQUEST_FIELD_MISPLACED`，`params.field` 是它在请求里的路径，
  `params.use` 是应写的字段，例如 `quick_params.tensor_parallel_size` 应写成 `placement.tp`，`quick_params.served_model_name` 应写成 `served_name`。
- **只读字段不回写**：响应里的字段不一定能出现在请求里。`id`、`created_at`、派生的状态（如部署的 `sleep_wakes_on_request`、
  `sleep_held`）等不属于任何写请求，原样回写会被当作未知字段拒收。按「读出 → 修改 → 写回」设计的接口，
  读接口返回的就是写请求的形状，可以原样回写：例如部署编辑用 `GET /deployments/{id}/draft` 的 `deployment` 作为
  `PUT /deployments/{id}` 的 `deployment`，草稿与编辑请求是同一个类型。
- agent 发给 server 的请求体（`/kube/enroll`、`/slurm/enroll`、`/slurm/gpu-nodes`）是例外：新版本 agent 可能带上旧 server
  不认识的字段，这些字段会被忽略，类型不对的字段照样拒收。

## 错误

管理 API 的每个错误响应都是 JSON 对象，包含 `error` 与稳定的 `code`，以及可选的 `params`。
例如登录时用户名或密码错误，返回 HTTP `401`：

```json
{"error": "invalid username or password", "code": "INVALID_CREDENTIALS"}
```

| 字段 | 用途 |
|---|---|
| `error` | 可直接查看的英文错误说明；不应靠匹配这段文字编写处理分支 |
| `code` | 稳定的错误标识，供程序区分原因；每个错误都有 |
| `params` | 错误涉及的字段、取值等上下文；客户端可与 `code` 一起用于本地化提示，未提供时省略 |

服务端没有为某个错误给出具体原因时，按 HTTP 状态填一个**通用码**：

| HTTP 状态 | 通用 `code` | HTTP 状态 | 通用 `code` |
|---|---|---|---|
| `400` | `BAD_REQUEST` | `422` | `UNPROCESSABLE` |
| `401` | `UNAUTHORIZED` | `424` | `FAILED_DEPENDENCY` |
| `403` | `FORBIDDEN` | `429` | `TOO_MANY_REQUESTS` |
| `404` | `NOT_FOUND` | `500` | `INTERNAL_ERROR` |
| `405` | `METHOD_NOT_ALLOWED` | `501` | `NOT_IMPLEMENTED` |
| `408` | `REQUEST_TIMEOUT` | `502` | `BAD_GATEWAY` |
| `409` | `CONFLICT` | `503` | `SERVICE_UNAVAILABLE` |
| `410` | `GONE` | `504` | `GATEWAY_TIMEOUT` |
| `413` | `REQUEST_TOO_LARGE` | `507` | `INSUFFICIENT_STORAGE` |
| `415` | `UNSUPPORTED_MEDIA_TYPE` | `416` | `RANGE_NOT_SATISFIABLE` |

表外的 4xx 用 `BAD_REQUEST`，其余用 `INTERNAL_ERROR`。通用码只说明类别，具体情况在 `error` 里，例如：

```json
{"error": "deployment 7 not found", "code": "NOT_FOUND"}
```

控制台把通用码显示为本地化的类别加上 `error` 原文（如「未找到：deployment 7 not found」），具体码按各自的文案显示。

### 常见 HTTP 状态与错误码

以下列出管理 API 中常见的情况。HTTP 状态表示错误类别，`code` 表示具体原因；二者不是一一对应。

| HTTP 状态 | 常见 `code` | 含义与处理 |
|---|---|---|
| `400` | `FIELD_INVALID` | 请求字段或 JSON 请求体不符合要求，检查 `params.field` 和 `error` |
| `400` | `REQUEST_FIELD_UNKNOWN` / `REQUEST_FIELD_TYPE` / `REQUEST_FIELD_DUPLICATE` | 请求体里有接口不接受的字段、字段的 JSON 类型不对，或同一个键写了两次，见[请求体](#请求体)；`params.field` 是字段路径 |
| `400` | `LIST_PAGE_INVALID` / `LIST_FILTER_INVALID` | 分页参数、筛选值或排序字段不合法，按接口支持的范围修改 |
| `401` | `INVALID_CREDENTIALS` | 登录的用户名或密码错误，核对凭据 |
| `401` | `AUTHENTICATION_REQUIRED` | 管理凭据缺失、无效或已过期，重新登录或更换有效平台令牌 |
| `403` | `ADMINISTRATOR_REQUIRED` | 操作需要管理员角色，使用有权限的账户 |
| `403` | `ACTION_NOT_ALLOWED` | 动作（`params.action`，扩展的动作另有 `params.extension`）不在调用方的角色上限之内，与是否管理员无关；见[路由的动作](api.md#路由的动作)。只有默认租户时不会出现 |
| `403` | `PLATFORM_TOKEN_READ_ONLY` / `PLATFORM_TOKEN_NOT_ALLOWED` | 只读平台令牌不能写入，或此接口只允许登录会话；按接口要求更换凭据 |
| `403` | `MANAGEMENT_ORIGIN_REJECTED` | 管理请求的来源校验失败，检查浏览器入口与反向代理配置 |
| `404` / `405` | 具体码，或通用码 `NOT_FOUND` / `METHOD_NOT_ALLOWED` | 资源或路由不存在 / HTTP 方法不支持，核对地址、资源 ID 和方法 |
| `409` | 由具体操作决定 | 资源当前状态或并发变化使操作不能执行，先读错误详情并重新查询资源状态 |
| `413` | 使用通用 JSON 解码的接口返回 `FIELD_INVALID` | 请求体超过接口限制；通用管理 JSON 请求体上限为 1 MiB，上传等接口以各自约定为准 |
| `429` | `LOGIN_THROTTLED` | 登录尝试过于频繁，按响应头 `Retry-After` 指定的秒数等待后重试 |
| `500` / `503` | 由失败原因决定，没有具体原因时为 `INTERNAL_ERROR` / `SERVICE_UNAVAILABLE` | 服务内部出错 / 当前无法提供服务，保留错误内容并检查控制面日志；`AUTH_NOT_CONFIGURED` 表示管理鉴权未配置（`503`） |

客户端先检查 HTTP 状态，再读取 `code` 和 `params`；遇到通用码或不认识的码时，仍须保留并显示 `error`。
上述约定针对管理 API，推理网关的错误格式见 [OpenAI 兼容网关](openai-gateway.md)。错误码定义见
`internal/server/api/errors.go`、`errors_<领域>.go`（如镜像目录与更新来源的 `errors_images.go`）与 `internal/server/messages`（通用码在 `messages/http.go`），具体接口还可能返回业务错误码。

集群注册监听器另用这些码：`CLUSTER_TLS_REQUIRED`（426，注册必须走已完成握手的 HTTPS）、`CLUSTER_REQUEST_INVALID`（400）、`CLUSTER_INVITATION_REQUIRED`（401，注册要用邀请 bearer）、`CLUSTER_IDENTITY_MISMATCH`（409）、`CLUSTER_ADMISSION_REJECTED`（403）、`CLUSTER_UNAVAILABLE`（503）。成员续期证书的成员路由被拒绝时回 `CLUSTER_CERTIFICATE_RENEWAL_REFUSED`（403，成员已被吊销或接纳记录与出示的证书不符，重试无用，见 [ADR 0119](../adr/0119-member-certificate-renewal.md)）。邀请签发走现有管理会话，角色不足时仍是 `ADMINISTRATOR_REQUIRED`。控制面集群升级表结构期间，每个成员对业务请求（包括 `/api/v1/readyz`）回 503 `CLUSTER_UPGRADE_IN_PROGRESS`，带 `Retry-After`；请求没有被处理，升级结束后成员自行恢复。

控制面集群的成员在不能提交写入时返回 503（代码 `SERVICE_UNAVAILABLE`）：写入只有持有数据库 leader 的成员能提交而本成员不是，或本成员的业务写入已关闭。此时没有任何内容被提交，集群入口可以把请求改发给别的成员。尚未开放业务的成员对业务路径返回 503，正文是纯文本 `member business service is not ready`，不是 JSON。

## 检查

`make check-api-conventions` 对 `internal/server/api` 做类型检查，找出每个 `writeJSON` / `writeSSE`
调用写出的值，并报告：

- `envelope`：写出的是切片或数组，应改为 `dto.List` / `dto.ListPage`；
- `snake_case`：可达的结构体字段、或原地写出的 map 字面量的键，编码后不是 snake_case。

它包含在 `make test-unit` 中。
