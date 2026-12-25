# ADR 0114: 管理 API 的请求体严格解码，按路径报字段问题；agent 发来的请求体豁免未知键；单机钉卡是取卡的池

日期：2026-12-03 · 状态：已接受（已实施，GWKS-548、GWKS-596、GWKS-582、GWKS-589；2026-12-04 修订由 GWKS-720 实施）。本 ADR 补记已经落地的契约，规则正文见 [API 约定](../reference/api-conventions.md#请求体)；产品负责人 2026-11-30 决定不提供过渡开关，2026-12-01 选定单机钉卡规则（决策 7）。

2026-12-04 修订（GWKS-720，已实施）：`container_overrides` 不再是开放字段，按 `deploy.ContainerOverrides` 逐层严格解码，见文末 2026-12-04 修订。

## 背景

在这次改动之前，大约 60 个写接口各自解码请求体，接口没声明的键被静默丢掉：

- 部署创建用部署表单自己的字段名（`pd_mode`、`pd_roles`）要求 PD，存下来的却是一个普通部署（GWKS-543）。
- 部署的 `placement` 是 `map[string]any`。`placement.nnodes` 这类不接受的键被存下或丢掉，读不懂的 `tp`/`pp`（`0`、`-2`、`1.5`、`"2"`）按未设置处理，以 1 运行（GWKS-582、GWKS-589）。
- `quick_params.tensor_parallel_size` 在参数字典里没有对应行（这个 flag 由适配器按 `placement.tp` 写），被静默丢掉。
- 部署编辑本来就拒收未知键，却把它报成「请求体不是合法 JSON」，看不出是哪个键（GWKS-548）。

客户端一旦依赖「多写的键会被忽略」，以后就收不紧了；而服务端一旦拒收，旧客户端就要改。所以这是一个不可逆的契约取舍，记在这里。

## 决策

1. **一个解码入口。** 管理 API 的 JSON 写请求体都经 `internal/server/api/request_body.go` 的 `decodeJSONBody` / `decodeJSONBodyAs` 读，每个接口的差别只写在 `jsonBody`（上限、是否可空、自己的整体错误码、是否来自 agent）里。手工读请求体的处理器数量由 `scripts/arch-constraints.txt` 的 `api_raw_request_body_reads` 预算约束，只降不升。

2. **不接受未知键。** 请求里有接口没声明的键，任意层级，回 400 `REQUEST_FIELD_UNKNOWN`，不静默丢掉，也不当成请求体不是 JSON。
   - `params.field` 是键在请求体里的路径：对象键用 `.` 连接，数组元素写成 `[i]`，例如 `deployment.wake_on_request`、`roles.prefill.units[0].node`。
   - 接口声明的字段按大小写不敏感比较，与 `encoding/json` 的解码一致。
   - 同一请求里有多个未知键时，只报按键名排序后的第一个，同一个请求每次报的都是同一个。

3. **类型不对的值按路径报。** 回 400 `REQUEST_FIELD_TYPE`，`params.field` 是路径，`params.expected` 是该处应有的 JSON 类型（`string`、`number`、`boolean`、`array`、`object`）；要整数却给了小数时为 `integer`。

4. **同一个键写两次拒收，不取后一个。** 回 400 `REQUEST_FIELD_DUPLICATE`，`params.field` 是第二次出现的路径，任意层级都查。接口声明的字段按决策 2 的大小写不敏感规则比较（`tp` 与 `TP` 是同一个字段）；map 的键（如 `container_overrides.env` 的变量名）与开放字段里的键按原样比较。取后一个值是 `encoding/json` 的默认行为，但两份不同的值说明客户端自己就不一致，静默取一个会让服务端执行一份客户端没想要的请求。

5. **开放字段由接口自己判断；放错位置的键说出该写在哪里。**
   - 类型为 `any`、`map[string]any` 或 `json.RawMessage` 的字段（如部署的 `quick_params`、`container_overrides`）是开放的，解码器不检查里面的键（`container_overrides` 已改为按具名类型解码，见 2026-12-04 修订）。
   - 接口认出一个放错位置的键时，回 400 `REQUEST_FIELD_MISPLACED`，`params.field` 是它在请求里的路径，`params.use` 是应写的字段，例如 `quick_params.tensor_parallel_size` → `placement.tp`、`quick_params.served_model_name` → `served_name`；如果该操作有专用接口，`params.use` 给出其 HTTP 方法与路径，例如 `PUT /api/v1/deployments/{id}/yield-policy`。
   - 有具名类型的子对象（如 `placement.Document`）逐层按决策 2 到 4 读，路径一直写到出问题的那一层。

6. **只有请求严格，存量数据按原样读。**
   - 已存的行不按新规则重新校验：读的时候按原样解析，草稿（`GET /deployments/{id}/draft`）只回显字段的实际含义（例如 `planning.StoredPlacementDocument`），所以一条旧行的草稿原样写回仍被接受。
   - 编辑比较的是含义，不是列里的原文：一次什么都没改的编辑不产生变更。
   - 响应里的只读与派生字段（`id`、`created_at`、`sleep_wakes_on_request`、`sleep_held` 等）不属于任何写请求，原样回写会作为未知键拒收。按「读出 → 修改 → 写回」设计的接口，读接口返回的就是写请求的形状，例如草稿的 `deployment` 与编辑请求的 `deployment` 是同一个类型。

7. **单机钉卡是各副本取卡的池，不是预留。** 决策 5 让 `placement.tp`/`pp` 有了类型，才能判断度数与钉的卡是否相符（`planning.CheckPinnedParallelism`，创建、评估与编辑共用）：
   - 多机部署：TP×PP×DP 必须等于每台节点钉的卡数 × 节点数，否则一部分钉的卡空着。
   - 单机部署：一个副本的 TP×PP×DP 不超过钉的卡数即可（required ≤ pinned），多钉的卡可以备用。这些卡能放几个副本，由 `PINNED_GPUS_TOO_FEW` 判断（GWKS-572）。
   - 不相符时回 400 `PLACEMENT_PARALLEL_CARDS_MISMATCH`，`params.field` 为 `placement.tp`。自动放置与 PD（各角色自带度数与钉卡）不在此列。
   - 没有选「钉的卡数必须是一个副本所需卡数的整数倍」：整除并不能防止卡空着（钉 4 张、tp 1、1 个副本照样通过）；它会拒收合理的备用钉卡（钉 3 张时多数模型只能用 tp 1）；而 GWKS-589 的真正问题是 required > pinned，本规则同样拒收。

8. **请求体大小有上限。** 通用上限 1 MiB。个别接口另设上限并写在 [API 参考](../reference/api.md)里，例如评测创建 15 MiB（装导入的数据集；数据集导入的回答控制在这个上限减 256 KiB 以内，导入得了的数据集就一定能用于创建）。超限回 413；不是合法 JSON、拼接了多个值、要求请求体却没给，回 400 `FIELD_INVALID`，`params.field` 为 `body`。个别开关类接口对这种整体问题回自己的码，字段层面的问题仍按决策 2 到 4 回答。

9. **agent 发来的请求体豁免未知键与重复键。** `/kube/enroll`、`/slurm/enroll`、`/slurm/gpu-nodes` 以 `jsonBody{FromAgent: true}` 读：未知键忽略，不查重复键，类型不对照样按路径拒收。新版 agent 可能连到旧版 server，带上 server 还不认识的字段；拒收会让升级必须先升 server，否则节点接入就断了。管理客户端与 server 同版本发布（控制台由 server 自己提供），没有这个问题。

10. **不提供过渡开关。** 不做 Kubernetes `fieldValidation=Warn` 那样「只告警不拒收」的模式（2026-11-30 决定）。同一版本里所有已知的客户端（控制台、`ui/src`、`cmd`、agent、AI 助手、文档示例、端到端与 L4 测试、企业仓库）都已核对，发送了被拒键的客户端在同一改动里改掉；一个开关会让「请求是否被照做」取决于部署配置，回到这次要消除的不确定性。

11. **码的分工。** 这次契约变化让五个旧码的一部分情况改由 `REQUEST_FIELD_*` 报出，剩下的情况仍由旧码报，所以五个码都还在用：

    | 码 | 改为 `REQUEST_FIELD_*` 的情况 | 仍是旧码的情况 |
    |---|---|---|
    | `EXPERIENCE_INVALID` | `enabled` 不是布尔值 → `REQUEST_FIELD_TYPE` | 缺失、`null`、JSON 损坏 |
    | `UPDATE_AUTO_CHECK_INVALID` | 同上 | 同上 |
    | `USAGE_REPORT_INVALID` | 同上 | 同上 |
    | `IMAGE_VERSION_PATCH_INVALID` | 未声明的键（启动字段）→ `REQUEST_FIELD_UNKNOWN` | JSON 损坏 |
    | `NODE_CONNECTION_DIAGNOSTICS_INPUT` | 任何字段（如 `url`）→ `REQUEST_FIELD_UNKNOWN` | 损坏、拼接或超限的请求体 |

    `REQUEST_FIELD_*` 是 server 内的码，在 `internal/server/messages` 声明并带 en/zh 文案（ADR 0067）。以后新加的字段规则（`container_overrides`、`quick_params` 按字典校验、编辑并入部署）沿用这些码与同一套路径文法，不另起码。

## 取舍

- **严格 vs 宽松（Postel 原则）。** 宽松让客户端写错键时请求照常成功、但没被照做，GWKS-543 与 GWKS-589 都是这样漏过去的。严格的代价是客户端多写一个键就失败，所以错误必须指出是哪个键（决策 2 到 5），客户端改一次就好。
- **自写的 walker vs `encoding/json` v2。** v2 有 `RejectUnknownMembers`、大小写敏感匹配与拒收重复键，但还没进标准库。现在的实现用 `json.Decoder.DisallowUnknownFields` 解码，被拒时再按目标类型遍历一遍原文（`walkJSONFields`），得到出问题的路径；解码成功后再扫一遍原文查重复键（`duplicateJSONField`）。v2 进入标准库后可以替换实现，只要决策 2 到 5 的码与路径不变；注意 v2 默认大小写敏感，替换时要保留决策 2 的大小写不敏感比较，否则就是契约变化。
- **agent 豁免 vs 一律严格。** 见决策 9。豁免只放过未知键与重复键，类型错误仍拒收，因为类型不对的值 server 读不懂，忽略它就是猜。

## 后果

- 写回读接口的整份响应（包括只读字段）的客户端会被拒收，要改成只写请求的形状。控制台的部署编辑本来就用草稿，不受影响。
- 新的写接口经同一个入口解码，不需要自己处理未知键；放错位置的键需要接口自己声明（决策 5）。
- 文档：规则正文在 [API 约定](../reference/api-conventions.md#请求体)，各接口另设的上限与整体错误码在 [API 参考](../reference/api.md)。

## 修订（2026-12-04）：`container_overrides` 按具名类型严格解码

背景：决策 5 把 `container_overrides` 和 `quick_params` 一起列为开放字段，解码器不检查里面的键。但 `container_overrides` 的每个键都由 `deploy.ContainerOverrides` 声明，不像 `quick_params` 那样由参数字典决定。所以挂载行写成 `readonly`、写一个不存在的 `volumes`，请求照常成功，挂载却按可写挂上，或者干脆没挂（GWKS-720）。类型不对的值（`env` 的值写成数字、`read_only` 写成 `"yes"`）倒是被拒收了，创建与编辑回的却是不带码、不带路径的 `BAD_REQUEST`，评估则把它报成 `FIELD_INVALID`，归到 `extra_args` 或 `container_mount_rows` 名下。

1. **按具名类型逐层读。** `container_overrides` 按 `deploy.ContainerOverrides` 解码，`extra_mounts[i]` 按 `deploy.ContainerMount` 解码，规则同决策 2 到 4，路径从请求体的根写起：
   - 未声明的键回 `REQUEST_FIELD_UNKNOWN`，例如 `container_overrides.volumes`、`container_overrides.extra_mounts[0].readonly`；
   - 类型不对回 `REQUEST_FIELD_TYPE` 并带 `params.expected`，例如 `container_overrides.env.FLAG` 为 `string`，`container_overrides.extra_mounts[0].read_only` 为 `boolean`；
   - 写两次回 `REQUEST_FIELD_DUPLICATE`。`env` 的变量名按决策 4 原样比较。

   部署编辑的请求体把部署包在 `deployment` 下，路径相应地以 `deployment.` 开头。`quick_params` 仍是开放字段，按参数字典判断，不受这条修订影响。

2. **认得出的放错位置的键说出该写在哪里。** 接口认出的放错位置的键回 `REQUEST_FIELD_MISPLACED` 和 `params.use`（决策 5），不报成 `REQUEST_FIELD_UNKNOWN`：严格解码先查放错位置的键，再查未知键。GWKS-574 声明的 `container_overrides.mounts` → `container_overrides.extra_mounts` 和 `extra_mounts[i].storage` → `extra_mounts[i].host_path` 就是这样的键，严格解码保留这两条映射。

3. **存量行按原样读，草稿只回显含义（决策 6）。**
   - 已存的 `container_overrides` 列不重新校验。读的时候跳过未声明的键：这些键当初就没有生效，现在也不生效。
   - 草稿只回显 `deploy.ContainerOverrides` 声明且有含义的字段，所以一条旧行的草稿原样写回时会被接受。
   - 编辑比较的是含义。一次没改 `container_overrides` 的编辑不产生变更，也不改写这一列。
   - 已存的行里已经有 `volumes`、`readonly` 这类键，所以实现时要用存量数据测试三件事：草稿里没有这些键；草稿原样写回不产生变更，也不改写这一列；评估、创建与编辑对同一个请求回同一个码和同一条路径。

4. **评估、创建与编辑共用一次解码。** 三个入口经 `deployment` 包里同一个函数把请求里的 `container_overrides` 读成 `deploy.ContainerOverrides`：
   - 评估把问题作为字段错误返回（200，`ok: false`），`field` 为上面的路径；
   - 创建与编辑回 400，码和参数与评估相同。

   不再有哪个入口用 `encoding/json` 的报错原文回答这一类问题。
