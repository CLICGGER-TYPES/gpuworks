# GLM-5.4 海光 BW1000 运行时补丁与内核资产

此配方生成内置模板资产 `internal/server/inferencecatalog/seed/catalog/models/zai-org/glm-5.4/assets/glm54-bw1000.tar.gz`，供 `zai-org/glm-5.4` 的两个海光 BW1000 规格使用：

- `w4a8-sglang-hygon-bw-tp8-dflash2`（8 卡 W4A8 + DFlash2 双向块扩散投机解码，低延迟极速）
- `w4a8-sglang-hygon-bw-tp8-mtp`（8 卡 W4A8 + 原生 MTP `NEXTN` 投机解码，高并发大吞吐）

## 构建与检查

在仓库根目录执行（需 Python 3.10+）：

```sh
python3 -B build/inference-templates/glm54-bw1000/build.py
python3 -B build/inference-templates/glm54-bw1000/build.py --check
python3 -B -m unittest discover -s build/inference-templates/glm54-bw1000 -p 'test_*.py'
```

构建产物固定 mtime、文件顺序与 USTAR 格式，确保跨平台逐字节可重现。重建后将打印的 SHA-256 与字节数同步更新至 `zai-org/glm-5.4/model.yaml` 对应 spec 的 `assets` 字段。

## 补丁内容

容器启动前由 `pre_start_script` 执行 `python3 /opt/gpuworks/glm54-bw1000/apply_patch.py`（DFlash2 规格附加 `--prepare-dflash2 /models/draft /tmp/glm54-dflash2-tp8`），对 `dtk26.04-sglang0.5.23-r5` 容器内 Python 源码做幂等锚点补丁：

- **GLM-5.4 LoopLM、视觉与 NextN 适配**：补齐 `glm_loop` 配置注册、共享循环层权重释放与重绑定（消除 repack 峰值 +15.75 GiB OOM）、MRoPE 3D 非连续 MLA 切片原地算子、`glm_loop_nextn` 1D/2D 位置编码保护，以及视觉编码器 `swiglu_clamped` 的 `limit=None` 空值守卫与去 `@torch.compile`（消除 8 卡并发首次编译竞争 `hipErrorNoBinaryForGpu`）。
- **Host DRAM 二层分级 KV 缓存（HiCache）兼容**：修复 `mem_cache/pool_host/dsa.py` 在 GLM-5.4 稀疏 `indexer_layer_ids` 下的主存索引池层映射，支持按需通过 `--enable-hierarchical-cache --hicache-ratio 4.0 --hicache-write-policy write_through` 挂接 200K Host DRAM 二层缓存。
- **DFlash2 TP8 适配与双向块注意力**：启动时将 `Inferact/GLM-5.4-DFlash2` 的 12 个 KV head 无损扩展为 24 个（`repeat_interleave(2)`，整除 TP=8），启用 `sliding_window_non_causal -> AttentionType.ENCODER_ONLY`，并下调 `hcu_lmhead.py` 阈值至 `>= 8192` 命中 TP8 分片。
- **BW1000 定制 Triton 内核与 HIPC W4A8 MoE**：
  - `hcu_dsa_loop.py`：Split-K (`BK=32, SA=64, SB=4`) 单/双 bank 稀疏 MLA Decode；
  - `hcu_fast_int8_linear.py`：零额外显存、bit-exact 小 M (`M <= 16`) INT8 融合反量化 GEMM；
  - `hcu_fast_standard_w4a8_moe.py` + `standard.py` + `compressed_tensors_w4a8_int8_moe.py`：解锁 BW1000 (`gfx936`, 80 CU) 预调优 HIPC W4A8 Masked 内核，替换局部专家 7 碎片映射为单 Triton 内核，向量化/分块路由计数，仅对活跃 token 量化与执行带 2 MiB guard 的融合 `silu_mul_quant`，并在 Prefill 路径及时释放 `masked_x` 且对热点单专家 `expected_m > 1024` 按 token 切分回跑（将 `chunk=4096` 下的 MoE 峰值临时显存压至 ~0.7 GiB 内，保障 `0.90` 50K+ KV 池零 OOM）。

## 验证环境

2026-12-24，单机 8 × 海光 BW1000（`gfx936`，每卡 64 GiB HBM2e，全互联 HSW，503 GiB 宿主机内存），驱动 `6.3.31-V1.5.3.beta`，基础镜像 `gpuworks/gpuworks-runner:dtk26.04-sglang0.5.23-r5`（DTK 26.04.1、PyTorch 2.11+dtk2604、SGLang 0.5.23），真实权重 `gpuworks/GLM-5.4-Channel-INT4-w4a8`。
