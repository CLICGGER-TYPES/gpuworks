# P800 PCIe 上的 Qwen3.8-27B

首次部署选择单卡通用档、原版 BF16 权重和公开 XRE r1 镜像。该档以 FP16 计算，接收文本。

| Web 选项 | 需要准备 | 验证范围 |
| --- | --- | --- |
| 双机双卡，每机 1 卡，TP2 或 PP2 | 公开 XRE r1，两端相同的权重 revision | 配置评估、创建和 rank 命令。27B 真机出字待验 |
| 双机四卡，每机 2 卡，TP4 或 TP2×PP2 | 同上 | 同上 |

在部署页选择多机、两个节点、一个副本、引擎 DP1，填写表中全局 TP/PP。两端均需 XDR 字符设备和带活动 RDMA 端口的计算网络。核对各 rank 的物理卡、网口和 BKCL_RDMA_NICS。通用档允许覆盖上下文、最大活跃序列和每批 token。

现场 TP8 和 TP2 新建部署默认传入 `--max-model-len auto`，最大活跃序列数和每批 token 留空时由 vLLM 选择。在 Web 填写数值可分别覆盖这三项。下述真机结果均在上下文设为 2048 时取得；自动模式下的可用长度需在目标机器启动后确认。

双机 TP8（每台四卡）已用 registry.example.invalid/gpuworks/qwen-tp8:20261026 从 Web 收到完整答案 42。Web 将手选的四个物理编号用于两台主机。两端只有不同编号的合格卡组时，该档位无法部署。现场两端使用 4–7。其他主机先看 xpu-smi topo -m，用目标镜像、网口和四卡组跑通 all-reduce，再到 Web 选卡。双机 TP2（每台一卡）用 registry.example.invalid/gpuworks/qwen-rdma-tp2:20261018 和随包的通信模块，8/8 请求成功、总输出 25.18 tok/s。
