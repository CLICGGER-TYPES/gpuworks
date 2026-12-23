# ADR 0133: AI 助手、MCP 与平台令牌按路由的影响等级放开写操作；助手有四种权限模式，需要确认的改动无状态地交给用户确认

日期：2026-12-07 · 状态：已接受

## 背景

AI 助手一直只读：模型经提问者身份读平台 API（`call_api`），需要改什么只能写成建议，由用户自己去控制台操作。这样拉起一个模型、调一组参数，要在助手和控制台之间来回很多次，而助手已经算清楚了该改什么。

平台令牌（[ADR 0041](0041-platform-api-tokens-and-mcp.md)）只有 `read`（GET 与 MCP）和 `write`（与登录相同）两级，MCP 的工具全部只读。想让外部代理调部署参数，只能发一个能删节点、改凭据的 `write` 令牌；而 `read` 令牌连 `/evaluate` 这种什么都不改的预演都调不了。

助手一旦能写，读到的日志、事件和模型输出都可能带着诱导它执行操作的文本（提示注入）；只读时最坏是答错，可写时最坏是删掉别人的服务。

## 决策

1. **每条写路由有一个影响等级**，在 `internal/server/api/route_effects.go` 逐条登记，`TestEveryWriteRouteHasAnEffect` 保证路由清单里的每条非 GET 路由都已登记、表里没有不存在的路由：
   - `read`：不改任何状态。GET/HEAD/OPTIONS，以及预演、探测、测试与估算类 POST（`/evaluate`、`preflight`、`preview`、`probe`、`test`、`estimate`、`doctor`、连接诊断）。由 query 决定是否预演的路由单列（`PUT /deployments/{id}?dry_run=1`）。
   - `recoverable`：改了状态，但之后的请求能原样改回，且不丢数据、不产生费用、不削弱安全。如部署的启停、重启、休眠、唤醒、副本数、编辑与创建，模型下载与同步，评测，节点标签与调度状态。
   - `irreversible`：其余全部。删除、卸载、升级、云主机的租用、退租、开关机与变配，凭据、账号与安全配置（含签发节点或集群接入凭据），决定流量与镜像从哪里走的拉取代理和镜像源规则，会把数据发到平台之外的配置。
   拿不准的一律记为 `irreversible`；表里没有的非 GET 路由（扩展路由）按 `irreversible` 处理。
2. **平台令牌三种范围**：`read`（读操作，含 `read` 等级的预演）、`recoverable`（再加可恢复操作）、`write`（所有操作，原有含义不变）。中间件 `tokensWithinScope` 按请求匹配到的路由及其 query 判定，越界时 `read` 令牌回 `PLATFORM_TOKEN_READ_ONLY`，`recoverable` 令牌回 `PLATFORM_TOKEN_RECOVERABLE_ONLY`（参数 `scope`、`effect`）。DTO 上的可操作字段按动作所含路由中最高的等级投影。只能用登录会话的路由（`sessionOnly`）照旧拒绝所有令牌。
3. **两个工具分开读写**：`call_api` 只做 `read` 等级的请求（GET 与预演 POST/PUT），永远不改东西；`change_api` 做其余写操作。`search_api` 同时列出写路由，并标出 `[read]`、`[recoverable]` 或 `[irreversible]`。助手另有一张写操作保留表 `assistantKeptWrites`，不论模式与令牌都不经工具调用：凭据与账号（含签发节点、Kubernetes 与 Slurm 集群接入凭据的 `POST /nodes`、`POST /kube/clusters`、`POST /slurm/clusters`）、插件、平台安全与对外发送数据的配置、拉取代理与镜像源规则、server 的监听、升级与重启、SSH 与节点连接、助手与 MCP 自身、playground 代理，以及只能用登录会话的路由（`TestSessionOnlyWritesAreKeptFromTheAssistant` 守护）。这些只在控制台里做，或用范围够的令牌直接调 REST API。
4. **助手四种权限模式**，随每次提问传入（`permission_mode`），控制台记住用户的选择、缺省 `confirm`；API 调用不带时为 `read_only`，保持原有行为。改动都以提问者身份执行，受其角色约束：
   | 模式 | 代码 | read | recoverable | irreversible |
   |---|---|---|---|---|
   | 禁止执行修改操作 | `read_only` | 执行 | 不提供 `change_api` | 不提供 `change_api` |
   | 所有修改需确认 | `confirm` | 执行 | 待确认 | 待确认 |
   | 允许自动执行可恢复命令 | `auto_recoverable` | 执行 | 执行 | 待确认 |
   | 允许所有命令 | `auto_all` | 执行 | 执行 | 执行 |
5. **确认是无状态的**。待确认的 `change_api` 调用不执行，记入本次回答的待确认列表（SSE `action` 事件，非流式回答的 `pending`）。一轮里有改动待确认时，本轮工具调用结束后模型不再拿到工具，只写一段说明，回答随之结束。用户确认后，控制台在同一线程里发一次追问，带上 `confirm_actions`。server 逐条重新判定、执行，失败即停，后面的记为未执行；结果作为模型自己的 `change_api` 调用与工具结果放进对话，模型接着做。server 不保存待确认状态，控制面多成员时也不需要会话粘连。
6. **让模型少申请**：系统提示写明当前模式。确认模式下要求先读、先预演，把任务需要的全部改动按执行顺序在同一轮提出，一张卡片一次确认，不在正文里求许可，也不一条一条地提。一轮最多待确认 5 条，`confirm_actions` 最多 5 条。同一轮的多个 `change_api` 按模型给出的顺序逐个执行或挂起，不并发（读工具仍并发）。
7. **MCP**：令牌范围达到 `recoverable` 时才列出 `change_api`，标注 `readOnlyHint: false, destructiveHint: true`，由 MCP 客户端按自己的规则确认。server 不再另设确认，令牌范围在每个请求的中间件处把关。用户愿意时，用 `write` 令牌经 MCP 删除也可以。
8. **审计**：每次非预演的写请求记 slog `ai api write`（用户、方法、路由、影响等级、状态）；`ai answer` 记录模式、确认执行与待确认的条数。不新增表。

9. **提示只在需要时给，不常驻上下文**。复杂的写接口靠三层：API 参考里少数接口那一行的开头写两三句**要点**（模型从 `search_api` 读到，结果只显示前 600 字），由测试核对要点里的字段与最小请求（`TestDeployKeyPointsHoldForTheRoute`）。为让最小请求 `{"model_id": N}` 预演与创建一致，单机的创建与评估请求不写 `placement_mode` 且不指定节点时按自动放置（此前这样的请求评估能预览、创建却要求 `node_uuid`）；多机仍须写明；请求体有未知键时，`REQUEST_FIELD_UNKNOWN` 带上 `params.accepted` 与 `params.did_you_mean`（修订 [ADR 0114](0114-management-request-body-contract.md) 的报文，所有调用方受益）；助手的请求被 400 拒绝时，工具结果附上该接口请求体的键与 JSON 类型，由处理函数实际解码的类型反射得到、不另维护，同一回答里每个接口只附一次。系统提示只多一句部署的做法。

## 取舍

- **按路由登记，而不是按动作（[ADR 0101](0101-action-authorization.md)）**：同一个动作下常常同时有可恢复和不可恢复的路由（`deployments.update` 里有删除调度项，`clusters.manage` 里有移除集群），按动作分级会把它们拉平。代价是一张 255 行的表，新路由要多登记一处，由完备性测试提醒。
- **待确认的改动由客户端带回**：不在 server 上保存「待确认」，确认请求里的改动由客户端原样送回，server 重新判定、以提问者身份执行。客户端本来就能以同一身份直接调这些路由，带回改动不会扩大权限；省掉的是一张待确认表、它的过期清理，以及多成员间的路由。代价是客户端可以改写待确认内容再确认，但效果与它直接调 API 相同。
- **保留表不随模式放开**：`auto_all` 也不能经工具签发凭据、改安全设置或升级 server。这些操作即使用户愿意，也不应由一段被日志诱导的模型输出触发。代价是这类操作仍要用户自己去控制台。
- **预演对 `read` 令牌放开**：这改变了 ADR 0041 中「`read` 令牌只能 GET」的边界。预演与探测不改状态，只读的自动化正需要它们；有的探测会连到节点或外部服务（连接诊断、凭据测试），属于检查，不是修改。
- **不设平台级的模式上限**：模式只决定改动是否要用户确认，权限仍是提问者的角色，`auto_all` 也越不过角色。需要时再加管理员可设的上限，作为新的设置项单独决定。

## 验证

- `internal/server/api/route_effects_test.go`：路由清单完备、query 预演、失败即按 `irreversible` 处理、三种令牌范围的放行矩阵与拒绝报文、助手写入口的判定与以提问者身份执行、MCP 按令牌范围列出 `change_api` 并由范围把关。
- `internal/server/api/testdata/route_answers.golden` 增加 `recoverable_token` 一列。
- `internal/server/aihelper/changes_test.go`：四种模式的判定、`change_api` 的执行、挂起与拒绝、一轮的挂起上限、`call_api` 只做预演、挂起后回答收尾、确认后的改动先执行并在失败处停下、流式的 `action` 事件。
- `internal/server/app/aiservice_changes_test.go`：模式进入系统提示与工具列表，挂起的改动以事件流出，确认后执行并把结果交还模型。

## 补充（2026-12-09）：交出凭据或打开会话的 GET 不算读（GWKS-1020）

背景：决策 1 把 GET 一律算作 `read`。有三处 GET 并不是读，所以 `read` 令牌也能拿到：
- 终端 `GET /nodes/{uuid}/terminal` 升级为 WebSocket，打开节点或容器的 root shell。
- `GET /kube/clusters/{uuid}/manifest` 和 `GET /slurm/clusters/{uuid}/setup` 交出集群的接入令牌。
- 集群列表、Slurm 列表和节点详情里也有带凭据的字段，同样会交给 `read` 令牌：前两者是 apply、verify、setup、check、remove、uninstall 命令，节点详情是节点令牌（也就是 agent 的身份）和安装命令。

决策（定义变更）：

1. **终端只接受登录会话**：挂在 `sessionOnly` 下，平台令牌（`write` 也一样）一律回 `403 PLATFORM_TOKEN_NOT_ALLOWED`。此前 `write` 令牌能开终端，这是行为变化。
2. **交出凭据的 GET 登记影响等级**：`route_effects.go` 的 `credentialReads` 表把上面两条登记为 `irreversible`，GET 只有不在表里时才算 `read`。理由：拿到接入令牌的人能往平台接入机器，之后的请求撤不回，符合决策 1「拿不准的一律记为 `irreversible`」。所以 `read` 和 `recoverable` 令牌都拿不到，前者回 `PLATFORM_TOKEN_READ_ONLY`，后者回 `PLATFORM_TOKEN_RECOVERABLE_ONLY`。动作的影响等级（DTO 投影所用）把这类 GET 一并算进去。`GET /slurm/clusters/{uuid}/script` 不登记：脚本里的令牌已经换成占位符。
3. **带凭据的字段按 `Claims.Offers` 投影**：
   - 集群与 Slurm 条目的命令字段，看调用方是否被提供 `clusters.manage`；
   - 节点详情的 `token`、`install_command`，看是否被提供 `nodes.access`。

   这两个动作都含不可恢复的路由，所以只有 `write` 令牌和登录会话能拿到，其余字段不变。返回条目的写接口同样按此投影：`recoverable` 令牌改条目时，响应里没有 apply 命令。
4. **守护**：
   - `TestEveryUpgradingRouteTakesOnlyASession` 从源码里找出调用 `websocket.Accept` 的处理器（经包内函数间接调用的也算），它挂载的路由必须拒绝所有平台令牌，或登记了影响等级。
   - `TestNoGETHandsANarrowTokenACredential` 用 `read` 和 `recoverable` 令牌遍历路由清单里的每条 GET（`{uuid}` 换成夹具里每个实体），响应里出现节点令牌、集群接入令牌或 SSH 密码与私钥就失败。新加的路由不用登记也会被检查。

   不在范围内：流式响应（SSE、日志跟随）前半秒之后写出的内容；企业版的扩展路由，由企业版按同样做法补。

## 补充（2026-12-10）：动作的影响等级逐条登记，不再从路由推导（GWKS-1021）

背景：决策 2 让 DTO 上的可操作字段和控制台清单的 `actions` 按「动作所含路由中最高的等级」投影，补充（2026-12-09）的决策 2 又把交出凭据的 GET 算进去。推导只看核心路由里的非 GET 路由和 `credentialReads`，有三处算低了，结果 `read` 与 `recoverable` 令牌被提供了它们一发请求就会被拒的动作：
- 方法为 `*` 的路由被跳过：`playground.use` 只挂在 `* /playground/v1/*` 上，推导成 `read`，而请求按路由判定时它的 POST 是 `irreversible`。
- 路由看不出动作做了什么：`nodes.terminal` 的终端只接受登录会话，`batches.submit` 的 `/v1` 路由不在核心路由里，`apikeys.manage_all` 只由处理器在请求的一部分上检查。
- 还没有路由的动作（`tenants.manage`、`held_actions.*`、`audit.read`、`audit.verify`）一律推导成 `read`。

请求按路由判定（`tokensWithinScope`）不受影响，这些令牌本来就拿不到这些操作；错的是提供给它们的东西。

决策（定义变更）：

1. **每个动作在 `internal/server/api/action_effects.go` 登记影响等级**，DTO 的可操作字段、控制台清单的 `actions` 与 `Claims.Offers` 都读这张表，替代决策 2「按动作所含路由中最高的等级投影」和补充（2026-12-09）决策 2 的最后一句。表里没有的动作按 `irreversible` 处理。
2. **登记的等级不低于它的核心路由**：方法为 `*` 的路由按 GET 和 `route_effects.go` 为同一路径登记的每个方法计算，交出凭据的 GET 按 `credentialReads` 计算。与路由相同的不写理由；高于路由的、没有核心路由的，在行里写明理由。
3. **没有自己路由或路由看不出的动作**，按决策 1「拿不准的一律记为 `irreversible`」：
   - `irreversible`：`playground.use`（推导的等级被纠正，不需理由）、`nodes.terminal`、`batches.submit`、`apikeys.manage_all`、`tenants.manage`、`held_actions.decide`、`held_actions.collect`、`held_actions.cancel`。
   - `read`：`batches.read_all`、`audit.read`、`audit.verify`、`held_actions.read`。
   等待中的路由上线时，按决策 2 核对：路由比登记的高就必须调高。
4. **行为变化**：`read` 与 `recoverable` 令牌不再被提供上面八个 `irreversible` 动作（控制台清单的 `actions`，以及按这些动作投影的 DTO 字段）。登录会话与 `write` 令牌不变；请求的放行矩阵不变。
5. **守护**：
   - `TestEveryActionHasADeclaredEffect`：词表里每个动作都有一行，表里没有词表外的动作。
   - `TestDeclaredActionEffectsAreNotBelowTheirRoutes`：按决策 2 逐条核对，`/v1` 批处理的写路由所对应的动作不能是 `read`。
   - `TestActionsBeyondTheirRoutesAreIrreversible`：上面的名单手写一份，把某行调回 `read` 就会失败。
   - `TestConsoleManifestActionsStayWithinTheTokensScope`：清单对每个动作的提供与按登记等级判定的结果一致，原先为这几个动作留的豁免删去。

## 补充（2026-12-22）：部署启动配置里的密钥跟随编辑权

背景：部署者会把密钥写进部署（环境变量里的 `HF_TOKEN`、参数里的 `--api-key`）。实例与部署详情、编辑草稿、另存为模板的导出都把它们原样返回，按决策 1 这些请求都算读，所以 `read` 令牌拿得到。

决策：

1. **能编辑部署的调用方读到原值，其他调用方读到遮盖后的值**：环境变量只给名字，值一律遮盖，不看名字或内容像不像密钥（部署者给变量起的名字不可靠，如 `MY_CRED`）；写在 `docker_args`、命令与脚本里的环境变量值同样遮盖，判断不了的脚本整段遮盖（`internal/server/deploy/env_hide.go`）；启动参数等其他内容按名字与格式识别密钥。命令日志、诊断信息收集仍只按名字识别。判定是动作 `deployments.update` 加令牌作用域达到 `PUT /deployments/{id}` 的等级，每个请求只判一次（`internal/server/api/launch_secrets.go`）。不用 `Claims.Offers`：`deployments.update` 登记为 `irreversible`（它还包含删除定时计划），按它判定，能提交编辑的 `recoverable` 令牌反而读不到要送回的草稿。
2. **编辑草稿不遮盖，直接拒绝**：`GET /deployments/{id}/draft` 在 `credentialReads` 中登记为 `recoverable`，动作改为 `deployments.update`。因此补充（2026-12-09）里「登记的两条都是 `irreversible`」不再是全部：表里的等级由拿到内容能做什么决定，草稿与送回它的编辑同级。
3. **导出模板时点名环境变量按编辑判定**：`POST /deployments/{id}/catalog-template` 仍是 `read`，`include_env` 非空时由处理器拒绝；不点名的导出对 `read` 令牌开放，参数里的密钥与环境变量的值遮盖，只保留与推理模板目录中相同、调用方本来就读得到的值；有遮盖时结果不可保存。
4. **AI 助手与 MCP 按不能编辑处理**：它们读到的内容会发给模型，与用户的角色和令牌作用域无关；点名环境变量的导出回 `ASSISTANT_LAUNCH_SECRETS_REFUSED`。
5. **下载诊断信息收集按编辑判定**：`GET /diagnostics/bundles/{id}/download` 在 `credentialReads` 中登记为 `recoverable`。收集里的部署与实例记录写入时就遮盖密钥，但之前留下的收集没有。
6. **实例日志在节点上遮盖，不看调用方**：引擎启动时会打印自己的参数，所以 agent 在容器输出离开节点之前，把该实例启动配置里的密钥值写成 `<redacted>`；所有路径（实时查看、历史、入库、移除前的最后几行、失败原因引用的行）用同一份遮盖（`internal/agent/engine/log_mask.go`）。按值而不是按格式替换，普通日志和模型输出才不会被误改，每行也只需扫描一遍；只有引擎打印启动参数的那一行另按参数名遮盖。不在 server 读取时遮盖，因为那样原值仍会入库。不覆盖的情况列在 [API 参考](../reference/api.md#启动配置里的密钥)。

验证：`TestNoGETHandsANarrowTokenACredential` 用环境变量（其中一个名字看不出是密钥）与 `--api-key` 的标记值询问每个 GET；`launch_secrets_test.go` 按路由核对 `read`、`recoverable`、`write` 令牌与登录会话的线上内容。
