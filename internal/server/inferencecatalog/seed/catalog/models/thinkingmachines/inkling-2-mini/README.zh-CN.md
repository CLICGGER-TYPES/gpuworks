# TML Inkling-2-Mini

## V100（1CatRT 2.0）

2026-12-21 在 4 × Tesla V100-SXM2-32GB（NVLink 全互联，驱动 580.178.04）上经 GPUWorks 部署与网关实测，镜像 `cuda12.8-v100-onecat2.0.0-r1`（1CatRT 2.0.0，原 1Cat-vLLM）。单路 decode 为闲聊 / 代码 / 数学三类提示词、512 token 输出、temperature 0 的范围；32 路为每请求 256 token 的合计输出；冷预填为约 6.6K / 26K token 提示词的输入 tok/s（提示词 token ÷ 首 token 时间）；GSM8K 为测试集前 100 题（关闭思考）。

| 卡数 | 单路 decode（tok/s） | 32 路合计（tok/s） | 冷预填 8K / 32K（tok/s） | GSM8K | 说明 |
| ---: | ---: | ---: | ---: | ---: | --- |
| 2 | 31–66 | 121 | 3,218 / 3,212 | 89/100 | `nvfp4-onecat-v100-dflash2`；比上游公布的单卡 104 tok/s 慢；单卡 32 GB 在默认参数下权重占 22.46 GiB 后没有 KV 块、启动失败，所以只开放 2 卡 |
