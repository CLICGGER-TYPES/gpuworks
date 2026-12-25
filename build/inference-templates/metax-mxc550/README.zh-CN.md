# MetaX MXC550 Qwen 目录包

本可选包为已有模型标识 `qwen/qwen3-0.6b` 增加一个单卡文本推理档位，不替换上游内置镜像矩阵，也不替换其他厂商的档位。见 [English](README.md)。

## 导入

1. 构建目录归档：`python3 build/inference-templates/metax-mxc550/build.py --output /tmp/metax-mxc550-qwen.tgz`。
2. 让被选中的 Docker 节点能拿到被固定的镜像。spec 直接固定其 manifest digest，因此不需要导入镜像目录。镜像公开发布在 Harbor（`harbor.baai.ac.cn/flagrelease-public/...`，tag `202612041337`），无需厂商账号即可拉取。
3. 在**推理模板 → 导入**上传 `metax-mxc550-qwen.tgz`。该档位是名为 `bf16-vllm-metax-mxc550` 的用户档位，已有档位保留。
4. 在 Qwen3-0.6B 下选择该档位，使用 Linux amd64、Docker 和一张整卡 MXC550。

镜像是公开的 FlagOS 构建，按 manifest digest 固定：
`sha256:ed38012129a7dd777d010e3eed647d2c83ed58792a31e807faea21c950d4616b`
（config digest `sha256:c6ea72dcdea98747d856a4dd91712e8fb77fb5f7e311c1cd2511ee9370f797a6`）。
spec 使用直接入口 `/opt/conda/bin/vllm serve`；`image-lock.json` 记录镜像自身的解释器 `/opt/conda/bin/python`。

权重是官方原始 BF16 文件，revision 固定在模型文件里：Hugging Face `Qwen/Qwen3-0.6B` 的
`c1899de289a04d12100db370d81485cdf75e47ca` 与 ModelScope `Qwen/Qwen3-0.6B` 的
`d033240f3f8fbdda767f6c43ba6d856b6871eaa6`，两者都与实际部署的快照逐文件核对过（1 519 209 873 字节）。

档位不声明任何选卡环境变量：容器拿到哪张卡由 agent 的授予决定，它自己写
`MACA_VISIBLE_DEVICES` 与 `CUDA_VISIBLE_DEVICES`。档位携带 2026-12-17 公开镜像实测使用的配置：
环境变量 `USE_FLAGGEMS=0`，引擎参数 `--trust-remote-code` 与 `--enforce-eager`（eager 模式关闭
CUDA graph capture；该栈的默认图捕获路径未验证）。

## 验证边界

`internal/server/inferencecatalog/seed/metax_catalog_test.go` 校验包归档、被固定的镜像与入口、
卡名谓词在上报名与带厂牌名上的一致结论、被固定的权重 revision、单节点单卡 resolver，以及平台据此组装出的启动命令。

2026-12-17 在一台八卡 MXC550 主机（mx-smi/KMD 3.100.0、宿主 MACA 3.8.5.14、Linux amd64、Docker）上，
用公开镜像并按档位的上述配置在 GPU#3（非 0 号卡，容器只挂载 `/dev/mxcd` 与该卡的 render 节点）部署跑通：
vLLM 0.32.0 经 GPUWorks 网关回答了一次真实的 `/v1/chat/completions`，停止并删除部署后没有残留容器、进程或设备占用。单卡授卡此前
（2026-12-12）已在 GPU#0 上用厂商 vLLM 0.30.0 镜像验证过。只验证了单卡；多卡、PD、dGPU 与性能调参不在范围，
resolver 拒绝任何其他卡数或跨节点部署。

被固定 digest 的公开镜像不是 `gpuworks/gpuworks-runner` 发布版。`build/runner-images/maca/` 里有它的构建配方；
在它发布之前，本包是可复现的路径。
