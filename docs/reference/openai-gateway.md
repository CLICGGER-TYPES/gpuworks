# OpenAI 兼容网关

server 的 `/v1/*` 默认要求 API key 鉴权，规则见下文[认证](#认证)。请求体中的 `model` 指定对外提供推理服务的模型名称（served model）；server 据此找到部署、实例和节点，通过 agent tunnel（agent 隧道）转发到本地端口。管理 API 使用 JWT，不能用管理 JWT 代替网关 key。

## 认证

```mermaid
flowchart LR
    Req["推理请求\n/v1/* 或 /serve/<服务名>/*"] --> Auth{"鉴权与状态校验\n(gw-... / 租户 / 范围)"}
    Auth -->|无效或缺失 key| E401["401 INVALID_API_KEY"]
    Auth -->|账号或租户停用| E403["403 USER / TENANT_DISABLED"]
    Auth -->|通过| Route["路由表选副本\n(least_request / prefix_affinity / failover)"]
    Route -->|副本休眠中| Wake["触发自动唤醒（可重试 503）"]
    Route -->|副本就绪| Tunnel["经 Agent 数据通道隧道转发至引擎端口"]
    Tunnel -->|连接级失败且可重放| Route
```

`/v1` 默认要求 API key：请求不带 `Authorization: Bearer <key>`，或带的 key 不存在、已吊销，都返回 401。

唯一例外由管理员显式打开，开关是安全设置里的 `inference_open_access`（默认 `false`），在控制台**设置 → 网络与安全 → 安全**的「安全」卡片里改，也可以用 `PATCH /api/v1/security/settings` 修改，见 [REST API 全量路由](api.md#settings--network-presets)。

- 关闭（默认）：每个请求都要带有效 key。库里没有任何 key 时也一样：新装的 server 不再自动创建 `default` 令牌，在操作员创建第一个 key 之前，`/v1` 拒绝所有请求。
- 打开：不带 key 的请求被匿名接受，能访问全部已部署模型；带了 key 的请求仍照常校验，key 无效照样返回 401。此时任何能访问这个监听地址的人都能调用已部署模型、占用它们的 GPU。
- 读不到设置时按关闭处理：设置读取失败不会放行不带 key 的请求，只按「要求 key」处理。
- 吊销 key 不改变这个判定：吊销最后一个 key 不会重新打开网关，`/v1` 会拒绝所有请求，直到再创建一个 key，或管理员打开上面这个开关。

这条规则覆盖全部 `/v1` 路由，包括 `/v1/models`、`/v1/key`、`/v1/files`、`/v1/batches`、`/v1/tokenize` 与 `/v1/detokenize`。401 的码按入口不同：网关路由返回 `INVALID_API_KEY`（`type` 为 `authentication_error`，见[错误](#错误)），Files 与 Batches 返回 OpenAI 格式的 `invalid_api_key`。

key 本身有效、但它所属的账号已被停用时，返回 403 而不是 401：网关路由的码是 `USER_DISABLED`（`type` 为 `permission_error`），Files 与 Batches 是 `user_disabled`。key 不用换，由管理员重新启用账号后照常可用（见 [API 参考的账号](api.md#accounts账号与外部身份)）。key 所属的账号的租户已停用时同样是 403：网关路由的码是 `TENANT_DISABLED`，Files 与 Batches 是 `tenant_disabled`，平台管理员重新启用租户后照常可用（见 [API 参考的停用与启用租户](api.md#停用与启用租户)）；集群里经别的成员写的停用在一分钟之内到达。只有带了完整、正确 key 的请求才会得到这些码；key 不对时仍是 401。Files 与 Batches 还按 key 所属账号检查路由的动作：扩展推的动作收紧不放行时回 403 `ACTION_NOT_ALLOWED`（`params.action` 为 `batches.read` 或 `batches.submit`，见 [API 参考的路由的动作](api.md#路由的动作)）。

带了 key、但 server 此刻读不到 key 的记录（例如控制面数据库正在换 leader）时，不能判断 key 是否有效，不返回 401，而是返回 503，带 `Retry-After: 2`：网关路由的码是 `SERVICE_UNAVAILABLE`，Files 与 Batches 是 `service_unavailable`。key 不用换，稍后重发即可；原因记在 server 日志里（`proxy could not check the API key`，同一段故障约 10 秒记一行）。

`GET /v1/models` 列出网关此刻能路由的服务名（来自网关按事件更新的路由表，不读数据库）：只含活跃部署，每个服务名一次，按名字排序；只有 key 所在租户的部署（不带 key 的匿名访问是默认租户），带范围的 key 只看到它能调用的部署的服务名。请求同样只路由到 key 所在租户的部署：别的租户的服务名对这把 key 不存在。刚创建或刚停止的部署在路由表重建后出现或消失：部署事件后最多约 0.5 秒，没有事件时也每 2 秒刷新一次。

## 支持的操作

| 操作 | 默认 endpoint | 编码/模式 |
|---|---|---|
| chat | /v1/chat/completions | JSON |
| text completion | /v1/completions | JSON；可流式。提示词原样交给引擎，不套聊天模板，用于基座模型和按固定格式驱动的任务模型 |
| embeddings | /v1/embeddings | JSON |
| rerank | /v1/rerank（兼容 /rerank） | JSON |
| audio transcription | /v1/audio/transcriptions | multipart |
| audio speech | /v1/audio/speech | JSON |
| image generation | /v1/images/generations | JSON 或 multipart |
| image editing | /v1/images/edits | multipart；必须以源图作为 `image` 文件字段 |
| video generation | /v1/videos | JSON 或 multipart；可 async |
| realtime | /v1/realtime | WebSocket；按查询参数 `model` 选部署，客户端 `session.update` 事件里的同名 `model` 一并改成引擎的模型名；需要改名时（引擎用别名或模型挂载路径应答），网关转发握手时去掉压缩扩展（`Sec-WebSocket-Extensions`），这条连接的帧不压缩 |
| System One | /v1/systemone | JSON；`state` 加一组带类型的问题（`noul` 是/否、`choice` 单选、`score` 打分；每次的问题数与选项数上限由模型决定，如 Intern-Decision 16 个问题、Laya 64 个），回每个问题的概率分布，不生成文本。线格式同 TypeSafe 的 System One API；用量只记 `usage.input_tokens` |
| batch（Files 与 Batches） | /v1/files、/v1/batches | JSON；上传文件为 multipart。异步批处理，见[批处理](#批处理files-与-batches) |

每个档位（spec）的 API contract（接口契约）声明该部署可用的操作和 endpoint（接口路径）。两个入口的检查范围不同：

- 控制台试验场（`/api/v1/playground/v1/*`）按 contract 限定，不在其中的路径返回 404。例外是[分词](#分词tokenize)的 `/v1/tokenize`、`/v1/detokenize`：它们不属于 contract，试验场与公网 `/v1` 一样提供（server 发压的评测经试验场取引擎的分词器）。
- 公网 `/v1` 不做 contract 检查，只按 `model` 选副本并转发；引擎不支持的路径由引擎自己返回（通常是 404）。命中 callable 模板声明的路由时，按路由改写上游路径，见[部署地址](#部署地址)。

视频异步任务还提供 `GET /v1/videos/{id}`、`GET /v1/videos/{id}/content` 和 `DELETE /v1/videos/{id}`。

## 部署地址

除共享的 `/v1`，每个部署还有一个按路径寻址的地址：`/serve/<服务名>/<路径>`（[ADR 0139](../adr/0139-template-declared-routes-and-deployment-address.md)）。路径的第二段就是部署的服务名，网关据此选部署，请求不需要再带模型名；服务名里有 `/` 时写成 `%2F`（`/serve/Qwen%2FQwen3-8B/v1/chat/completions`）。

- 部署地址下可以调用 `/v1/...`，处理与共享地址完全一样，相当于给每个部署一个独立的 OpenAI base URL（`base_url = http://<server>/serve/<服务名>/v1`）。其中 `/v1/models`、`/v1/key`、`/v1/files`、`/v1/batches` 是平台自己的接口，在部署地址下也由平台应答（与 `/v1` 相同），不转给引擎。
- 部署地址下还可以调用 callable 模板在 [`api.routes`](inference-catalog-spec.md#apiroutescallable-引擎的自带接口) 里声明的自带接口，路径与原服务一致：`POST /serve/bianque/api/v4/bianque-inference`。`path` 在 `/v1/` 下的路由，在共享地址上也可用，这时按模型名（`X-GPUWorks-Model` 头或 `?model=`）选部署。
- 声明路由上的请求按原样转发：网关不读也不改请求体和回复（`model`、`priority`、`kv_transfer_params` 等字段原样送达，服务自己的 4xx/5xx 错误也原样返回），照常选副本、在拿到上游响应前重试、记账、留请求记录，token 用量记为未知。为了能重试，请求体会先缓存（受请求体上限约束，见[配置](configuration.md)），不是边收边转。
- 路径不存在或方法不对的请求，在选副本、唤醒休眠部署之前就被拒绝。
- 认证、租户与 key 的部署范围与 `/v1` 相同。

部署地址的错误：

| 情形 | 状态码 | 码 |
|---|---|---|
| `/serve/` 后没有服务名，或服务名后没有路径 | 404 | `ROUTE_NOT_FOUND` |
| 服务名在 key 所在租户里不存在 | 404 | `MODEL_NOT_FOUND` |
| 路径既不在 `/v1/` 下，也不是部署声明的路由 | 404 | `MODEL_ROUTE_NOT_EXPOSED` |
| 路由不接受该方法 | 405，带 `Allow` 头 | `METHOD_NOT_ALLOWED` |

`/serve/` 与 `/v1` 一样属于网关功能：按功能分开监听时，它只在网关地址上应答（见[配置](configuration.md)的 `listen.gateway`）。

```bash {tab="curl" group="gateway-sdk" value="curl"}
curl -sS "http://192.0.2.10:8800/v1/chat/completions" \
  -H "Authorization: Bearer $GPUWORKS_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"qwen3","messages":[{"role":"user","content":"Hello!"}]}'
```

```python {tab="Python (OpenAI SDK)" value="python"}
from openai import OpenAI

client = OpenAI(
    base_url="http://192.0.2.10:8800/v1",  # 或 http://192.0.2.10:8800/serve/qwen3/v1
    api_key="gw-...",
)
resp = client.chat.completions.create(
    model="qwen3",
    messages=[{"role": "user", "content": "Hello!"}],
)
print(resp.choices[0].message.content)
```

```javascript {tab="Node.js (OpenAI SDK)" value="node"}
import OpenAI from "openai";

const client = new OpenAI({
  baseURL: "http://192.0.2.10:8800/v1", // 或 http://192.0.2.10:8800/serve/qwen3/v1
  apiKey: "gw-...",
});
const resp = await client.chat.completions.create({
  model: "qwen3",
  messages: [{ role: "user", content: "Hello!" }],
});
console.log(resp.choices[0].message.content);
```

## 副本选择与重试

多副本部署默认使用 least-request（优先选择请求较少的副本）：网关在内存候选表中按本网关正在向各副本转发的请求数（在途请求数）选择副本，并参考近期有效的引擎排队数/KV 使用率，对排队较多或 KV 使用率达到阈值的副本降低选择优先级（软惩罚）。

- 连接级失败时，请求仍可重放才会换副本重试。
- 已经收到上游响应（包括 5xx）时，不会重试。
- 实例休眠、启动中或 rank 非 0 不可服务时，返回 503，并保留重试语义。
- server 正常停止时，正在等休眠部署唤醒的请求返回 503 `SERVER_RESTARTING`，带 `Retry-After: 10`，重发即可。

部署可以通过管理 API `PUT /api/v1/deployments/{id}/routing` 选择 `least_request`、`prefix_affinity` 或 `failover`。前缀亲和优先读取 `X-GPUWorks-Affinity-Key`，也支持从 chat messages、prompt 或 input 提取稳定 key；该请求头不会转发给引擎。

## 批处理（Files 与 Batches）

网关支持 OpenAI 的 Batch API：用 `POST /v1/files`（`purpose=batch`）上传 JSONL 文件，用 `POST /v1/batches` 创建任务，再用 `GET /v1/batches/{id}` 查询进度，从 `GET /v1/files/{id}/content` 取输出文件和错误文件。已支持的路由有：

- Files：`POST /v1/files`、`GET /v1/files`、`GET /v1/files/{id}`、`GET /v1/files/{id}/content`、`DELETE /v1/files/{id}`。
- Batches：`POST /v1/batches`、`GET /v1/batches`、`GET /v1/batches/{id}`、`POST /v1/batches/{id}/cancel`。

任务里的 `chat/completions`、`completions`、`embeddings` 请求按 `body.model` 走和普通请求相同的网关路径，计入用量和请求记录，不支持流式。这两组路由和其余 `/v1` 路由一样用 API key 鉴权，错误按 OpenAI 格式返回。步骤和示例见[运行批处理任务](../how-to/batch-api.md)，对象与错误码见 [REST API 全量路由](api.md#batches批处理任务)。

## 分词（tokenize）

`POST /v1/tokenize` 与 `POST /v1/detokenize` 按请求体的 `model` 选部署与副本，和其他 `/v1` 请求一样走 API key 鉴权、模型名改写、休眠/启动中的 503 与连接级重试，但转给引擎的根路径 `/tokenize`、`/detokenize`（vLLM 只在根路径提供，SGLang 根路径与 `/v1` 都有）。请求与回复原样转发，形状是引擎自己的，例如 vLLM：

- `/tokenize` 收 `prompt`，或 `messages`（可带 `add_generation_prompt`，缺省 `true`、`chat_template_kwargs`），另有 `add_special_tokens`、`return_token_strs`；回复 `{"count", "max_model_len", "tokens", "token_strs"}`，`token_strs` 不要时为 `null`。
- `/detokenize` 收 `tokens`（整数数组），回复 `{"prompt": "..."}`。
- 引擎的校验错误（400）与模型不存在（404，`{"error": {"message", "type": "NotFoundError", "param": "model", "code": 404}}`）原样返回。

控制台试验场的 `/api/v1/playground/v1/tokenize`、`/api/v1/playground/v1/detokenize` 规则相同，另外遵守试验场的实例固定头 `X-GPUWorks-Instance`。

分词不是推理流量：不计入网关的请求数、耗时与在途数，不留请求记录，不更新部署的最近请求时间，也不导出 trace。只接受 POST，其他方法网关回 405（带 `Allow: POST`）。根路径 `/tokenize` 归控制台，网关不接管。

每个部署可以关掉分词转发：创建时 `tokenize_enabled: false`，或 `PUT /api/v1/deployments/{id}/tokenize`（见 [API 参考](api.md)）；默认开启。关掉后网关直接回 404（`deployment <model> does not expose POST /v1/tokenize: tokenize is turned off for it`），不联系引擎。开关随网关路由表生效，不重启实例。vLLM、SGLang 以外的引擎未必提供分词接口，届时请求收到引擎自己的错误。

## 请求优先级

请求的优先级由网关决定：按 API 令牌绑定的优先级类，以及客户端用请求头 `X-GPUWorks-Priority-Class: <名称>` 在令牌允许范围内的指定；批处理请求使用任务创建时选的类，通过 `/v1/batches` 创建的任务固定为 `batch` 类。名称不存在时返回 400 `PRIORITY_CLASS_UNKNOWN`，令牌的三种策略（包括「固定」）都是如此；不带令牌的匿名访问不看这个请求头。响应头 `X-GPUWorks-Priority-Class` 给出请求实际使用的类。

部署开启了请求优先级时，网关把类的数值按引擎方向写进请求体的 `priority`；否则把已有的 `priority` 改为 `0`。客户端自带的 `priority` 字段和 `X-Vllm-Priority` 请求头都不会到达引擎，无论模型写在请求体、`?model=` 还是 `X-GPUWorks-Model` 里，也无论请求体声明的 Content-Type；声明为 JSON 或文本的请求体须为 UTF-8 编码，否则返回 400。详见[请求优先级](../explanation/request-priority.md)。

响应头 `X-GPUWorks-Priority-Scheduling` 说明引擎是否按这个类调度了请求：接收请求的实例是带着优先级调度启动的、请求走生成路径且网关写入了引擎的 `priority` 时为 `on`，其他情况（部署没有开启、实例启动时没带上、`/v1/tokenize` 等辅助接口、网关不改写的请求体如 multipart 上传）为 `off`。网关在选定实例时写这个头；连接失败后换副本重发只发往调度方式与第一次选定的实例相同的副本，所以这个值总是说明实际接收请求的实例。

### 令牌信息

`GET /v1/key` 返回调用它的 API 令牌的令牌信息，供放在 GPUWorks 前面的网关在转发之前判断该怎么带优先级请求头、繁忙声明对哪些模型起作用。鉴权、令牌范围与匿名访问的处理同 `/v1/models`；其他方法返回 405 `METHOD_NOT_ALLOWED` 并带 `Allow: GET`。它不是推理流量：不计入网关请求数，不留请求记录，从路由表与优先级类快照回答，不读部署表。

```json
{
  "object": "key",
  "features": ["priority_scheduling_header", "busy_reject"],
  "priority": {
    "own": {"name": "normal", "value": 0},
    "ceiling": {"name": "critical", "value": 40},
    "reachable": [
      {"name": "critical", "value": 40},
      {"name": "high", "value": 20},
      {"name": "normal", "value": 0},
      {"name": "low", "value": -20},
      {"name": "batch", "value": -40}
    ]
  },
  "models": [
    {"id": "qwen3-8b", "priority_scheduling": "all", "busy_reject": true}
  ]
}
```

| 字段 | 含义 |
|---|---|
| `features` | 本 server 支持的网关能力，只增不减。`priority_scheduling_header`：响应带 `X-GPUWorks-Priority-Scheduling`；`busy_reject`：认 `X-GPUWorks-If-Busy`，见[繁忙婉拒](#繁忙婉拒) |
| `priority` | 令牌的优先级绑定；不带令牌的匿名访问为 `null` |
| `priority.own` | 不带 `X-GPUWorks-Priority-Class` 时请求使用的类 |
| `priority.reachable` | 请求头能用到的全部类（含 `own`），按数值从高到低 |
| `priority.ceiling` | 请求头指定了不在 `reachable` 里的类时实际使用的类。策略为「固定」或「只降不升」时等于 `own` |
| `models` | 令牌有权调用的模型，与 `/v1/models` 的 `id` 相同，按名字排序 |
| `models[].priority_scheduling` | 运行中的副本里按优先级调度的有多少：`all`、`some` 或 `none`（没有运行中的副本也是 `none`） |
| `models[].busy_reject` | 带繁忙声明的请求在模型繁忙时会不会被婉拒：令牌能调用的该模型的部署都不是 PD 分离或多机部署，且每个运行中的副本的运行位已知（启动参数写明了并发序列上限、数据并行规模为 1）时为 `true`；没有运行中的副本时为 `false` |

调用方解析一个类只用一条规则：在 `reachable` 里就按它，否则按 `ceiling`；网关的策略逻辑不必在调用方重写。字段只增不改，调用方应忽略不认识的字段。没有这个接口的旧版本 server 把它当作没写模型的模型请求，带有效令牌时返回 400 `MODEL_REQUIRED`：调用方把 404，以及 400 且 `error.code` 为 `MODEL_REQUIRED`，都当作「该版本不提供」，401、403 当作令牌无效或无权，其他失败当作暂时读不到。类与令牌绑定的改动生效时间同请求本身（见[请求优先级](../explanation/request-priority.md)）。

### 繁忙婉拒

有别处可以改投的调用方（例如放在 GPUWorks 前面的网关）可以在模型请求上带 `X-GPUWorks-If-Busy: reject`，声明「忙就别排队」：GPUWorks 判断当前接不了这个请求时，立即返回 429 `MODEL_BUSY` 并带 `Retry-After: 1`，调用方可以马上改投；判断接得了就照常转发。不带这个头，或取值不是 `reject`，行为与今天完全相同。这个头不会转给引擎。

```json
{"error": {"message": "every replica of qwen3-8b is busy and the request asked not to wait; send it again later, elsewhere, or without X-GPUWorks-If-Busy", "type": "invalid_request_error", "code": "MODEL_BUSY", "param": null, "params": {"model": "qwen3-8b"}}}
```

调用方只按状态码与 `error.code` 识别婉拒，不要匹配 `message`，也不要依赖下面的口径：口径会随版本变准，语义不变。

当前的口径：网关在选副本并占位的同一时刻判断，两个并发请求不会同时拿到最后一个空位。副本的运行位是实例启动参数里明确写出的并发序列上限（vLLM `--max-num-seqs`、SGLang `--max-running-requests`）；副本上本请求要排在其后的在途请求数达到运行位，就算没有空位：按优先级调度的副本只数优先级不低于本请求的（引擎会先运行本请求，更低的不算），其他副本按到达顺序运行，所有在途请求都算。部署的路由策略（`least_request`、`prefix_affinity`、`failover`）首选的副本没有空位而别的可选副本有时，请求落到有空位的副本；所有可选副本都没有空位才婉拒。

以下情况不婉拒，照常转发或按原有规则处理：

- 有运行中的副本的启动参数没有写明并发序列上限（GPUWorks 不猜引擎的默认值），或写明了数据并行规模大于 1：这样的部署 `models[].busy_reject` 为 `false`，即使那个副本正在排空或所在节点离线、可选的只剩写明了上限的副本，也不婉拒；
- PD 分离部署、多机部署；
- 部署在休眠或唤醒中：照常等唤醒或返回 503 `MODEL_ASLEEP`；
- 连接失败后换副本重发、被抢占后重放的那一次；
- `/v1/tokenize` 等辅助接口与试验场的请求（声明被丢弃）。

婉拒计入部署网关请求数的 429 一类，不留请求记录，不更新部署的最近请求时间。让部署参与婉拒的步骤见[上游网关接入](../explanation/request-priority.md#上游网关接入)，设计取舍见 [ADR 0083](../adr/0083-busy-rejection-for-upstream-gateways.md)。多个 server 时每个 server 只数自己转发的在途请求，结果是该婉拒时可能没婉拒，不会误拒。[令牌信息](#令牌信息)的 `features` 含 `busy_reject` 表示 server 认这个声明，`models[].busy_reject` 说明哪些模型会婉拒。

## Trace context

追踪上下文用于把**同一次调用在不同系统中的记录关联起来**。例如，请求经过上游网关、GPUWorks 和推理引擎时，可以据此查出哪一段耗时或失败。GPUWorks 会为每个转发请求自动建立追踪上下文；普通推理调用不需要手工填写这些信息。

### 追踪标识与请求 ID

| 名称 | 含义与用途 |
|---|---|
| trace / trace id | 一次完整追踪及其标识。上游网关、GPUWorks 和引擎沿用同一个 trace id，才能在追踪系统中关联各自的记录 |
| span | 追踪中的一段操作。例如，GPUWorks 转发请求是一段，引擎处理请求是另一段；父子关系表示哪段操作调用了下一段 |
| 请求 ID / `X-Request-ID` | GPUWorks 为本次请求分配的标识，通过响应头返回，也与 trace id 一起保存在请求记录中。用于在平台内查找请求；跨系统关联使用 trace id |

客户端传入的 `X-Request-ID` 不会替换 server 分配的请求 ID。

### 如何接上调用方的追踪

系统之间通过 W3C 请求头传递追踪上下文：`traceparent` 携带 trace id、调用方的 span id 和采样标记；`tracestate` 携带追踪系统的附加信息。采样标记用于表达该追踪是否被选中记录。

| 调用方的请求 | GPUWorks 的处理 |
|---|---|
| 带合法的 `traceparent` | 沿用 trace id，以调用方的 span 为父创建网关 span，并沿用调用方的采样决定与 `tracestate` |
| 未带 `traceparent`，或其值不合法 | 新建一个 trace 和网关 span |

因此，Higress、Kong、LiteLLM 等上游网关开启 W3C 上下文传播后，GPUWorks 的处理记录就可以接入同一次追踪。

GPUWorks 转发给引擎时，会更新 `traceparent`，让引擎知道这次调用来自哪一个 span，并继续传递有效上游上下文中的 `tracestate`（重复头合并并去除首尾空白，超过 512 字节时丢弃）：

- 普通转发、重试，以及 PD 分离部署的 decode 请求，都以网关 span 为父。
- PD 分离部署把提示词计算（prefill）和后续内容生成（decode）交给不同实例。顺序交接时，网关另建 `pd.prefill` 子 span，发给 prefill 实例的请求以它为父；并发交接的 prefill 请求仍以网关 span 为父。
- 引擎启用 OpenTelemetry（OTel，例如 vLLM 的 `--otlp-traces-endpoint`）后，才能生成引擎自己的 span，并按上述父子关系接入追踪。

网关新建的 trace id 为 16 字节：前 6 字节保存建立追踪时的 Unix 毫秒时间，后 10 字节随机。它同时设置 Trace Context Level 2 的 random 位，表示最右侧 7 字节符合随机性要求。设计依据见 [ADR 0046](../adr/0046-gateway-request-traces.md)；PD 子 span 见 [ADR 0047](../adr/0047-pd-request-breakdown.md)。

导出到外部追踪系统见[导出请求 trace 到 OpenTelemetry](../how-to/export-request-traces.md)；在控制台按 trace id 或请求 ID 查找请求见[查看指标与检索日志](../how-to/monitor-and-logs.md#2-看请求视图与请求分布)。

## 用量（usage）

`usage` 是引擎在响应中提供的用量统计。对文本生成请求，它通常记录输入、输出各使用了多少 token。token 是模型处理文本的计数单位，不等同于字数或字符数。

| 常见字段 | 含义 |
|---|---|
| `prompt_tokens` | 输入提示词的 token 数 |
| `completion_tokens` | 生成内容的 token 数 |
| `total_tokens` | 输入与生成内容的 token 总数 |
| `prompt_tokens_details.cached_tokens` | 输入中命中缓存、无需重复计算的 token 数；它是输入 token 的一部分，不额外加到总数中 |

具体返回哪些字段取决于引擎。网关通常原样转发 `usage`，下面几种情况有额外处理。

### 流式请求如何获取用量

流式响应会分多次发送生成内容，用量统计可能作为流末尾的一个独立事件返回。**平台需要记录用量，但客户端不一定请求了这个事件。**

网关仅在以下条件全部满足时，自动向引擎索取用量：

- 引擎是 vLLM 或 SGLang。
- 接口是 `/v1/chat/completions` 或 `/v1/completions`。
- 请求体是网关可读取的 JSON，且设置了 `stream: true`。
- 客户端没有设置 `stream_options`。

满足条件后，网关在转发的请求中补上 `"stream_options":{"include_usage":true}`。引擎返回用量时，网关先记录统计，再从响应流中移除因此增加的独立 usage 事件，客户端不会额外收到这个事件。

如果客户端希望在响应流中收到用量，可在请求体中加入以下字段：

```text
"stream_options": {"include_usage": true}
```

只要客户端已经设置 `stream_options`（包括设置为 `null` 或 `include_usage: false`），网关就不再自动补充或覆盖它；是否返回用量由引擎按客户端的设置处理。

### Messages 与 Responses 的用量

Anthropic Messages（`/v1/messages`）与 OpenAI Responses（`/v1/responses`）请求原样转发。网关不往请求里加任何字段，因为这两个协议的流式响应也总带 usage；网关只从回复里读取平台自己的统计。

输入统一记为**总输入**：

| 协议与引擎返回字段 | 总输入 token 数 | 缓存命中 token 数 |
|---|---|---|
| Responses | `input_tokens` | `input_tokens_details.cached_tokens` |
| Messages 带 `cache_read_input_tokens` / `cache_creation_input_tokens`（vLLM） | `input_tokens` 仅为未命中部分；总输入为这三个字段之和 | `cache_read_input_tokens` |
| Messages 不带这两个缓存字段（SGLang） | `input_tokens` | 未知 |

Messages 流式的输入取自 `message_start`，输出取自最后的 `message_delta`（SGLang 最后的 `message_delta` 只有输出）。只有 Responses 报告思考 token 数（`output_tokens_details.reasoning_tokens`）。

结束原因归一成 chat 的写法：`max_tokens`，或状态为 `incomplete` 且原因是 `max_output_tokens`，记为长度截断；`end_turn` 与 `completed` 记为正常完成。vLLM 在截断时仍发 `response.completed`，因此以其中 response 的 `status` 为准。

### PD 分离部署的缓存命中数取自哪里

PD 分离将输入提示词计算和后续生成交给不同实例。vLLM 顺序交接成功时，prefill 实例先计算提示词，再把计算结果（KV）交给 decode 实例继续生成内容。decode 把收到的 KV 全部算作缓存命中，因此它报告的 `cached_tokens` 等于整个提示词长度，不能用来判断 prefill 阶段实际复用了多少缓存。

**顺序交接模式 `vllm-nixl-ucx`、`vllm-ascend-mooncake-hccl`、`vllm-mooncake` 使用 prefill 实例报告的缓存命中数。** 例如，输入有 1,036 个 token，prefill 实际命中缓存 512 个；即使 decode 报告命中 1,036 个，网关返回的 `cached_tokens` 仍为 512，表示有 512 个输入 token 直接复用了 prefill 的缓存结果。

| 情况 | 返回的 `cached_tokens` |
|---|---|
| 顺序交接成功，prefill 回复提供了缓存命中数 | 用 prefill 的值替换 decode 回复中的 `prompt_tokens_details.cached_tokens` |
| prefill 回复未提供该值 | 保留 decode 的值 |
| 请求降级，由 decode 独立完成输入计算和内容生成 | 保留 decode 的值 |
| SGLang 并发交接 | 保留 decode 的值 |

替换只影响这个缓存命中数，`usage` 其他字段仍来自 decode。网关原地改写数字，数字变短时补空格，保持 `Content-Length` 不变；新值需要的位数超过原值时不改写。客户端、平台请求记录、网关计数和导出的 trace 使用同一个数。

## 错误

网关自己给出的错误（转发前的拒绝、到引擎的连接失败）都是 OpenAI 形状，`code` 是稳定的 UPPER_SNAKE 码：

```json
{"error": {"message": "no deployment serves model qwen", "type": "not_found_error", "code": "MODEL_NOT_FOUND", "param": "model", "params": {"model": "qwen"}}}
```

| 字段 | 用途 |
|---|---|
| `message` | 英文说明；不要靠匹配这段文字写处理分支 |
| `type` | OpenAI 错误类型：`invalid_request_error`、`authentication_error`、`permission_error`、`not_found_error`、`server_error` |
| `code` | 稳定的错误码，按它区分原因 |
| `param` | 错误针对的请求字段，没有时为 `null` |
| `params` | 填进 `message` 的取值，供客户端本地化；没有时省略 |

每个 `/v1` 响应（包括转发前就被拒绝的请求）都带 `X-Request-ID`。引擎自己的错误响应在安全时原样转发，形状是引擎的；Files 与 Batches 按 OpenAI 的格式与小写码返回，见 [REST API 全量路由](api.md#batches批处理任务)。

| `code` | 状态 | `type` | `param` | 含义 |
|---|---|---|---|---|
| `INVALID_API_KEY` | 401 | `authentication_error` | — | 缺少 API key 或 key 无效 |
| `USER_DISABLED` | 403 | `permission_error` | — | key 有效，但它所属的账号已停用；管理员重新启用后照常可用 |
| `TENANT_DISABLED` | 403 | `permission_error` | — | key 有效，但它所属的账号的租户已停用；平台管理员重新启用租户后照常可用 |
| `MODEL_ACCESS_DENIED` | 403 | `permission_error` | `model` | 这个 API key 无权调用该模型（`params.model`）：key 所在租户的部署提供它，但都在 key 的范围之外 |
| `MODEL_REQUIRED` | 400 | `invalid_request_error` | `model` | 请求没有指定 `model` |
| `PRIORITY_CLASS_UNKNOWN` | 400 | `invalid_request_error` | — | 请求头 `params.header`（`X-GPUWorks-Priority-Class`）里的名称不是任何优先级类；令牌的每种策略都拒绝，不转发、不唤醒休眠的部署 |
| `REQUEST_BODY_INVALID` | 400 | `invalid_request_error` | — | 请求体无法读取（如 multipart 缺 boundary、不是 JSON 对象），`params.detail` 说明原因 |
| `REQUEST_TOO_LARGE` | 413 | `invalid_request_error` | — | 请求体超过上限（`params.max_bytes`） |
| `METHOD_NOT_ALLOWED` | 405 | `invalid_request_error` | — | 该路由只接受 `params.method`（如 `GET /v1/tokenize`），响应带 `Allow` |
| `CHAT_INPUT_UNREADABLE` | 400 | `invalid_request_error` | `messages` | 无法校验对话输入的媒体类型 |
| `MODEL_INPUT_MODALITY_UNSUPPORTED` | 400 | `invalid_request_error` | `messages` | 模型不接受这种输入（`params.modality`、`params.supported`） |
| `MODEL_NOT_FOUND` | 404 | `not_found_error` | `model` | key 所在租户没有部署提供该模型名（别的租户的部署不算） |
| `MODEL_ROUTE_NOT_EXPOSED` | 404 | `not_found_error` | — | 部署的 contract 不提供该路由（试验场） |
| `TOKENIZE_DISABLED` | 404 | `not_found_error` | — | 部署关闭了分词转发 |
| `ROUTE_NOT_FOUND` | 404 | `not_found_error` | — | 这个监听地址不提供 `/v1`（只开了控制台或 agent 功能） |
| `INSTANCE_NOT_FOUND` | 404 | `not_found_error` | — | 固定的实例不存在 |
| `INSTANCE_MODEL_MISMATCH` | 404 | `not_found_error` | `model` | 固定的实例不提供该模型 |
| `MODEL_BUSY` | 429 | `invalid_request_error` | — | 请求带了 `X-GPUWorks-If-Busy: reject`，而模型 `params.model` 当前接不了；带 `Retry-After: 1`，改投别处或稍后重发，见[繁忙婉拒](#繁忙婉拒) |
| `MODEL_ASLEEP` | 503 | `server_error` | — | 部署在睡眠；唤醒部署 `params.deployment_id`，或等定时唤醒、排队中的唤醒；可能带 `Retry-After` |
| `INSTANCE_ASLEEP` | 503 | `server_error` | — | 固定的实例所属部署在睡眠 |
| `INSTANCE_NOT_RUNNING` | 503 | `server_error` | — | 固定的实例没有在运行 |
| `INSTANCE_OFFLINE` | 503 | `server_error` | — | 固定的实例所在节点离线 |
| `MODEL_NOT_READY` | 503 | `server_error` | — | 没有可连接的运行实例；检查部署状态和节点连接，不能仅据此判断引擎仍在启动 |
| `MODEL_NODE_OFFLINE` | 503 | `server_error` | — | 实例在运行且未休眠，但所在节点的 agent 当前没有连接，且 30 秒内没有心跳（单机、非 PD 部署在没有已连接副本时，会先等正在重连的节点重连）；检查节点连接，引擎本身无需重启 |
| `DEPLOYMENT_START_FAILED` | 503 | `server_error` | — | 部署已停止重试启动，查看部署列表 |
| `DISTRIBUTED_NOT_READY` | 503 | `server_error` | — | 多机部署没有副本的全部 rank 都在在线节点上运行 |
| `DISTRIBUTED_LEADER_OFFLINE` | 503 | `server_error` | — | 多机部署的 rank 0 所在节点离线 |
| `PD_PLACEMENT_UNREADABLE` | 503 | `server_error` | — | PD 部署的放置信息无法读取 |
| `PD_PREFILL_UNAVAILABLE` | 503 | `server_error` | — | 没有 prefill 实例能接收请求（`params.reason`），带 `Retry-After: 2` |
| `PD_DECODE_UNAVAILABLE` | 503 | `server_error` | — | PD 部署有 prefill 实例能接收请求（运行中、未休眠、所在节点已连接，且不在两种排空之中：放置里已没有它的单元、等待移除的排空，以及休眠前网关的排空），而 decode 单元都已用完重试次数、没有实例：不会再有 decode 实例启动，查看该部署的 decode 实例并重试。decode 实例还没创建（如节点仍在接收模型）、处在两次重试之间或正在启动时回 `MODEL_NOT_READY`，在休眠或唤醒中回 `MODEL_ASLEEP`。有多个 prefill 实例时，只要有一个能接收请求就按上面判断，其余的离线不影响；没有 prefill 实例在已连接的节点上时回 `MODEL_NODE_OFFLINE`；唯一的 prefill 实例在排空时回 `MODEL_NOT_READY` |
| `WAKE_REQUEST_ENDED` | 503 | `server_error` | — | 等待唤醒期间客户端断开 |
| `SERVER_RESTARTING` | 503 | `server_error` | — | server 正在停止，带 `Retry-After: 10`，重发即可 |
| `SERVICE_UNAVAILABLE` | 503 | `server_error` | — | 请求带了 key，但 server 此刻读不到 key 的记录（如控制面数据库正在换 leader），无法校验；key 可能有效，带 `Retry-After: 2`，重发即可，见[认证](#认证) |
| `UPSTREAM_UNAVAILABLE` | 502 | `server_error` | — | 到引擎的隧道或连接失败（`params.detail`） |
| `DATA_LANE_UNAVAILABLE` | 503 | `server_error` | — | 节点数据通道断开，5 秒内没重连，带 `Retry-After: 2`，可重试 |
| `INSTANCE_UNAVAILABLE` | 503 | `server_error` | — | 实例在请求途中停止或重启，带 `Retry-After: 2`，可重试 |
| `UPSTREAM_REJECTED` | 引擎的状态 | 按状态 | — | 引擎的错误体过大或可能回显输入时，网关改写为这个码，`params.detail` 是截短后的引擎原文 |
| `EXTERNAL_*` | 400/404/500/502 | 按状态 | — | 试验场外部模型的错误：`EXTERNAL_ROUTE_UNSUPPORTED`、`EXTERNAL_MODEL_INVALID`、`EXTERNAL_MODEL_NOT_FOUND`、`EXTERNAL_ENDPOINT_INVALID`、`EXTERNAL_KEY_UNREADABLE`、`EXTERNAL_REQUEST_INVALID`、`EXTERNAL_UPSTREAM_UNAVAILABLE` |
| `INTERNAL_ERROR` | 500 | `server_error` | — | 网关内部出错 |

## Playground

模型列表只展示已部署且声明了推理 API 操作的模型；全局设置中的外部模型供 AI 助手使用，不自动加入试验场。

已部署模型可从管理 JWT 保护的 `/api/v1/playground/v1/*` 调用。

外部模型名形如 `external:<config-id>:<model>`，仅允许 chat completions。外部 endpoint key 在 server 端加密解密后转发，不写入浏览器或实例环境。

## 差异与排查

网关不模拟 OpenAI 的全部产品接口，具体能力以 spec contract 和 `GET /api/v1/playground/openapi.json` 为准。

| 状态码 | 检查项 |
|---|---|
| 401 `INVALID_API_KEY` | 先检查 `Authorization: Bearer <key>`。完全不带 key 时，确认是否真的需要匿名访问（见[认证](#认证)）；`/v1` 默认拒绝一切不带 key 的请求 |
| 403 `USER_DISABLED` | key 所属的账号已停用；请管理员在账号管理里重新启用，key 不用换 |
| 403 `TENANT_DISABLED` | key 所属的账号的租户已停用；请平台管理员在租户页重新启用，key 不用换 |
| 404 `MODEL_NOT_FOUND` / `MODEL_ROUTE_NOT_EXPOSED` | 检查 `model` 名称；试验场还要看 contract |
| 503 | 按 `code` 看[错误](#错误)：睡眠、启动中、节点离线或数据通道重连 |
| 502 `UPSTREAM_UNAVAILABLE` | 查看 tunnel 和引擎日志 |

流式 SSE 与二进制（例如 WAV）按原始 content type 转发，不截断响应。
