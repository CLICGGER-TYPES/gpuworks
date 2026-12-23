# ADR 0052: Kubernetes 是一种节点来源加一种运行时，卡按需向 kubelet 借用

日期：2026-10-19 · 状态：已接受

## 背景

用户已有带 GPU 的 Kubernetes 集群，希望不逐台装 agent 就接入，并且 gpuworks 的工作负载在 Kubernetes 里可见、可记账。
server 里有 30 余处依赖“节点后面有一个 agent”，agent 承担探测、镜像、模型文件、健康检查、sleep、日志、终端与隧道。

## 决策

1. **agent 以 DaemonSet 运行，新增运行时 `kube`**：实例是钉在本节点的裸 Pod（`spec.nodeName`、`restartPolicy: Never`、
   host 网络、hostPath 同路径挂载、ownerReference 指向 agent 的 DaemonSet）。server 下发的期望状态不变，不知道执行载体
   是 Pod；与 Mac 的 host 运行时（ADR 0044）同构。不做 agentless 虚拟节点，不做 Operator / CRD。
2. **集群接入令牌换节点 token**：独立的 `POST /api/v1/kube/enroll`，按 `(集群, 节点名)` 幂等，首次使用时绑定集群
   （`kube-system` namespace 的 UID）；hub 握手不变。server 不持有 kubeconfig、不连 apiserver（2026-10-22 由 [ADR 0063](0063-apply-to-cloud-clusters.md) 修订：从云账号接入的集群，经用户确认后用云厂商现发的短期 kubeconfig 应用 manifest，不保存）。
3. **每张卡一个分配者**：有 device plugin 时卡归 kubelet，gpuworks 为要用的卡起只申请 1 张卡的占位 Pod。device plugin
   不接受指定设备，所以借卡时一次为全部空闲卡各起一个占位 Pod（kubelet 没有选择余地），经 kubelet PodResources 认出
   每个占位 Pod 拿到的卡，退回不需要的；最后一个实例停止超过集群的空闲时间（默认 60 秒，2026-10-20 由 600 秒改定；-1 常驻；该时间由 server 实时下发，见 2026-11-14 修订）后归还。分给其他
   Pod 的卡作为外部占用上报，沿用“卡被平台外占用则不调度”的规则，调度器不改。
4. **只依赖标准库**：apiserver 用最小 REST 客户端（in-cluster ServiceAccount），PodResources 用标准库 h2c 与手写
   protobuf 解码；镜像操作委托 `k8s.io` 命名空间的 nerdctl。不引 client-go 与 gRPC。
5. **设备经 agent 自带的 device plugin，命令进节点的挂载命名空间**（2026-10-20 补充）：实例要的设备节点沿用各厂商
   docker / nerdctl 路径已验证的注入（`--device` 列表与驱动目录挂载）。agent 向 kubelet 注册每卡一个资源
   `gpuworks.ai/accelerator-<卡号>` 与各卡共用节点的 `gpuworks.ai/accelerator-shared`，实例 Pod 申请它要的，kubelet 经 Allocate 把设备
   节点交给容器；不要 privileged，不依赖厂商容器运行时与厂商 device plugin。按卡分资源名是因为 Allocate 不带 Pod 身份，
   只有资源名能指定是哪张卡。曾试过 Pod 注解 + CDI：kubelet 不把 Pod 注解交给容器，containerd 只认 device plugin 给的
   CDI，真机上设备并未注入（PPU 实例 `Failed to infer device type`）。agent 经 hostPID 以 `nsenter -t 1 -m` 在节点挂载
   命名空间运行 nerdctl、mount 与厂商 CLI：containerd socket、`certs.d`、exec 的 FIFO、NFS 挂载、厂商 CLI 依赖的 C 库都
   在节点自己的路径与版本上（PPU SDK 需要 glibc 2.38，agent 镜像是 2.36）。NVIDIA 的 CLI 由 NVIDIA 运行时注入：集群
   条目指定 RuntimeClass 时 agent 在其下运行；不指定时（默认）agent 容器用节点的默认运行时，托管 Kubernetes 的默认运行时就是
   NVIDIA 的，注入了 `nvidia-smi`，没注入时（k3s 默认 runc）agent 在节点上运行它；实例 Pod 用集群的 `nvidia` RuntimeClass，
   没有就用默认运行时（实例 Pod 的 RuntimeClass 现由 server 实时下发，见 2026-11-14 修订；这几句关于 agent 运行时与 `nvidia-smi` 的做法已由 2026-11-12 修订取代：agent 一律在默认运行时下运行，`nvidia-smi` 的查找见修订）。kubelet 用的 containerd 按 agent 容器的 shim 的 `-address` 认定，不按 socket 位置猜。
   一个集群条目一个厂商（已由 2026-11-12 修订取代：条目没有厂商）。device plugin 以非整卡分配（time-slicing、MIG、没有 HAMi 登记的 vNPU）时不借卡，卡报为外部占用并带原因；HAMi 与 ACK 共享 GPU 见第 7 条。
6. **生命周期跟随 Kubernetes**：节点 cordon 时平台同样 cordon；离线 15 分钟的节点经同集群在线 agent 确认已不存在且无实例时
   移除；节点自报引擎端口段，避开 NodePort 范围（已由 2026-11-14 修订取代：引擎端口段由条目决定，server 下发）。升级见第 8 条（2026-11-12 修订，此前是把 DaemonSet 换到与 server 同版本的镜像）。
7. **借卡方式随节点上的分配者而定**（2026-11-10 补充）：HAMi 与 ACK 共享 GPU 不是"一份一张卡"，按下面的办法借整卡，其余切分仍拒绝并写明原因（MIG、time-slicing、没有 HAMi 登记的 vNPU 模板）。
   - HAMi（节点有 `hami.io/node-*-register` 注解）：占位 Pod 写 `schedulerName`（默认 `hami-scheduler`，环境变量 `GPUWORKS_KUBE_HAMI_SCHEDULER` 覆盖）与 `nodeSelector kubernetes.io/hostname`，不写 `nodeName`（绕过调度器的 Pod HAMi 的 device plugin 不分配）；
     申请整张并按 UUID 指定，所以要哪张借哪张，不再先借全部再退。卡的归属以 HAMi 写在占位 Pod 上的 `hami.io/vgpu-devices-allocated` 为准并核对是整卡（kubelet 的设备 ID 是 `<UUID>-<份额号>`，不能按卡号解析）。
   - ACK 共享 GPU（有 `aliyun.com/gpu-mem` 资源，或标签 `ack.node.gpu.schedule` 为 `share` / `cgpu` / `core_mem`）：占位 Pod 申请一张卡的 GiB 数；没有指定卡的办法，借到哪张读 `scheduler.framework.gpushare.allocation`，沿用"借全部空闲卡、留要的、退其余"。
   - 外部占用来自同节点其他 Pod 上的分配注解（需要 agent 读本节点所有 namespace 的 Pod）；占位 Pod 被调度器留在 Pending 时，借卡失败并带调度器的原因与占着卡的 Pod。
   - 平台借着卡时节点换了模式，新调度器的账本里没有旧占位 Pod，会把同一张卡再分出去：这些卡报为外部占用并写明原因，不再按旧模式借卡，旧占位 Pod 在卡上没有实例后删除。
   - NVIDIA 的 HAMi 2.11 与 ACK 共享 GPU 的行为在阿里云 ACK 集群（k8s 1.36）上核对过；昇腾的 HAMi 只按 HAMi 文档的形态用夹具验证过，未上真机。
8. **镜像只是 agent 的运行环境，agent 在节点的状态目录里运行和升级**（2026-11-12 补充）：
   - 镜像的 tag 是运行环境的版本（`build/agent-image/REVISION`，如 `r1`），只有基础镜像或 nerdctl 变了才升；manifest 写的就是这个 tag，与 server 版本无关。
   - 容器启动时，镜像里的 agent 把自己拷到状态目录（hostPath，Pod 重建后还在）的 `agent/gpuworks-agent` 并 exec 它；同一镜像再启动时沿用目录里的那份，换了镜像就重新拷。新拷的那份在注册前先从 server 的 `/dl/` 取一次 server 自己的 agent，与普通节点安装时装 server 的版本一致。
   - 之后的升级就是普通节点的原地升级（推送或拉取二进制、exec、注册后确认、不确认就回滚到上一份），容器重启替代 systemd 当守护者；批量升级不再跳过这样的节点（agent 以能力 `upgrade.kube_binary` 声明）。
   - 运行环境版本变化时，manifest 渲染出新 tag，重新 apply 一次 DaemonSet 就换到新镜像；agent 不再有修改自己 DaemonSet 的权限（Role 对 DaemonSet 只有 get）。状态目录挂成 noexec 时 agent 继续运行镜像自带的程序、不声明这个能力，升级跳过它并说明原因。
   - 镜像发布到 Docker Hub、quay.io 与华为云 SWR；条目记录从哪个仓库拉（`agent_image_source`），从云账号接入时按地域预选（阿里云中国内地地域选 SWR），手动接入时由用户选，填了自己的镜像则以它为准。
9. **占位 Pod 与实例 Pod 的优先级由条目决定，默认不抢占**（2026-11-12 补充）：PriorityClass 按命名空间命名（`gpuworks-inference-<命名空间>`，同一集群的多个条目互不覆盖），agent 从 DaemonSet 的环境变量得知名字；数值默认 10000（此前固定 100000），默认 `preemptionPolicy: Never`。HAMi 与 ACK 共享 GPU 模式下占位 Pod 经调度器，平台看到的卡与调度器的账不一致时（例如读完分配到建占位 Pod 之间有 Pod 被调度上来），原先的默认会让调度器驱逐优先级更低的普通 Pod；现在只会等待并判借卡失败。PriorityClass 的数值与抢占策略在 Kubernetes 里不可修改，改了要删掉重建。

## 取舍

- **裸 Pod 而不是 Deployment**：重试、整组失败与排空已由 unit 对账负责（ADR 0029），再交给 Kubernetes 控制器会有两个
  对账循环争抢同一批 Pod。
- **host 网络**：端口分配、loopback 健康检查、隧道、serving 转发、NCCL/RDMA 选网卡全部原样可用；代价是实例不走 Pod
  网络与 Service。
- **借卡而不是关闭 device plugin**：不要求用户改动已有的 GPU Operator，k8s 账面如实；代价是借卡瞬间空闲卡会被短暂全部
  占用（其他 Pod 只会短暂 Pending），以及 time-slicing / MIG 副本的节点不能用。
- **privileged agent**：探测、NFS 挂载传播、进入节点挂载命名空间、注册 device plugin 需要；manifest 给 namespace 打 PSA `privileged` 标签。
- **二进制在状态目录而不是镜像里**（第 8 条）：升级不碰镜像仓库、不改 DaemonSet，私有仓库与离线集群不必每个版本推一次镜像，
  入口与普通节点统一；代价是 `kubectl` 里看到的镜像 tag 不说明 agent 版本（以平台显示为准），集群新加的节点仍要从仓库拉一次运行环境镜像。
  也考虑过由 server 经 agent 连接把新版本镜像分发进各节点的 containerd，再改 DaemonSet：同样不碰仓库，但每次升级要给每个节点传一份镜像，比只传二进制重。
- **复用厂商 device plugin 而不是自带**：自带各厂商的 device plugin 就要求用户关掉厂商的；gpuworks 是集群的客人，
  沿用用户已装的插件，代价是只能按整卡借，集群自己已切分（MIG、time-slicing 等）的节点不能用；
  借到整卡后，gpuworks 自己的 dGPU 切分照常可用。

## 后果

- 新增持久化事实：`kube_clusters` 表；`nodes` 的 `kube_cluster_id`、`kube_node_name`、`kube_unschedulable`；网络清单
  快照的 `engine_port_range`。
- 新包：`internal/server/kubemanifest`、`internal/agent/runtime/kube`（含 `kubeapi`、`podresources` 两个叶子包）。
- agent 镜像（`build/agent-image`，debian-slim：NVIDIA 运行时挂进来的 `nvidia-smi`、宿主机的 `npu-smi` 都是 glibc
  程序；只 COPY，amd64 与 arm64 都不需要模拟即可构建）。发布 tag 为运行环境版本 `rN` 与 `rN-<server 版本>`。
- 新包：`internal/agent/kubeboot`（第 8 条的交接与对齐）；新增持久化事实：`kube_clusters` 的 `agent_image_source`（渲染时无从得知节点能访问哪个仓库）。
- 新增持久化事实：`kube_clusters` 的 `priority`、`allow_preemption`（第 9 条）。
- 新增持久化事实：`kube_clusters` 的 `vendor`（2026-11-12 修订后已移除）、`state_dir`、`api_server`（manifest 参数）。agent 用节点的 DNS
  （`dnsPolicy: Default`），不依赖集群 DNS；没有组件提供 Service 地址的节点（KubeEdge、OpenYurt 边缘节点）用
  `api_server` 直连 API server。

## 修订（2026-11-12）：零厂商配置

集群条目不再有厂商。此前的条目要选厂商，manifest 据此给 agent 挂载厂商专用的宿主机路径（驱动目录、厂商 CLI、设备节点）；这一修订取消该字段，由 agent 自己识别：

1. **条目没有厂商。** 创建请求没有 `vendor`，条目 DTO 没有 `vendor`（改为 `vendors:[{vendor, nodes}]`，已接入节点按厂商的计数，没有上报加速卡的节点 `vendor` 为空），表单字典没有厂商列表；`kube_clusters.vendor` 列删除。一个条目一个 DaemonSet，没有厂商专用挂载，agent Pod 在默认运行时下运行（不再有 agent 的 RuntimeClass）。RuntimeClass 设置只影响 NVIDIA 的实例 Pod；其他厂商的设备经 agent 自带的 device plugin 交给实例，不受它影响。
2. **agent 经宿主机根目录和宿主机挂载命名空间用厂商工具，不靠挂载。** agent 以 privileged、hostPID 运行，经 `/proc/1/root` 读宿主机的文件，用 nsenter 在宿主机的挂载命名空间里运行 `npu-smi`、`hy-smi`、`ppu-smi` 与 `nvidia-smi`，用宿主机自己的 C 库与驱动库。`nvidia-smi` 的查找顺序：宿主机根目录，`/run/nvidia/driver`（NVIDIA GPU Operator 的驱动容器），最后是 NVIDIA 运行时放进 agent 容器的那份（manifest 固定设 `NVIDIA_VISIBLE_DEVICES=all`、`NVIDIA_DRIVER_CAPABILITIES=compute,utility`，只在 NVIDIA 运行时下生效）。设备节点检查看宿主机实时的 `/dev`。
3. **不支持的节点待命。** Kubernetes 上支持 NVIDIA、昇腾、海光与 PPU。没有加速卡或是别家的卡（AMD、昆仑芯等）的节点上，agent Pod 照常运行但不注册，所以不会成为平台节点。选择器仍可选，只用来收窄平台使用的节点。
4. **一个节点只属于一个条目。** 同一个集群的两个条目选中同一个节点时，后来者注册被拒绝（403 `KUBE_ENROLL_REFUSED`，`reason: node_taken`，`entry` 为占着节点的条目名），直到先到者在该节点的 agent 离线超过 15 分钟，之后节点可以转到另一个条目。这条规则让改节点选择器可以安全地把节点从一个条目挪到另一个条目，也避免两个 DaemonSet 的 agent 争同一个节点的卡与状态目录。
5. **条目可编辑、可卸载。** `PUT /kube/clusters/{uuid}` 改除命名空间、server 地址与状态目录之外的设置；manifest 变了而集群里还是旧的，响应的 `reapply` 与（手动条目的）`commands` 说明怎么追上。RuntimeClass、引擎端口段与空闲归还不写进 manifest：server 在节点连上时、条目被修改后把它们发给在线的 agent（`kube.settings` 控制消息，引擎端口段随节点的网络配置），agent 原地生效，所以只改这三项时 `reapply` 为 false。manifest 只带 agent 启动所需的东西。卸载给出不依赖接入令牌的 `kubectl` 命令（`remove_commands`），云条目由 server 执行。改节点选择器后不再被选中的节点离线，15 分钟后由同条目另一个在线 agent 确认并自动删除记录。

原因：同一个集群常有多个厂商的节点，一个条目一个厂商迫使用户建多个条目并各配选择器与命名空间；厂商专用挂载（驱动库目录、CLI 路径、设备节点）随节点的发行版与驱动安装方式变化，错配时 agent 起得来却探测不到卡，是接入失败最常见的来源；让 agent 在宿主机上直接运行宿主机自己的工具，减少了这一类配置与失败面。

取舍：agent 对宿主机的依赖更重（hostPID、读宿主机根），但它本来就是 privileged；`nvidia-smi` 在容器里没有注入时多一层查找。

后果：持久化事实减少 `kube_clusters.vendor`（迁移删除该列）；`KUBE_CLUSTER_MIXED_VENDORS` 错误与云条目节点池须同一厂商的规则（ADR 0063）同时取消；节点页对 Kubernetes 节点只提供 Kubernetes 上支持的厂商切换。


## 修订（2026-11-12）：AMD 与昆仑芯

Kubernetes 上的厂商由 `accelerator.RunsOnKube` 决定，加入 AMD 与昆仑芯（整卡）。第 3 条的“待命”因此只对这几家之外的卡成立。做法沿用上一修订：设备节点经宿主机根目录（`lstat`、glob）检查宿主机实时的 `/dev`，`xpu-smi` 在宿主机的 `PATH` 目录与 `/usr/local/xpu/bin` 里找，AMD 的 ROCm 版本文件读宿主机根；昆仑芯的注入在驱动为 `kube` 时不写 `--runtime runc`（Pod 没有这个选项，它会变成不存在的 RuntimeClass `runc`）。AMD 的 device plugin 用卡的 PCI 地址给设备命名，所以 kube 运行时除 UUID 外也按 PCI 地址把设备 ID 对到卡。AMD 的 dGPU 切分不开放给 Kubernetes（它的运行时约束仍只有 Docker、nerdctl 与 udocker）（已由 2026-11-14 修订取代：AMD 与 PPU 的 dGPU 切分在 Kubernetes 上可用）。某张卡的设备注入失败时，该卡不提供，不再让整个节点的设备计划失败。

## 修订（2026-11-14）：设置实时下发、AMD 与 PPU 的 dGPU、NVIDIA CDI 软隔离、注册拒绝的事件

1. **RuntimeClass、引擎端口段与空闲归还由 server 实时下发，不再是 manifest 或 agent 一侧的设置。** server 在节点连上（初始状态回放之后）和条目被修改之后，把它们发给该条目的每个在线 agent：RuntimeClass 与空闲归还是控制消息 `kube.settings`（`internal/proto/kube_settings.go`，每次都是完整的当前值而不是增量），引擎端口段随节点的网络配置（`NetworkConfig.EnginePorts`）下发，并以条目的值为准；离线的 agent 重新连上时拿到。agent 在原地更换：之后新起的 NVIDIA 实例 Pod 用新的 RuntimeClass（运行中的 Pod 不变），之后分配的实例端口来自新端口段（运行中实例的端口不变），借来的卡按新的空闲时间归还（改成常驻时立即借下空闲的卡）。不用重新应用、不重启 agent。早于此的 manifest 里的 `--engine-ports` 参数、`GPUWORKS_KUBE_RUNTIME_CLASS` 环境变量与 Pod 模板注解仍然有效，只是第一条消息到达前的初值，之后以 server 的值为准，下次重新渲染 manifest 时不再出现。因此第 3、5、6 条里“agent 自己判断 RuntimeClass”“节点自报引擎端口段”的说法以本条为准；RuntimeClass 留空时 agent 仍按“集群有 `nvidia` 类就用它、没有就用节点默认运行时”判断。
2. **AMD 与 PPU 的 dGPU 切分在 Kubernetes 上可用。** NVIDIA HAMi-core 与昇腾 vcann-rt 借到整卡之后本来就能切分（第 7 条）；PPU 的 ppu-slicing-shim 与 AMD 的 rocm-slicing-shim 现在也允许 `kube` 运行时（`accelerator.RuntimeConstraint`）。这两个后端的跨进程账本在其他运行时上是宿主机 `/dev/shm` 下的实例专属文件，靠容器 `--ipc=host` 共享；Kubernetes 上 agent 的 `/dev/shm` 是 agent Pod 私有的 tmpfs，所以 agent 经宿主 root（`/proc/1/root`）在宿主机的 `/dev/shm` 里预先建好这个账本文件（0666），再以 hostPath 把同一个宿主路径挂进实例 Pod，账本路径与环境变量不变，清理同样经宿主 root 删除。PPU 要逐卡行为探针，探针 Pod 在 Kubernetes 上用 host 网络（它不需要网络，不应依赖集群的网络插件，与实例 Pod 一致）；AMD 豁免行为探针。海光的原生 vdev 仍只支持 Docker 与 udocker，在 Kubernetes 上不可用，这些卡只做整卡部署；昆仑芯没有 dGPU。上一条同名修订里“AMD 的 dGPU 切分不开放给 Kubernetes”由本条取代。
3. **NVIDIA CDI 模式下没有逐卡名字时，退到软隔离而不是让 Pod 起不来。** NVIDIA 容器工具包处在 CDI 模式（GPU Operator 的默认）时，把 `NVIDIA_VISIBLE_DEVICES` 的卡号或 UUID 当 `management.nvidia.com/gpu` 的设备名读，而这个规格里只有 `all`。NVIDIA 自己的 device plugin 运行时会写出按 UUID 命名的逐卡规格，agent 用这个名字让 Pod 只拿到分到的那张卡（严格隔离）。集群用 HAMi 或别的 device plugin 取代了 NVIDIA 的之后，没有任何 CDI 规格按 UUID 给这张卡命名（`internal/agent/runtime/kube/nvidia_cdi.go`）：agent 把 Pod 的 `NVIDIA_VISIBLE_DEVICES` 设为 `management.nvidia.com/gpu=all`，再用 `CUDA_VISIBLE_DEVICES`（宿主机卡号）把引擎限制在分到的卡上，并设 `CUDA_DEVICE_ORDER=PCI_BUS_ID` 使卡号与宿主机 `nvidia-smi` 一致。节点把这种状态随状态上报带给 server（`NVIDIAIsolation`），节点详情显示「GPU 设备为软隔离」标签，并给出原因和可复制的恢复命令（保持 GPU Operator 自带的 device plugin，或把工具包切到 legacy 模式）。取舍：在这类集群上实例能跑起来，代价是 Pod 看得到节点的全部 GPU 设备、只有 CUDA 受限制，不遵守 `CUDA_VISIBLE_DEVICES` 或直接打开设备节点的程序能访问别的卡；需要严格隔离的环境照标签里的命令改回严格模式。曾经的行为是这种情况下 Pod 因 `unresolvable CDI devices` 起不来。
4. **注册被拒绝时在 agent Pod 上写 Kubernetes 事件。** agent 除了写日志，还在自己的 Pod 上记一条 Warning 事件（原因 `GpuworksEnrollRefused`），写明拒绝原因（`node_taken`、`unknown_token`、`other_cluster`）和处理办法，`kubectl describe pod -n <命名空间> <agent Pod>` 的 Events 里能看到；同一原因持续期间每 10 分钟刷新一次，原因变了立刻写新的。这需要 manifest 的 Role 里有 agent 自己命名空间内 `events` 的 `create`；旧 manifest 要重新应用才有，没有时只是看不到事件，注册重试不受影响。

原因：引擎端口段、RuntimeClass 与空闲归还写在 manifest 里时，改一次要重新应用并让 DaemonSet 滚动，agent 重启；而它们是 server 已经知道的条目设置。软隔离让 HAMi 一类的集群也能接入，而不是在 CDI 模式下整个节点不可用。

后果：没有新增持久化事实；agent 与 server 之间多一条控制消息 `kube.settings`（老 agent 忽略它，非 Kubernetes 节点也忽略）；节点状态上报多一个可选字段 `NVIDIAIsolation`。

## 修订（2026-12-07）：HAMi 下按厂商借卡，借到后核对容器里的设备节点

第 7 条只为 NVIDIA 与昇腾写了 HAMi 的借法，昇腾的那份还认错了登记注解（HAMi 的昇腾写 `hami.io/node-register-<型号>`，不是 `hami.io/node-<词>-register`），所以真实的昇腾 HAMi 节点从未走到 HAMi 的借法；海光、AMD、昆仑芯在 HAMi 下全部拒绝，卡报为外部占用。本修订按 HAMi 源码（v2.4.1–v2.11.1 与 master，含海光、昇腾、AMD 的 device plugin）与各厂商的官方文档补齐，并给不是按 UUID 对上的卡加一道物理核对。

1. **认出 HAMi 与厂商。** 节点注解 `hami.io/node-<词>-register` 与 `hami.io/node-register-<词>` 两种写法都认（昇腾与昆仑芯 vXPU 用后一种），由词定厂商：`nvidia` 是 NVIDIA；`dcu`、`hcu` 等含 `cu` 的词是海光（HAMi 2.11 起海光的前缀可配，默认 `hcu`，老集群用 `dcu`）；`Ascend` 开头的是昇腾，词即 HAMi 的型号名（`commonWord`）；`xpu` 是昆仑芯 vXPU；`amd` 是 AMD。其他词（寒武纪、沐曦等）不借并写明原因；一个节点上有两种登记仍然拒绝。
2. **每家一行规格**（`internal/agent/runtime/kube/cards_hami_vendors.go`），整卡请求一律经 HAMi 的调度器、按卡指定、不写 `nodeName`：

   | 厂商 | 卡资源 | 整卡请求 | 指定卡的注解 | 分配注解 | 分配里的算力 |
   |---|---|---|---|---|---|
   | NVIDIA | `nvidia.com/gpu` | 1 张，`gpucores` 100，显存 100%（被准入拒绝时改写整卡的 MiB） | `nvidia.com/use-gpuuuid` | `hami.io/vgpu-devices-allocated` | 百分比，须为 100 |
   | 海光 | `hygon.com/<词>num` | 1 张，`hygon.com/<词>cores` 100，不写显存 | `hygon.com/use-gpuuuid` | `hami.io/<词>-devices-allocated` | 百分比，须为 100 |
   | 昇腾 | `huawei.com/<型号>` | 1 张，不写显存（HAMi 把不写显存读作整卡显存的 100%） | `hami.io/use-<型号>-uuid` | `hami.io/<型号>-devices-allocated` | 不核对 |
   | 昆仑芯 vXPU | `kunlunxin.com/vxpu` | 1 张，不写显存 | `hami.io/use-xpu-uuid` 与 `baidu.com/use-gpuuuid` | `hami.io/xpu-devices-allocated` | 不核对 |
   | AMD | `amd.com/gpu` | 1 张，不写显存与算力 | `amd.com/use-gpu-uuid` | `hami.io/amd-devices-allocated` | CU 个数，须等于登记的 `devcore` |

   海光总写算力 100：HAMi 2.11 起默认 0，海光的插件只在算力 100% 且显存是整卡时直通整卡，否则建 vHCU。整卡一律以分配的显存等于登记的整卡显存为准。
3. **HAMi 的卡名对到平台的卡。** 名字与平台的卡 UUID 相同（NVIDIA）就直接对上；否则按 HAMi 登记的序号：JSON 的 `index`（为 0 时 HAMi 省略不写）、9 段格式的第 8 段；登记格式本身不带序号（7 段格式）或序号对不成一一对应时，取卡名末尾的 `-<n>`（海光插件 v1.0.6 及以前的 `DCU-0`，昇腾插件 v1.1.0 以前的 `Ascend910B3-0`）。序号对到平台探测的卡号；节点上只有一张卡、HAMi 也只登记一张健康卡时直接对上。对不成一一对应（数量不同、序号缺失或重复）时整个节点不借，原因写明。不健康的卡按同样的办法对照，只用来显示上面的外部占用，不借。昆仑芯 vXPU 的卡名 HAMi 文档称为 BusID，插件不开源；HAMi 自己的分配注解以 `:` 分隔设备，卡名不可能是带冒号的 PCI 地址，所以按登记序号对照并走第 4 条的核对。
4. **不是按名字对上的卡，借到后核对物理卡。** 占位 Pod 运行、分配注解核对是整卡之后，agent 经节点的 containerd 在占位容器里列出字符设备的设备号，与宿主机上每张卡独有的设备节点（实例注入用的同一份设备清单）比对：容器里的逐卡设备节点必须恰好属于要借的那张卡。不是就删掉占位 Pod，这张卡借卡失败、不重试，原因写明容器里实际是哪张卡。两边编号不一致时，没有这一步 HAMi 的账上记的是 A 卡、平台的实例却跑在 B 卡上，B 卡随后会被 HAMi 分给别的 Pod。名字对上的卡（NVIDIA）与只有一张卡的节点（此时没有哪张卡独有的设备节点可比）不做这一步。agent 重启后接手的、按序号对上的占位 Pod 同样核对一次，设备节点不是这张卡的就不算平台持有、当作残留删掉；读不到容器时保留这张卡，因为收回它会让 HAMi 把实例可能正在用的卡分给别人。每个容器只读一次，之后按容器 ID 沿用结果；读失败的过一分钟再试，每次读最多等 15 秒。
5. **外部占用按同一张对照表换成平台的卡**，其他 Pod 的分配显示显存与算力（AMD 显示 CU 个数）。节点因第 6 条的情形暂时不能经 HAMi 借卡时，此前借卡留下的占位 Pod 也按这张表换成平台的卡（登记还在就按登记，登记没了或读不了就按 agent 上次见到的对照表），作为旧模式下持有的卡处理：有实例在用就保留，不会因为按 HAMi 的卡名找不到实例而被提前归还。
6. **仍不借的情形，原因写明：** 昇腾 910C 超节点（HAMi 把 1 张的请求改成一对 die）；只开 ENPU 的昇腾节点（`hami.io/enpu: "true"`）；AMD 的硬分区（登记的 `mode` 为 `spx`、`dpx`、`qpx`、`cpx`）；登记的份数之和与节点上的资源数不一致（海光的 hcu 插件在有 vHCU 时缩减份数，昇腾插件 v1.0.0 每张登记 1 份）。HAMi 不写登记注解的组合（昆仑芯整卡 `kunlunxin.com/xpu`、HAMi 2.10 以前的 AMD、HAMi 2.3 的昇腾）认不出是 HAMi 在管，沿用普通插件的借法，而 HAMi 的准入拒绝写了 `nodeName` 的占位 Pod：借卡失败，错误里原样带着 HAMi 准入的回答（"pod has node assigned"），不留下占位 Pod。agent 不按这句话把节点改报为由 HAMi 管理：仓库只在登记过的外部系统适配器里按错误文本分类（ADR 0067），而 HAMi 的准入除了这句话没有可判断的结构化信息。
7. **PPU 不在本修订内。** HAMi 不支持 PPU；阿里的 kGPU 方案另议。

验证：NVIDIA 仍是 HAMi 2.11 真机核对过的形态；海光、昇腾、昆仑芯 vXPU 与 AMD 的夹具照 HAMi 与插件源码里的格式写（每个夹具注明版本），没有上真机。第 4 条的物理核对就是为此设的：编号假设在某个现场不成立时，借卡失败并说明原因，而不是两边用同一张卡。

后果：没有新增持久化事实，agent 与 server 之间的消息不变；agent 多一次在占位容器里的 exec（经节点 containerd，与对实例容器的 exec 相同，不需要新的 RBAC）。第 7 条里“昇腾的 HAMi 只按 HAMi 文档的形态用夹具验证过”由本条取代：此前的夹具认错了登记注解与卡名。

## 修订（2026-12-24）：`--ulimit` 与 `--security-opt` 不再让 Pod 变成特权

此前驱动用特权 Pod 表达 `--ulimit` 与 `--security-opt`，因为 Pod 没有 ulimit，`memlock=-1` 靠它生效。现在只给选项要的那一项，`--privileged=false` 也按它的值读：

| docker 选项 | Pod 里的写法 |
|---|---|
| `--privileged` | `privileged: true`；值为 `false`（含 `0`、`f` 等 docker 认的写法）时不写 |
| `--ulimit memlock=…`，不限或高于 64 KiB | 加能力 `IPC_LOCK` |
| `--security-opt seccomp=unconfined`、`seccomp=builtin` | `seccompProfile.type` 为 `Unconfined`、`RuntimeDefault` |
| `--security-opt no-new-privileges` | `allowPrivilegeEscalation: false` |
| `--security-opt apparmor=unconfined`、`apparmor=<名字>` | `appArmorProfile` 的 `Unconfined`、`Localhost` 加名字（只在节点已加载该配置时写）；`docker-default` 不写，Pod 默认就是运行时自己的配置 |
| `--security-opt label=user:`/`role:`/`type:`/`level:` | `seLinuxOptions` 的同名字段；`label=disable` 是 `type: spc_t` |

- **为什么 `IPC_LOCK` 够用。** 平台给 `memlock_unlimited` 加 `--ulimit memlock=-1:-1`，给主机 RDMA 加 `--device /dev/infiniband`、`--ulimit memlock=-1` 和 `--cap-add IPC_LOCK`。内核对有 `IPC_LOCK` 的进程不计锁定内存的上限，`mlock`、RDMA 内存注册和 io_uring 都是这样；特权 Pod 的 ulimit 同样是节点容器运行时的那一份，当时起作用的也是这个能力。用非 root 用户运行的镜像在两种写法下都拿不到这个能力。
- **RDMA 实例仍是特权。** `/dev/infiniband` 不在 agent 的 device plugin 里，原因是第 5 条的设备，不是 ulimit，本修订不改。
- **没有对应写法的不拒绝，去掉并在 agent 日志里写明。** 本驱动的规则是拒绝，但这些选项今天都能启动，拒绝会让已有部署停下。包括：其他 ulimit（`nofile`、`stack` 等）用节点容器运行时的上限，和以前的特权 Pod 相同；有限的 `memlock` 不能按数值限制，高于 64 KiB 的给 `IPC_LOCK`，不高于的用节点的上限，写了多次时和 docker 一样以最后一次为准；seccomp 配置文件在 docker 所在的节点上，Pod 只能引用 kubelet 目录里的，按 `Unconfined` 运行；`systempaths=unconfined` 需要用户命名空间，与主机网络不能同用；特权、`SYS_ADMIN` 或 `ALL` 能力的容器不能同时写 `allowPrivilegeEscalation: false`，写了 `no-new-privileges` 也不生效。
- **指名的 AppArmor 配置只在节点已加载它时写。** 节点没有启用 AppArmor 或没有加载这个配置时，写了它 Pod 会被 kubelet 或 containerd 拒绝，而以前的特权 Pod 忽略这个选项、照常启动。所以 agent 启动实例前看节点：AppArmor 已启用、装有 `apparmor_parser`、内核的配置列表里有这个名字，才写 `Localhost`；否则去掉，实例按 Pod 的默认约束启动，日志里写明。
- **老集群。** `appArmorProfile` 从 Kubernetes 1.30 起才有，更早的 API server 会丢掉它，所以同时写注解 `container.apparmor.security.beta.kubernetes.io/engine`；新版本要求两者一致，一致时都接受。
- **SELinux。** 特权 Pod 不受 SELinux 隔离。节点对容器启用 SELinux 时，不再特权的实例和其他实例一样以默认的容器类型运行；需要不隔离的写 `label=disable`。
- **设备。** 不再特权的实例和其他实例一样，只经 device plugin 或 NVIDIA 运行时拿到自己的卡，看不到节点上的其他设备。靠这条捷径用到没有写出来的设备或能力的部署，要自己写 `--device`、`--cap-add`。带 `--ulimit` 或 `--security-opt`、而 `--device` 的值驱动读不懂（如 CDI 设备名）或节点的卡设备列不出来时，Pod 仍是特权并在日志里写明，因为这样的部署一直能启动；不带这两个选项时照旧拒绝。
- 内置模板里用到的这类选项只有 `seccomp=unconfined` 与 `memlock_unlimited`，都有对应写法。server 的规则不变（ADR 0129 决策 9）。
- 以上写法对照 Kubernetes 的 security context、seccomp、AppArmor 文档与 1.34 的 API 校验核对，没有在真机上验证。
