# PD 分离部署

**适用场景**：提示长（上千 token）、并发高，prefill 抢占 decode 导致输出不稳时，把推理拆成 prefill 与 decode 两组实例（可跨机）。

完成后，通过同一个服务名调用模型，并从交接事件和请求详情确认 prefill 参与了请求。

**前置条件**：

- 已熟悉普通部署流程，见[部署模型、选卡与解释调度结果](deploy-models.md)。
- 硬件与引擎符合所选 PD 模式：`vllm-nixl-ucx` 面向 NVIDIA 与 AMD，`vllm-ascend-mooncake-hccl` 面向昇腾，`vllm-mooncake` 面向摩尔线程 S4000 与海光 DCU（要求 vLLM 0.21 的海光镜像，见[海光 DCU](#海光-dcu)），`sglang-ppu-mooncake-ipc` 面向 PPU（P、D 必须在同一节点），`sglang-ppu-mooncake-rdma`、`vllm-ppu-mooncake-rdma` 面向经 RoCE 网卡传 KV 的 PPU（可跨机），`sglang-hygon-mooncake-rdma` 面向海光 DCU 上的 SGLang（经 RDMA 网卡传 KV，见[海光 SGLang 经 Mooncake RDMA](#海光-sglang-经-mooncake-rdma)，未验证），`sglang-nvidia-nixl-ucx` 面向 NVIDIA 上的 SGLang（经 UCX 传 KV）。
- NVIDIA Mooncake RDMA 选用 `sglang-nvidia-mooncake-rdma`，仅支持 `docker` 和 `nerdctl`。节点须加载 NVIDIA peer memory，在共用的 `host_rdma` 参数网络上有可路由地址和 HCA。该模式尚待跨机实测，可手动配置。验证时检查 Mooncake 日志和对应 HCA 的收发计数。
- PPU Mooncake 模式：节点在主机 RDMA 参数网络上，并已加载 `alixpu_peermem`（见[PPU 经 RDMA 传 KV](#ppu-经-rdma-传-kv)）。
- `sglang-hygon-mooncake-rdma`：P、D 的节点共用一个主机 RDMA 参数网络（单机也一样）。
- NVIDIA 与海光模式的 P、D 跨机时 KV 走参数网络，可选 RDMA 或以太网；昇腾模式跨机时必须共用加速器 RDMA、HCCS 或 UB 网络，且 prefill 与 decode 所在 NPU 在对应加速器网络上互通。配置与验证见[配置节点网络](configure-networks.md)。

PD 分离把一个模型的推理拆成两组实例：prefill 实例只算提示，decode 实例从它那里取走 KV 后逐 token 生成。对外仍是
一个部署、一个服务名，请求照常发给 `/v1`，由网关协调两组实例。设计与取舍见
[ADR 0028](../adr/0028-pd-disaggregated-deployment.md)。

```mermaid
sequenceDiagram
    participant C as "客户端"
    participant G as "GPUWorks 网关"
    participant P as "Prefill 实例"
    participant D as "Decode 实例"

    rect rgb(235, 244, 255)
        note over C,D: "顺序交接（vLLM NIXL / Mooncake）"
        C->>G: "POST /v1/chat/completions"
        G->>P: "发送完整提示（max_tokens=1）"
        P-->>G: "返回 kv_transfer_params"
        G->>D: "转发请求并附带 kv_transfer_params"
        D->>P: "经参数网络（RDMA / TCP）拉取 KV"
        P-->>D: "返回 KV Cache"
        D-->>G: "流式生成后续 token"
        G-->>C: "流式返回最终响应"
    end

    rect rgb(240, 250, 240)
        note over C,D: "并发交接（SGLang NIXL / Mooncake / IPC）"
        C->>G: "POST /v1/chat/completions"
        par 并发下发（带 bootstrap 信息）
            G->>P: "下发请求（仅做 Prefill）"
        and
            G->>D: "下发请求（等待 KV 并 Decode）"
        end
        D->>P: "按 bootstrap 信息拉取 KV"
        P-->>D: "传输 KV Cache"
        D-->>G: "流式生成并返回 token"
        G-->>C: "流式返回最终响应"
    end
```

## 何时值得用

- 提示长（上千 token）、并发高，prefill 抢占 decode 导致输出不稳时收益最明显；提示很短时 KV 传输的开销可能超过
  收益，服务页 PD 卡片的平均提示长度可以帮助判断。
- NVIDIA 模式跨机时可比较 RDMA 与以太网的交接开销；不能把以太网可用的条件套用到昇腾模式。
- NVIDIA 模式在同一节点上让 P、D 各用各的卡，可用于验证功能，不代表跨机性能。

## 部署

1. 部署页的 **节点放置** 选 **PD 分离**，再选 PD 模式。可选模式来自引擎档位：vLLM 有 `vllm-nixl-ucx`（NVIDIA、AMD）、
   `vllm-ascend-mooncake-hccl`（昇腾）、`vllm-mooncake`（海光、摩尔线程）、`vllm-ppu-mooncake-rdma`（PPU，RDMA），SGLang 有 `sglang-ppu-mooncake-ipc`（PPU，同机）、
   `sglang-ppu-mooncake-rdma`（PPU，RDMA）、`sglang-hygon-mooncake-rdma`（海光，RDMA，未验证）、`sglang-nvidia-mooncake-rdma`（NVIDIA，RDMA，未验证）与 `sglang-nvidia-nixl-ucx`（NVIDIA，UCX）。

2. 选择放置方式（见[自动放置与手动放置](#自动放置与手动放置)），为 prefill 与 decode 各设 TP，并逐个添加实例：手动时每个实例选一个节点，可选钉卡；自动时实例可以不选节点，由平台挑。模式有 TP 规则：`vllm-nixl-ucx` 要求
   decode TP ≥ prefill TP，`vllm-ascend-mooncake-hccl` 相反；其余模式平台不比较 TP，两边 TP 不同时由引擎配对，配不上时实例启动失败或首次交接失败，从实例日志看原因。`sglang-hygon-mooncake-rdma` 和 `sglang-nvidia-mooncake-rdma` 另要求 decode 的 PP 等于 prefill 的 PP 或为 1（见[海光 SGLang 经 Mooncake RDMA](#海光-sglang-经-mooncake-rdma)）。
   创建部署时 P、D 每个角色都需要至少一个实例。

3. 一个实例要跨多台节点时，在该实例下 **添加节点**：第一台是 leader（对外服务），其余是 follower。此时必须写 TP，
   TP × PP 平均分到各节点。平台会等模型与镜像在每台节点上都就绪后才同时启动各 rank。

4. 按模式选择故障处理策略，避免把请求成功误认为 PD 交接成功：

   | 模式 | P 不可用时 | decode 取 KV 失败时 |
   |---|---|---|
   | `vllm-nixl-ucx`、`vllm-ascend-mooncake-hccl`、`vllm-mooncake` | 默认由 decode 本地完成（`fallback: decode`），也可选返回 503（`fail`） | 默认报错（`kv_load_failure: fail`），可选本地重算（`recompute`） |
   | `sglang-nvidia-nixl-ucx`、`sglang-hygon-mooncake-rdma`、`sglang-nvidia-mooncake-rdma`、`sglang-ppu-mooncake-ipc`、`sglang-ppu-mooncake-rdma` | 只支持返回 503，decode 不能独立完成 prefill | 不提供这项配置 |
   | `vllm-ppu-mooncake-rdma` | 只支持返回 503（降级未验证） | 不提供这项配置 |

   模式、TP、PP 与 KV 加载失败策略启动后不能改，需要克隆部署；提交前确认这些选择。

   模板可以声明 PD 版式：选中这样的模板时，表单自动切到 **PD 分离**、选上模板的模式，并按模板填好各角色的 TP、PP 和实例行。
   一个实例要跨多台节点时，实例行按手动放置留出空的 follower 槽位，你只需选节点；模板自带启动命令时，命令编辑框也已填好（手动模式，仍可改）。写法见[推理目录语法 · PD 版式与手工命令](../reference/inference-catalog-spec.md#pd-版式与手工命令)。

5. 昇腾模式的 KV 走所选的加速器网络：910B/910 系列使用 NPU 自带的 RoCE 网口，A3/910C 灵衢网络使用 HCCS，SuperPod 内的 1DMESH 直连可使用 UB。跨机部署时这些节点必须共用一个加速器 RDMA、HCCS 或 UB 网络（见
   [配置节点网络](configure-networks.md)），否则被拒绝；prefill 与 decode 所在的 NPU 还必须在对应网络上互通。RoCE 用
   `hccn_tool -i <卡号> -ping -g address <对端 IP>`，HCCS 用 `hccn_tool -i <卡号> -hccs_ping -g address <对端 IP>` 验证；`hccn_tool -i <卡号> -lldp -g` 可查看 RoCE 口的对端。

   跨机使用 UB 时，预检会核对两端卡对的直连端点。固定卡必须接入所选网络，自动选卡时还会检查候选卡。单机 P/D 无需跨机 UB 链路。

   没有交换机、两台机器按卡号直连时，P、D 要选择实际互通的同号卡。
   在网络**内部测试**中运行**卡连通性 · 全卡矩阵**确认布线。
   系统按卡对读取最近一次已完成且有效的测试结果，结果须在 24 小时内且两端卡口地址匹配。
   P、D 各只有一个单节点实例且各固定一张卡时，实测不通会以 `PD_CARD_NETWORK_BLOCKED` 拒绝评估和创建。
   多卡、多实例等布局仍提示不通告警。缺少有效结果时，平台提示重测并允许提交。

6. 预览按实例给出放置、显存与完整命令。KV Offload 只在 prefill 上生效，decode 不挂 KV 缓存层；不要在自定义参数里
   写 `--kv-transfer-config` 或 `--kv-offloading-size`，平台会拒绝。

7. 提交部署，在详情中确认 P、D 各角色达到期望的就绪数，再检查 prefill 实例时间线中的交接自检结果。
   通过 Playground 或 `/v1/chat/completions` 发起请求，并在请求详情确认 prefill 实例与降级原因。
   对顺序交接的 vLLM 模式，还能看到「PD Prefill」阶段；出现降级原因时，即使回复成功，也不能据此确认分离生效。
{.steps}

API 形式：`POST /api/v1/deployments` 的 `placement.pd`，字段见 [API 参考](../reference/api.md)。

需要手写启动命令时，在命令预览点「编辑命令文本」：编辑框从服务端生成的脚本开始，prefill 与 decode 的命令放在按
`${GPUWORKS_PD_ROLE}` 分支的 `case` 里，side channel 地址与端口等按实例才知道的值由变量或平台注入的环境变量给出。命令必须引用
`${GPUWORKS_PD_ROLE}`（实例跨多机时还要引用 `${GPUWORKS_NODE_RANK}` 或 `${GPUWORKS_HEADLESS}`），否则评估与创建返回
`MANUAL_COMMAND_RANK_BLIND`。详见[多机与 PD 的手工命令](../explanation/launch-config.md#多机与-pd-的手工命令)。

### 内核让 UCX 卡住

> [!WARNING]
> **部分 Linux 内核会导致 UCX/NIXL 在读取 IPv6 路由时永久阻塞**（实测 Ubuntu `5.15.0-198`、`-203`）。如果手动将 `vllm-nixl-ucx` / `sglang-nvidia-nixl-ucx` 部署到受影响节点且未先关闭整机 IPv6，引擎会在初始化 NIXL 时挂住、单线程占满 CPU，实例一直无法启动。

`vllm-nixl-ucx`、`sglang-nvidia-nixl-ucx` 的 KV 经 NIXL 内置的 UCX 传输。UCX 1.20–1.22 在部分内核上（实测 Ubuntu 5.15.0-198、-203）读 IPv6
路由时找不到结束标记而永久阻塞，引擎初始化 NIXL 时挂住、一个线程占满 CPU，实例一直起不来。agent 会探测这一点：

- 节点详情出现提示「UCX/NIXL 在此节点会卡住（PD 分离不可用）」，带内核版本和可复制的修复命令；**诊断** 报告也列出
  `ucx_netlink_hang`。节点没有该问题时没有这个字段，修复后下一次探测（每 15 分钟）提示自动消失。
- 自动放置（含之后的重新放置与节点失联重调度）会**跳过**这样的节点：KV 走以太网（含管理网）参数网络时不会把 PD 实例放到它上面。
  跳过后没有节点可放就返回通常的 `UNIT_PLACEMENT_NONE`，`params` 另有 `ucx_netlink_hang`（被排除的个数）与
  `ucx_netlink_nodes`（前几个节点名）；失联重调度找不到节点时事件里同样列出它们。
- 手动指定节点（`placement_mode: manual`）时不拒绝也不替你换节点：评估给警告（`PD_UCX_NETLINK_HANG`，`params` 含
  `nodes`、`fixes` 与 `fix`），部署表单评估结论里的这条警告下列出可复制的修复命令，部署照常创建；不先修复的话引擎很可能一直起不来。
- 在主机 RDMA 参数网络上都不排除，只给较弱的警告（`PD_UCX_NETLINK_HANG_RDMA`），因为 UCX 此时只用 RDMA 传输，可能不触发该检查。
- 修复：在该节点上关闭**整机** IPv6（这会让这台主机不再使用 IPv6；只关单个网卡无效）。立即生效，到下次重启：

  ```bash
  sudo sysctl -w net.ipv6.conf.all.disable_ipv6=1 net.ipv6.conf.default.disable_ipv6=1
  ```

  重启后仍保持：

  ```bash
  printf 'net.ipv6.conf.all.disable_ipv6=1\nnet.ipv6.conf.default.disable_ipv6=1\n' | sudo tee /etc/sysctl.d/90-gpuworks-ucx.conf && sudo sysctl --system
  ```

  上游已在 openucx/ucx #12182 修复，随后的 UCX 发布版带上它之后就不再需要。原因与取舍见
  [ADR 0028](../adr/0028-pd-disaggregated-deployment.md)。

### PPU 同机 IPC

`sglang-ppu-mooncake-ipc` 需要镜像里的 Mooncake IPC 补丁。镜像目录明确标为不支持时，预检查和创建都会返回 `PD_IMAGE_UNSUPPORTED`。例如，在 PPU 上部署 Qwen3-0.6B 时，选择带补丁的 `hggc13.0-sglang0.5.13-r3`。`hggc13.0-sglang0.5.23-r1` 和默认自动选择的 `hggc13.0-sglang0.5.23-r6` 均缺少此补丁。自定义镜像没有声明时，请先确认其支持同机 IPC。

### PPU 经 RDMA 传 KV

`sglang-ppu-mooncake-rdma`、`vllm-ppu-mooncake-rdma` 用 Mooncake 经主机的 RoCE/IB 网卡直接读写卡的显存，所以：

- 节点必须在一个**主机 RDMA** 参数网络上，单机部署也一样：只有这样实例才拿到 `/dev/infiniband`、不限量的锁页内存和
  `IPC_LOCK`，KV 走该网络声明的 HCA（SGLang 的 `--disaggregation-ib-device`、vLLM 的 `device_name`）。不满足时拒绝
  `PD_NETWORK_RDMA_REQUIRED`。
- 每个节点要加载 PPU 的 peer memory 模块 `alixpu_peermem`，否则网卡注册卡的显存失败（Mooncake 日志
  `Failed to register memory ... Bad address`）。在节点上执行：

  ```bash
  modprobe alixpu_peermem && echo alixpu_peermem > /etc/modules-load.d/alixpu_peermem.conf
  ```

  后半句让它开机自动加载。节点详情的「健康检查」中 **GPUDirect RDMA** 一列显示每张卡的状态（未加载是警告，卡照常可调度），
  **诊断** 报告也会列出这一项。手动放置到未加载的节点被拒绝（`PD_PEER_MEMORY_MISSING`，带修复命令）；自动放置跳过这些
  节点，跳过后放不下时返回 `PD_PEER_MEMORY_NONE`，说明有几个节点因此被排除。
- vLLM 的 MooncakeConnector 在 prefill 的回复里不带交接参数，网关按 prefill 实例的 KV 端点自己生成
  `kv_transfer_params`（`remote_engine_id`、`remote_bootstrap_addr` 和每个请求一个 `transfer_id`）交给 decode。
- 两个模式都开启后不能休眠：KV cache 显存注册给网卡后醒来申请不回（`PD_SLEEP_RDMA_UNSUPPORTED`）。

## 自动放置与手动放置

PD 部署与单机、多机一样有两种放置方式：

| 方式 | 谁选节点和卡 | 怎样用 |
|---|---|---|
| **自动** | 平台挑节点（创建时按空闲卡挑，单元启动时放不下再换）；卡由调度器在启动时现挑，不写进放置 | `placement_mode: "auto"`；`placement.pd` 里的实例可以不写 `node_uuid`，写了的实例留在原处，平台只补没写的 |
| **手动** | 你。每个实例的节点（以及可选的卡）都由你写，并按此钉死 | 省略 `placement_mode`，每个实例写 `node_uuid`，需要时写 `gpus` |

升级前已有的 PD 部署都是手动。部署详情的 `placement_mode` 给出当前方式；`PUT /api/v1/deployments/{id}/placement-mode` 可以在两者之间切换，不重启实例。切到自动会去掉所有实例钉住的卡，之后由调度器启动时挑。

### 自动放置怎样挑节点

P 与 D 要交换 KV，所以整个 PD 部署的实例都在同一张计算网络、同一种 GPU 架构里挑，一次为所有没写节点的实例挑完：

1. 先选组：RDMA 网络优先于以太网，再看哪一组里已有模型文件的节点多。
2. 组里按放置策略分配，PD 默认 `binpack`：
   - **集中（`binpack`）**：只要有一台节点放得下全部实例所需的卡，就把全部实例放在这一台，KV 不经过网络；没有这样的节点，就尽量填满已经用到的节点，用最少的节点。
   - **分散（`spread`）**：每个实例取空闲卡最多的节点，prefill 与 decode 尽量不在同一台。
3. 已有模型文件的节点在两种策略里都优先。

挑中的节点要先过 PD 的常规校验（模式、TP 规则、参数网络能否承载 KV）。没有一组放得下时，创建返回 409 `UNIT_PLACEMENT_NONE`，参数写明各项检查排除了多少台节点。

每个自动放置的实例必须一台节点放得下；带 `followers`（跨节点）的实例要自己写节点，请求里有这样的实例而又没写节点时返回 400 `AUTO_PLACEMENT_PD_MULTI_NODE`。

评估接口对自动放置的 PD 请求返回 `auto_placed: true`，预览显示此刻会挑中的节点；创建时重新挑一次。

### 实例启动时的重新挑选

挑中的节点写进了放置，之后实例照常按它们匹配、解析网络、节点失联重调度和驱逐。一个实例需要启动而没有运行中的实例时，平台用当前的空闲卡试算一次：

- 节点都在线且放得下：照原样启动。
- 节点已停止调度、不再满足节点条件，或者启动会被拒绝（卡被其他部署占了）：只把这个实例放不下的 rank 换到别的节点，同一个部署的其他实例不动，也不重启。时间线记 `UNIT_PLACED`（`role`、`unit`、`from`、`to`、`reason`）。
- 没有地方可去：保留原节点，继续等待，每分钟再找一次。
- 节点离线仍走[节点失联重调度](node-failover.md)的等待时间，驱逐仍走先起后切，两者自动与手动一样。

### 手动放置钉住的卡被占

手动放置钉住的卡被其他部署占着时，实例不会去用同一节点上的其他空卡，而是等到钉住的卡空出来。此时 `DEPLOYMENT_UNSCHEDULABLE` 的调度原因是 `pinned_gpus_unavailable`：它给出节点、钉住的卡号，以及占着这些卡的部署和它们在这些卡上的实例状态（启动中、运行中、休眠中、移除中等；只点名本部署所在租户的部署，别的租户的只给出个数），而不再只写「空闲整卡不够」。单机部署钉住的卡被占时也是这个原因。处理方法：停掉或迁走占卡的部署，或把这个部署切成自动放置，由平台改用空闲的卡。钉住的卡被平台外的进程占着、不健康，或者卡空着却仍放不下（显存、共享）时，沿用调度器原来的原因。

## 海光 DCU

`vllm-mooncake` 使用 vLLM 自带的 MooncakeConnector，KV 由海光为 DTK 编译的 Mooncake 传输引擎搬运。

- **镜像**：启用 PD 时请选择海光 vLLM 0.21 内置镜像 `gpuworks/gpuworks-runner:dtk26.04-vllm0.21.0-r4`。部分 K100 / BW 规格默认选择普通部署用的 vLLM 0.18.1。
  `-r1` 的连接器拉取 KV 失败时不报错：decode 仍返回 200 且内容是错的，`kv_load_failure` 不生效，失败的块还会留在前缀缓存里；r2 修复了这一点，PD 部署不要再用 r1。
  `-r2` 不支持下面的混合模型；`-r3` 能跑，但偶尔会把正在接收远端 KV 的块清零，导致 decode 回答错误，混合模型请用 r4。
  海光 vLLM 0.18.1 r2 镜像缺少 Mooncake。如果评估或创建时返回 `PD_MOONCAKE_IMAGE_UNSUPPORTED`，请换用上面的镜像或关闭 PD 分离。
- **传输协议**：平台按 P、D 共用的参数网络选择：主机 RDMA 网络用 `rdma`，以太网、管理网络或同机用 `tcp`。
- **TP**：平台不比较；真机只验证过两边 TP 相等，不等时能否配对取决于镜像里的 vLLM 与 Mooncake 版本，配不上时实例启动失败或首次交接失败。
- **GDN 混合模型**（Qwen3.5、Qwen3.6、Qwen3.8 等含线性注意力或 Mamba 层的模型）：需要 r4 镜像。
  vLLM 配了 KV 连接器就会关掉混合 KV cache 管理器，这类模型没有它起不来，平台按模型 `config.json` 的 `layer_types` 自动加
  `--no-disable-hybrid-kv-cache-manager`；部署自己写了 `--disable-hybrid-kv-cache-manager` 或 `--no-disable-hybrid-kv-cache-manager` 时以部署为准。
  KV 按页整页传输，prefill 只算到倒数第二个 prompt token，最后一个由 decode 重算，所以 decode 的 `local_compute` 每个请求多 1 个 token。
  r2 上这类模型 P、D 两端都启动失败（`Hybrid KV cache manager is disabled but failed to convert the KV cache specs to one unified type`）。
- **交接**：prefill 实例启动一个 bootstrap 服务（占该实例的一个额外端口），各 TP rank 把自己的地址登记在那里。
  网关第一次用某个 prefill 实例前，先向这个服务查询它的 engine id 并缓存；每个请求再生成一个 transfer id，
  分别写进发给 prefill 与 decode 的 `kv_transfer_params`，decode 据此到 prefill 拉取 KV。
  查询失败或还有 TP rank 没登记时，网关跳过这个 prefill 实例；所有实例都不可用时按 `fallback` 处理，原因记为 `prefill_no_bootstrap`。
- **自检**：连接器不导出传输字节数，交接自检只根据 decode 是否正常回答判断，传输方式记 `unmeasured`。
- **休眠**：与 NIXL 一样，可休眠的部署不能使用主机 RDMA 参数网络。
- **摩尔线程**也使用 `vllm-mooncake`。MTT S4000 已验证单机双卡、TP 1、vLLM 0.28.1、Mooncake TCP 和 NHD KV 布局。本节海光镜像配置仅适用于 DCU。
- **验证状态**：已在海光 K100 上验证（同机两卡、TP 1，Docker 与 runveil）；跨机、`rdma` 协议与 TP > 1 未验证。
  GDN 混合模型在 K100 上用 Qwen3.5-0.8B 与 `hygon/Qwen3.8-27B-Channel-INT8-w8a8` 验证（同机两卡、TP 1、`tcp`）：输出与不开 PD 的部署逐字一致，
  拉取失败时 `fail` 返回 500 且 decode 继续服务，`recompute` 重算出正确结果；BW 上未验证。

### 海光 SGLang 经 Mooncake RDMA

`sglang-hygon-mooncake-rdma` 在海光 DCU 上用 SGLang 的 Mooncake 传输后端（海光为 DTK 构建的 SGLang 带 Mooncake 传输引擎），KV 经主机的 RDMA 网卡传输。
P 与 D 并发收到请求，网关不等 prefill，与 `sglang-nvidia-nixl-ucx` 同一种交接线协议。**该模式未验证**：评估给出 `PD_UNVERIFIED_COMBINATION` 警告，尚未在平台上端到端跑通。

- **网络**：节点必须共用一个**主机 RDMA** 参数网络，单机也一样，否则拒绝 `PD_NETWORK_RDMA_REQUIRED`。可休眠的部署不能用这类网络（`PD_SLEEP_RDMA_UNSUPPORTED`）。
  不需要 `alixpu_peermem` 这类 PPU 模块。
- **TP**：平台不比较 prefill 与 decode 的 TP。SGLang 按各自的注意力 TP（TP 除以 attention-dp、attention-cp 度数）配对，平台看不到这些度数，
  宽度不等的配对由引擎处理；配对不上时 decode 实例启动失败，从它的日志里看原因。
- **PP**：decode 的 PP 必须等于 prefill 的 PP，或为 1（每个 decode rank 向 prefill 的各个流水线级拉取 KV），否则拒绝 `PD_PP_DECODE_MISMATCH`。
- **多机实例**：bootstrap 服务只在 prefill 实例的 leader 上启动，follower 要向 leader 的这个端口登记。平台给每个 rank 各分一个端口
  （`${GPUWORKS_PD_SIDE_CHANNEL_PORT}`，号码通常不同），但平台组装的 SGLang 命令给 follower 传的是 leader 的端口，不依赖 SGLang 自己
  （0.5.13 起）把 leader 端口同步给各 rank。手工命令同样在各 rank 上写 `--disaggregation-bootstrap-port ${GPUWORKS_PD_LEADER_SIDE_CHANNEL_PORT}`。
- **平台注入的环境变量**：只有通用的网络变量，与其他模式相同。跨多台节点的实例在主机 RDMA 网络上得到 `NCCL_IB_HCA`（`设备:端口`，逗号分隔）、
  `NCCL_SOCKET_IFNAME`（该网络的网卡，逐节点覆盖后可能是 `bond1` 这类名字）；单机实例没有这两个变量，下面的脚本会直接报错退出。所有 PD rank 都有启动变量 `${GPUWORKS_PD_SIDE_CHANNEL_HOST}`（本 rank 节点在 P、D 共用网络上的地址）。
  平台按结构化参数组装命令时还会写 `--disaggregation-ib-device`（设备名，去掉端口后缀）。
- **由模板脚本推出的变量**：海光定制版 SGLang 还需要的 `MC_TE_FILTERS`（Mooncake 的设备过滤）、`ROCSHMEM_ALLOWED_IBV_DEVICES` 与
  `ROCSHMEM_BOOTSTRAP_SOCKET_IFNAME`（DeepEP 节点间所用的 ROCSHMEM 只用这个网络）、`SGLANG_HOST_IP`（向 bootstrap 登记的地址）
  不由平台注入，写在模板的 `manual_command` 里，从上面的通用变量推出：

  ```sh
  : "${NCCL_IB_HCA:?needs a multi-node instance on a host RDMA network}" "${NCCL_SOCKET_IFNAME:?needs the network interface}"   # 命令替换会吞掉 set -u，先检查
  IB_DEVICES=$(printf '%s\n' "$NCCL_IB_HCA" | tr ',' '\n' | sed 's/:.*//' | awk 'NF && !seen[$0]++' | paste -sd, -)
  export MC_TE_FILTERS="$IB_DEVICES" ROCSHMEM_ALLOWED_IBV_DEVICES="$IB_DEVICES"
  export ROCSHMEM_BOOTSTRAP_SOCKET_IFNAME="$NCCL_SOCKET_IFNAME" SGLANG_HOST_IP="${GPUWORKS_PD_SIDE_CHANNEL_HOST}"
  ```
- **默认环境**：`SGLANG_ENABLE_HEALTH_ENDPOINT_GENERATION=0`，健康检查不触发生成：生成式检查会在 prefill 侧排一个假请求，大模型的首批请求又很慢。
- **缩放**：P、D 都必须保留实例，prefill 不能缩到 0。

## 运行中

### 状态

部署显示 **未就绪 / 部分就绪 / 运行中**，按每个角色的期望数与就绪数推导；有意缩到 0 的 prefill 不算缺。

### 自检

每个 prefill 实例首次就绪后，平台自动经网关做一次交接，在该实例的时间线记
`PD_HANDOFF_VERIFIED`（传输方式为 rdma、tcp、local 或 unmeasured）；参数网络是 RDMA 却没有 RDMA 流量时记
`PD_HANDOFF_NOT_RDMA`，交接失败记 `PD_HANDOFF_FAILED`。

### 扩缩

在部署详情打开 **调整角色**，修改各角色的实例（`PUT /api/v1/deployments/{id}/pd`）。被去掉的实例先排空再停。

- 自动放置的部署新增实例时可以不写节点：平台把它们放进已有实例所在的那张网络、那种架构里，并按放置策略挑。写了节点的实例按你写的放，并和其他实例一起过 PD 的常规校验。没有节点放得下新实例返回 409 `UNIT_PLACEMENT_NONE`。
- `vllm-nixl-ucx`、`vllm-ascend-mooncake-hccl`、`vllm-mooncake` 支持将 prefill 缩到 0，此时请求有意全部由 decode 完成，不计为降级。
  这与仍期望 P 实例、但 P 故障时按 `fallback` 选择降级或返回 503 不同。
- `sglang-nvidia-nixl-ucx`、`sglang-hygon-mooncake-rdma`、`sglang-nvidia-mooncake-rdma`、`sglang-ppu-mooncake-ipc`、`sglang-ppu-mooncake-rdma`、`vllm-ppu-mooncake-rdma` 的 P、D 都必须保留实例。

### 重试一个实例

一个实例连续失败达到上限后平台不再重建，部署详情会列出它的失败次数与最后一次原因，并给出
**重试**：只清掉该实例的失败记录并重新创建，不影响其他实例。在 **调整角色** 里删掉一个实例，它的失败记录也随之清除，
再加回来就重新计次。

### 镜像与网络变化

新增或重建的实例按当前的镜像与参数网络启动，与在跑实例不同也不拦（例如逐个换成新镜像做
灰度，或网络割接）；两边不兼容或连不通时交接会失败，由自检（`PD_HANDOFF_FAILED`）与降级率反映出来，必要时整组重启。

### 重启

部署详情页头的 **重启**（`POST /api/v1/deployments/{id}/restart`，所有部署形态通用）按当前解析重建全部实例，每个实例的
重试次数重新计算。默认逐个替换（其余实例照常服务，一个实例恢复后才换下一个）；选 **全部一起重启** 时停掉全部实例后一起重建，期间服务中断。

### 监控

![PD 分离部署与交接监控视图](../assets/screenshots/readme/pd.zh.webp)

服务页的 PD 卡片给出：

- **PD 有效性**：decode 的提示 token 中，经 KV 传输得到的比例；分母包括传输、本地计算和缓存命中的 token。
  偏低不能单独证明交接失败，应结合 P 的期望数量、休眠状态、降级原因和交接自检结果判断。
- **降级率与主要原因**：降级请求数占网关请求数的比例，并按原因汇总。`vllm-nixl-ucx`、`vllm-ascend-mooncake-hccl`、`vllm-mooncake` 主动将 P 缩到 0 或全部休眠时，
  请求由 decode 独立完成，不计为降级。
- **prefill 阶段平均与 P95**（网关等 prefill 实例的时间）、prefill 实例的排队、平均提示长度；
- **KV 传输**：平均 / P95 传输时间、平均大小、吞吐、失败与过期次数，取自 vLLM NIXL 连接器的 `vllm:nixl_*` 指标，按次传输统计、
  不对应单个请求。

  失败是 decode 拉取 KV 失败的次数；过期是 prefill 实例算好的 KV 在租约（vLLM 0.30 默认 30 秒，decode 收到请求后
  持续续约）到期前没被拉走、只好释放的请求数，说明 prefill 之后请求没有到达
  decode（客户端断开、交给 decode 失败）或 decode 实例出了故障。

  `vllm-ascend-mooncake-hccl` 与 `vllm-mooncake` 的连接器不导出这些指标，卡片显示「引擎不提供」；`vllm-ascend-mooncake-hccl` 的单次传输时间只在 decode 实例日志里
  （`KV cache transfer for request … took … ms`）。

### 请求

#### 查看详情与色条

请求详情的 PD 一节给出 prefill 实例、prefill 阶段、该实例自报的排队与 Prefill、降级原因；
还在 prefill 阶段的请求也出现在在途表里。字段定义见[请求时间线与阶段拆分](../reference/request-timeline.md#6-pd-分离部署)。

vLLM 模式都采用顺序交接：请求视图在「网关」之后单列「PD Prefill」段；端到端延迟拆解里同一段直接叫「Prefill」。decode 实例自报的排队显示为
「KV 传输·排队」（vLLM、vllm-ascend 与 vllm-hcu 都把等远端 KV 的时间算在排队里），自报的 Prefill 显示为「首 token 重算」；延迟拆解里
它只占端到端平均的 1% 或更少时不画出。

#### 判断缓存命中

顺序交接请求的缓存命中（以及返回给客户端的 `cached_tokens`）取 prefill 实例的值，因为 decode 把拉来的 KV 也算作命中，见 [OpenAI 兼容网关](../reference/openai-gateway.md#用量usage)。

#### 查看 Trace

顺序交接导出的 OTel trace 里 prefill 阶段是 `pd.prefill` 子 span。
`sglang-nvidia-nixl-ucx`、`sglang-hygon-mooncake-rdma`、`sglang-nvidia-mooncake-rdma`、`sglang-ppu-mooncake-ipc`、`sglang-ppu-mooncake-rdma` 并发调用 P、D，网关不等待 P 回复，因此没有独立的 `pd.prefill` 子 span。

### 评测

默认经网关测端到端；指定某个实例时直接测该实例，结果只代表一个普通副本。

## 排查

- **降级率高**：看网关计数的原因（`prefill_unreachable`、`prefill_5xx`、`prefill_no_kv_params`、`prefill_no_bootstrap` 等）与 prefill 实例日志。
  `prefill_no_kv_params` 通常说明 prefill 的 KV 连接器没有生效；`prefill_no_bootstrap` 只出现在 `vllm-mooncake`，说明网关问不到 prefill 实例的
  bootstrap 服务，或还有 TP rank 没有登记上去（见[海光 DCU](#海光-dcu)）。
- **实例曾就绪，后来请求持续失败或降级**：先看实例事件和日志。agent 会定期检查运行中的容器，
  容器退出或消失后按失败处理，并由控制器按重试策略重建；达到重试上限时使用**重试**。
  该检查不等于持续的 HTTP 健康探测：容器仍运行但引擎无响应时，应核对日志和请求错误，必要时重启或调整角色替换实例。
