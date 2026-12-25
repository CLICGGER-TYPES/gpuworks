# GLM-Image

## GPUWorks 实测性能

### Ampere 及以上 · BF16（`bf16-vllm-nvidia-general`） · GeForce RTX 3090 × 4（24.0 GiB/卡）

测量记录日期 2026-12-10（UTC+8）。引擎 `vllm`（镜像版本标注 `0.30.0`），镜像 `gpuworks/gpuworks-runner:cuda13.0-vllm-omni0.30.0-r4`，运行时镜像 ID `sha256:1228e9bd87fee116a6151708b7f464e9a366050a40e130362a6a89d93478ef52`。

权重来自 ModelScope 的 `ZhipuAI/GLM-Image`。记录的权重版本为 `94f178584c8f`。请求经 GPUWorks 网关发送。先完成一次探测请求，再对各点分别预热（并发 1 发 1 个）。

文生图（每次 1 张图片）
请求分辨率 `1024x1024`。
实测输出分辨率 `1024x1024`。

| 客户端并发 | 有效请求 | 端到端延迟 P50 | 整体吞吐 | 端到端延迟均值 | 端到端延迟最大值 | 整组墙钟时间 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 3 | 80.549 秒 | 0.012 请求/秒 | 80.567 秒 | 80.622 秒 | 241.705 秒 |

正式测量中并发 1 发起 3 个，有效 3 个。各组测量请求均成功。P50 基于表中的少量样本。

实测实例额外启用了启动参数 `--stage-overrides '{"0":{"devices":"0,1","tensor_parallel_size":2,"max_model_len":65536},"1":{"devices":"2,3","tensor_parallel_size":2}}'`。
