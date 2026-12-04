# ADR 0121: 推理容器的 CPU 与内存上限是带类型的启动事实：部署 > 模板 > 站点默认（按卡） > 不限，由运行时执行，执行不了的节点在调度时拒绝

日期：2026-12-04 · 状态：提议中（GWKS-291；产品负责人 2026-12-04 认可设计备忘中的全部建议）

## 背景

推理容器今天启动时不带 CPU 与内存上限。共用一台主机的站点（GWKS-291 的站点）要求每个服务的容器不能占满主机。

- agent 的容器描述 `runtime.WorkloadSpec`（`internal/agent/runtime/runtime.go`）里与主机资源有关的只有 `ShmBytes`，以及原样交给 `docker run` 的 `DockerArgs`。
- 用户今天可以把 `--cpus`、`--memory` 写进部署或模板的 `docker_args`：`managedDockerOptions`（`internal/server/deploy/docker_args.go`）不拦它们，docker 与 nerdctl 照样传下去。server 不知道这个值，预览、休眠检查、OOM 说明都看不到它；kube 驱动不认识这两个选项，整个启动被拒绝（`internal/agent/runtime/kube/podspec.go` 的 `translateDockerArgs`）。
- kube 驱动给每个 Pod 写死 `requests: cpu 500m, memory 1Gi`，不写 CPU 与内存的 `limits`。
- udocker（runveil，基于 ptrace 的 PRoot）与 macOS 的 host 运行时没有 cgroup，执行不了任何上限。
- server 已经在若干地方按主机内存做判断：CPU KV 层在 `/dev/shm` 里（`deploy.launchShmBytes`），L1 休眠把权重搬进主机内存并按节点可用内存拒绝（`planning.L1HostMemoryRefusal`），容器被 OOM 杀掉时上报 `CONTAINER_OOM_KILLED`。加了内存上限之后，这几处都要把上限算进去。
- 平台已有「启动用到 agent 才提供的能力，老 agent 就在调度时拒绝」的规则（`planning.launchAgentCapabilities`、`agentCapabilityRefusal`，原因码 `agent_capability_missing`）。
- 宿主机的 CPU 与内存预留（ZStack Cloud 一侧，GWKS-292）是另一张单。它需要知道 gpuworks 的服务用多少，本 ADR 给出这个数，但不决定预留怎么做。

## 决策

1. **CPU 与内存上限是两个独立的、带类型的启动事实。**
   - CPU 以毫核计（`cpu_millis`），落到 CFS 配额，不是绑核；内存以字节计（`memory_bytes`），是 cgroup 硬上限。
   - 两者各自解析：模板可以只写内存、不写 CPU。
2. **来源与优先级：部署 > 模板 > 站点默认 > 不限，先写了值的那一层生效。**
   - 部署：运维对这个服务的决定。
   - 模板规格：模板作者对引擎所需的说明，例如 CPU KV 层大的模板写 64 GiB。
   - 站点默认：**按卡**给出（每卡多少毫核、每卡多少字节），乘以实例的卡数。用 dGPU 分到半张卡的实例按一张卡计：这个默认值管的是宿主机一侧的进程，它们不随卡被切分而变少。不占卡的实例同样按一张卡计（卡数取 `max(卡数, 1)`），站点默认不会因为乘以零而变成「不限」。
   - 都没写：不限。容器创建时不带 `--cpus` 与 `--memory`，与今天相同。
   - 部署层与模板层用同一组取值：`0` 表示没写、沿用下一层，`-1` 表示**明确不限**、不再沿用下一层，正数是值。运维因此能让一个服务不受模板或站点默认的限制。控制台把它显示成「沿用 / 不限 / 指定值」三选一，不显示原始取值。
   - 站点值是**默认值，不是上限**：部署或模板写了更大的值照样生效。站点上限不在本 ADR 内；以后要加，单独作为一条设置，在解析之后检查，超过就以码拒绝，不悄悄压低。
   - 本 ADR 不设按节点的默认值。「这台主机有多少归 gpuworks」是 GWKS-292 宿主机预留要回答的问题，不在这里另开一个节点级的设置。
3. **解析只有一处，结果连同来源记在实例的启动快照里。**
   - 在 `deploy.ResolveLaunch` 里、与 `launchShmBytes` 并列解析，预览、创建、编辑与控制器都看同一个结果。
   - 解析结果与来源（`deployment` / `template` / `site_default` / `none`）写进 `proto.ResolvedLaunch`，随实例已有的启动快照（`instances.spec`）保存，不另开列。新字段零值不写出（`omitempty`），没有上限的实例的快照与今天逐字节相同，快照比较不因本 ADR 而变化。
   - 站点默认改了之后，正在运行的实例要等下次创建容器才用上新值。只有**实例详情**显示「当前以 X 运行，下次启动用 Y」：X 取自快照，Y 由 server 在这次详情请求里按部署、模板与站点设置各读一次、用纯函数乘该实例的卡数算出。实例列表只显示快照里的值，不逐实例重新解析。
4. **server 在解析时按已知的需求检查上限。**
   - **拒绝下限 = CPU KV 层 + `cpu_offload_gb`**。两者都由引擎整块写入：CPU KV 层在 `/dev/shm` 的 tmpfs 里，`cpu_offload_gb` 在进程的匿名内存里，都计入容器的内存 cgroup。内存上限低于它就**拒绝**，码 `CONTAINER_MEMORY_LIMIT_BELOW_LAUNCH_NEED`，参数是上限、下限与两个组成部分。容器若照常启动，会在加载阶段被 OOM 杀掉。
   - `/dev/shm` 大小（`launchShmBytes` 的结果）已经包含 CPU KV 层，下限里不再加它，免得把 KV 层算两次。`--ipc=host` 时 `launchShmBytes` 返回 0，但 KV 层写在主机的 `/dev/shm` 里，tmpfs 的页仍计入写它的进程所在的 cgroup，所以下限照样包含 KV 层。
   - 内存上限低于「下限 + `/dev/shm` 余量（`launchShmBytes` 结果减去 KV 层，给 NCCL 与 torch IPC 用，按实际写入计费）+ 引擎档案里的进程开销」时**警告**，码 `CONTAINER_MEMORY_LIMIT_TIGHT`。经页缓存加载权重可以回收，只会变慢，不计入。
   - CPU 上限低于引擎需要的核数（与现有 W10 同一个算法：API server 数 + DP + 卡数，有 DP 时再加一）时**警告**，码 `CONTAINER_CPU_LIMIT_BELOW_ENGINE_NEED`。核少了引擎照样能起，只是慢，所以不拒绝。
   - 容器被 OOM 杀掉而且实例快照里有内存上限时，server 渲染 `CONTAINER_OOM_KILLED` 的说明时从快照取上限，作为参数 `memory_limit_bytes`，说明写成「在内存上限 X 处被杀，请调高上限」。码不变，agent 不新增上报字段：快照就是这个容器启动时用的值。
5. **不给容器交换空间：`--memory-swap` 等于 `--memory`。** docker 的默认是给上限两倍的交换空间，推理引擎被换出时延迟会失控，而且这时的「上限」也不再是运维写的那个数。
6. **驱动按带类型的字段执行，server 不往 `DockerArgs` 里写选项。**
   - `runtime.WorkloadSpec` 增加 `Resources ResourceLimits{CPUMillis, MemoryBytes}`，零值表示不限；agent 在 `toWorkloadSpec` 里从 `ResolvedLaunch` 拷贝。
   - docker 与 nerdctl 写 `--cpus=<毫核/1000>`、`--memory=<字节>`、`--memory-swap=<字节>`。
   - kube 写 `resources.limits.cpu` 与 `resources.limits.memory`；`requests` 仍是今天的 `500m` / `1Gi`，但不超过上限。
   - udocker 与 host 什么都不写，也不会收到带上限的启动（决策 7）。
   - 驱动里没有厂商分支，也不比较驱动名（[接入一个新的加速卡厂商](../dev/add-accelerator-vendor.md)「评审规范」）。
7. **执行不了上限的节点，在调度时以 agent 能力拒绝。**
   - 静态的一半：`runtime.DriverInfo` 增加 `ResourceLimits bool`。docker、nerdctl、kube 为真，udocker 与 host 为假。
   - 运行时的一半：可选接口 `runtime.ResourceLimitProber`，由 docker 与 nerdctl 实现，读各自的 `info`，判断是否支持内存上限与 CFS 配额（rootless 需要 cgroup v2 并委派了 cpu 与 memory 控制器）。
   - 两半都成立时，agent 在 hello 里声明能力 `proto.CapLaunchResourceLimits = "launch.resource_limits"`；不成立时声明原因码，作为 hello 里与 `Caps` 并列的带类型字段：`RESOURCE_LIMITS_RUNTIME_UNSUPPORTED`（驱动本身不支持）或 `RESOURCE_LIMITS_CGROUP_UNAVAILABLE`（探测失败）。原因码跟能力一样只放在 hub 的会话里，不落库：离线节点不接受启动，下次 hello 会重新上报。
   - 启动的上限不为零时，`launchAgentCapabilities` 列出这个能力；节点没有声明它，就由现有的 `agentCapabilityRefusal` 以 `agent_capability_missing` 拒绝，原因码放进参数。老 agent 没有能力也没有原因码，按「agent 版本太老」拒绝。调度器不加新路径。
   - 不选「在执行不了的节点上去掉上限照常启动、只给警告」：那样跑起来的容器与预览里显示的不同，正是能力规则要防止的。
   - 节点 DTO 增加 `container_resource_limits: {status: supported | unsupported | unknown, code}`，由 server 算出。
8. **`docker_args` 不再能写这些选项；迁移后存量里一个都不留。**
   - `--cpus`、`--cpu-quota`、`--cpu-period`、`--memory`、`-m`、`--memory-swap`、`--memory-reservation` 加入 `managedDockerOptions`，码 `DOCKER_ARG_USE_RESOURCE_FIELD`。否则同一个上限会有两个来源。
   - `--cpuset-cpus` 照样允许：绑核（NUMA 放置）是另一回事，不是配额。
   - 存量必须清干净：部署的 `container_overrides` 在每次解析启动时都会重新校验（`ResolveEffectiveCommand` → `ContainerOverrides.Validate` → `ValidateDockerArgs`），模板规格的 `docker_args` 在目录校验里也过 `ValidateDockerArgs`。迁移若留下任何一个被管理的选项，这个部署升级后下一次解析启动（重启、滚动、扩副本）就会失败。所以迁移对部署的 `container_overrides.docker_args` 与模板规格的 `docker_args` 逐个处理：
     - `--cpus=<小数>`：`cpu_millis = round(值 × 1000)`。
     - `--memory`、`-m`：按 docker 接受的写法换算成 `memory_bytes`：纯数字为字节，后缀 `b`、`k`/`kb`、`m`/`mb`、`g`/`gb`、`t`/`tb` 不分大小写、按 1024 进位，允许小数（`1.5g`）。不引入 docker 的解析库；迁移测试的用例取自 docker 对这些写法的实际换算结果。
     - `--cpu-quota` 与 `--cpu-period`：`cpu_millis = quota × 1000 / period`；只有 quota 时 period 取 docker 默认的 100000；只有 period 时没有配额，删除。
     - 同一层既有 `--cpus` 又有 `--cpu-quota` / `--cpu-period`：docker 拒绝两者并用，这样的部署今天起不来；迁移取 `--cpus`，删掉其余并写日志。
     - `--memory-swap`：决策 5 定了不给交换空间，删除并写进迁移日志（部署或模板、名字、原参数）。
     - `--memory-reservation`：软预留只在主机内存紧张时起作用，没有对应字段，也不换算成上限（换算会把软值变成硬上限），删除并写进迁移日志。
     - 解析不了的值：删除并写进迁移日志。docker 本身拒绝这样的 `docker run`，这些部署今天本来就起不来。
     - 迁移只读写这两处的 JSON，不在启动路径上给存量放行，所以校验规则只有一条。
   - 升级不触发滚动：迁移直接改库，不经过编辑与滚动的路径；控制器也不拿启动字段与实例快照比较（它只比较分区字段：`VRAMLimitBytes` 是否大于零、`SMLimitPct`、`PartitionBackend`），启动字段的改动只经编辑后滚动生效。所以不需要给任何比较函数开例外。正在运行的容器保留它今天经 `docker_args` 拿到的同一个上限；被删除的 swap 与软预留在下次创建容器时消失。测试断言迁移之后的一轮对账不替换任何实例。
   - 目录导入（外部导入的模板文件、官方目录）里带这些选项时**拒绝**，码同上，说明里写应改用模板规格的 `cpu_limit_millis` 与 `memory_limit_bytes`；导入不做换算，导入的文件由它的作者改。内置模板里没有这些选项。
9. **持久化：四个带类型的列与一条站点设置，同一个迁移。**
   - `deployments.cpu_limit_millis`、`deployments.memory_limit_bytes`：`BIGINT NOT NULL DEFAULT 0`，取值按决策 2。与 `VRAMLimitBytes` 并列。
   - `inference_specs.cpu_limit_millis`、`inference_specs.memory_limit_bytes`：同上，与 `shm_bytes` 并列。
   - 站点设置键 `container_resources`，值是一个具名类型 `store.ContainerResourcePolicy{CPUPerCardMillis, MemoryPerCardBytes}`，整体读写。
   - 为什么不推导：这三者都是人的决定（运维、模板作者、站点），从任何现有数据都推不出来。
   - 为什么部署的值不放进 `container_overrides` 的 JSON：往已有 JSON 里加键与加列同等对待，省不了什么；而以后按节点汇总上限（GWKS-292，或节点容量准入）要在不解码 JSON 的情况下读它。
   - 迁移在一个事务里加列、加设置类型、执行决策 8 的 `docker_args` 搬移；测试覆盖 schema、版本标记、重复执行幂等、中途注入错误整体回滚，以及旧数据的搬移。
   - 不持久化：节点能否执行（hub 会话）、推出的需求下限、预览里按节点的汇总。
10. **v1 里上限不占节点容量。**
    - 上限是上限，不是预留。调度器不把它算进节点容量，`CPUCores` 与 `MemTotalKB` 不参与放置。
    - 只有请求**按节点身份点名了节点**时预览才算这个和：`node_requirements` 里有节点身份键 `nodelabel.KeyNode`（值是节点 UUID；手动放置就表达为它，多机时是各 rank 点名的节点）。算的节点就是点名的那几个，个数由请求写明，不由匹配结果决定。只用其他标签键的选择器从不算这个和，不论它匹配到几个节点，所以没有要调的上限。对每个点名的节点，节点上已有实例的上限之和加上这一个，与节点的核数、内存比较，超出时警告，码 `CONTAINER_LIMITS_OVERSUBSCRIBE_NODE`。也不对 `eligible_nodes` 逐个计算。
    - 这是**新增的读取**：今天的评估与预览路径不读实例。每个钉住的节点一次按 `node_id` 走索引的实例读取（只取 `spec` 列），从快照解出上限；读的行数等于这几个节点上的实例数，与集群规模无关（1000 节点 / 3000 实例规模约束）。
    - kube 的 `requests` 不随上限上调，kube 的调度行为不变。
    - 按容量准入（需要每个实例的上限成为带类型的列、在节点快照里增量维护每个节点的和、调度器新增原因码）与 GWKS-292 的宿主机预留一起另行设计。本 ADR 提供纯函数 `planning.InstanceResourceLimits(launch)`，给那个设计取数。
11. **多机、PD 与休眠。**
    - 多机：上限按容器计，每个 rank 各自一份；每个 rank 所在节点都要有能力，现有的按组拒绝照样适用；站点默认按该 rank 自己的卡数相乘。
    - PD：prefill 与 decode 从同一个部署和模板解析，上限相同；需求下限按角色各算一次（`/dev/shm` 已按角色解析）。按角色分别覆盖不在 v1。
    - L1 休眠把这个实例的权重份额搬进引擎进程的主机内存，计入内存 cgroup。实例有内存上限时，`ResolveSleepLevel` 增加一条检查：权重份额 + CPU KV 层 + 进程开销超过上限就拒绝 L1，码 `SLEEP_MEMORY_LIMIT_INSUFFICIENT`；自动休眠退回 L2，与 `SLEEP_HOST_MEMORY_INSUFFICIENT` 的处理相同。
    - L2 休眠与唤醒不重建容器，上限不变。改了上限要等下次创建容器才生效，走编辑后滚动的现有路径；不用 `docker update` 在线修改。
12. **API 与控制台只展示 server 算出的值。**
    - 部署创建与编辑请求增加 `container_resources: {cpu_millis, memory_bytes}`，取值按决策 2，在 `deployment` 包里校验，非法值回 `CONTAINER_LIMIT_INVALID`。
    - 预览 DTO 增加 `resources: {cpu_millis, memory_bytes, cpu_source, memory_source, enforced, unenforced_code, floors}`，警告走已有的 `warnings`。来源为 `site_default` 时，值是 server 按这次草稿的卡数算好的具体值。
    - 部署表单的「沿用」一栏显示预览 `resources` 里的值与来源（例如「沿用站点默认：8 核 / 64 GiB」），随每次预览刷新；前端不做「每卡 × 卡数」。部署字典不下发站点默认。
    - 站点默认经已有的设置接口在 `container_resources` 键下读写，设置页显示每卡值。
    - 模板规格 DTO 增加两个字段，目录校验码 `CATALOG_CPU_LIMIT_INVALID`、`CATALOG_MEMORY_LIMIT_INVALID`。
    - 实例 DTO 显示快照里的上限与来源；「下次启动用」只出现在实例详情（决策 3）。
    - 码的归属（ADR 0067）：`RESOURCE_LIMITS_RUNTIME_UNSUPPORTED`、`RESOURCE_LIMITS_CGROUP_UNAVAILABLE` 由 agent 产出、server 读取，放 `internal/proto`；`DOCKER_ARG_USE_RESOURCE_FIELD` 与同类码一起放 `internal/server/deploy/docker_args.go`；`SLEEP_MEMORY_LIMIT_INSUFFICIENT` 与 `SLEEP_HOST_MEMORY_INSUFFICIENT`、`SLEEP_HOST_BACKING_INSUFFICIENT` 一起放 `internal/server/messages/sleep.go`；其余 `CONTAINER_*`、`CATALOG_*` 放 `internal/server/messages`。
    - 每个新码在同一个改动里补 en/zh 文案，路由清单与 DTO 的字面 wire JSON 测试同步更新。
## 取舍

- **带类型的字段，还是认可 `docker_args` 里的 `--cpus` / `--memory`**：后者最便宜，但 server 永远不知道上限，做不了需求检查、休眠检查，也给不了 GWKS-292 数；kube 还要翻译这两个选项。前者多四个列、一个能力、四处驱动改动，换来上限是平台知道的事实。
- **执行不了时拒绝，还是去掉上限照常启动**：拒绝会让只有 udocker 或 macOS 节点的站点无法使用上限；去掉上限会让容器与预览不一致，而且运维以为限住了。选拒绝，原因码说明哪个节点为什么不行。
- **站点值是默认还是上限**：上限更符合「不能占满主机」的字面要求，但会挡住确实需要更多内存的模板。站点目前要的是有一个合理的默认，先做默认；上限以后作为单独的设置补上。
- **按卡还是绝对值的站点默认**：绝对值对 1 卡和 8 卡的实例一视同仁，8 卡实例的宿主进程明显更多。按卡更接近实际需要；模板与部署写绝对值。
- **现在就做容量准入，还是先不占容量**：准入是长期正确的做法，但要新增实例上的事实、节点快照里的增量和、新的调度原因码，还要与一份尚不存在的 GWKS-292 设计对齐。先只做执行与预览警告。

## 后果

- 部署表单的容器一节增加 CPU 与内存两栏（沿用 / 不限 / 指定值）；节点详情显示是否能执行上限及原因；实例时间线在 OOM 时说明是被上限杀掉。
- 文档：部署操作指南说明三层来源与「不限」；[API 参考](../reference/api.md) 增加请求字段与 DTO 字段；失败码参考补新码。
- 迁移：四个列、一条设置、`docker_args` 搬移，见决策 9。
- 老 agent 不声明 `launch.resource_limits`：写了上限的部署不会放到它们上，原因是 agent 版本太老；没写上限的部署不受影响。
- udocker 与 macOS 节点不能承载写了上限的部署；站点默认一旦设了值，这些节点上就只能放明确「不限」的部署。
- 用 `docker_args` 写过 `--cpus` / `--memory` 的存量部署，迁移后改由新字段表达，在 kube 节点上也能启动了；写过 `--memory-swap` 或 `--memory-reservation` 的部署，下次创建容器时不再有交换空间与软预留，迁移日志逐条列出。
- 测试：docker 与 nerdctl 的 `info` 夹具取自真实输出（rootful、rootless 有委派、rootless 无委派），断言驱动生成的完整 argv；kube 断言 Pod 的 `limits`；udocker 与 host 断言不声明能力；`planning` 用不开库的表格测试覆盖优先级（每一层的 `-1`）、按卡相乘、需求下限与老 agent 拒绝；迁移的旧数据测试：在迁移前的 schema 里写入带各种 `--cpus`、`--memory`/`-m`、`--cpu-quota`/`--cpu-period`、`--memory-swap`、`--memory-reservation` 与无法解析写法的部署和模板规格，断言迁移后新列的值、`docker_args` 里不再有任何被管理的选项、迁移日志逐条列出删除项，且之后解析启动不再报 `DOCKER_ARG_USE_RESOURCE_FIELD`；L3（docker）真跑一个 512 MiB 上限、分配 1 GiB 的容器，断言实例以带上限参数的 `CONTAINER_OOM_KILLED` 失败。
