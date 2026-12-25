# ADR 0098: KV 卸载能做到哪一步由镜像声明

日期：2026-12-02 · 状态：已接受（沿用 [ADR 0069](0069-kv-offload-backends.md) 的原生行与组装点、[ADR 0067](0067-runtime-outcomes-as-codes.md) 的码）

## 背景

vLLM 原生 KV 卸载有内存层（`kv_offloading_size`）和磁盘层（`kv_disk_offload`）。平台现在按两级判断能不能用：

- 按厂商：`kvbackend` 原生行的厂商白名单，加上 `accelerator` 里的 `FeatureKVDiskTier`。
- 按引擎：`KVDiskMinKernel = "5.14"` 是 vLLM 引擎级常量，只用在节点页的提示上，评估、创建和调度都不看它。

实测结果却随镜像里的引擎构建而变，同一厂商、同一引擎的两个镜像结论相反：

| 镜像 | 内存层 | 磁盘层 |
|---|---|---|
| 海光 `dtk26.04-vllm0.21.0` | 起不来：vllm_hcu 交给 connector 的 KV cache 不是每层一个张量，`offloading/worker.py:99` 断言失败 | 起不来：只注册了 `CPUOffloadingSpec`，`TieringOffloadingSpec` 报 `Unsupported spec type` |
| 海光 `dtk26.04-vllm0.18.1` | 能跑，但必须带 `--disable-hybrid-kv-cache-manager`；不带时 connector 报 HMA 不支持。K100_AI 实测：开关加上后对话正常，GPU→CPU 卸载 18 MB | 起不来：同样只注册了 `CPUOffloadingSpec` |
| PPU `hggc13.0-vllm0.23.0` | 未实测；源码里 `CPUOffloadingSpec` 不经过 `SharedOffloadRegion` | `SharedOffloadRegion` 调 `madvise(MADV_POPULATE_WRITE)`，没有回退。在 4.19 内核上实测 EINVAL，要求内核 ≥ 5.14 |
| PPU `hggc13.0-vllm0.34.0` | — | 代码里有 EINVAL 回退，未实测 |

结果是：`/evaluate` 对上面每种组合都返回 `ok:true`；实例反复重建，失败原因只有引擎日志。GWKS-592 是海光的情况，GWKS-594 是 PPU 的情况。

在厂商一级关掉也不对。把海光从原生行去掉，会误伤 0.18.1 能用的内存层。把 `kv_disk_tier` 从海光定义里去掉，海光就成了部分支持的厂商，8 个内置 callable spec 会因为 `LAUNCH_FEATURES_UNKNOWN` 被拒。

## 决策

1. **能力是镜像版本（引擎构建）的事实，在镜像目录里声明。** 不放在厂商定义里，也不放在引擎档案或模板 spec 里。
   - 模板只是引用一个镜像，镜像和模板同时声明，两处就可能互相矛盾。
   - 来源是 `build/runner-images/matrix.yaml` 里每一档的 `kv_offload` 块。镜像清单生成器把它写进 `catalog-seed.json` 中这个版本的条目，导入时写入 `images` 表。
   - 系统镜像行在每次目录同步时，按清单整体覆盖这些字段。

2. **声明只有四个带类型的事实，词汇封闭。** 写进 `images` 表的四列：

   | 字段 | 取值 | 作用范围 |
   |---|---|---|
   | `kv_memory_tier` | `supported`、`unsupported`，空表示未声明 | 内存层 |
   | `kv_disk_tier` | `supported`、`unsupported`，空表示未声明 | 磁盘层 |
   | `kv_needs_hma_off` | 布尔 | 任一原生层生效时 |
   | `kv_disk_min_kernel` | `主版本.次版本`，空表示未声明 | 磁盘层生效时 |

   - 每个事实单独可选，没写的项保持现状。例如 PPU 0.23 只声明内核下限，不声明两层支不支持。
   - 不设通用的"必需参数"列表。今后再有引擎要求的开关，各自加一个带类型的事实，不开 `[]string` 口袋（CLAUDE.md 持久化规约）。
   - 这些事实都不能从现有数据推出来：同一引擎版本号在不同厂商构建上结论不同。

3. **只约束原生后端。** 选中外部后端（ADR 0069，例如 LMCache）时，原生层不渲染，镜像的这几个声明不参与判断。

4. **"层生效"按最终 argv 判断。** 与 GWKS-344 的厂商门同一套判定：快捷参数、模板参数、用户参数合成之后，内存层大于 0 或磁盘层的 `OffloadingConnector` 在位，才算生效。只写在 `kv_offloading_size` 里、被完整命令覆盖掉的不算。

5. **评估、创建、启动统一由 `ResolveLaunch` 拒绝。**
   - 层生效、而镜像把这一层声明为 `unsupported` 时，返回新码 `KV_OFFLOAD_TIER_UNSUPPORTED_BY_IMAGE`，参数为 `{image, tier}`，`tier` 取 `memory` 或 `disk`。字段错误挂在对应的键上。
   - 不扩展 `KV_OFFLOAD_BACKEND_UNSUPPORTED_ON_TARGET`：那个码说的是"后端 × 厂商"，参数和文案都写后端与厂商；镜像拒绝的对象是一层，与厂商无关。合成一个码就是一个码表达两件事，违背 ADR 0067。
   - 存着的部署下一次启动走同一条路径，所以声明对已有部署同样生效。这些部署本来就起不来。

6. **要求关闭 HMA 的镜像，由平台补开关。**
   - 镜像声明 `kv_needs_hma_off`、且原生层生效时，vLLM 适配器注入 `--disable-hybrid-kv-cache-manager`。用的是 PD 注入 `--no-disable-hybrid-kv-cache-manager` 的同一个 builder 机制。
   - 如果启动里已经有 `--no-disable-hybrid-kv-cache-manager`，就拒绝，返回 `KV_OFFLOAD_NEEDS_HMA_OFF`，参数 `{image, source}`，`source` 是写这个开关的一方（`user`、`template`、`pd`，或完整命令覆盖与模板入口这类整条写出的命令 `command`），文案据此说明开关从哪来：平台为 PD 注入的开关用户删不掉。这个开关可能来自模板（例如 deepseek-v4-flash）、用户参数，或者平台为 PD 混合模型的自动注入。三种来源都说明模型需要 HMA，而这个镜像开着 HMA 不能卸载 KV。
   - 不悄悄去掉对方的开关。

7. **磁盘层的内核下限是调度过滤条件。**
   - 磁盘层生效（与决策 4 一样按最终命令判断，原样写在参数里的 `--kv-transfer-config` 磁盘层也算）、且镜像声明了 `kv_disk_min_kernel` 时，调度器过滤掉内核低于下限的节点，原因 `kv_disk_kernel_too_old`，参数 `{kernel, min_kernel}`。
   - 内核按节点上报的 `uname -r` 取前两个数比较，与节点页提示的读法相同。读不出的视为未知，放行，与厂商未知同理。
   - 自动落位因此避开这些节点。手动指定的节点不满足时，评估和创建按调度拒绝处理，返回同一个原因。
   - 引擎级的 `KVDiskMinKernel` 保留，只作节点页提示，用于没有声明的镜像。

8. **没有声明的镜像，行为完全不变。** 社区镜像、自定义镜像、未声明的系统镜像，以及模板直接写的镜像引用（在目录里查不到）都属于这一类。操作员给社区镜像或自定义镜像声明能力，不在本 ADR 内。

9. **声明要有真机证据。** `matrix.yaml` 里每一项声明，都在该档 `note` 里写明硬件型号、内核版本、镜像、日期和现象，对应 `docs/dev/add-accelerator-vendor.md` 评审规范第 8 条的真机证据。机器地址与主机名不出现在任何公开的地方（仓库、发布目录、合并请求），只写这些事实。首批声明如下：

   | 镜像档 | 声明 |
   |---|---|
   | `dtk26.04-vllm0.21.0` | 内存层 `unsupported`，磁盘层 `unsupported` |
   | `dtk26.04-vllm0.18.1` | 内存层 `supported`，`kv_needs_hma_off: true`，磁盘层 `unsupported` |
   | `hggc13.0-vllm0.23.0` | `kv_disk_min_kernel: "5.14"` |

   `hggc13.0-vllm0.34.0` 没有实测，不作声明。

## 后果

- 迁移给 `images` 加四列，默认值都表示未声明。四列是新增的持久化事实，理由是它们无法从现有数据推出：引擎名、版本号与厂商都相同的镜像，结论可以相反（见背景里的两个海光镜像）。迁移测试覆盖旧数据（存量行升级后四列为空，行为不变）、重复执行幂等，以及中途出错时表结构与版本标记一起回滚。
- `kv_offload` 进入镜像目录的 schema 5。已安装的 schema 4 服务（v26.12.0 及之前）按它认识的字段重算 `sha256`，新字段会让整份目录校验失败，所以渠道照引入 schema 4 时的做法发布三份：签名索引的 `image_catalog_v5` 是完整目录，`image_catalog_v4` 是去掉 `kv_offload` 的 schema 4 投影（版本带 `-schema4` 后缀），`image_catalog` 与 `<channel>/manifest.json` 仍是 schema 3 投影。新版服务把两种投影都当作旧版目录拒绝上传，以免丢掉声明。用例用 schema 4 服务原样的结构体与哈希读这两份投影。
- 评估返回的 argv 与计划预览里就能看到平台注入的 `--disable-hybrid-kv-cache-manager`，不是隐藏的改动。
- `deploy.Params` 多一个持久化无关的 `ImageKV`（`deploy.ImageKVOffload`），由 `planning` 在解析启动时按 `ResolveImageRef` 查到的镜像行填入。镜像大小与节点缓存记录原来各读一次这一行，现在三者共用一次读取，每次启动的读不增反减；评估与创建的预检按每个 rank 的镜像各读一次。
- 新增两个产品码 `KV_OFFLOAD_TIER_UNSUPPORTED_BY_IMAGE`、`KV_OFFLOAD_NEEDS_HMA_OFF`，一个调度原因 `kv_disk_kernel_too_old`，都要补中英文案。行为写进 `docs/dev/kv-offload-backends.md`，并同步 `docs-en`。
- 部署表单暂时不在评估之前把不支持的层置灰：评估返回的字段错误已经指到具体的键。要提前提示，需要镜像 DTO 带上这些声明，另行处理。
- 不处理启动失败原因重复时的无限重建（GWKS-592 评论）。那是通用行为，另行处理。

## 2026-12-03 修订：dGPU 显存限额

1. `capabilities.dgpu: false` 表示某个明确的镜像版本在真实推理中无法执行 dGPU 显存限额。声明由 runner 矩阵生成进系统目录。迁移 302 为镜像行增加可空布尔列，存量行默认无声明。省略字段时沿用节点能力判断，显式 `true` 也仍需通过节点能力校验。schema 6 的 Omni 声明由迁移 290 加入的镜像列持久化。镜像、硬件、内核来源、日期和现象按决策 9 记录。逐卡探针通过只说明它覆盖的路径通过，确认运行时超限还需推理 worker 日志或分配证据。
2. 评估、创建和实例启动读同一个镜像事实。带显存限额的请求被拒绝时返回 `DGPU_QUOTA_IMAGE_UNSUPPORTED`，调度事件记录 `dgpu_quota_image_unsupported`。已运行的实例继续服务。重启、故障恢复、扩容或编辑需要创建新实例时应用该限制。自动选镜像继续遵循发布版本与设备兼容性规则。如果选中的镜像有该声明，评估提示更换镜像或关闭显存限额。未声明的旧镜像属于未知范围。
3. 当带声明的 runner 被更新版本取代时，生成器仍保留该镜像行，把它标为 `manual`。这样引用旧版本或其已声明镜像源的部署仍能查到原有的限制。其他版本以各自的实测证据决定声明。
4. schema 6 表示含 `vllm_omni` 的目录。schema 7 增加 `capabilities` 并通过签名索引 `image_catalog_v7` 发布完整目录。`image_catalog_v6` 投影去掉 `capabilities`，保留 Omni 和 KV 声明。schema 5 投影进一步剥离 Omni，schema 4 跳过 KV 卸载，schema 3 保留既有旧版选择语义。每份投影重算完整性哈希，并在版本上标记目标 schema。schema 7 的服务拒绝上传标记为旧版投影的目录，以免覆盖完整目录时丢失证据。

## 2026-12-10 修订：矩阵里的镜像能力只写在 `capabilities` 下

1. `build/runner-images/matrix.yaml` 里，一档镜像能做什么、不能做什么，只写在该档的 `capabilities` 下：`dgpu`、`vllm_omni`、`kv_offload` 三项。原来写在档顶层的 `vllm_omni` 和 `kv_offload` 块挪进 `capabilities`，取值和含义不变。决策 1 里“每一档的 `kv_offload` 块”指 `capabilities.kv_offload`。
2. 只改矩阵这个构建输入。镜像目录（`catalog-seed.json`）的字段位置、schema 版本、各级投影和 `images` 表都不变：生成器把 `capabilities.vllm_omni`、`capabilities.kv_offload` 写回版本上原来的 `vllm_omni`、`kv_offload`，`capabilities.dgpu` 仍写进版本的 `capabilities`。迁移前后生成的目录逐字节相同。
3. 生成器严格解码矩阵：`capabilities` 之外的能力键、`capabilities` 下未声明的键都报错。新增一项镜像能力，先在本 ADR 写修订，再在生成器的 `matrixCapabilities` 里声明，不在档顶层另起任何能力键。

## 2026-12-14 修订 Mooncake 传输引擎校验

1. `capabilities.mooncake` 声明镜像是否包含 Mooncake 传输引擎。迁移 323 新增可空列 `image_versions.mooncake_supported`。只有显式 `false` 才拦截使用该传输引擎的 PD 模式。评估和创建返回 `PD_MOONCAKE_IMAGE_UNSUPPORTED`，已有部署在调度时也能看到拒绝原因。未声明时保持原行为。
2. 签名索引通过 `image_catalog_v8` 发布 schema 8。schema 7 投影只去掉 `mooncake`，保留 `dgpu`。各级投影分别计算完整性哈希。

## 2026-12-15 修订：PPU 同机 PD 的 IPC 注册能力

1. 普通 SGLang 部署只用到镜像的部分能力。同机 PPU 分离部署还要求镜像能按分配区注册 Mooncake IPC 内存。由镜像版本声明 `capabilities.pd_ipc`。仅在使用 IPC 传输且镜像明确声明 `false` 时拒绝，返回 `PD_IMAGE_UNSUPPORTED` 和 `{image, mode}`。不根据引擎版本推断自定义镜像的补丁，也不影响 RDMA 模式。
2. 迁移 331 新增可空列 `image_versions.pd_ipc_supported`，NULL 表示未知。签名索引通过 `image_catalog_v9` 发布 schema 9。schema 8 投影只去掉 `pd_ipc`，schema 7 投影还去掉 `mooncake`，均保留 `dgpu` 并重算摘要。
3. Schema 9 是最后一次为单项能力新增布尔列并升级目录版本。下一次扩展前，先将每个镜像版本的能力整合为类型明确的快照或独立表。厂商由 backend 标识，公开能力名不带厂商前缀。

## 2026-12-15 修订：摘要引用的声明解析

1. 模板包常用私有仓库的 `@sha256:` 摘要钉住与系统镜像同一内容的镜像（例如昆仑 P800 模板包）。决策 5 的启动检查按 `registry_digest` 找到对应的官方镜像行：摘要就是内容身份，跨仓库拼写不影响它声明的层，即使同一摘要先命中了一条自定义别名行，声明仍取官方摘要行；只查 `source = official` 的行，重复摘要按最低 ID 取值。
2. `ResolveImageRef` 仍不把摘要引用当成一般镜像解析，仍只用于声明查询（`ImageByRegistryDigest`），沿用 Omni 证据的既有边界。行为、产品码与参数不变，只是让摘要钉住的同一镜像也进入决策 5 的检查。
3. 这份官方摘要行只供能力声明使用。镜像大小估算与节点缓存身份仍取 `ResolveImageRef` 解析出的普通行，与镜像拉取和交付使用的版本一致；因此自定义别名先命中时，计划和交付对节点是否存在该镜像给出一致结论。

## 2026-12-22 修订：仓库下载体积测量（schema 10）

1. schema 10 新增可选数值字段 `download_size_bytes`（迁移 248 对应 `image_versions.download_bytes` 列，不属于镜像能力布尔列），记录单个固定发布标签在单平台下的仓库压缩层字节总和（多平台取最大值）。签名索引的 `image_catalog_v10.path` 指向完整目录。
2. schema 9 投影保留 `pd_ipc`、`mooncake`、`dgpu` 声明并省略 `download_size_bytes`，schema 8 及更早版本继续按各自的格式投影。兼容目录的版本号由旧读者可见内容计算摘要，因此只修正下载量不会触发旧读者更新。导入原生 schema 2 至 9 目录时，为同一固定标签和架构保留已测值；schema 10 可以更正或撤回测量。
