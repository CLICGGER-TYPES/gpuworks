# 接入 Kubernetes 集群

**适用场景**：已有带 GPU 的 Kubernetes 集群，希望把其中一批 GPU 节点交给 gpuworks 部署模型，而不逐台安装 agent。

公有云托管集群（阿里云 ACK、DigitalOcean DOKS、Nebius mk8s）的逐步操作见 [接入公有云托管 Kubernetes](connect-managed-kubernetes.md)。

**前置条件**：

- server 已经启动，集群节点能访问 server 地址（接入时填在「管理节点接入地址」里；agent 主动外连，不需要节点入站端口）。
- 集群使用 containerd（kubeadm、k3s、RKE2、microk8s、GPU Operator 环境都是）。CRI-O（OpenShift）与 Docker 节点不支持，
  agent 启动时会拒绝并写明原因。
- 节点上装好厂商驱动：Kubernetes 上支持 NVIDIA、昇腾、海光（DCU）、PPU、AMD 与昆仑芯，一个集群条目可以同时覆盖这几种厂商的节点，
  不需要按厂商各建一个条目（见下一节）。NVIDIA 节点的 NVIDIA 容器运行时可用：或者是 containerd 的
  默认运行时（托管 Kubernetes 如 DOKS、Nebius、ACK 都是），或者有名为 `nvidia` 的 RuntimeClass（k3s 会自动创建）；
  其他厂商只要求节点上装好厂商驱动，不需要厂商的容器运行时，也不需要厂商的 device plugin。
- 要挂 NFS 存储的节点装有 `mount.nfs`（nfs-utils / nfs-common）：agent 在节点的挂载命名空间里用它挂载。挂载点要在默认挂载目录 `/mnt/gpuworks` 或 agent 的状态目录下：agent 的 Pod 只与节点共用这两个目录，在别处创建的挂载点节点上没有。挂载点在别处时该节点报「agent 与节点不共用这个目录」，不会挂载；这时在节点上自行挂载，并为这些节点选**使用已有挂载**。从不共用 `/mnt/gpuworks` 的版本升级后，要重新应用一次 manifest（`kubectl apply` 或「应用到集群」），NFS 存储才能在这些节点上挂载。
- 能在集群里执行 `kubectl apply`，并允许一个 `privileged` 的 namespace（manifest 会给 namespace 打上
  Pod Security Admission 的 `privileged` 标签；Kyverno、Gatekeeper 一类的策略需另外放行）。

## 工作方式

一个集群以一个 DaemonSet 接入。被选中的每个节点上跑一个 agent，它用集群的接入令牌换取自己的节点 token，之后与
普通节点完全一样：调度、部署、网关、日志、终端都不区分。实例落成钉在该节点上的 Pod（`restartPolicy: Never`、
host 网络、模型目录以 hostPath 同路径挂载），`kubectl get pods -n gpuworks-system` 能看到每个实例；重试与重建仍由
gpuworks 负责，Kubernetes 不会把失败的实例拉起来。

```mermaid
sequenceDiagram
    participant S as GPUWorks Server
    participant A as Agent DaemonSet
    participant K as Kubernetes / kubelet
    participant P as 推理实例 Pod
    Note over A,K: 1. 接入阶段: DaemonSet 以接入令牌换取节点 token
    S->>A: 下发部署期望状态（指定目标 GPU）
    A->>K: 创建占位 Pod（gpuworks-hold-*）申请整卡
    K-->>A: 绑定目标 GPU（防止 kube-scheduler 再分配）
    A->>P: 启动推理实例 Pod（可选 dGPU 切分多实例共享）
    P-->>S: 实例就绪并接入推理网关
    Note over A,P: 2. 最后一个实例停止并超过「空闲归还」时间
    A->>K: 删除占位 Pod，整卡自动归还 Kubernetes
```

> [!NOTE]
> **各调度模式下的借卡差异**：普通 device plugin 与 ACK 共享 GPU 无法在请求中指定卡号，因此借卡时会为该节点当时空闲的每张卡短暂起一个占位 Pod，认出目标卡后立即退回其余卡；HAMi 支持直接按 UUID/序号指定目标卡，无短暂并发占位。

每张卡同一时刻只有一个分配者。节点上装了 device plugin（`nvidia.com/gpu` 等）时，卡归 kubelet 分配：gpuworks 要用
哪张卡，就为它起一个只申请 1 张卡的占位 Pod（`gpuworks-hold-*`），实例全部停止并超过集群的「空闲归还」时间后删除
占位 Pod，把卡还给 Kubernetes。被其他 Pod 占着的卡在 gpuworks 里显示为外部占用，不会被调度。节点没有 device
plugin 时，gpuworks 直接使用节点上的卡。集群用 HAMi、ACK 共享 GPU 或其他方式把一张卡分成多份时，借卡的办法随之不同，
见下一节。

## 与集群里的其他业务共存

gpuworks 不接管集群的 GPU，只借用要用的卡，集群里原有的业务照常运行：

- **不改动集群已有的 GPU 组件。** 沿用集群已装的 device plugin、HAMi 或 ACK 共享 GPU，不需要关闭、替换或卸载它们。
- **两边的调度互相看得见。** gpuworks 用着的卡在 Kubernetes 里由占位 Pod 占着，kube-scheduler 不会再把它分给别的 Pod；
  别的 Pod 占着的卡在 gpuworks 里显示为外部占用，gpuworks 不会在上面放实例。
- **借卡只涉及实例所在的那个节点。** 占位 Pod 钉在该节点上，其他节点的卡不受影响。普通 device plugin 与 ACK 共享 GPU
  不接受指定哪一张卡，所以借卡时 gpuworks 为该节点当时空闲的每张卡各起一个占位 Pod，认出要的那张后立即退回其余的；
  这期间该节点上新来的 GPU Pod 会短暂 Pending。HAMi 可以指定卡，要哪张借哪张，没有这个过程。
- **借到的是整卡，卡上仍可用 gpuworks 自己的 dGPU 切分。** 一张借来的卡可以切给多个实例，与普通节点一致。不能用的是集群
  自己已经切分的节点（MIG、time-slicing 等，见下文的表）。
- **不用的卡会还回去。** 卡上最后一个实例停止并超过条目的「空闲归还」时间后，占位 Pod 被删除，卡回到 Kubernetes。

## 加速卡厂商：自动识别

集群条目没有厂商这一项。一个条目只有一个 DaemonSet，没有厂商专用的挂载，agent Pod 在默认运行时下运行（不给 agent 指定
RuntimeClass）；每个 agent 自己探测所在节点的加速卡：

- Kubernetes 上支持的厂商：NVIDIA、昇腾、海光（DCU）、PPU、AMD、昆仑芯（整卡；AMD 与 PPU 的 dGPU 切分在 Kubernetes 上也可用，海光的 dGPU 切分在 Kubernetes 上不可用，见下文）。
- 节点没有加速卡，或者是别家的卡（上述以外的厂商暂不支持 Kubernetes）时，节点处于待命状态：agent Pod 照常运行，但不向
  server 注册，这样的节点不会出现在平台的节点页。
- 所以同一个条目可以覆盖含多个厂商节点的集群，不再需要一个厂商一个条目。节点选择器仍是可选项，用来只让平台使用其中一部分节点
  （例如只用部分 GPU 节点）。

agent 没有厂商挂载也能用到厂商工具：它以 privileged、hostPID 运行，经宿主机根目录（`/proc/1/root`）读宿主机的文件，并在宿主机的
挂载命名空间里（nsenter）运行厂商命令行工具 `npu-smi`、`hy-smi`、`ppu-smi`、`xpu-smi` 与 `nvidia-smi`，用宿主机自己的 C 库与驱动库。`xpu-smi`（昆仑芯）在 `PATH` 的常见目录与 `/usr/local/xpu/bin` 里找。AMD 不需要命令行工具：agent 读宿主机的 amdgpu sysfs 与 KFD，ROCm 版本读宿主机的 `/opt/rocm/.info/version`。
`nvidia-smi` 按这个顺序查找：宿主机根目录；`/run/nvidia/driver`（NVIDIA GPU Operator 的驱动容器）；NVIDIA 运行时放进 agent 容器的那一份
（manifest 固定设置 `NVIDIA_VISIBLE_DEVICES=all` 与 `NVIDIA_DRIVER_CAPABILITIES=compute,utility`，这两个变量只在 NVIDIA 的运行时下生效）。
设备节点是否存在，看的是宿主机实时的 `/dev`。

**NVIDIA GPU Operator 的 CDI 模式**（Operator 的默认）下，容器工具包把 `NVIDIA_VISIBLE_DEVICES` 当作 CDI 设备名读，卡号或
UUID 这样不带种类的名字会落到 `management.nvidia.com/gpu`，而那里只有 `all`，按卡号选卡的 Pod 起不来
（`unresolvable CDI devices management.nvidia.com/gpu=0`）。agent 创建实例 Pod 时经宿主机根目录读节点的 CDI 规格
（`/etc/cdi`、`/var/run/cdi`）：工具包处在 CDI 模式（有 `management.nvidia.com/gpu` 规格，且工具包配置不是 legacy 模式）时，
把选中的卡写成 NVIDIA device plugin 规格里按 UUID 命名的完整设备名（如
`k8s.device-plugin.nvidia.com/gpu=GPU-…`），Pod 只拿到这张卡。

规格里找不到这张卡时（典型情况：集群用 HAMi 或别的 device plugin，NVIDIA 自己的 device plugin 没有运行，没人写逐卡的名字），
agent 不再让 Pod 失败，而是退到**软隔离**：Pod 的 `NVIDIA_VISIBLE_DEVICES` 写成 `management.nvidia.com/gpu=all`
（该规格里唯一的设备，带上节点全部的 `/dev/nvidiaN`），再用 `CUDA_VISIBLE_DEVICES`（宿主机上的卡号，如 `1` 或 `1,0`）把引擎限制在
分到的卡上，同时设 `CUDA_DEVICE_ORDER=PCI_BUS_ID`（除非工作负载自己设了），让这个卡号与宿主机 `nvidia-smi` 的卡号一致。
软隔离下 Pod 能看到节点上所有的 GPU 设备，只有 CUDA 被限制；不遵守 `CUDA_VISIBLE_DEVICES` 或直接打开设备节点的程序可以访问其他卡。
agent 在每次状态上报里带上这件事，节点详情的「基础信息」里就出现「GPU 设备为软隔离」标签，下面给出原因和要执行的命令
（命令由 server 生成；节点离线时不显示，重新上线并上报后恢复）。要回到严格隔离，二选一：

- 集群用 GPU Operator、且没有用别的 GPU device plugin：保持启用 Operator 自带的 device plugin，它会写出逐卡的 CDI 名称。
  不要在 HAMi 或别的 device plugin 旁边再装 NVIDIA 的 device plugin，两者会重复上报同一批 GPU。
- 把工具包设为 legacy 模式，按卡号隔离。

GPU Operator 启用自带的 device plugin（没有别的 GPU device plugin 时）：

```bash
kubectl patch clusterpolicy "$(kubectl get clusterpolicy -o jsonpath='{.items[0].metadata.name}')" --type=merge -p '{"spec":{"devicePlugin":{"enabled":true}}}'
```

GPU Operator 把 toolkit 改成 legacy 模式。`spec.toolkit.env` 已存在时，追加一项，不动原有条目：

```bash
kubectl patch clusterpolicy "$(kubectl get clusterpolicy -o jsonpath='{.items[0].metadata.name}')" --type=json -p '[{"op":"add","path":"/spec/toolkit/env/-","value":{"name":"NVIDIA_CONTAINER_RUNTIME_MODE","value":"legacy"}}]'
```

上一条因为 `spec.toolkit.env` 不存在而失败时，改用这条（创建这个列表；已存在的列表会被替换）：

```bash
kubectl patch clusterpolicy "$(kubectl get clusterpolicy -o jsonpath='{.items[0].metadata.name}')" --type=json -p '[{"op":"add","path":"/spec/toolkit/env","value":[{"name":"NVIDIA_CONTAINER_RUNTIME_MODE","value":"legacy"}]}]'
```

工具包装在节点上、没有用 GPU Operator：在该节点上执行（默认配置文件 `/etc/nvidia-container-runtime/config.toml`），再重启容器运行时：

```bash
sudo nvidia-ctk config --in-place --set nvidia-container-runtime.mode=legacy
sudo systemctl restart containerd
```

agent 已知工具包属于 GPU Operator 还是装在节点上时，节点详情只列出适用的那几条。重启容器运行时的服务名因发行版而异（`containerd`、`rke2-agent`、`k3s`……）。

**一个 Kubernetes 节点同一时间只属于一个条目。** 同一个集群的两个条目选中了同一个节点时，后来的那个条目的 agent 注册被拒绝
（`KUBE_ENROLL_REFUSED`，原因 `node_taken`，并指出占着它的条目名），直到第一个条目在这个节点上的 agent 离线超过 15 分钟；
之后节点可以转到另一个条目（例如改了节点选择器之后）。其他拒绝原因：`unknown_token`（接入令牌未知或已吊销；已经注册过的 agent 保留自己保存的身份，
不受影响）、`other_cluster`（令牌属于另一个 Kubernetes 集群）。保存的身份记着发给它的条目，agent 只用自己条目发的那份：
几个条目共用默认的状态目录时，节点从一个条目转到另一个条目不会顶着前一个条目的身份连上来。

注册被拒绝时，agent 除了写日志，还会在自己的 Pod 上记一条 Warning 事件（原因 `GpuworksEnrollRefused`），写明拒绝的原因和怎么处理，
`kubectl describe pod -n <命名空间> <agent Pod>` 的 Events 一栏就能看到，不用去翻 agent 日志。同一个原因在拒绝持续期间每 10 分钟刷新一次，
原因变了（例如占着节点的条目换了）立刻写一条新的。写事件需要 manifest 的 Role 里有 `events` 的 `create`（只在 agent 自己的命名空间）；
用旧 manifest 接入的集群重新 `kubectl apply` 才有这条权限，没有时只是看不到事件，注册的重试不受影响。

启动阶段如果发现状态目录已被宿主机手动安装的 agent 占用（存在 `gpuworks-agent.conf`，或检查该路径失败），DaemonSet agent 会拒绝启动，
不会静默继承独立节点的令牌；原因会写入容器终止日志（`/dev/termination-log`），并在 Pod 上记一条 Warning 事件（原因 `GpuworksHostAgentConflict`）。
如果状态目录里的 `agent.lock` 正被另一个进程持有（宿主机 agent 正在运行，或滚动更新 / 强制删 Pod 时旧 agent Pod 尚未退出），agent 也会拒绝启动并记一条 Warning 事件（原因 `GpuworksStateDirLocked`），
后者在旧 Pod 退出后随 kubelet 重启自动恢复。这两条事件使用同一条 `events` 的 `create` 权限。使用接入令牌（`GPUWORKS_KUBE_ENROLL_TOKEN`）启动时，agent 还会把冲突原因（`host_agent_conf` / `state_dir_locked`）上报到管理节点；
另外，即使改用了独立状态目录，当某台节点上报的物理加速卡序列号已被另一来源的节点（例如独立宿主机节点或其他集群条目）持有时，管理节点也会拒绝该次跨来源抢占（仅剔除冲突的卡，不影响同节点上的非冲突卡；若升级前已存在双持且高编号节点卡上正运行实例，会保留该忙卡不中断业务，同时照常上报冲突）并记为 `cross_source_gpu` 冲突。
上述活跃冲突（10 分钟内）会直接显示在「外部平台」页对应集群条目的详情里（列出冲突节点、原因和处理命令），并解释为何条目处于「长时间未接入」；云账号折叠行也会汇总下属集群的节点冲突、凭证权限或连接告警，无需逐个展开才能发现。
冲突记录保存在单个 server 进程的内存中（不落库，10 分钟过期）：在多成员高可用控制面下，上报到某一成员的冲突在控制台请求落到其他成员时可能看不到，成员重启后也会清空直至下一次上报。
反之，在已有 `kube-node-token.json` 的节点上执行手动宿主机安装脚本（`install.sh`）或已有 agent 纳管时，也会拒绝覆盖并提示先卸载 Kubernetes agent 或改用独立状态目录。

同一个 Kubernetes 集群接入两个条目时，**两个条目要用不同的命名空间**：manifest 里的对象按命名空间命名，同名命名空间下后应用的
会覆盖先应用的，前一个条目的节点就悄悄转到了后一个条目。可能属于同一集群、又用了同一命名空间的条目会标「命名空间重复」：独立接入的集群标在列表那一行的名称旁，
从云账号接入的集群标在它分组的组头
（还没有节点接入的条目不知道是哪个集群，也算在内；已知属于不同集群的不标）。命名空间创建后不能改，删掉其中一个换个命名空间重建。

## 集群用 HAMi、ACK 共享 GPU 或其他切分时

借卡的办法按节点上跑着的东西自动选择，集群条目不需要配置：

| 节点上 | gpuworks 的做法 |
|---|---|
| 普通 device plugin（`nvidia.com/gpu` 一份一张卡） | 如上：占位 Pod 申请 1 张卡 |
| HAMi（节点有 `hami.io/node-<词>-register` 或 `hami.io/node-register-<词>` 注解；NVIDIA、海光、昇腾、昆仑芯 vXPU、AMD） | 占位 Pod 经 HAMi 的调度器指定并申请一整张卡，要哪张借哪张 |
| ACK 共享 GPU（节点有 `aliyun.com/gpu-mem` 资源，或 `ack.node.gpu.schedule` 标签为 `share` / `cgpu` / `core_mem`） | 占位 Pod 申请一整张卡的显存，借到哪张读调度器写在 Pod 上的分配注解 |
| MIG、time-slicing / MPS、没有 HAMi 登记的昇腾 vNPU 模板等其他切分 | 不借卡：节点的卡全部显示为外部占用，原因（MIG、time-slicing、vNPU 模板……）写在卡的占用信息里，不会在上面放实例；集群改回整卡分配后自动恢复 |

三种模式借到整卡以后，卡上的 dGPU 切分（NVIDIA HAMi-core、昇腾 vCANN、PPU ppu-slicing-shim、AMD rocm-slicing-shim）与普通节点完全一致：实例 Pod 不申请 HAMi
或 ACK 的资源，由 gpuworks 自己的 dGPU 把一张卡切给多个实例。PPU、AMD 的跨进程账本在其他运行时上靠容器
`--ipc=host` 共享宿主机 `/dev/shm`；Kubernetes 上 agent 自己的 `/dev/shm` 是 agent Pod 私有的 tmpfs，
agent 改经宿主 root（`/proc/1/root`）预先在宿主机 `/dev/shm` 建好账本文件，再把这个宿主路径以 hostPath
挂进实例 Pod，账本路径本身不变。海光的 dGPU 切分目前只在 Docker 与 udocker 上验证，在 Kubernetes 节点上不可用，这张卡只做整卡部署。

**HAMi**：占位 Pod 不绑定节点，而是写 `schedulerName: hami-scheduler`、`nodeSelector: kubernetes.io/hostname=<节点>`，
申请一整张卡，并用注解指定 HAMi 登记的卡名。HAMi 的 device plugin 只给经过 HAMi 调度器、带分配注解的 Pod 分配，所以借卡不能绕过调度器。各厂商的写法：

| 厂商（登记注解） | 占位 Pod 申请 | 指定卡的注解 |
|---|---|---|
| NVIDIA（`hami.io/node-nvidia-register`） | `nvidia.com/gpu: 1`、`nvidia.com/gpucores: 100`、`nvidia.com/gpumem-percentage: 100`（集群准入以 403 拒绝只写百分比的 Pod 时，改写 `nvidia.com/gpumem: <HAMi 登记的整卡显存 MiB>` 再建一次） | `nvidia.com/use-gpuuuid` |
| 海光（`hami.io/node-dcu-register`；HAMi 2.11 起前缀可配，默认 `hcu`） | `hygon.com/<前缀>num: 1`、`hygon.com/<前缀>cores: 100` | `hygon.com/use-gpuuuid` |
| 昇腾（`hami.io/node-register-<型号>`，如 `Ascend910B3`） | `huawei.com/<型号>: 1`，不写显存 | `hami.io/use-<型号>-uuid` |
| 昆仑芯 vXPU（`hami.io/node-register-xpu`） | `kunlunxin.com/vxpu: 1`，不写显存 | `hami.io/use-xpu-uuid`、`baidu.com/use-gpuuuid` |
| AMD（`hami.io/node-amd-register`，HAMi 2.10 起） | `amd.com/gpu: 1` | `amd.com/use-gpu-uuid` |

卡归谁以 HAMi 写在占位 Pod 上的分配注解（`hami.io/<词>-devices-allocated`）为准，并核对确实是指定的那张、显存等于 HAMi 登记的整卡显存、
算力是整卡（NVIDIA 与海光 100%，AMD 等于登记的 CU 个数），否则退回并报原因。其他 Pod 占着卡的一部分时，它们在 gpuworks 里显示为外部占用（Pod 名、显存、算力）；
占位 Pod 因此一直 Pending 时，借卡失败，错误里写调度器给的原因（例如 `CardInsufficientMemory`）和占着这张卡的 Pod。

HAMi 的卡名与 gpuworks 的卡 UUID 相同时（NVIDIA）直接对上；其他厂商按 HAMi 登记的序号（或卡名末尾的 `-<n>`）对到节点探测的卡号。
按序号对上的卡，占位 Pod 运行后 agent 在占位容器里核对它拿到的设备节点确实属于这张卡；不是就删掉占位 Pod、借卡失败，原因写明容器里实际是哪张卡，
避免 HAMi 账上记一张卡、实例却跑在另一张卡上。

以下情形不借卡，节点的卡显示为外部占用并写明原因：昇腾 910C 超节点（HAMi 把 1 张的请求改成一对 die）、只开 ENPU 的昇腾节点、AMD 的硬分区
（`spx`/`dpx`/`qpx`/`cpx`）、HAMi 登记的份数之和与节点资源数不一致（例如海光节点上已有 vHCU）、寒武纪等其他厂商的 HAMi 登记。
HAMi 不写登记注解的组合（昆仑芯整卡 `kunlunxin.com/xpu`、HAMi 2.10 以前的 AMD）无法按卡指定：这类节点上的卡看起来空闲，但部署时借卡失败，
错误里带着 HAMi 准入的回答 "pod has node assigned"。PPU 不在 HAMi 的支持范围内。

节点注册注解支持 HAMi 官方 JSON 和冒号分隔的旧 7/9 字段格式。无法完整解析、身份重复或健康卡缺少容量的注解仍保留未知占用原因，不会按空闲处理。兼容格式不会使 MIG、MPS 或 remote 模式变成可借整卡，真实外部 Pod 占用仍由原调度与借卡校验保护。

- HAMi 调度器的名字默认是 `hami-scheduler`。集群里改过名时，给 agent 的 DaemonSet 设环境变量：
  `kubectl -n gpuworks-system set env ds/gpuworks-agent GPUWORKS_KUBE_HAMI_SCHEDULER=<调度器名>`。名字不对时占位 Pod 不会被任何调度器处理，借卡超时，错误里会提示这个变量。
- NVIDIA 的 HAMi 在 HAMi 2.11 真机上验证过；海光、昇腾、昆仑芯 vXPU 与 AMD 按 HAMi 与各厂商插件源码里的格式实现，目前只用测试夹具验证过，没有在真机上验证。
- 在阿里云 ACK 上安装 HAMi 要多处理两件事：（1）chart 生成的 kube-scheduler 用默认的 leader 租约 `kube-system/kube-scheduler`，它被 ACK 托管的调度器占着，
  HAMi 的调度器永远当不上 leader，扩展一直报 `Scheduler extender has not become leader yet`，单副本时设 `scheduler.leaderElect=false`；
  （2）Kubernetes 1.36 的 kube-scheduler 要 list / watch `resource.k8s.io` 的 `resourceclaims`、`resourceslices`、`deviceclasses`，
  chart 的 ClusterRole 没有这些只读权限，需要补上。

**ACK 共享 GPU**：只有 ACK Pro 集群支持。占位 Pod 用默认调度器、`nodeSelector` 选中本节点，申请 `aliyun.com/gpu-mem: <一张卡的 GiB 数>`。
一张卡的显存是节点的 `aliyun.com/gpu-mem` 除以 `aliyun.com/gpu-count`，并与标签 `aliyun.accelerator/nvidia_mem` 核对；
各卡大小不一致、数量与探测不符时不借卡并写明原因。这种模式没有指定卡的办法，借卡的办法与普通 device plugin 一样：为每张空闲卡各起一个占位 Pod，
借到哪张读 `scheduler.framework.gpushare.allocation` 里的卡号，留下要的，退回其余的。其他 Pod 的这个注解记着它们占的卡与 GiB 数，显示为外部占用。

**agent 需要的额外权限**：HAMi 与 ACK 共享 GPU 把谁占了多少记在占用者 Pod 的注解里，agent 要读本节点上所有 namespace 的 Pod（只读，
manifest 的 ClusterRole 里的 `pods` 的 `get` / `list`）。用旧 manifest 接入的集群重新 `kubectl apply` 才有这条权限；没有时只能看到 kubelet 给了哪些 Pod 卡，
看不到各占多少，借卡与归属判断不受影响。

**节点中途换了模式**：平台借着卡的时候，集群把节点从 `nvidia.com/gpu` 改成 ACK 共享（或装上 HAMi）时，新的调度器看不见旧的占位 Pod，
会把同一张卡再分给别的 Pod。gpuworks 发现后，这些卡在 gpuworks 里显示为外部占用，原因写明「借卡时由 A 分配，现在由 B 分配，
Kubernetes 可能把卡分给别的 Pod」，不再按旧模式借卡，也不在这些卡上放新实例；已经在卡上的实例不受影响，卡上没有实例后旧的占位 Pod 会被删除。
节点改回原来的模式后卡自动恢复。

实例要的设备节点（昇腾的 `/dev/davinci*`、海光的 `/dev/kfd`、`/dev/dri/*`、PPU 的 `/dev/alixpu*`、AMD 的 `/dev/kfd` 与 `/dev/dri/renderD*`、昆仑芯的 `/dev/xpu*` 与 `/dev/xpuctrl` 等）由 agent 自带的
device plugin 交给实例：每张卡一个扩展资源 `gpuworks.ai/accelerator-<卡号>`，各卡共用的控制节点是 `gpuworks.ai/accelerator-shared`，
实例 Pod 申请它用的卡与共用资源，kubelet 只把这几个设备节点给容器，实例不需要 privileged。哪些节点属于哪张卡取自厂商
本身的设备注入，与普通节点上的 docker / nerdctl 实例一致。需要插件之外设备的实例（例如 InfiniBand 的
`/dev/infiniband`）以 privileged 运行。

`--ulimit` 与 `--security-opt` 不会让实例变成 privileged：不限锁定内存（`memlock_unlimited`、`--ulimit memlock=-1`）变成能力 `IPC_LOCK`，`--security-opt` 变成
Pod 的 seccomp、AppArmor、SELinux 与 `allowPrivilegeEscalation` 设置。Pod 表达不了的（如 `--ulimit nofile=…`）不影响启动，用节点容器运行时的上限，agent 在日志里写明是哪一项；对照表见
[ADR 0052](../adr/0052-kubernetes-nodes.md) 2026-12-24 的修订。

借卡用的资源按厂商不同：NVIDIA `nvidia.com/gpu`、昇腾 `huawei.com/Ascend910` 等、海光 `hygon.com/dcu`、PPU `alibabacloud.com/ppu`、AMD `amd.com/gpu`、昆仑芯 `kunlunxin.com/xpu`（百度智能云 CCE 上是 `baidu.com/xpu`）。AMD 的 device plugin 用卡的 PCI 地址（如 `0000:43:00.0`）给设备命名，gpuworks 按卡的 PCI 地址（不区分大小写，忽略 `0000:` 域前缀）把它对到卡上；昆仑芯的设备 ID 与卡的对应只在名字里带有卡的 UUID 或以卡号结尾时成立（目前只用测试夹具验证，没有在带 device plugin 的真机上验证）。某张卡的设备注入校验失败（设备节点不在、卡不健康）时，agent 在日志里记下原因并不提供这张卡，节点上其余的卡照常可用。

agent 用节点自己的 DNS（`dnsPolicy: Default`），与直接装在主机上的 agent 一样，不依赖集群 DNS；server 地址因此要是
节点能解析的地址，不能写集群内的 Service 名。agent 在节点的挂载命名空间里运行 nerdctl（拉取镜像、导入、终端）和 `mount`（NFS），所以 containerd 的 socket 与
镜像仓库配置（k3s 的 `registries.yaml` 生成的 `certs.d`）都按节点自己的位置使用，不需要配置。节点上同时跑着 Docker
自带的 containerd 时，agent 按自己容器的 shim 认出 kubelet 用的那一个。

## 接入

> [!IMPORTANT]
> **接入前避坑检查**
> - **切勿与宿主机手动安装的 agent 共用状态目录**：若节点已有 `/opt/gpuworks/gpuworks-agent.conf`，请先卸载宿主机 agent 或在「高级」中更换独立状态目录（如 `/opt/gpuworks-kube`），否则 agent 会拒绝启动并记录 `GpuworksHostAgentConflict` 事件。
> - **同一集群接入多个条目必须使用不同命名空间**：同名命名空间下后应用的 manifest 会覆盖前者，导致节点静默迁移。

1. 在「外部平台」页点右上角「添加外部平台」，在「外部平台」下选「Kubernetes 集群」（自建的集群，以及没有云账号可接入的
   其他云上的集群，都从这里接入）；也可以点「快速接入」区的「Kubernetes 集群」卡片（只有管理员能看到），打开的是同一个弹窗，已经选好。弹窗里填名称、
   「管理节点接入地址」（集群里的 agent 连接 GPUWorks 管理节点用的地址，须能从集群的 Pod 访问到，不是 Kubernetes API Server
   的地址），按需填节点选择器（例如 `nvidia.com/gpu.present=true`，留空表示所有节点）。没有厂商这一项：每个节点上的 agent 自己识别加速卡，集群里
   有多个厂商的节点时一个条目就够了；没有加速卡或厂商暂不支持的节点保持待命，不会成为平台的节点。
2. 「高级」里的选项：
   - 状态目录：agent 在节点上的目录，默认 `/opt/gpuworks`。节点上已经装着一个宿主机 gpuworks agent 时必须换一个目录（例如
     `/opt/gpuworks-kube`）或先卸载宿主机 agent（`gpuworks-agent uninstall`；若已停用且二进制已删，直接删除残留的 `gpuworks-agent.conf`）并在控制台移除独立节点：
     使用接入令牌启动的 DaemonSet agent 检测到状态目录里存在 `gpuworks-agent.conf` 时会拒绝启动并记录 `GpuworksHostAgentConflict` 事件，不再复用宿主机令牌。
     与宿主机 agent 共用状态目录、继承了其令牌的节点，agent 一启动（包括原地升级后）即拒绝并离线，不会自动回滚；按上述方式处理后恢复。
   - containerd socket：留空时 agent 自己找（containerd、k3s、RKE2、microk8s 的默认位置）；装在别处时填写。
   - API server 地址：只给节点上没有组件提供 Service 地址的集群用（没有 kube-proxy 或其替代品，例如 KubeEdge、
     OpenYurt 的边缘节点），写成 `https://host:port`，地址须在 API server 的证书里；留空时 agent 经集群的
     `kubernetes` Service 访问。
   - agent 镜像仓库：新建手动接入默认华为云 SWR，也可选 Docker Hub、quay.io；云账号接入仍按地域预选。
     已有条目保留原来源，历史空来源仍按 Docker Hub 解释，不随默认值迁移；自定义镜像优先。镜像的 tag 是 agent 运行环境的版本（如 `r1`），不随 server 版本变化，见下文「升级 agent」。
   - agent 镜像：填了就用你自己的镜像，不再从上面的仓库拉。节点访问不了公网时，把 `gpuworks/gpuworks-agent:r1` 推到集群能访问的
     私有仓库（或在每个节点上 `ctr -n k8s.io images import` 导入）后填这个地址；运行环境版本变化前都不用再推。离线环境的镜像归档见[离线环境部署](deploy-offline.md#kubernetes-集群的-agent-镜像)。
   - 镜像拉取凭据：agent 镜像放在需要登录的仓库（企业 Harbor、云厂商的私有仓库）时，先在命名空间里建一个
     docker-registry 类型的 Secret（`kubectl -n gpuworks-system create secret docker-registry regcred …`，namespace 不存在时
     先建），再在这里填它的名称。agent Pod 用它拉镜像，agent 起的占位 Pod 也沿用它。
   - RuntimeClass（保存后立即生效，见下文「修改集群条目」）：只影响 NVIDIA 的实例 Pod，它们访问 GPU 用的 RuntimeClass；其他厂商的设备由 agent 自带的 device plugin
     交给实例，不受它影响。留空（默认）时每个节点自己判断：集群里有 `nvidia` RuntimeClass 就用它，没有就用节点的默认运行时。
     只有 RuntimeClass 叫别的名字时才需要填写。
   - 引擎端口段（保存后立即生效）：默认 `40000-42767`。不要与集群的 NodePort 范围（默认 `30000-32767`）重叠：kube-proxy 会把发往本机
     地址的 NodePort 流量转走。
   - 空闲归还（保存后立即生效）：借来的卡在最后一个实例停止后保留多久，默认 60 秒（每 30 秒检查一次，实际在 60 到 90 秒之间归还）；「常驻」表示一直不还，节点池整体交给 gpuworks。
   - 优先级：gpuworks 的占位 Pod 与实例 Pod 所用 PriorityClass（`gpuworks-inference-<命名空间>`）的数值，默认 10000，范围 0 到 1000000000，越大越优先；普通 Pod 是 0。它也决定节点内存、磁盘紧张时的驱逐顺序：优先级低的先被驱逐。
   - 允许抢占：默认关闭（PriorityClass 写 `preemptionPolicy: Never`），借卡放不下时占位 Pod 只会等待，调度器不会为它驱逐你的其他 Pod。开启后，HAMi 与 ACK 共享 GPU 模式下（占位 Pod 经调度器）调度器可能驱逐优先级更低的 Pod；普通 device plugin 模式的占位 Pod 与所有实例 Pod 直接绑定节点，不经调度器，不受这个开关影响。
3. 预检查（推荐，不是必需的）：点「接入」前先点「预检查」，弹窗按表单当前填写的内容给出一个脚本 `gpuworks-precheck.sh`，可复制或下载，在能用
   `kubectl` 访问集群的机器上执行：

   ```bash
   bash gpuworks-precheck.sh
   ```

   脚本在每个要接入的节点上起一个临时 Pod（DaemonSet `gpuworks-precheck`，节点选择、容忍、拉取凭据、主机网络与 DNS 都与正式的 agent 一致，不需要特权；当状态目录位于 `/opt`、`/var/lib` 等标准目录之下时，以 `type: Directory` 只读挂载其父目录检查是否存在宿主机 `gpuworks-agent.conf`，不在节点上新建目录），
   检查节点是否有宿主机 agent 冲突（`HOST_AGENT_CONFLICT`）、能否拉到 agent 镜像、能否连上管理节点接入地址（TCP），最多等 3 分钟，然后每个节点输出一行“节点 状态码 详情”，例如：

   ```text
   gpu-node-1                       OK
   gpu-node-2                       IMAGE_PULL_FAILED    Failed to pull image "swr.cn-southwest-2.myhuaweicloud.com/gpuworks/gpuworks-agent:r1": … dial tcp …: i/o timeout
   gpu-node-3                       SERVER_UNREACHABLE   10.0.0.5:8800
   ```

   拉取失败时详情取自 kubelet 的事件，是真实原因（连接超时、未授权、镜像不存在），而不是 Pod 状态里的 back-off。每个状态码的含义和处理办法在弹窗里列出；
   其余的状态码说明选择器没选中节点、Pod 调度不上或创建不了（如 PodSecurity、配额）、拉取凭据 Secret 不存在、kubectl 连不上集群等。全部通过时退出码为 0。
   脚本结束（包括中途中断）时删掉它创建的 DaemonSet，命名空间是它创建的也一并删除；脚本里没有接入令牌，也不会让任何节点接入。离线环境或连不上
   SWR、Docker Hub、quay.io 时，先按上文把镜像放进内网仓库、填好「agent 镜像」，再预检查。从云账号接入的集群（按节点池选节点）没有预检查。
4. 点「接入」，弹窗里显示要在集群里执行的 `kubectl apply` 命令（按钮变为「关闭」），复制后在集群里执行：

   ```bash
   kubectl apply -f 'https://server.example/kube/manifest.yaml?token=…'
   ```

   命令下面是「apply 之后检查各节点」：

   ```bash
   curl -fsSL 'https://server.example/kube/check.sh?token=…' | bash
   ```

   它只读集群，按同样的格式逐个节点说明 agent 的 Pod 是否在运行、拉镜像是否失败（详情同样取自 kubelet 的事件）、调度不上或容器退出的原因；
   Pod 都 `OK` 但节点没有出现在节点页时，多半是 agent 连不上管理节点接入地址，看 agent 的日志。

   被选中的节点会自动出现在节点页，带系统标签 `gpuworks.ai/kubernetes-cluster`（值是集群的 UUID，显示集群名）和 `gpuworks.ai/kubernetes-node`（Kubernetes 里的节点名），节点页可据此筛选，部署的节点条件也可以用它们限定在某个集群上；扩容出来的节点同样自动加入。
   集群在「已接入的外部平台」列表里占一行，「厂商」列显示「—」，「平台类型」列显示 Kubernetes，「已接入节点」列的数字点开是只列这些节点的
   「计算节点」页；展开这一行，是两列“标签 值”：接入方式、节点选择器、命名空间、卡归还、创建时间和已接入节点（节点数和按厂商的分布，
   如“2 个节点 · NVIDIA ×2”，有节点时可点开「计算节点」页），还没有节点接入时下面是接入命令。集群名旁出现「命名空间重复」时，
   表示另有条目用了同一命名空间（见上文[与集群里的其他业务共存](#与集群里的其他业务共存)）。管理员在「操作」列直接点「编辑」「复制接入命令」，
   其余在「更多」菜单里：「查看 manifest」，分隔线下是「卸载」（见下文「卸载」）「吊销」「删除」；吊销、删除都先弹确认框。创建 10 分钟后仍没有
   节点加入时，「状态」列改为「长时间未接入」，旁边的「排查」先给出上面那条检查命令，再给出要执行的 `kubectl` 命令和常见原因（拉不到 agent 镜像、节点
   选择器没选中节点、agent 连不上 server）。

命令里带着集群的接入令牌，只给管理员看。吊销接入令牌后新节点不能再加入，已加入的节点不受影响。

展开后的“已接入节点”一项按厂商列出已加入的节点数（节点最多的厂商在前；没有上报加速卡的节点单独归为一类）。

## 修改集群条目

在「外部平台」页，独立接入的集群在它那一行的「操作」列点「编辑」，从云账号接入的集群在云账号展开后、该集群分组的组头操作里点「编辑」
（管理员，接口是 `PUT /api/v1/kube/clusters/{uuid}`），打开的是接入时的同一个集群表单。可以改：名称、节点选择器、agent 镜像与镜像仓库、
镜像拉取凭据、RuntimeClass、containerd socket、API server 地址、引擎端口段、空闲归还、优先级与允许抢占，校验规则与创建时一致。
命名空间、管理节点接入地址与状态目录创建后固定，要改就删掉条目重建。从云账号接入的条目按节点池选节点，不能改节点选择器，
改它的节点池：集群分组里“GPU 节点池”一项下面的「修改」（见[接入公有云托管 Kubernetes](connect-managed-kubernetes.md)）。

后台轮询会更新列表，不会重置已打开表单的草稿或收起「高级」。保存只提交本次编辑改变的字段；关闭后重新打开会读取最新条目。

**RuntimeClass、引擎端口段、空闲归还这三项不在 manifest 里，保存后立即对在线的 agent 生效**：不用重新应用、不重启 agent、网关不中断。
server 把它们直接发给该条目的每个在线 agent（离线的在重新连上时拿到），agent 在原地更换：新起的 NVIDIA 实例 Pod 用新的 RuntimeClass
（已经在跑的 Pod 不变）；之后的实例端口从新的端口段分配（已经在跑的实例端口不变）；借来的卡按新的空闲归还时间归还，
改成「常驻」时 agent 马上把空闲的卡都借下来。只改这三项时，保存响应的 `reapply` 为 false、`commands` 为空。
改引擎端口段允许在有实例运行时进行，哪怕运行中实例占用的端口落在新范围之外：保存照常成功，实例保留原端口、继续运行，只有之后分配的端口来自新范围；
响应的 `warnings` 里带一条 `KUBE_ENGINE_PORTS_OUTSIDE`（`range`：新范围；`instances`：每项 `instance_uuid`、`deployment` 和落在范围外的 `ports`），
页面保存后显示它。已经停止或失败的实例不算，正被请求停止的实例也不列入。
更早的 manifest（还带着 `--engine-ports` 参数、`GPUWORKS_KUBE_RUNTIME_CLASS` 环境变量或 Pod 模板注解）仍能用，以 server 发来的值为准；
下次因别的原因重新应用时这些旧内容就不再出现。

保存其余设置只改 gpuworks 里的记录，manifest 随即按新设置渲染，**集群里跑的仍是旧的，直到再应用一次**：

- 手动接入的条目（没有吊销）：保存后弹窗给出一行 `kubectl` 命令，先删条目的 PriorityClass 再应用 manifest
  （`kubectl delete priorityclass gpuworks-inference-<命名空间> --ignore-not-found && kubectl apply -f ...`）：Kubernetes 不能原地修改
  PriorityClass 的数值与 `preemptionPolicy`，只能删了重建；之前改过优先级却没应用时，单独的 `kubectl apply` 会因此失败，
  所以每次都带上删除。写成一行是为了两步之间不留没有 PriorityClass 的空档。
- 从云账号接入的条目：点「应用到集群」，server 自己应用；PriorityClass 变了时由 server 先删后建（应用结果里这一项的动作是 `replace`）。
- 重新应用会让 DaemonSet 滚动更新，agent 随之重启（agent 重启不会重启实例 Pod）。

**改节点选择器（云条目是节点池）**：重新应用后，DaemonSet 不再在不被选中的节点上运行。这些节点上的 agent 在退出前读一次自己的
DaemonSet，发现节点已经不在选中范围内，就把该节点借的卡还给 Kubernetes（删除占位 Pod）再退出，不留下占着卡、却没有 agent 管的占位 Pod；
仍被选中时（普通重启、滚动更新或原地升级）不受影响。agent 退出后节点离线；
离线 15 分钟后，平台请同一个条目里另一个在线的 agent 确认：该节点在 Kubernetes 里是否还在、是否还运行着本条目的 agent Pod。
连续两次确认（约隔 5 分钟，避开滚动更新时 agent Pod 删了还没重建的空档）都不是、节点上没有实例且没有部署指定它时，节点记录自动删除；指定了它的部署（包括已停止的）由你决定去留，服务端日志记下是哪些部署留住了它。条目里没有别的在线节点时没有谁可问，不自动删除，需要在节点页手动删除这个节点
（删除 Kubernetes 节点不需要 SSH）。新选中的节点自己加入。

**缩小选择范围要确认**：改节点选择器（云条目是改节点池）会让某些节点退出选择、而这些节点上还有实例在运行时，server 拒绝保存，回 409
`KUBE_SELECTION_DROPS_INSTANCES`，页面弹出确认框，列出这些节点和它们上面的部署。再次应用 manifest 时这些节点上的 agent 会被移除；
留着不管的话，实例会继续运行、占着卡，但不再受平台管理、不能经网关访问，也不会被归还。所以点「停止实例并保存」（请求带
`confirm_drop_instances: true`）后，server **先请求停止这些节点上的实例，再保存**：只停退出节点上的实例（重新计算，以确认那一刻为准），
同一个部署在其他节点上的副本不动；停实例、设停止调度与保存在同一个事务里，所有校验（含重名）都先过，保存失败时不会停任何实例；实例走平台自己的移除流程（状态变为 `removing`，由 agent 停掉容器、回收卡），请求不等它们停完，
也不会因此回滚保存；只运行在这些节点上的部署会没有副本（确认框里已经列出了它的名字）。server 已经确认这些节点会退出时，还会把它们设为
「停止调度」（cordon），免得控制器在即将被移除的节点上重建刚停掉的副本；已经是停止调度或排空的节点保持原状；这个停止调度按管理员的操作记录，节点之后重新被选中时仍保持停止调度，要在节点页恢复调度后才再接收新副本；无法核实时节点可能仍被选中，只停实例、不设停止调度。
响应里的 `stopped_instances`（每项 `instance_uuid`、`deployment`、`node_uuid`）列出被请求停止的实例，页面保存后显示这份清单。
server 不知道集群里节点的标签，所以请条目里一个在线的 agent 读取这些节点、按新的选择判断是否仍被选中；
问不到任何 agent（条目里没有在线节点，或 agent 版本太旧）时，把所有还有实例的节点都列出来，确认框注明无法核实、这些节点可能受影响
（参数 `verified` 为 false），确认后停的就是列出的这些节点上的实例。选择没变、只是放宽，或退出的节点上没有实例时不询问、也不停任何实例。
除此之外，保存本身仍只改 gpuworks 的记录，集群要等再次应用 manifest 才变。

## 卸载

gpuworks 不能替你卸载的条目（独立接入的集群，以及 API Server 只有内网地址的云集群），操作里有「卸载」（管理员可见，吊销过的条目也有），
弹窗列出把它的 agent 从集群里移走的 `kubectl` 命令，按顺序执行：

```bash
kubectl -n <namespace> delete daemonset gpuworks-agent --ignore-not-found --wait
kubectl delete clusterrolebinding gpuworks-agent-<namespace> --ignore-not-found
kubectl delete clusterrole gpuworks-agent-<namespace> --ignore-not-found
kubectl delete priorityclass gpuworks-inference-<namespace> --ignore-not-found
kubectl delete namespace <namespace> --ignore-not-found
```

删 DaemonSet 时实例 Pod 与占位 Pod 一起被删除，卡还给 Kubernetes。这些命令不需要接入令牌；`kubectl delete -f <manifest 地址>`
则要用令牌取 manifest，吊销令牌后就不能用了。server 够得着集群的条目（从云账号接入）由 server 代为执行（「从集群卸载」，先检查、确认后删除）。
节点都从节点页消失后才能删除条目（还有节点时拒绝，`KUBE_CLUSTER_HAS_NODES`）：仍有节点时点「删除」，确认框写明还有几个节点，
并给出「从集群卸载」或「卸载」的入口。

## 日常运维

| 场景 | 做法 |
|---|---|
| 维护节点 | 在 Kubernetes 里 `kubectl cordon`：gpuworks 在下一次状态上报（一分钟内）跟着停止往该节点放新副本，`uncordon` 后同样恢复；节点的调度状态显示为平台停止调度，原因为「Kubernetes 已停止向该节点调度」 |
| 升级 agent | 与普通节点一样：节点页勾选后点「批量升级 Agent」，或在节点详情里点「升级 Agent」。agent 运行在节点状态目录里的 `agent/gpuworks-agent`，升级原地替换这份程序，不改 DaemonSet、不访问镜像仓库，实例 Pod 不受影响；升级后的程序在 Pod 重建后仍在。运行环境版本（镜像 tag）很少变化；某个版本升了它时，发布说明会写明，重新 apply 一次 manifest（`kubectl apply` 或「应用到集群」）即可。`kubectl` 里看到的镜像 tag 是运行环境版本，不代表 agent 版本，以节点页为准 |
| 节点被删除或缩容 | 节点离线 15 分钟后，gpuworks 请同集群另一台在线节点确认；Kubernetes 里已没有该节点、其上没有实例且没有部署指定它时自动移除 |
| 从 gpuworks 删除节点 | 只删除记录，不卸载 agent；DaemonSet 仍选中该节点时它会重新加入，需要先调整节点选择器 |
| 修改节点选择器或节点池 | 见上文「修改集群条目」：重新应用后，不再被选中的节点离线，15 分钟后自动清理；新选中的节点自己加入 |
| 卸载 | 条目的「卸载」给出 `kubectl` 命令（见上文「卸载」）：DaemonSet、实例 Pod、占位 Pod 一起删除，卡还给 Kubernetes |

## 限制

- 只支持 containerd：镜像由 agent 经节点的 containerd（kubelet 的 `k8s.io` 命名空间）拉取与导入，不经过 kubelet，
  所以实例镜像不用 Pod 的 `imagePullSecrets`，私有仓库的凭据配在 gpuworks 的镜像来源里（集群条目的镜像拉取凭据只管
  agent 镜像）。
- 实例使用 host 网络，不创建 Service / Ingress，经 gpuworks 网关访问。
- 厂商的命令行工具（`npu-smi`、`hy-smi`、`ppu-smi`、`xpu-smi`、`nvidia-smi`）在节点的挂载命名空间里运行，用节点自己的 C 库与驱动库，所以 agent
  镜像与节点的发行版无关；查找顺序见「加速卡厂商：自动识别」。
- 只支持 NVIDIA、昇腾、海光、PPU、AMD 与昆仑芯的节点；其他厂商的节点保持待命，不成为平台节点。海光与昆仑芯只做整卡部署：海光的 dGPU 显存切分在 Kubernetes 上不可用，昆仑芯本来就没有 dGPU；AMD 与 PPU 的 dGPU 切分在 Kubernetes 上可用。
- agent 以 privileged、hostNetwork、hostPID 运行（探测、经节点挂载命名空间运行 nerdctl 与 mount 需要）。
