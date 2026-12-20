# Qwen3.8-Flash-Next 海光 BW1000 运行时补丁

此配方为 `qwen/qwen3.8-flash-next` 的 `w4a8-sglang-hygon-bw1000-tp4-ep4` 和
`int8-sglang-hygon-bw1000-tp4` 生成同一份补丁包
`internal/server/inferencecatalog/seed/catalog/models/qwen/qwen3.8-flash-next/assets/qwen38-bw1000-patch.tar.gz`。

## 构建与检查

在仓库根目录执行以下命令，需要 Python 3.10 或更高版本。

```sh
python3 -B build/inference-templates/flash-next-bw1000/build.py
python3 -B build/inference-templates/flash-next-bw1000/build.py --check
python3 -B -m unittest discover -s build/inference-templates/flash-next-bw1000 -p 'test_*.py'
```

重建后将打印的字节数和 SHA-256 写回对应 spec 的 `assets`。模板在启动时将补丁解压到
`/opt/gpuworks/qwen38-bw1000-patch`。W8A8 执行 `python3 /opt/gpuworks/qwen38-bw1000-patch/apply_patch.py`，
应用 HC Mix 和 QSA 两项补丁。W4A8 在同一命令后加 `--w4a8-moe`，额外启用专家路由对齐优化。
安装器先检查 SGLang 构建版本和所有源码锚点，再更新当前实例的 Python 文件。重复启动不会重复插入代码。
它不会写入原始镜像或模型目录。回退时同时去掉该 spec 的资产和预启动命令，用原镜像新建实例。

## 补丁作用

- `hc_mix.py` 针对固定形状的小批量 BF16 HC Mix，分开执行低秩下投影和门控上投影。
- `qsa_scatter.py` 仅在 HIP 非图捕获、行数和行形状匹配、数据类型相同、索引为一维整数时走快速路径。源行和目标槽位使用 64 位字节偏移。多个源行写到同一槽位时保留最后一行，避免逐行同步。
- `moe_align.py` 在 AITER EP4 小批量路径上按专家计算补齐位置，保留同一专家内的 token 顺序。其他尺寸继续使用原路径。

## 验证环境

2026-12-16，单机 4 张海光 BW1000（gfx936，每卡 64 GiB），驱动 `6.3.31-V1.5.3.beta`。
镜像为 `harbor.sourcefind.cn:5443/hcu/admin/base/sglang:0.5.18-ubuntu22.04-dtk26041-py3.10@sha256:a19a5f25ef700c8fc8f830402eb23dd698a21fc3de49b3652c78391ad177bdd7`。
更新镜像必须重新核对构建版本、源码锚点和真机推理表现。
