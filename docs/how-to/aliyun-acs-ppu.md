# 在阿里云 ACS 上部署 GPUWorks 并接入平头哥 PPU

本文介绍如何在阿里云容器计算服务 ACS（Alibaba Cloud Container Compute Service）上部署 GPUWorks 控制面，并按秒按量申请 1、8 或 16 张平头哥 PPU-ZW810E 接入集群、部署大模型与对外提供推理服务。

**适用场景**：希望在云端按需使用平头哥 PPU 算力运行大模型推理，用完即停，无需提前采购整机或维护宿主机。

由于 ACS 采用 Serverless 容器形态，不支持 DaemonSet 和特权容器，本方案不使用「接入 Kubernetes 集群」，而是把 GPUWorks 控制面与每个 PPU 算力节点分别作为独立容器实例部署：PPU 节点通过内网负载均衡主动回连控制面，并在容器内自动使用无特权的 [runveil 运行时](../explanation/runveil-and-udocker.md)拉起推理引擎。全程均可在网页控制台通过点选与粘贴模板完成。

![基于阿里云 ACS 部署 GPUWorks 并接入平头哥 PPU 的整体架构](../assets/screenshots/acs-ppu-01-arch.png)

## 1. 创建 ACS 集群

打开阿里云容器计算服务 ACS 控制台，在「集群列表」页顶部确认 **GPU 按量付费、GPU 容量预留、CPU 按量付费** 均已显示为「已开通」。

![ACS 集群列表与顶部服务开通状态](../assets/screenshots/acs-ppu-02-service-enabled.png)

点击「创建集群」，地域选择支持 PPU810E 的区域（例如华北 6 乌兰察布、华北 2 北京、华东 2 上海或华东 1 杭州），Kubernetes 版本保持默认最新即可。在「网络配置」与「组件配置」中确认以下三项：

- **专有网络与 SNAT**：专有网络选「自动创建」，并勾选 **为专有网络配置 SNAT**。系统会自动创建 NAT 网关、弹性公网 IP、默认路由和 SNAT 条目；缺少此项将导致节点无法从公网拉取推理镜像和模型权重。
- **通过资源配置推荐选择可用区**：在「资源配置推荐」下拉菜单中依次选择 **GPU型 → PPU810E**，页面会自动给出当前推荐可用区并完成筛选。PPU 库存按可用区分布且实时变动，建议直接采用推荐值。
- **Ingress 选不安装**：本方案通过 LoadBalancer 类型 Service 暴露控制面入口，不需要安装 Ingress；其余选项保持默认。

![ACS 网络配置中的资源配置推荐菜单](../assets/screenshots/acs-ppu-03-reco-ppu810e.png)

![选定 PPU810E 后自动匹配推荐可用区](../assets/screenshots/acs-ppu-04-zone-snat.png)

点击创建，约 4 分钟后集群状态变为「运行中」。ACS 集群本身不收管理费，费用仅来自按量计费的 NAT 网关、负载均衡、云盘和后续运行的实例。进入「集群信息 → 基本信息」，可以看到自动创建的 VPC、控制面交换机、集群安全组与公网 NAT 网关，作为后续网络排查索引。

![ACS 集群基本信息与网络资源索引](../assets/screenshots/acs-ppu-05-cluster-overview.png)

## 2. 部署 GPUWorks 控制面

进入 ACS 集群，在左侧菜单打开 **工作负载 → 无状态**，点击「使用 YAML 创建资源」。

> [!TIP] 控制面部署模板
> 下载或打开模板文件：<https://gpuworks-dl.oss-cn-shanghai.aliyuncs.com/manifests/aliyun-acs-ppu/server-full.yaml>
>
> 只修改文件开头的 `<管理员密码>` 为自定义密码，清空编辑框默认示例后全选粘贴并点击「创建」。

提交后，ACS 会一次性创建 5 个资源：

| 自动创建的资源 | 用途说明 |
| --- | --- |
| 管理员密码配置 | 保存自定义的控制台登录密码 |
| 40 GiB 按量云盘 | 持久化保存 GPUWorks 数据，重建不丢失 |
| GPUWorks 控制面 | 2 核 4 GiB 通用容器，首次启动自动完成安装 |
| 内网接入入口 `gpuworks-internal` | 监听 8800 端口，供同 VPC 内的 PPU 节点私网回连 |
| 公网访问入口 `gpuworks-public` | 监听 80 端口并转发至 8800，供浏览器与外部 API 访问 |

模板内置自动安装与启动流程，首次提交后等待约 1 分钟即可就绪。随后打开左侧 **网络 → 服务**，向右滑动表格查看「外部 IP 地址」列并记下两个地址：

- **公网控制台地址**：`gpuworks-public` 对应的公网 IP，在浏览器打开 `http://<公网IP>/`，使用用户名 `admin` 与刚才设置的密码登录。公网入口只监听 80 端口，访问时请使用 `http://`。
- **节点内网接入地址**：`gpuworks-internal` 对应的私网 IP，下一步接入节点时需拼成 `http://<内网 CLB IP>:8800`。

![ACS 服务列表中的内网与公网 CLB 外部 IP](../assets/screenshots/acs-ppu-06-services-endpoints.png)

> [!NOTE] 安全访问与复用已有控制面
> 公网负载均衡开启后即公网可达，建议在阿里云 CLB 控制台的 80 监听上配置访问控制白名单，仅放行受信任来源 IP。若已有外部可达的 GPUWorks 控制面，可跳过本节，在后续步骤中直接填写已有控制面地址。

## 3. 在 GPUWorks 中添加节点并获取 Token

登录 GPUWorks 控制台，打开左侧 **计算节点 → 添加节点**，按以下选项填写：

- **目标机器是否支持 SSH**：选择 **不支持 SSH**
- **节点名称**：填写易辨识名称，例如 `acs-ppu-1`
- **连接方向**：保持 **Agent 发起连接**
- **管理节点接入地址**：填写上一步记录的内网 CLB 完整地址，务必包含 `http://` 与 `:8800`（例如 `http://172.23.95.5:8800`），不要填写公网地址
- **高级 → 通过 systemd 启动**：关闭该开关

![GPUWorks 添加节点抽屉与生成的安装命令](../assets/screenshots/acs-ppu-07-add-node.png)

创建后抽屉底部会生成一条安装命令。无需在终端手动执行该命令，只需从中复制 `--token` 后面的字符串，供下一步填入节点模板使用。每新增一个 PPU 节点，均重复本步骤生成独立 Token。

## 4. 拉起 PPU 节点并自动接入

回到 ACS 控制台 **工作负载 → 无状态 → 使用 YAML 创建资源**，按需下载对应卡数的 PPU 节点模板：

- **1 卡模板**：<https://gpuworks-dl.oss-cn-shanghai.aliyuncs.com/manifests/aliyun-acs-ppu/agent-1card.yaml>
- **8 卡模板**：<https://gpuworks-dl.oss-cn-shanghai.aliyuncs.com/manifests/aliyun-acs-ppu/agent-8card.yaml>
- **16 卡模板**：<https://gpuworks-dl.oss-cn-shanghai.aliyuncs.com/manifests/aliyun-acs-ppu/agent-16card.yaml>

打开模板后只需修改 `env` 中的两处占位符：将 `<内网 CLB IP>` 替换为实际内网 IP 并保留 `:8800`，将 `<节点 Token>` 替换为上一步复制的 Token，全选粘贴到 ACS 编辑框并点击「创建」。模板已内置 agent 安装与守护逻辑，无需手工执行命令。

上手前需注意以下三点：

- **跨地域修改镜像地址**：ACS 仅向容器注入设备节点而不注入 `ppu-smi` 与用户态驱动，模板默认选用阿里云官方 VPC 仓库中的 `egslingjun/inference-xpu-pytorch` 镜像以利用镜像缓存秒级拉起。模板默认指向乌兰察布，若集群位于北京、上海或杭州，将镜像地址中的 `cn-wulanchabu` 替换为对应地域 ID 即可。
- **共享内存与临时盘**：模板已将 `/dev/shm` 扩容至 32 GiB 以上，并预留 200 GiB 至 500 GiB 临时盘用于存放推理镜像与模型权重。临时盘前 30 GiB 免费，超出按量计费；实例重建后临时盘内容会清空。
- **卡数规格与按量估算**：ACS 为不同卡数规定了固定 CPU 与内存组合，模板已按实测可用组合预置：

| 卡数 | 模板内置规格 | 临时盘 | 估算单价（中国内地按量） |
| --- | --- | --- | --- |
| 1 卡 | 10 核 · 64 GiB · shm 32 GiB | 200 GiB | 约 ¥17 / 时 |
| 8 卡 | 64 核 · 512 GiB · shm 128 GiB | 300 GiB | 约 ¥138 / 时 |
| 16 卡 | 128 核 · 1024 GiB · shm 256 GiB | 500 GiB | 约 ¥275 / 时 |

实例提交后约 40–90 秒进入运行状态，再等待约半分钟，回到 GPUWorks「计算节点」列表即可看到 `acs-ppu-1` 状态为 **在线**，并自动识别出 **1× PPU-ZW810E**。

![GPUWorks 计算节点列表显示 PPU 节点在线](../assets/screenshots/acs-ppu-08-node-online.png)

## 5. 部署模型并验证推理

节点在线后，打开 GPUWorks 左侧 **推理模板**，搜索目标模型。平台会自动筛选适配当前 PPU-ZW810E 的档位，点击「部署」，国内环境权重来源选择 **ModelScope**。

提交前，GPUWorks 会自动执行 **配置评估**，展示每张卡的显存拆解与预计 KV cache 容量，并预览最终启动配置。确认评估通过后再点击「部署」。

![GPUWorks 部署前配置评估与启动命令预览](../assets/screenshots/acs-ppu-09-deploy-eval.png)

同一 VPC 内接入多个节点后，部署新服务时 GPUWorks 会自动从已有节点同步推理镜像，无需重复从公网下载大体积镜像。

![GPUWorks 8 卡张量并行部署与同 VPC 节点间镜像同步](../assets/screenshots/acs-ppu-10-tp8-sync.png)

等待「推理服务」状态变为 **运行中** 后，点击服务右侧的 **打开试验场** 即可直接在网页对话框中验证推理效果。

如需接入业务代码或外部 OpenAI 兼容客户端，可在左侧 **API 令牌** 创建一枚 `gw-` 开头的密钥后经公网入口调用：

```bash
curl http://<public-clb-ip>/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer gw-xxxxxxxx" \
  -d '{"model":"qwen3-8b","messages":[{"role":"user","content":"Introduce yourself in one sentence. /no_think"}]}'
```

## 6. 网络排障、扩展可用区与停机省钱

### 负载均衡分工与扩展可用区

部署完成后，阿里云负载均衡 CLB 控制台会出现 3 个实例：80 端口公网 CLB 负责控制台与推理接口访问，8800 端口内网 CLB 负责 PPU 节点回连，6443 端口私网 CLB 属于集群自身 API server，请勿删除。

![阿里云 CLB 控制台中的三个负载均衡实例](../assets/screenshots/acs-ppu-11-clb-list.png)

当当前可用区申请多卡实例提示无库存时，可按以下三步扩展其他可用区：

1. 在 VPC 控制台为新可用区新建一个网段不重叠的交换机。
2. 在 ACS 集群「配置管理 → 配置项」切换到 `kube-system` 命名空间，编辑 `acs-profile`，将新交换机 ID 追加到 `vSwitchIds`（逗号分隔）。
3. 在公网 NAT 网关「SNAT 管理」按 **交换机粒度** 为新交换机补建一条 SNAT 条目。缺少此步骤时，新可用区实例能够调度但无法访问公网拉取镜像和模型。

![NAT 网关按交换机粒度配置的 SNAT 条目列表](../assets/screenshots/acs-ppu-12-snat-vswitch.png)

### 常见问题速查

| 现象 | 常见原因 | 处理方式 |
| --- | --- | --- |
| 公网打不开控制台 | 浏览器使用了 `https://` | 显式改用 `http://<公网IP>/` 访问 |
| 节点日志连 80 超时 | 接入地址漏写 `:8800` | 在 ACS「无状态」编辑 `GPUWORKS_SERVER`，补上 `:8800` 保存重建 |
| 节点在线但显示无 GPU | 镜像缺少 `ppu-smi` | 保持使用模板自带的官方 PPU 推理镜像 |
| 新可用区拉不动镜像 | 新交换机缺少 SNAT 条目 | 在 NAT 网关补建交换机粒度 SNAT 条目 |

### 停机与资源清理

- **保留环境暂停算力费**：在 ACS「工作负载 → 无状态」找到对应 PPU 节点，点击 **伸缩** 将实例数调为 `0`。PPU 算力计费立即停止，控制面、40 GiB 数据云盘和节点记录全部保留；下次使用时调回 `1`，约 1 分钟重新上线。
- **彻底释放所有资源**：在 ACS 集群列表删除集群并勾选一并释放 NAT 网关、CLB 和弹性公网 IP；随后到 ECS「块存储」确认 40 GiB 按量云盘已删除，手工新增的交换机与 SNAT 条目亦在 VPC 控制台一并清理。
