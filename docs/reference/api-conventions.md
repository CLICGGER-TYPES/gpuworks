# HTTP API 规范

`/api/v1` 下的接口都遵守本文的约定。新增或修改接口时照此执行，`make check-api-conventions`
（`scripts/apiconv`）会对能从类型上读出来的部分做检查。逐个接口的说明见 [api.md](api.md)。

```mermaid
flowchart LR
    subgraph Mgmt["管理控制面 API (/api/v1/*)"]
        M1["Web 控制台会话 Cookie"]
        M2["登录 JWT (/api/v1/auth/login)"]
        M3["平台 API 令牌 gwp_...（按 read / recoverable / write 限权）"]
        M1 --> MAPI["节点 / 存储 / 模型 / 部署 / 评测管理"]
        M2 --> MAPI
        M3 --> MAPI
    end
    subgraph Infer["OpenAI 兼容推理网关 (/v1/* 与 /serve/<名称>/*)"]
        I1["推理服务令牌 gw-...（绑定租户 / 部署范围 / 优先级类）"]
        I1 --> IAPI["Chat / Embeddings / Rerank / Batch / Tokenize"]
    end
```

> [!WARNING]
> **两套凭据不可混用**：管理面 JWT 与平台令牌（`gwp_...`）仅用于 `/api/v1/*`，不能调用 `/v1/*` 推理网关；推理令牌（`gw-...`）仅用于 `/v1/*` 与 `/serve/*`，不能调用管理 API。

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
  只报按键名排序后的第一个。`params.accepted` 列出这个键所在对象接受的全部键（排序），有一个明显相近的键时
  `params.did_you_mean` 给出它的完整路径（例如 `spec_name` 给出 `template_spec_name`：以它为完整词结尾或包含它的唯一一个键，
  否则编辑距离在键长三分之一以内且不并列的那个），英文 fallback 末尾也会问一句；调用方据此改正请求，不必再查文档。
- **类型不对的字段**同样带上路径：回 400 `REQUEST_FIELD_TYPE`，`params.field` 是路径，`params.expected` 是该处应有的 JSON 类型
  （`string`、`number`、`boolean`、`array`、`object`）；要整数的地方给了小数时为 `integer`。
- **同一个键写两次**同样拒收，不取后一个值：回 400 `REQUEST_FIELD_DUPLICATE`，`params.field` 是第二次出现的路径，
  任意层级都查。接口声明的字段按解码时的大小写不敏感规则比较（`tp` 与 `TP` 是同一个字段）；map 的键（如
  `container_overrides.env` 的变量名）与开放字段里的键按原样比较。agent 发来的请求体（见下）不查。
- 有具名类型的子对象逐层按同样的规则读，例如部署的 `placement`：`placement.nnodes` 报 `REQUEST_FIELD_UNKNOWN`，
  `placement.pd.roles.decode.replicas` 同样带完整路径。部署的 `container_overrides` 也是这样：
  `container_overrides.extra_mounts[0].readonly` 报 `REQUEST_FIELD_UNKNOWN`（应写 `read_only`），
  `container_overrides.env.FLAG` 的值不是字符串时报 `REQUEST_FIELD_TYPE`；编辑请求里路径以 `deployment.` 开头。
  评估把这些问题作为字段错误返回（`ok: false`），创建与编辑回 400，码与路径相同。已存的部署按原样读，
  草稿只回显这些字段的含义，原样写回仍被接受。
- 类型为 `any`、`map[string]any` 或 `json.RawMessage` 的字段是开放的（如部署的 `quick_params`），
  里面的键由接口按自己的规则判断。放错地方的键回 400 `REQUEST_FIELD_MISPLACED`，`params.field` 是它在请求里的路径，
  `params.use` 指出应使用的字段，例如 `quick_params.tensor_parallel_size` 应写成 `placement.tp`，`quick_params.served_model_name` 应写成 `served_name`。
  如果该操作有专用接口，`params.use` 可以给出 HTTP 方法和路径，例如 `PUT /api/v1/deployments/{id}/yield-policy`。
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
| `403` | `ACTION_NOT_ALLOWED` | 动作（`params.action`，扩展的动作另有 `params.extension`）不在调用方的角色上限之内（与是否管理员无关），或被扩展推的动作收紧拒绝；见[路由的动作](api.md#路由的动作)。只有默认租户、也没有收紧时不会出现 |
| `403` | `PLATFORM_TOKEN_READ_ONLY` / `PLATFORM_TOKEN_NOT_ALLOWED` | 只读平台令牌不能写入，或此接口只允许登录会话；按接口要求更换凭据 |
| `403` | `MANAGEMENT_ORIGIN_REJECTED` | 管理请求的来源校验失败，检查浏览器入口与反向代理配置 |
| `404` / `405` | 具体码，或通用码 `NOT_FOUND` / `METHOD_NOT_ALLOWED` | 资源或路由不存在 / HTTP 方法不支持，核对地址、资源 ID 和方法 |
| `409` | 由具体操作决定 | 资源当前状态或并发变化使操作不能执行，先读错误详情并重新查询资源状态 |
| `409` | `LIMIT_EXCEEDED` | 创建、克隆、扩容或启动部署会超出扩展给调用方租户推的计数上限；`params` 有 `dimension`、`level`、`limit`、`used`、`asked`，按卡型的上限另有 `gpu_model`，推送方带了通知时另有 `notice`。什么都没写；先缩容或删除别的部署，或请推送上限的一方调高，见[计数上限](api.md#计数上限)。没有上限时不会出现 |
| `413` | 使用通用 JSON 解码的接口返回 `FIELD_INVALID` | 请求体超过接口限制；通用管理 JSON 请求体上限为 1 MiB，上传等接口以各自约定为准 |
| `429` | `LOGIN_THROTTLED` | 登录尝试过于频繁，按响应头 `Retry-After` 指定的秒数等待后重试 |
| `500` / `503` | 由失败原因决定，没有具体原因时为 `INTERNAL_ERROR` / `SERVICE_UNAVAILABLE` | 服务内部出错 / 当前无法提供服务，保留错误内容并检查控制面日志；`AUTH_NOT_CONFIGURED` 表示管理鉴权未配置（`503`） |

### 「仍被使用」的拒绝

删除一个仍被别的对象使用的资源时回 `409`，`code` 是这种资源自己的码（如 `NODE_IN_USE`、`MODEL_IN_USE`、`STORAGE_IN_USE`、`IMAGE_IN_USE`），`params` 按使用者的种类给出（[ADR 0138](../adr/0138-one-set-delete-per-resource.md) 决策 4）：

| 参数 | 含义 |
|---|---|
| `<种类>s` | 调用方看得到的使用者，每项 `{id, name}`（部署另带 `state`、`instances`），至多 20 项；只列调用方租户的对象与平台对象。只计数的种类没有这一项 |
| `<种类>_count` | 使用者总数，含所有租户；大于列表长度时说明还有调用方看不到的使用者 |
| `deletable_with_<种类>s` | 调用方能否把这些使用者与资源一起删除（如节点、模型的已停止部署：全部已停止、没有实例记录，并且全在调用方的租户里或调用方是平台管理员），只在提供一起删除的码上出现 |

例如模型仍被一个已停止的部署引用：

```json
{"error": "The model is referenced by a deployment. Delete the related deployments first.", "code": "MODEL_IN_USE", "params": {"count": 1, "deletable_with_deployments": true, "deployment_count": 1, "deployments": [{"id": 12, "instances": 0, "name": "chat", "state": "stopped"}]}}
```

`NODE_IN_USE`、`MODEL_IN_USE`、`SLURM_CLUSTER_NODES_IN_USE` 另保留 `count`（调用方租户的部署数，列表至多 20 项）和 `other_tenants`（别的租户的部署数，没有时不出现），供旧客户端读取。是否拒绝只在删除的写事务里判定。

客户端先检查 HTTP 状态，再读取 `code` 和 `params`；遇到通用码或不认识的码时，仍须保留并显示 `error`。
上述约定针对管理 API，推理网关的错误格式见 [OpenAI 兼容网关](openai-gateway.md)。错误码定义见
`internal/server/api/errors.go`、`errors_<领域>.go`（如镜像目录与更新来源的 `errors_images.go`）与 `internal/server/messages`（通用码在 `messages/http.go`），具体接口还可能返回业务错误码。

平台访问地址校验与收敛使用以下错误与告警码（见 [ADR 0153](../adr/0153-access-address-is-a-replicated-setting.md)）：`ENTRY_PROOF_NONCE_INVALID`（400，`/api/v1/entry-proof` 的 `nonce` 不合法）；七步核对失败码 `ACCESS_ADDRESS_INVALID`、`ACCESS_ADDRESS_LOOKUP_FAILED`、`ACCESS_ADDRESS_IS_MEMBER`、`ACCESS_ADDRESS_MEMBERS_MIXED`、`ACCESS_ADDRESS_UNREACHABLE`、`ACCESS_ADDRESS_NOT_THIS_PLATFORM`、`ACCESS_ADDRESS_HOLDER_NOT_READY`、`ACCESS_ADDRESS_VIP_NOT_HELD`、`ACCESS_ADDRESS_VIP_HELD_BY_SEVERAL`、`ACCESS_ADDRESS_HOLDER_UNSTABLE`、`ACCESS_ADDRESS_CHECK_INCOMPLETE`（`PUT /api/v1/access-address` 核对未通过时回 409），告警码 `ACCESS_ADDRESS_SEVERAL_KEYS`、`ACCESS_ADDRESS_HTTPS_NODES_STAY`；agent 收敛与诊断码 `AGENT_ACCESS_ADDRESS_NOT_PERSISTABLE`、`AGENT_ACCESS_ADDRESS_DOWNGRADE_REFUSED`、`AGENT_ACCESS_ADDRESS_PROBE_FAILED`、`AGENT_ACCESS_ADDRESS_REVERTED`、`AGENT_ACCESS_ADDRESS_STRANDED`（定义于 `internal/proto/access_address.go`）。

集群注册监听器另用这些码：`CLUSTER_TLS_REQUIRED`（426，注册必须走已完成握手的 HTTPS）、`CLUSTER_REQUEST_INVALID`（400）、`CLUSTER_INVITATION_REQUIRED`（401，注册要用邀请 bearer）、`CLUSTER_IDENTITY_MISMATCH`（409）、`CLUSTER_ADMISSION_REJECTED`（403）、`CLUSTER_UNAVAILABLE`（503：注册身份暂不可用，请求没有运行；500：集群操作因无法归类的原因失败，可能已经运行，重试之前先查询已有的准入）。成员续期证书的成员路由被拒绝时回 `CLUSTER_CERTIFICATE_RENEWAL_REFUSED`（403，成员已被吊销或接纳记录与出示的证书不符，重试无用，见 [ADR 0119](../adr/0119-member-certificate-renewal.md)）。邀请签发走现有管理会话，角色不足时仍是 `ADMINISTRATOR_REQUIRED`。控制面集群升级表结构期间，每个成员对业务请求（包括 `/api/v1/readyz`）回 503 `CLUSTER_UPGRADE_IN_PROGRESS`，带 `Retry-After`；请求没有被处理，升级结束后成员自行恢复。不是 leader 的成员时钟与 leader 相差超过 30 秒时，它对业务请求、agent 接入与 `/api/v1/readyz` 回 503 `CLUSTER_CLOCK_SKEW`，带 `Retry-After`，参数 `offset_ms`、`limit_ms`；请求没有被处理，偏差回到 5 秒以内后成员自行恢复（见 [ADR 0109](../adr/0109-member-serving-state.md) 决策 12）。成员的数据被集群恢复取代（看到同一集群更高的代际）时，它对业务请求、agent 接入与 `/api/v1/readyz` 回 503 `CLUSTER_DATA_SUPERSEDED`，不带 `Retry-After`，参数 `generation`、`superseding_generation`、`peer`；成员不会自行恢复，要停掉它、删除旧数据目录后重新加入（见 [ADR 0137](../adr/0137-membership-and-cluster-generation.md)）。

控制面集群的成员回 503，当且仅当这个请求没有运行：没有提交任何写，也没有发出任何会改变东西的节点 RPC 或出站调用。集群入口可以把它改发给别的成员，客户端可以按 `Retry-After` 重发。可能已经运行的失败不是 503（见 [ADR 0147](../adr/0147-one-cluster-refusal-and-console-reconnect.md) 决策 2）。已知的例外只有一处：OpenAI 兼容的上传 `POST /v1/files` 达不到多数成员时回 503 `BATCH_FILE_NOT_REPLICATED`，回答之前文件已写在本成员、字节已送到其他成员（产品负责人的决定，见 [ADR 0120](../adr/0120-member-local-data-in-a-cluster.md)）。网关原样转回的推理引擎自己的 503 不在此列，见 [OpenAI 兼容网关](openai-gateway.md)。

成员的拒绝是这样的 503：`Content-Type: application/json`，正文 `{"code":…,"error":…,"params":{…},"retry":true|false}`（没有参数时省略 `params`）；`retry` 为 `true` 表示状况会自己结束，此时带 `Retry-After`（整秒，至少 1），为 `false` 表示要有人处理，不带 `Retry-After`，客户端不要自动重发；`X-Gpuworks-Refusal` 头给出诊断用的拒绝代码（可能随版本变化，不进正文），另带 `Cache-Control: no-store` 与 `X-Content-Type-Options: nosniff`。尚未开放业务的成员对业务路径（包括 `/api/v1/readyz`）这样回 `CLUSTER_MEMBER_NOT_READY`，例如：

```json
{"code": "CLUSTER_MEMBER_NOT_READY", "error": "member business service is not ready", "retry": true}
```

会自己结束的状态带 `Retry-After: 2`；要运维处理的状态（如拒绝代码 `member_revoked`、`cluster_identity_conflict`、`target_not_current`）`retry` 为 `false`。写入只有持有调度 leader 的成员能提交而本成员不是，或集群数据库正在换主（拨号时没有 leader，或连接在一个读、`BEGIN` 或 `COMMIT` 还没发出的事务内语句上断开）时，语句没有运行，成员回 503 `CLUSTER_LEADER_CHANGING`，带 `Retry-After: 1`；开始之前的等待（写入准入排队、从池里取连接、找 leader 或 `BEGIN`）超过上限时，什么也没有写入，成员回 503 `CLUSTER_DATABASE_BUSY`，带 `Retry-After: 2`、`retry: true` 与参数 `waited_ms`；本成员的业务写入已关闭时回 503 `CLUSTER_MEMBER_NOT_READY`，带 `Retry-After: 2` 与拒绝代码 `business_writes_closed`；数据库 leader 因检查点拒绝语句超过等待上限时回 503 `CLUSTER_DATABASE_CHECKPOINT_BUSY`，参数 `statement`、`attempts`、`waited_ms`，`retry` 为 `false`。这些码只由带集群运行时的服务器给出，单机服务器的数据库错误照旧（见 [ADR 0147](../adr/0147-one-cluster-refusal-and-console-reconnect.md) 决策 3、4）。

一个写在可能已经生效之后失败时回 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN`，不带 `Retry-After` 与拒绝头：入口不改发，客户端先读回结果，再决定是否重做。`COMMIT` 已经发出、答复丢失时是这样；请求在路由处理器里已经提交过写、发出过会改变东西的节点 RPC 或出站调用，之后才被拒绝时也是这样，原来的码放在参数 `refused_code` 里。只有读路由、能证明处理器的每一次发出都记了账的路由，以及登记为「开始之前就拒绝」的（路由, 码），在处理器里什么也没发出时仍回 503。客户端自己断开的请求不回任何正文，访问日志记为 `client_closed`。

当控制面成员本机尚未持有请求所需的数据档文件（目录包、运行时资产、离线镜像、评测明细、模型图标）且当前没有可达持有者应答时，只让用到该文件的请求回 503 `MATERIAL_NOT_ON_THIS_MEMBER`（带 `Retry-After`、`retry: true`，参数 `class`、`digest`），成员本身照常保持就绪；由 server 发压的评测在开始前最多等待两个完整同步间隔仍取不到托管分词器时，在发出请求前持久失败为 `BENCHMARK_TOKENIZER_UNAVAILABLE`（参数 `tokenizer_ref`），见 [ADR 0148](../adr/0148-data-materials-degrade-trust-roots-close.md) 决策 5。

## /api/v1 兼容与弃用策略

`/api/v1` 是管理控制面的稳定外部契约（供控制台、平台 API 令牌、脚本与 MCP 客户端调用）。在 `/api/v1` 主版本线内遵循**只增不破（additive-only）**原则：

- **非破坏性变更（允许直接演进）**：
  - 新增路由或允许新的 HTTP 方法；
  - 新增可选查询参数或可选请求体字段（带明确向后兼容的默认值）；
  - 响应对象新增字段（客户端须忽略自己不认识的响应字段）；
  - 新增业务错误码、告警码或检查状态外的枚举值（客户端须按[错误](#错误)对未知码回退展示 `error`）；
  - 放宽输入校验或扩大参数允许范围。
- **破坏性变更（禁止在 `/api/v1` 内未经弃用窗口直接实施）**：
  - 删除或重命名现有路由、查询参数、请求字段或响应字段；
  - 更改现有请求/响应字段的 JSON 类型、单位或既有语义；
  - 将原先可选的请求字段改为必填，或在未提前弃用的情况下收紧现有字段校验导致原本合法的请求被拒；
  - 更改现有稳定错误码的触发语义或移除既有错误码（仅通用码细化为更具体的稳定码且保持同一 HTTP 状态类别的除外）。
  - 注意：写接口请求体默认严格拒绝未知字段、且响应中的只读字段不可原样回写（见[请求体](#请求体)与 [ADR 0114](../adr/0114-management-request-body-contract.md)）；因此「向写请求发送未声明的字段」不属于兼容承诺范围。

### 弃用通告与移除窗口

需要替换或移除 `/api/v1` 接口、字段或参数时，兼容生命周期与 [ADR 0122](../adr/0122-compat-code-support-window.md) 的 **N-2 发布线支持窗口**对齐：

1. **提前通告与替代方案**：在 [API 参考](api.md) 与对应版本的发布说明中明确标注「已弃用」、替代接口/字段以及仍依赖旧形态的最新发布线；必要时在响应中附带 `Deprecation` / `Sunset` 头提示调用方迁移。
2. **N-2 兼容保留与代码标记**：在旧形态完全退出支持窗口前，服务端保留旧字段或旧路由的兼容处理，并在承载兼容逻辑的 Go 声明文档注释中标注 `compat: until vYY.M`、登记到 `scripts/compat-sites.txt`（其中 `vYY.M` 为 `scripts/release-lines.txt` 中已登记且仍依赖该旧形态的最新发布线）。
3. **到期移除**：当 `vYY.M` 早于当前构建线的 N-2 窗口最老线时，在登记新发布线的变更中随 `make check-compat-markers` 一并删除兼容代码并更新文档，不在代码里保留无期限的永久兼容分支。
4. **不可兼容的协议升级**：若某项改动无法在 `/api/v1` 内通过增量字段或新路由表达，须先经 ADR 确立方案并引入新版本路径前缀（如 `/api/v2`），或按明确迁移步骤在发布说明中提前声明。

## 检查

`make check-api-conventions` 对 `internal/server/api` 做类型检查，找出每个 `writeJSON` / `writeSSE`
调用写出的值，并报告：

- `envelope`：写出的是切片或数组，应改为 `dto.List` / `dto.ListPage`；
- `snake_case`：可达的结构体字段、或原地写出的 map 字面量的键，编码后不是 snake_case。

它包含在 `make test-unit` 中。
