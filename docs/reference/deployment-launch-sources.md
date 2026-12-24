# 部署启动参数来源

本文说明推理容器最终的 entrypoint、argv、环境变量、挂载、docker 参数、`/dev/shm`、端口、网络与设备，
各自从哪一层来、谁覆盖谁、什么条件下生效。entrypoint 是启动入口，argv 是传给入口的参数列表。
术语以 [`CONTEXT.md`](../../CONTEXT.md) 为准
（[解析后启动方案]、[容器覆盖]、[命令模式]、[实例期望状态]）。

## 唯一真相与两个边界

服务端只有一个合并点：`deploy.ResolveLaunch`（`internal/server/deploy/assemble.go`）。部署页预览与
controller 都经 `planning.PlanLaunch` 调它，产物是 `proto.ResolvedLaunch`，序列化进实例期望状态
（`Instance.DesiredStateJSON` 的 `launch`）后下发 agent。`TestPlanLaunchAgreesBetweenTheControllerAndThePreview`
守护「预览 == 下发」。

**预览与实际运行的差异只有这些**，其余字段逐字相同：

| 差异 | 预览 | 实际 |
|---|---|---|
| API 端口 | 固定 `30000` | 调度分配的端口 |
| 未解析的放置变量 | `$TP_SIZE`、`$GPU_COUNT`、resolver 变量保留为符号 | 按分配到的 GPU 展开 |
| 模型组件挂载源 | `$MODEL_COMPONENT_<NAME>_PATH` | 节点上的真实目录 |
| agent 侧注入（见「agent 注入」） | 不显示 | 设备、dGPU、准备脚本包装 |
| 镜像内置 ENV/ENTRYPOINT/CMD | 不显示 | 容器运行时照常继承；可在镜像详情对节点检查，或看实例「启动事实」里的观察值 |

镜像本身只是运行制品：镜像目录不提供任何会改写部署的启动配置（ADR 0022、ADR 0031）。

## 各层一览

```mermaid
flowchart TB
    subgraph Server["控制面合并点: deploy.ResolveLaunch（预览 == 下发）"]
        direction TB
        L1["1-3. 引擎基线 + 参数字典 + GPU 方言补缺"]
        L2["4-5. 调度推导值 + 推理模板档位（args / env / shm / docker_args）"]
        L3["6-7. 拓扑注入（多机 / PD / RDMA，平台所有）+ 引擎收尾"]
        L4["8-9. 用户输入（字段 / extra_args）+ 容器覆盖（env / mounts / shm / 命令模式）"]
        L1 --> L2 --> L3 --> L4
    end
    Spec["proto.ResolvedLaunch\n（写入 Instance.DesiredStateJSON）"]
    subgraph Node["计算节点侧执行"]
        direction TB
        L10["10. Agent 注入: 模型挂载 / 准备脚本包装 / 设备与 dGPU env（覆盖一切）"]
        L11["11. 运行时拼装: docker run 固定标志（--name / --restart / --network 等）"]
        L10 --> L11
    end
    L4 --> Spec --> L10
```

> [!TIP]
> **一眼记住覆盖顺序**：普通参数与环境变量按 **用户覆盖 > 推理模板档位 > 引擎基线** 生效（冲突直接报 `LAUNCH_CONFIG_CONFLICT`）；**拓扑 PD connector、Agent 设备/dGPU 环境变量与运行时固定标志**归平台所有，不可被模板或用户改写。

按合并顺序列出。通常后面的层覆盖前面的层；表中标明「补缺」或「平台所有」的项按各自规则处理：
「补缺」只在该项尚未设置时生效；「平台所有」的覆盖限制以对应行说明为准。

| # | 层 | 贡献什么 | 与其他层的关系 | 代码 |
|---|---|---|---|---|
| 1 | 引擎基线 | 可执行文件、模型路径、`--host`/`--port`、`--served-model-name`、TP/PP、基线 env、健康/指标路径、`/dev/shm` 基线（callable 只有可执行文件、基线 env 与路径，不追加参数） | 最底层 | `deploy/vllm.go`、`sglang.go`、`callable.go` |
| 2 | 参数字典 | 已声明的字典参数（类型化字段）→ flag | 模板 args 与用户 args 里的字典 flag 先被拆成字段（ADR 0020），冲突报 `LAUNCH_CONFIG_CONFLICT` | `deploy/param_specs.go`、`materialize.go`、`args.go` |
| 3 | GPU/芯片方言 | 少数 vLLM 兼容性修正 | **补缺**：字段、模板与用户已设置时不生效 | `deploy/quirks.go` |
| 4 | 调度推导值 | 分配到的 GPU 数 → TP；放置变量 | 估算器的值**不进** argv | `planning/launch_plan.go` |
| 5 | 推理模板档位 | 字典外的 args、env、entrypoint、准备脚本、资产、组件、API 契约、`/dev/shm` 下限（`shm_bytes`）、不限锁定内存（`memlock_unlimited`）、额外 docker 参数（`docker_args`） | 覆盖引擎注入的值；用户输入可再覆盖本层 | `inferencecatalog/flat.go`、`deploy/catalog_selection.go` |
| 6 | 拓扑 | 多机、PD 的角色参数与 env、RDMA docker 参数 | 平台所有，模板与用户不得重写 PD connector | `deploy/pd.go`、`deploy/compute_network.go` |
| 7 | 引擎收尾 | 如 SGLang 日志配置 | **补缺** | `deploy/sglang_logging.go` |
| 8 | 用户输入 | 字典字段、`extra_args` | 盖过模板 | `deployment/launch_config.go` |
| 9 | 容器覆盖 | env、env_unset、挂载、docker 参数、`/dev/shm`（不填时由引擎基线加 CPU 内存层推导，见「`/dev/shm` 大小」）、模型挂载路径、entrypoint、命令、命令模式 | 部署级最终一层 | `deploy/assemble.go`、`kv_cpu_tier.go`、`effective_command.go` |
| 10 | agent 注入 | 模型目录挂载、准备脚本包装、设备、dGPU 分区 | 设备与 dGPU 的 env **覆盖一切** | `agent/engine/engine.go`、`agent/gpu/*.go`、`agent/engine/partition*.go` |
| 11 | 运行时拼装 | `docker run` 固定部分：名称、`-d`、`--restart no`、网络、`--shm-size` | 平台所有，docker 参数里写这些会被拒绝 | `agent/runtime/docker/docker.go`、`nerdctl/nerdctl.go` |

## 引擎基线

| 引擎 | 命令 | 基线 env |
|---|---|---|
| vLLM | `vllm serve <模型路径>`，`--host 127.0.0.1`、`--port`、`--served-model-name`（部署别名；未设别名时为模型路径 `/model`；headless 时不带）、`--tensor-parallel-size` 总是注入、`--pipeline-parallel-size` 大于 1 时注入 | `HF_HUB_OFFLINE=1`、`TRANSFORMERS_OFFLINE=1`、`VLLM_HOST_IP=127.0.0.1`、`GLOO_SOCKET_IFNAME=lo`、`NCCL_SOCKET_IFNAME=lo`（单机非 PD 昇腾改为 `HCCL_SOCKET_IFNAME=lo`、`TP_SOCKET_IFNAME=lo` 且不设 `NCCL_SOCKET_IFNAME`；Apple 改为 `GLOO_SOCKET_IFNAME=lo0` 且不设 `NCCL_SOCKET_IFNAME`） |
| SGLang | `python -m sglang.launch_server --model-path … --tp-size --pp-size --host --port --served-model-name`（全部在 entrypoint 里；`--served-model-name` 同 vLLM） | `HF_HUB_OFFLINE=1`、`TRANSFORMERS_OFFLINE=1` |
| callable | `gpuworks-callable`（通常被模板 entrypoint 替换），argv 只有模板参数与用户参数，平台事实由模板以 `${MODEL_PATH}`、`${API_HOST}`、`${API_PORT}` 等变量摆放（ADR 0036） | 同上，另并入模板 env |

三者的 `/dev/shm` 基线都是 16 GiB（引擎 Profile 的 `shm_bytes`，经 `GET /api/v1/engines` 下发）。
这只是基线：部署实际得到的大小在它之上再加 CPU 内存层，规则见「`/dev/shm` 大小」。
健康检查路径默认 `/health`，模板 API 契约的 `health_endpoint` 可以覆盖；指标路径、前缀与映射只来自引擎 Profile。

## 参数字典

参数字典（`GET /api/v1/engines` 的 `param_specs`）列出平台认识的引擎参数，描述每个参数在各引擎里的 flag 拼写与取值格式。

- **只有新请求会写入默认值**。已存部署不补默认值。
- 默认值写进配置，**不等于出现在 argv 里**：
  - 会出 flag：vLLM `gpu_memory_utilization` 0.9、`enable_cache_report`；SGLang `log_level`、`--mem-fraction-static 0.88`、`--enable-cache-report`。
  - 看镜像版本：vLLM `enable_request_metrics`（`--enable-per-request-metrics`）只在镜像目录或镜像 tag 表明为 vLLM 0.25.0 及以上、且模板与 `extra_args` 都没有 `--disable-log-stats` 时套默认值；SGLang diffusion server 从 0.5.18 起套 `enable_cache_report`、从 0.5.21 起套 `enable_metrics`。版本未知或更旧的镜像上不写默认值、不出 flag（表单显示「自动」，用户仍可显式打开），以免引擎因不认识参数起不来。请求没指定镜像时，按目标节点（未选节点时按目标厂商）从镜像目录挑出的镜像判断。
  - 只写配置不出 flag：`dtype auto`、`kv_cache_dtype auto`、`performance_mode balanced`、值为 false 的布尔开关。
  - 没有默认值：SGLang `max_model_len`、三态开关（`enable_prefix_caching` 等）与其他 `automatic` 行。
- vLLM 上下文默认按内存适配：普通引擎命令的新请求，镜像目录记录或明确 tag 表明为 vLLM 0.14.0 及以上时，未指定的 `max_model_len` 物化为整数 `-1`，命令发出 `--max-model-len auto`。不按 GPU 厂商加额外门槛；版本未知、更旧、manual 命令或 Omni 多阶段不套这个默认值。模板固定长度、用户明确数值和 `quick_params_unset` 优先，存量部署重建及编辑不凭空添加默认值。
- vLLM 的显式 `auto` 与 `-1`（字段、模板 args、`extra_args`）归一为同一个整数 `-1`，用于保存、编辑、估算及另存模板；它是自动适配意图，不是实际生效 token 数。显式配置沿用其他版本相关参数的策略，由用户负责所选镜像的兼容性。SGLang 不接受此哨兵。估算仍用模型窗口作上限，不声称已知道拟合结果；不再把自动模式当成必须容纳完整模型窗口的固定配置发出 KV 不足警告。auto 不能解决权重本身或多模态运行时内存不足。
- 平台参数（如 `kv_disk_limit_gib`）永远不进 argv，只影响平台行为（ADR 0021）。
- 当前 entrypoint 方言或镜像版本可能不接受的参数不写默认值，交给引擎决定（`engine_decides_param_keys`），但不隐藏、不拒绝：表单显示「自动」，用户仍可开或关，表单上看到的值与 argv 一一对应。
- 镜像系列的「常用参数/环境变量候选」只是按钮：点了才写进用户的 `extra_args` 或环境变量行，不点不生效。

优先级：显式字段 > `extra_args` > 模板 args；同一参数两处给出不同值时拒绝，而不是悄悄挑一个。

## GPU/芯片方言

argv 层面的硬件规则**只有** vLLM 的三条兼容修正，全部是补缺：字段、模板或用户已经给了同一 flag 时不生效。

| 规则 | 条件 | 注入 |
|---|---|---|
| `turing-no-bf16` | NVIDIA 且 compute capability < 8.0（V100、T4 等） | `--dtype float16` |
| `deepseek-mla-fp8-kv` | DeepSeek MLA 架构，非昇腾 | `--kv-cache-dtype fp8` |
| `minimax-block-size` | MiniMax 架构 | `--block-size 128` |

判断依据取自分配到的第一张 GPU 的厂商、架构与 compute capability。SGLang 没有这类规则；昇腾、海光、PPU
在 argv 层没有硬编码规则。厂商差异来自两处：

- **档位选择**：推理模板按 GPU 匹配条件（谓词）为每类卡选出不同档位（`chipmatch`），各档位自带 args 与 env；每次重调度都会复查。
- **agent 设备注入**：见「agent 注入」。

dtype 兼容矩阵只用于准入与告警，不改写 argv。

## 调度推导值

- 分配到的 GPU 集合决定 `--tensor-parallel-size`/`--tp-size`，最终 argv 还要通过拓扑校验。
- 档位的 placement 解析器可以输出变量，见[变量展开](#变量展开)。
- 模型权重大小决定 KV 磁盘层挂载的容量上限（`size_hint`）。
- 估算器使用的 `max_model_len`、显存利用率等只参与估算，**不会写回 argv**。

## 推理模板档位

档位字段语法见 [推理目录 model.yaml 语法参考](inference-catalog-spec.md)，此处只写它们落到哪里：

| 档位字段 | 落点 |
|---|---|
| `args` | 字典能识别的拆成类型化字段；其余作为模板剩余参数原样透传，排在引擎注入之后。模板写过的 flag 平台不再注入，用户写的同名 flag 覆盖模板 |
| `env` | `env_layers.template` |
| `entrypoint` | 只替换可执行文件部分，保留引擎生成的模型与拓扑参数 |
| `pre_start_argv` / `pre_start_script` | 由 agent 包装在主命令之前执行（见「agent 注入」） |
| `assets` | agent 只读挂载到 `unpack_to` |
| `components` | 主组件成为模型挂载路径，其余以只读挂载进入 |
| `api` | API 契约与健康检查路径 |
| `shm_bytes` | 容器 `/dev/shm` 的下限，见「`/dev/shm` 大小」；随档位快照保存，之后改模板不影响已有部署 |
| `memlock_unlimited` | 为 `true` 时容器带 `--ulimit memlock=-1:-1`，见「锁定内存」；随档位快照保存 |
| `cpu_limit_millis` / `memory_limit_bytes` | 容器 CPU 与内存上限的模板层，见「容器 CPU 与内存上限」；随档位快照保存，之后改模板不影响已有部署 |
| `start_timeout_sec` | 启动等待上限的模板一步（来源 `template`），见「启动等待上限」；随档位快照保存，之后改模板不影响已有部署 |
| `docker_args` | 追加到 `docker run` 的最前面，排在部署自己的 `docker_args` 与平台追加的参数之前，见「docker run 参数的三层顺序」；随档位快照保存，之后改模板不影响已有部署 |
| `image` | 部署使用的镜像；无需先在镜像目录登记 |

模板档位固定使用 `engine` 命令模式；`image-entry`、`manual` 只能由本次部署显式选择。

## 拓扑

- **多机**：rank 0 为 leader，其余为 headless follower。vLLM 注入 `--distributed-executor-backend mp --nnodes --node-rank --headless --master-addr --master-port`（端口默认 29500），`VLLM_HOST_IP` 取节点的参数网络地址；SGLang 注入 `--nnodes --node-rank --dist-init-addr`。
- **peers 文件**：每个 rank 带一份列出全组 rank 与 rail 的只读 JSON，路径在 `GPUWORKS_PEERS_FILE`，见下文「多机 peers 文件」。
- **参数网络**：注入 `NCCL_SOCKET_IFNAME`、`GLOO_SOCKET_IFNAME`、`NCCL_IB_*`、`UCX_NET_DEVICES` 等系统层 env；使用 RDMA 时追加 docker 参数 `--device /dev/infiniband --ulimit memlock=-1 --cap-add IPC_LOCK`（ADR 0027）；部署自己的 docker 参数已写 `memlock` 时不再追加这一项，见「锁定内存」。
- **PD 分离**：按角色生成 vLLM `--kv-transfer-config` 或 SGLang `--disaggregation-*`，以及 NIXL/UCX 相关 env 与主机挂载；`vllm-mooncake` 另在 `kv_connector_extra_config` 写 `mooncake_protocol`（主机 RDMA 网络为 `rdma`，否则 `tcp`），并给 prefill 设 `VLLM_MOONCAKE_BOOTSTRAP_PORT`、给所有实例设 `VLLM_HOST_IP`，模型含线性注意力或 Mamba 层（`config.json` 的 `layer_types`）时再加 `--no-disable-hybrid-kv-cache-manager`（模板或用户写了任一极性时不加）；模板或用户写 connector 参数会被拒绝（ADR 0028）。

sleep、LoRA、投机解码、KV 卸载等特性只在对应字典字段被声明时注入参数，例如 vLLM sleep 注入
`--enable-sleep-mode` 与 `VLLM_SERVER_DEV_MODE=1`。

### 多机 peers 文件（`GPUWORKS_PEERS_FILE`）

多机部署（`nnodes > 1`，含多机 PD 角色）的每个 rank 都带一份只读 JSON，列出同组全部 rank 的位置，配方据此写自己的 rendezvous 或 rank table（fleet.conf、HCCL rank table、Mooncake 配置等），不必自建发现。文件在 `/gpuworks/peers.json`：agent 把它写在实例自己的运行时挂载目录里并只读挂载到这里，容器每次启动重写，实例删除时一并删除。路径既是启动变量 `${GPUWORKS_PEERS_FILE}`（模板的 args、env、准备脚本与手写命令里都会展开），也以同名同值的系统层 env `GPUWORKS_PEERS_FILE` 出现在容器里。多机启动里这个变量总展开为该路径，组内 rank 尚未放置时（如部署表单的汇总预览）也一样，文件是否挂载另由 peers 决定；单机启动在模板字段里引用 `${GPUWORKS_PEERS_FILE}` 会报错，和单机引用 `${GPUWORKS_MASTER_ADDR}` 一样；手写命令里则与其他本次没有的变量一样留给 shell。`/gpuworks` 是平台放自己文件的目录，见[推理目录语法](inference-catalog-spec.md#变量展开)中的平台路径规则。

内容在组被放置时确定（对应 Go 类型 `proto.PeersFile`，决策见 [ADR 0078](../adr/0078-multi-node-peers-file.md)），各 rank 的文件只有 `node_rank` 不同。字段名沿用启动变量（`node_rank`、`nnodes`、`node_addr`、`master_addr`、`master_port`，即对应变量的小写）与网络接口的词汇（节点的 `interface`、`hcas`，每条 rail 的 `name`、`netdev`、`ip`）；凡是同时作为启动变量存在的值，在每个 rank 上都与该 rank 的启动变量相等：

```json
{
  "version": 1,
  "node_rank": 1,
  "nnodes": 2,
  "master_addr": "192.168.177.51",
  "master_port": 29500,
  "network": {"type": "host_rdma", "link_layer": "roce"},
  "ranks": [
    {
      "node_rank": 0,
      "node_uuid": "3f0c…",
      "node_name": "gb10-1",
      "hostname": "gb10-1",
      "node_addr": "192.168.177.51",
      "management": {"interface": "eno1", "ip": "10.0.0.51"},
      "interface": "enp1s0f1np1",
      "hcas": [
        {"name": "roceP2p1s0f1:1", "device": "roceP2p1s0f1", "port": 1, "netdev": "enP2p1s0f1np1", "ip": "192.168.178.51"},
        {"name": "rocep1s0f1:1", "device": "rocep1s0f1", "port": 1, "netdev": "enp1s0f1np1", "ip": "192.168.177.51"}
      ]
    },
    {
      "node_rank": 1,
      "node_uuid": "9a41…",
      "node_name": "gb10-2",
      "hostname": "gb10-2",
      "node_addr": "192.168.177.52",
      "management": {"interface": "eno1", "ip": "10.0.0.52"},
      "interface": "enp1s0f1np1",
      "hcas": [
        {"name": "roceP2p1s0f1:1", "device": "roceP2p1s0f1", "port": 1, "netdev": "enP2p1s0f1np1", "ip": "192.168.178.52"},
        {"name": "rocep1s0f1:1", "device": "rocep1s0f1", "port": 1, "netdev": "enp1s0f1np1", "ip": "192.168.177.52"}
      ]
    }
  ]
}
```

| 字段 | 含义 |
|---|---|
| `version` | 形状版本，当前 `1`；字段含义变化才升版本，只新增字段不升，读者应忽略不认识的键 |
| `node_rank` / `nnodes` | 读者自己的 rank（等于 `${GPUWORKS_NODE_RANK}`，0 为 leader）与组内 rank 数（等于 `${GPUWORKS_NNODES}`，也是 `ranks` 的长度） |
| `master_addr` / `master_port` | 全组的 rendezvous，等于 `${GPUWORKS_MASTER_ADDR}`、`${GPUWORKS_MASTER_PORT}`；没有时省略 |
| `network` | 组共用的参数网络：`type`（`host_rdma`、`host_ethernet`、`accelerator_rdma`、`accelerator_hccs`）与 `link_layer`（`infiniband`、`roce`、`hccs`，以太网为空）；走管理网络时省略 |
| `ranks[].node_rank` | 该 rank 的序号 |
| `ranks[].node_uuid` / `node_name` / `hostname` | 节点在平台里的身份与名字，以及节点上报的主机名 |
| `ranks[].node_addr` | 该 rank 对组宣告的地址，等于它自己的 `${GPUWORKS_NODE_ADDR}`：参数网络上的地址，没有时为可路由的管理地址 |
| `ranks[].management` | 节点在管理网络上的 `interface` 与 `ip`；agent 未上报时省略 |
| `ranks[].interface` | 承载组 bootstrap 流量的主机网卡；未解析出时省略 |
| `ranks[].hcas[]` | 参数网络在该节点上的 rail，顺序与 `NCCL_IB_HCA` 相同：主机 RDMA 网络为 RDMA 端口，加速卡网络为卡的端口，以太网为空。`name` 是平台对 rail 的命名（RDMA 端口为 `设备:端口`，如 `rocep1s0f1:1`；卡为 `npu3`），`device`、`port` 是 RDMA rail 拆开的设备与端口（卡为空），`netdev` 是持有该 rail 地址的主机网卡（RoCE 下即 GID 表对应地址所在的网卡，可能是端口之上的 bridge、bond），`ip` 是 rail 自己的 IPv4 地址（RoCE 为经端口 GID 表核实的地址，否则取网卡地址；IPoIB 地址；卡的端口地址），未上报时省略 |

文件只写平台放置时已知、或 agent 上报的事实；RoCE GID index 这类在容器里探测的值不写。peers 文件由 agent 写，按[模板与平台的分工](inference-catalog-spec.md#模板与平台的分工)里统一的 agent 能力规则下发（能力 `launch.peers_file`，旧版本 agent 不宣告）：模板在启动字段里引用 `${GPUWORKS_PEERS_FILE}` 时，旧 agent 的节点以 `agent_capability_missing` 拒绝；没有引用时，旧 agent 上的 rank 照常启动，只是既没有文件也没有这个环境变量（同组其他 rank 的文件里仍列出它）。单机部署没有 peers 文件，引用该变量会像引用 `MASTER_ADDR` 一样在部署时报错。

## 用户输入与容器覆盖

### 参数

字典字段与 `extra_args` 见「参数字典」；`quick_params_unset` 表示显式关闭模板或默认开启的参数。

### 命令模式

| 模式 | entrypoint | argv | env |
|---|---|---|---|
| `engine`（默认） | 引擎生成；覆盖 entrypoint > 模板 entrypoint | 引擎参数 + 模板剩余 + 用户剩余 | 系统 → 模板 → 用户 |
| `image-entry` | 空（使用镜像 ENTRYPOINT），可覆盖 | 覆盖命令（若有）+ 引擎参数向量 | 系统 → 模板 → 用户 |
| `manual`（手写命令） | `/bin/sh -c`，整段脚本由用户写 | 带 `GPUWORKS_` 前缀的平台变量按 rank 展开；单机非 PD 写成数字的 `--port` 是指定的端口，其他情况 `--port` 改写成平台分配值；配置了引擎别名时改写 `--served-model-name` | 单机非 PD **不含系统层**，只有模板 → 用户；多机 rank 与 PD 实例为系统 → 模板 → 用户 |

手写命令勾选「命令已包含准备脚本」后，模板的准备脚本不再执行，避免重复。多机与 PD 的手写命令由所有 rank 共用，
必须引用能区分 rank 的变量，否则评估与创建返回 `MANUAL_COMMAND_RANK_BLIND`，见
[多机与 PD 的手工命令](../explanation/launch-config.md#多机与-pd-的手工命令)。手写命令要写 `--port ${GPUWORKS_API_PORT}`，没写端口时评估给出 `MANUAL_COMMAND_PORT_UNSTATED` 提醒，见[手工命令的端口与平台变量](../explanation/launch-config.md#手工命令的端口与平台变量)；
写成数字是指定端口，被占用的节点放不了副本，见[指定 API 端口](../explanation/launch-config.md#指定-api-端口)。

### 容器覆盖字段

| 字段 | 作用 | 限制 |
|---|---|---|
| `env` / `env_unset` | 设置或删除部署启动环境中的变量 | 同一变量同时设置和删除时返回 `CONTAINER_ENV_SET_AND_UNSET`；设备与 dGPU 的 env 由 agent 在节点上注入，不受影响 |
| `extra_mounts` | 主机目录、命名卷或已注册模型（`model_id`）→ 容器路径，可只读；模型行总是只读，部署像依赖模板组件一样依赖该模型：节点上没有时按模型所在存储获取，启动时挂载节点上的实际目录，例如把投机解码的 draft 挂到 `/draft` | 每行只有一个来源；路径须绝对、非根；不得与平台挂载重叠或嵌套；`model_id` 须是已注册模型（`MOUNT_MODEL_NOT_FOUND`）；卷名以字母或数字开头、只含字母数字与 `_.-`（`MOUNT_VOLUME_INVALID`）；命名卷由容器运行时创建并保留，只有 docker 与 nerdctl 节点能挂，udocker、Kubernetes 与宿主机进程节点拒绝启动（`MOUNT_VOLUME_UNSUPPORTED`） |
| `model_mount_path` | 模型挂载路径（默认 `/model`），同时改写命令里的模型路径 | 有模型组件时不得改主组件路径 |
| `shm_bytes` | 容器 `/dev/shm` tmpfs 的大小上限，不是内存预留；不填为引擎基线 16 GiB 加上 CPU 内存层的大小（没开内存层就是 16 GiB），模板档位声明了 `shm_bytes` 且更大时取模板的值；docker 参数含 `--ipc=host` 时启动配置不带大小（也不下发 `--shm-size`），容器共用宿主机 `/dev/shm` | 与 `--ipc=host` 同时设置被拒（`SHM_SIZE_WITH_HOST_IPC`）；小于 CPU 内存层被拒（`SHM_BELOW_KV_CPU_TIER`） |
| `docker_args` | 按顺序追加到 `docker run`，排在模板档位自己的 `docker_args` 之后；最终的参数里还有平台追加的 RDMA 选项，以及模板档位 `memlock_unlimited` 带来的 `--ulimit memlock=-1:-1`，见「docker run 参数的三层顺序」 | 见下表 |
| `entrypoint_display`、`cmd_display`、`command_mode`、`command_includes_preparation` | 见命令模式 | — |

额外挂载写在 `container_overrides.extra_mounts`。若 NFS 已挂载到计算节点，用 `host_path` 填节点上的绝对路径，用 `container_path` 填容器内的路径。`host_path` 与 `volume` 只有默认租户的部署能写，见[取得宿主访问的项](#取得宿主访问的项)。
预检、创建和编辑会以 `REQUEST_FIELD_MISPLACED` 拒绝 `container_overrides.mounts` 或挂载行的 `storage`，`params.field` 和 `params.use` 分别指明原字段和正确位置。编辑旧部署时，草稿会去掉这些无效字段，保留实际生效的挂载配置。

### `/dev/shm` 大小

vLLM 把 CPU 内存层（字典参数 `kv_offloading_size`，GiB）放在 `/dev/shm` 里，所需空间等于整个内存层
（所有 worker 的总量，不是每个张量并行 rank 各一份；实测 19 GiB 的内存层要 19450 MiB）。
容器的 `/dev/shm` 比它小，引擎启动就以 `Insufficient space in /dev/shm` 退出，所以 `ResolveLaunch`
按下面的规则推导大小，`--kv-transfer-config` 里的 `cpu_bytes_to_use` 与这里读的是同一个值
（`deploy.KVCPUTierBytes`）：

```mermaid
flowchart LR
    IPC{"docker_args 含\n--ipc=host?"}
    IPC -->|是| Host["沿用宿主机 /dev/shm\n（不下发 --shm-size）"]
    IPC -->|否| Explicit{"部署显式填了\nshm_bytes?"}
    Explicit -->|是| Check{"shm_bytes >=\nCPU 内存层?"}
    Check -->|否| Err["拒绝: SHM_BELOW_KV_CPU_TIER"]
    Check -->|是| UseExp["使用部署填写的值"]
    Explicit -->|否| Derive["取较大值:\nmax(16 GiB + CPU 内存层, 模板 shm_bytes)"]
```

| 情况 | `/dev/shm` |
|---|---|
| docker 参数含 `--ipc=host` | 不带大小，容器用宿主机的 `/dev/shm`（此时不校验内存层） |
| 部署填了 `shm_bytes` | 用填的值（盖过模板的 `shm_bytes`，即使比它小）；小于 CPU 内存层时 `ResolveLaunch` 就报 `SHM_BELOW_KV_CPU_TIER`（参数 `shm_gib`、`tier_gib`） |
| 没填 | 「引擎基线 + CPU 内存层」与「模板档位的 `shm_bytes`」中较大的一个；没开内存层、模板也没声明就是引擎基线 |

- 模板档位的 `shm_bytes` 是引擎自己需要的 `/dev/shm` 总量（例如 DeepInfer 把约 400 GB 的 Engram 表放在共享内存里；DeepSeek-V4.1-Flash 原版与 1017 的 A3 档各声明 512 GiB，容纳两张约 103 GiB 的本地 DP 共享表），所以与派生值取较大者，而不是相加；它不属于容器覆盖，镜像目录同样不贡献它（ADR 0031 不受影响）。部署自己填的 `shm_bytes` 永远优先，模板的值不会让一个小于内存层的显式值通过校验。模板声明的值超出节点实际内存时，容器照常启动（`--shm-size` 只是上限，不是预留），写入超限时由引擎报错。
- 基线保留给 NCCL、torch IPC 等其他共用 `/dev/shm` 的东西：内存层分配失败时 16 GiB 是完全空闲的，所以是相加而不是从中划出。填写的值只要求不小于内存层，要给这些留余量由部署者自己加。
- 内存层只在引擎能表达该参数、且命令由平台生成时才算。手写命令（`manual`）或完整的 `cmd_display` 覆盖由用户负责自己的命令，平台不按快速参数里残留的内存层推导，也不据此拒绝。
- PD 分离只有 prefill 角色带内存层（decode 角色的卸载配置被去掉），所以 decode 实例仍是引擎基线；部署级的 `shm_bytes` 对两个角色同样适用，因此必须满足 prefill。预览里每个实例的 `shm_bytes` 各自如实给出。
- 评估接口把该错误挂在共享内存控件（`container_shm_gib`）旁，创建接口返回 400，两者都在任何东西开始运行之前。
- 不校验的情况：udocker 没有 `--shm-size`，容器用宿主机的 `/dev/shm`（默认是内存的一半）；`--ipc=host` 也用宿主机的。平台目前不上报宿主机 `/dev/shm` 的大小，这两种情况内存层超出宿主机 `/dev/shm` 时仍会在引擎启动时失败。

### 锁定内存（memlock）

有的引擎要把大块主机内存锁页（例如 DeepInfer 用 `cudaHostRegister` 锁住约 197 GB 的 Engram 表，DeepSeek 的 A3 档用 `aclrtHostRegisterV2` 注册共享 Engram 表），默认的 `memlock` 上限会让它启动失败。模板档位写 `memlock_unlimited: true` 即可只对该部署的容器取消上限，不改宿主机。DeepSeek-V4.1-Flash 原版与 1017 的 A3 档都这样声明，不在模板 `args` 里重复写 Docker 的 memlock 参数。

| 情况 | 最终 docker 参数里的 `memlock` |
|---|---|
| 部署自己的 `docker_args` 写了 `--ulimit memlock=…`（`--ulimit memlock=…`、`--ulimit=memlock=…` 两种写法都算） | 用部署写的那一条，模板与 RDMA 都不再追加 |
| 没写，档位 `memlock_unlimited: true` | `--ulimit memlock=-1:-1` |
| 没写，主机 RDMA 网络上的多机 rank 或 PD 实例 | `--ulimit memlock=-1`（档位同时写了 `memlock_unlimited` 也只有这一条） |
| 没写，档位未声明（缺省或 `false`），也不在主机 RDMA 网络上 | 不带 `memlock` |

- 最终参数里 `memlock` 至多一条，由 `deploy/memlock.go` 的 `launchDockerArgs` 统一决定。
- 这一项在 `ResolveLaunch` 里生成，所以部署页的「运行规格」预览（评估接口的 `docker_args`）和实例详情的运行时信息显示的就是容器真正会带的参数。
- 取消上限需要容器有权限：docker 在默认配置下允许 `--ulimit memlock=-1`；udocker 只解析 `--device`，不应用 ulimit；Kubernetes 的 Pod 没有 ulimit，这一项变成能力 `IPC_LOCK`，其他 `--ulimit` 用节点容器运行时的上限（[ADR 0052](../adr/0052-kubernetes-nodes.md) 2026-12-24 的修订）。
- 档位的值随部署的档位快照保存，之后改模板不影响已有部署。

### 容器 CPU 与内存上限

> [!NOTE]
> **三层回退与哨兵值语义**：按 **部署 (`container_resources`) > 模板档位快照 > 站点默认（每卡 × 卡数）> 不限** 依次取值。每层中 `0` 表示沿用下一层，`-1` 表示显式不限；请勿在 `docker_args` 中手写 `--cpus` / `--memory`（会被 `DOCKER_ARG_USE_RESOURCE_FIELD` 拒绝）。

容器的 CPU 上限（CFS 配额，单位毫核，不是绑核）与内存硬上限各自取第一个给出值的层：部署 > 模板档位快照 > 站点默认 > 不限（[ADR 0121](../adr/0121-container-cpu-and-memory-limits.md)）。每层 `0` 表示沿用下一层，`-1` 表示明确不限，小于 `-1` 报 `CONTAINER_LIMIT_INVALID`（`params.resource` 为 `cpu` 或 `memory`；模板档位在导入时就报 `CATALOG_CPU_LIMIT_INVALID` / `CATALOG_MEMORY_LIMIT_INVALID`）。部署层是创建与编辑请求的 `container_resources`（编辑时不写就保持，见 [API 参考](api.md)），模板层是档位的 `cpu_limit_millis`、`memory_limit_bytes`，站点默认是设置项 `container_resources` 的每卡值乘以实例的卡数，没有卡的实例按 1 张算。评估响应的 `resources` 给出解析结果。

- 解析结果在启动配置的 `resources` 里，每项带来源（`deployment`、`template`、`site_default`）；两项都不限时不带 `resources`。
- 内存上限不能低于引擎整块写入主机内存的量（CPU 内存层加 `cpu_offload_gb`），否则报 `CONTAINER_MEMORY_LIMIT_BELOW_LAUNCH_NEED`。容器不另给 swap：`--memory-swap` 等于 `--memory`。
- 带上限的启动只放到 agent 宣告了 `launch.resource_limits` 能力的节点，否则该节点被拒（`agent_capability_missing`）。agent 能说明自己为什么不能执行时，原因随 `params.unavailable_code` 与 `params.runtime` 给出：`RESOURCE_LIMITS_RUNTIME_UNSUPPORTED`（运行时本身没有容器上限，如 runveil）或 `RESOURCE_LIMITS_CGROUP_UNAVAILABLE`（缺少 cgroup 控制器，或探测没有应答）；没有原因说明 agent 版本早于这项能力。
- 上限只写在这些字段里，docker 参数里的上限选项被拒绝（`DOCKER_ARG_USE_RESOURCE_FIELD`，见「docker 参数里不允许的项」）。升级时，部署、部署的档位快照与模板档位的 docker 参数里写着的上限，按 docker 的读法搬进同一层的字段（该字段已有值时保留字段的值）；没有字段对应的（swap、软预留、单独的 `--cpu-period`、读不懂的值）丢弃并写一条日志。

### docker run 参数的三层顺序

模板档位自己的 `docker_args`（推理目录字段，见 [推理目录语法](inference-catalog-spec.md)）是部署
`docker_args` 的模板层：与 `shm_bytes`、`memlock_unlimited` 一样，随档位快照保存，之后改模板不影响
已有部署。最终 `docker run` 参数的顺序固定为：

1. 模板档位的 `docker_args`
2. 部署自己的 `docker_args`（容器覆盖字段）
3. 平台追加的参数（拓扑 RDMA 选项、`memlock_unlimited` 带来的 `--ulimit`，见「锁定内存」）

前两层里把选项和值写在同一项的（如 `--group-add video`），下发时拆成两个参数；`=` 之后的空格属于值。

校验与部署自己的 `docker_args` 完全一致（`deploy.ValidateDockerArgs`，见下节「docker 参数里不允许的项」），
对模板档位自己的 `shm_bytes` 生效：一个模板写 `--ipc=host` 又写 `shm_bytes` 在导入时就被拒绝。

部署自己没写 `--ipc=host`，但选中的模板档位写了：部署自己填的 `shm_bytes` 因此不生效，这时拒绝而不是
静默忽略（`SHM_SIZE_WITH_HOST_IPC`），因为那个大小根本不会生效，参见「`/dev/shm` 大小」。

评估接口的 `docker_args`（部署页「运行规格」预览）与实例详情的运行时信息已经是三层合并后的结果，
与容器真正拿到的参数一致。

### docker 参数里不允许的项

平台自己的 docker 参数（RDMA）不受此限；这里的校验（`deploy.ValidateDockerArgs`）对部署自己的
`docker_args` 与模板档位自己的 `docker_args` 一视同仁。

| 写法 | 错误码 | 应改为 |
|---|---|---|
| `--name`、`-d`/`--detach`、`-a`、`--rm`、`--restart`、`--network`/`--net`、`-p`/`--publish`、`-P`、`--gpus`、`--runtime` | `DOCKER_ARG_PLATFORM_MANAGED` | 由平台设置，不可改 |
| `--shm-size` | `DOCKER_ARG_USE_SHM_FIELD` | `shm_bytes` |
| `-e`、`--env`、`--env-file` | `DOCKER_ARG_USE_ENV_FIELD` | 环境变量行 |
| `-v`、`--volume`、`--mount` | `DOCKER_ARG_USE_MOUNT_FIELD` | 挂载行 |
| `--entrypoint` | `DOCKER_ARG_USE_ENTRYPOINT_FIELD` | entrypoint 覆盖 |
| `--cpus`、`--cpu-quota`、`--cpu-period`、`-m`/`--memory`、`--memory-swap`、`--memory-reservation` | `DOCKER_ARG_USE_RESOURCE_FIELD` | CPU 与内存上限字段（绑核 `--cpuset-cpus` 不受限） |
| 既不是选项、也不是选项的值的参数，如多出来的一个词或 `--` | `DOCKER_ARG_NOT_AN_OPTION` | 去掉；是某个选项的值时，用 `=` 写在该选项后面 |
| 取值的选项写在本层最后、后面没有值，如 `["--hostname"]` | `DOCKER_ARG_VALUE_MISSING` | 写上它的值，或去掉 |
| `--ipc=host` 且同一层自己的 `shm_bytes` 非零 | `SHM_SIZE_WITH_HOST_IPC` | 清空该层 `shm_bytes`，或去掉 `--ipc=host` |

判断的是启动时实际执行的参数：以选项开头的一行在第一个空格处拆成两个参数，所以 `--init --network=host` 里的 `--network` 同样拒绝；拆出来的后一半确定是选项的值时不算（`--ulimit memlock=-1:-1`），但 `--gpus`、`--runtime`、`--device` 写成值也算，因为 agent 按文本找它们。错误里的 `arg` 是原文那一行。已有部署存着这类项的，编辑时要去掉，否则拒绝，克隆也拒绝；写在行中、以前没有被发现的，重启、唤醒、扩缩照旧执行。行中的 `--ipc=host` 与 `shm_bytes` 同时存着的同样处理，启动时不写共享内存大小。

既不是选项、也不是选项的值的参数，docker 不会读成选项，所以拒绝（`arg` 是原文那一行，`argument` 是那个参数）。平台认识的选项按 docker 的读法：`--init x` 里的 `x` 拒绝，`--label x` 里的 `x` 是值。平台不认识的选项可能取值，所以紧跟着的一个词按值接受，再后面的词拒绝；紧跟着的 `--` 仍然拒绝。已有部署存着这类参数的照旧启动，编辑时要去掉，克隆拒绝。

平台认识的取值选项写在一层的最后、又没有值时，会把后一层或平台追加的下一个参数当成自己的值，所以拒绝（`arg` 是原文那一行，`option` 是那个选项）。每一层单独判断：模板层最后的 `--hostname` 不会用部署层的第一个参数作值。平台不认识的选项写在最后时，分不清是开关还是缺了值，照常接受。已有部署与已存下的模板按上一段同样处理。

评估接口一次给出全部不合规的项，挂在部署表单的 docker 参数或共享内存控件旁；创建接口返回 400。udocker 运行时只解析其中的 `--device`。
模板档位的 `docker_args` 不合规会在导入时被拒绝，不会留到部署阶段才发现。以前导入、不合规的项写在行中的模板仍然可以读取，集群成员之间照常复制。

### 取得宿主访问的项

部署自己写的 `docker_args` 与额外挂载里，下面这些项让容器取得节点本身的访问权限或绕过隔离（[ADR 0129](../adr/0129-container-host-access-refused-by-default.md)）。
安全设置 `container_host_access`（默认关闭，只有平台管理员能改，见 [安全](security.md)）关闭时它们被拒绝；打开后照常接受，评估对每一项给出警告。

| 项 | 什么时候算 |
|---|---|
| `--privileged` | 除了 `--privileged=false` |
| `--use-api-socket`（docker 把节点的 API socket 和镜像仓库凭据挂进容器） | 除了 `--use-api-socket=false` |
| `--pid` | 任何值 |
| `--ipc` | `host`、`container:<名字>` |
| `--uts`、`--userns`、`--cgroupns` | `host` |
| `--cap-add` | docker 默认能力之外的任何能力，以及 `ALL`（大小写、`CAP_` 前缀不影响） |
| `--security-opt` | 除了 `no-new-privileges` |
| `--device`、`--device-cgroup-rule`、`--volumes-from`、`--cgroup-parent`、`--cidfile`、`--label-file` | 任何值 |
| nerdctl 的 `--pidfile`、`--init-binary` | 任何值 |
| nerdctl 的 `--rootfs` | 除了 `--rootfs=false` |
| nerdctl 的 `--log-driver`、`--log-opt` | `binary://` 开头的日志驱动；`log-path=` |
| `--sysctl` | Pod Security Baseline 安全集合之外的键 |
| `--annotation`，以及 `--label`/`-l`（nerdctl 把 label 作为注解交给运行时） | 键名请求 CDI 设备：第一个 `/` 之前的前缀以 `cdi.k8s.io` 结尾，如 `cdi.k8s.io/<名字>`、`nvidia.cdi.k8s.io/<名字>`，不分大小写 |
| 挂载行的 `host_path` | 按字面清理后等于、在里面或者是这些目录的上级：`/etc`、`/root`、`/boot`、`/proc`、`/sys`、`/dev`、`/run`、`/var/run`、`/var/lib`、`/usr`、`/bin`、`/sbin`、`/lib`、`/lib32`、`/lib64`、`/libx32`、`/opt/gpuworks`（`/opt/gpuworks/models` 及其下面不算） |

- 与上一节一样按启动时实际执行的参数判断：`--init --privileged` 写在一行里也算，`arg` 是原文那一行。
- 拒绝时评估把 `DOCKER_ARG_HOST_ACCESS_REFUSED`（`arg`、`option`）报在 docker 参数控件旁、`MOUNT_HOST_PATH_HOST_ACCESS_REFUSED`（`host_path`、`protected`）报在挂载行旁，一次列出全部；创建、编辑、克隆返回 400，码与参数相同。
- 接受时的警告是 `DOCKER_ARG_HOST_ACCESS` 与 `MOUNT_HOST_PATH_HOST_ACCESS`。
- 模板档位自己的 `docker_args` 写了这些项不拒绝，只警告：模板只有平台管理员能写。平台自己加的参数（RDMA、memlock）不算。
- 已经带着这些项的部署照常运行，重启、唤醒等不再判断；编辑可以保留部署已有的项（换一种写法也算同一项），新加的按开关判断；克隆按新部署判断。
- 挂载只按路径字面判断，节点上的符号链接不解析。
- 其他注解不拒绝，部署层和模板层都给警告 `DOCKER_ARG_ANNOTATION`（`arg`）。请求 CDI 设备的注解按上表处理：节点的运行时读这类注解时（nvidia 运行时、containerd 的 CRI），一行 `cdi.k8s.io/<名字>=nvidia.com/gpu=all` 就能让容器拿到整机的 GPU，见 ADR 0129 决策 2。

**默认租户之外的部署**：开关不放行，编辑也不沿用（[ADR 0129](../adr/0129-container-host-access-refused-by-default.md) 决策 9）。除了上表的每一项，还拒绝任何 `host_path`、任何命名卷，值里写了节点路径的其他 docker 参数（路径在容器里的 `--workdir`、`--tmpfs`、`--health-cmd` 不算），以及不在已知安全清单里的 docker 选项（`--ulimit`、`--security-opt`、`--link` 与不认识的选项都在此列；`--log-opt` 只接受清单里的键），还有既不是选项、也不是选项的值的参数。

| 项 | 码 | 参数 |
|---|---|---|
| docker 参数 | `DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED` | `arg`、`option` |
| 挂载行的 `host_path` | `MOUNT_HOST_PATH_TENANT_REFUSED` | `host_path` |
| 挂载行的 `volume` | `MOUNT_VOLUME_TENANT_REFUSED` | `volume` |
| 下一节的设备开关 | `ENV_HOST_ACCESS_TENANT_REFUSED` | `key` |

按 `model_id` 挂载已注册的模型、模板档位自己的参数照常可用。

### 厂商运行时读取的环境变量

部署的 `env` 和镜像自带的 `ENV` 里，有些键由厂商的容器运行时或运行库读取，决定容器拿到哪些设备，或改变运行时挂进来的东西（[ADR 0129](../adr/0129-container-host-access-refused-by-default.md) 决策 8）。哪些键属于哪家、属于哪一档，写在各厂商自己的定义里（`internal/accelerator`）；server 按所有厂商的并集判断。

| 档 | 键 | 部署自己写时 |
|---|---|---|
| 选卡 | `NVIDIA_VISIBLE_DEVICES`、`HCU_VISIBLE_DEVICES`、`VHCU_VISIBLE_DEVICES`、`AMD_VISIBLE_DEVICES`、`DOCKER_RESOURCE_` 开头的键、`ASCEND_VISIBLE_DEVICES` | 接受，评估警告 `ENV_IGNORED`（`key`）：选卡由平台决定，agent 每次启动时让它不起作用 |
| 设备开关 | `NVIDIA_MOFED`、`NVIDIA_GDS`、`NVIDIA_NVSWITCH`、`NVIDIA_GDRCOPY`、`NVIDIA_IMEX_CHANNELS`，值不是空、也不是关闭值（`disabled`，IMEX 为 `void`）时 | 与上节的项相同：`container_host_access` 关闭时拒绝（`ENV_HOST_ACCESS_REFUSED`，`key`），打开时接受并警告（`ENV_HOST_ACCESS`） |
| 平台自管 | `ASCEND_VNPU_SPECS`、`ASCEND_RUNTIME_OPTIONS`，有值时 | 拒绝，没有开关（`ENV_PLATFORM_OWNED_REFUSED`，`key`） |
| 运行时选项 | `ASCEND_RUNTIME_MOUNTS`、`ASCEND_ALLOW_LINK` | 接受，评估警告 `ENV_VENDOR_RUNTIME_OPTION`（`key`） |

- 拒绝报在环境变量行旁（`container_env_rows`），一次列出全部；创建、编辑、克隆返回 400，码与参数相同。
- 模板档位自己的 `env` 写了这些键不拒绝，每一个都给警告（平台自管的那档是 `ENV_PLATFORM_OWNED`）。
- 已有部署与上节相同：编辑可以保留已有的设备开关与平台自管项（名字和值都相同才算同一项，预览给警告），克隆按新部署判断。

## 启动等待上限

实例启动后等引擎健康检查通过的最长时间（`start_timeout_sec`，秒，60–86400）按以下顺序决定，每一步的结果记在实例与评估响应的 `start_timeout_source`：

1. `cluster`：集群默认，设置 `deployment.start_timeout_sec`（出厂 1800）。
2. `template`：所选推理模板档位声明了 `start_timeout_sec` 时取代上一步。
3. `engine`：托管 vLLM 的最终环境显式声明 `VLLM_ENGINE_READY_TIMEOUT_S`、且它加 30 秒探测余量比上一步更长时，抬高到它（最多 86400）。
4. `deployment`：部署自己的 `start_timeout_sec` 取代以上全部，不再被抬高；短于引擎等待上限时只报冲突（`start_timeout_conflict`）。

模板与部署用的是同一个字段名、同一单位和同一取值范围；模板的值随档位快照保存，之后改模板不影响已有部署。值在实例创建时定下，修改只影响之后启动的实例。

## 环境变量分层

`ResolvedLaunch.env_layers` 记录每层来源，`env` 是合并结果：

1. `system`：引擎基线 env + 参数网络 env。
2. `template`：档位 env。
3. `user`：容器覆盖 env。

`env_unset` 可以删除引擎或模板设置的变量，例如删除 `HF_HUB_OFFLINE=1` 让自定义镜像联网下载。`env_layers` 保留各层的来源。
预检、新建和编辑部署时，如果同一变量同时出现在 `env` 和 `env_unset` 中，系统会提示修正容器环境变量。预检会列出所有同名冲突。
已有部署按保存的配置启动，旧配置中的同名冲突以 `env` 的值为准。克隆会原样复制已保存的容器覆盖。重新提交含同名冲突的配置前需要修正。

之后还有两类补充：SGLang 日志配置与 agent 的多机网卡填充都是补缺；agent 的设备与 dGPU env 覆盖以上所有层。

镜像内置 ENV 在容器运行时继承，只有被 `-e` 显式设置的键会被替换（例如昇腾 vcann-rt 会先读出镜像的
`LD_LIBRARY_PATH` 再追加驱动路径）。

udocker 运行时（runveil 与 udocker CLI 两种启动器）在非国产卡上自带
`LD_LIBRARY_PATH=/opt/nvidia-shim:/usr/local/nvidia/lib64:/usr/local/nvidia/lib:/usr/local/cuda/lib64`：部署 env
未设置该键时，它排在镜像值之前合并（去重、丢弃空段）；部署 env 设置了则原样采用部署值。

## 变量展开

每次启动都展开，作用于模板的 args、env、entrypoint 与准备脚本，以及 `manual` 模式的手写命令；其余用户输入**从不展开**。
写法 `${GPUWORKS_NAME}`，名称为大写字母、数字与下划线。可用变量：解析器输出，加上平台给出的 `GPUWORKS_GPU_COUNT`、
`GPUWORKS_TP_SIZE`、`GPUWORKS_MODEL_PATH`、`GPUWORKS_SERVED_MODEL_NAME`、`GPUWORKS_API_HOST`、`GPUWORKS_API_PORT`、
`GPUWORKS_NNODES`、`GPUWORKS_NODE_RANK`、`GPUWORKS_HEADLESS`，多机时另有 `GPUWORKS_NODE_ADDR`、`GPUWORKS_MASTER_ADDR`、
`GPUWORKS_MASTER_PORT`，带 peers 文件时另有 `GPUWORKS_PEERS_FILE`，PD 实例另有 `GPUWORKS_PD_ROLE`、`GPUWORKS_PD_SIDE_CHANNEL_HOST`、`GPUWORKS_PD_SIDE_CHANNEL_PORT`、`GPUWORKS_PD_LEADER_SIDE_CHANNEL_PORT`；
`PP_SIZE` 没有默认值。模板字段里不带前缀的旧写法（`${NODE_RANK}`）仍然展开；手写命令只展开带前缀的名字，其余 `${...}`
留给 shell。完整词表、出现条件与报错规则见[推理目录语法](inference-catalog-spec.md#变量展开)。

## agent 注入

agent 不重建目录、镜像或命令语义，只做以下节点事实相关的补充，按顺序：

1. 模型目录只读挂载到 `model_mount`。
2. vLLM 多机：`GLOO_SOCKET_IFNAME`、`NCCL_SOCKET_IFNAME` 为空时按 `VLLM_HOST_IP` 所在网卡填充。
3. 档位资产只读挂载。
4. 有准备脚本时写 `/gpuworks/pre-start.sh`（`set -eu`、脚本、`exec "$@"`），entrypoint 变为 `/bin/sh /gpuworks/pre-start.sh`，原命令作为参数。
5. 多机 rank 带 peers 文件时，把它写成只读文件并挂载到 `/gpuworks/peers.json`，见「多机 peers 文件」。
6. KV 磁盘层挂载源与配额。
7. **设备注入**（覆盖同名 env，替换已有的 `--gpus`/`--runtime`）：
   - NVIDIA：`--gpus "device=…"` + 从 0 开始编号的 `CUDA_VISIBLE_DEVICES`；docker 与 nerdctl 上 `NVIDIA_VISIBLE_DEVICES=void`，不论部署或镜像写了什么（卡由 `--gpus` 交给 toolkit，这个值只有默认运行时是 NVIDIA 的节点会读；Kubernetes 的 pod 里它是所选的卡）。实例没有分到卡时，同样写 `void` 和设备开关的关闭值（GWKS-903）
   - 海光：`--runtime runc`、`--device` kfd/DRM、`/opt/hyhal`、`--group-add video`、`HIP/ROCR/HYGON_VISIBLE_DEVICES`
   - AMD：`--runtime runc`、`--device` kfd 与所选卡的 render 节点
   - 昇腾 docker：`--runtime ascend` + `ASCEND_VISIBLE_DEVICES` 等；昇腾 nerdctl：`/dev/davinci*` 设备与驱动挂载（nerdctl 不读 containerd CRI 的默认运行时，本来就用 runc）
   - PPU：`/dev/alixpu*` 设备、`NVIDIA_VISIBLE_DEVICES=void`、`CUDA_VISIBLE_DEVICES`
   - 昆仑芯：Linux amd64 / Docker 整卡 TP；逐卡重新核对 UUID/BDF/minor 与 sysfs 后，注入所选 `/dev/xpuN` 和一个 `/dev/xpuctrl`。设备占用由公共计算进程清单上报，不以显存用量替代占用检查。模板参数遵循公共管理员契约，不另设厂商专属 Docker 参数过滤器。多机原生通信依赖见[厂商支持矩阵](support-matrix.md)。
   - `--runtime runc` 让默认运行时是某家厂商的节点不能再按环境变量加卡；Kubernetes 的 pod 不带它（kubelet 的默认运行时本来就是 runc）。
   - 该厂商的设备开关与平台自管的键，启动配置里没写时，由运行时驱动在启动容器时写关闭值（docker、nerdctl、Kubernetes；不进工作负载的 env），盖过镜像自带的：NVIDIA 的 `NVIDIA_GDS`、`NVIDIA_MOFED`、`NVIDIA_NVSWITCH`、`NVIDIA_GDRCOPY` 写 `disabled`，`NVIDIA_IMEX_CHANNELS` 写 `void`；昇腾的 `ASCEND_VNPU_SPECS`、`ASCEND_RUNTIME_OPTIONS` 不写，启动配置里写的空值也从组装后的启动配置中去掉，镜像自带的值保留（ascend-docker-runtime 在它已设置且同时指定 `ASCEND_VISIBLE_DEVICES` 时会创建任务失败，GWKS-965）。见[厂商运行时读取的环境变量](#厂商运行时读取的环境变量)。
8. **dGPU 分区**：服务端只下发显存上限、算力百分比与后端名，注入全部在 agent：
   - HAMi-core：挂载 `libvgpu.so`，`LD_PRELOAD`、`CUDA_DEVICE_MEMORY_LIMIT_<i>`，以及部署带算力百分比时的 `CUDA_DEVICE_SM_LIMIT`（部署请求目前不接受算力百分比，见 [dGPU 说明](../explanation/dgpu.md)）。启动配置里 HAMi-core 读来定限额的键先去掉，再写平台的值：显存上限（`CUDA_DEVICE_MEMORY_LIMIT` 与 `_<i>`）、共享缓存路径 `CUDA_DEVICE_MEMORY_SHARED_CACHE`、`CUDA_REDIRECT` 总是去掉，算力的键（`CUDA_DEVICE_SM_LIMIT` 与 `_<i>`、`GPU_CORE_UTILIZATION_POLICY`）只在平台限制算力时去掉。部署或模板写了前一组键，而部署是 NVIDIA 切片（带显存上限，后端为 `nvidia-dgpu` 或未指定）时，评估与编辑预览警告 `ENV_PARTITION_LIMIT_IGNORED`（`key`）
   - vcann-rt：挂载 `libvruntime.so` 等，`ENPU_DSMI_HOOK=1`、`LD_LIBRARY_PATH`
   - HGGC：挂载 `hggc_quota.so` 等，`LD_PRELOAD`、`HGGC_DEVICE_MEMORY_LIMIT_<i>`

详见 [dGPU 说明](../explanation/dgpu.md)。

## 运行时拼装

docker 的参数顺序：

```text
docker run -d --name gpuworks-<uuid前12位> --restart no
  --network host                 # Linux；其他系统改为 -p 127.0.0.1:<端口>:<端口>
  <docker_args>                  # 档位 docker_args + 部署 docker 参数 + 平台 RDMA 参数 + 档位 memlock_unlimited + 设备注入
  --label gpuworks.…=…           # 归属标签，见下
  --shm-size <shm_bytes>         # shm_bytes 为 0（--ipc=host）时省略
  -e …  -v …
  --entrypoint <entrypoint[0]> <镜像> <entrypoint[1:]> <argv>
```

nerdctl 顺序相同但不带 `--restart`；udocker 不支持网络、shm 与大部分 docker 参数。

docker 与 nerdctl 容器带归属标签，用于区分同一台机器上多个 agent（各自的状态目录、各自接入的管理节点）起的容器，只供排障查看，agent 不按标签选择或清理容器。值未知时不写该标签：

| 标签 | 值 |
| --- | --- |
| `gpuworks.server` | agent 连接的管理节点地址（`--server`）；server_dial 节点不知道该地址，不写 |
| `gpuworks.node` | 管理节点分配的节点 UUID |
| `gpuworks.state-dir` | agent 状态目录的绝对路径 |
| `gpuworks.instance` | 实例 UUID（仅实例容器） |
| `gpuworks.deployment` | 部署 ID（仅实例容器） |

例如 `docker ps -a --filter label=gpuworks.server=https://gpuworks.example:8800`，或 `docker inspect -f '{{json .Config.Labels}}' <容器>`。卡运行时检查与 dGPU 行为探针容器只带前三个标签。

## 相关文档

- ADR [0009](../adr/0009-flat-spec-catalog.md)（扁平档位）、[0013](../adr/0013-image-command-mode.md)（命令模式）、
  [0020](../adr/0020-launch-config-single-source.md)（启动配置单一来源）、[0021](../adr/0021-platform-params-copyable-command.md)（平台参数不进 argv）、
  [0022](../adr/0022-template-owned-deployment-launch.md)（模板主导启动）、[0031](../adr/0031-image-catalog-carries-no-launch-config.md)（镜像目录不承载启动配置）
- [推理目录 model.yaml 语法参考](inference-catalog-spec.md)、[镜像目录与推理镜像家族](image-families.md)
- [部署模型](../how-to/deploy-models.md)、[多机推理](../how-to/multi-node-inference.md)、[PD 分离](../how-to/pd-disaggregation.md)
