# DeepSeek-V4.1-Flash-1017 的 H20 单机 1P1D 启动器

内置模板 `deepseek-ai/deepseek-v4.1-flash-1017` 的 `fp4-callable-h20-1p1d` 档位使用
`internal/server/inferencecatalog/seed/catalog/models/deepseek-ai/deepseek-v4.1-flash-1017/assets/h20-1p1d-launcher.tar.gz`。
启动器在一个容器内管理路由、预填充和解码进程。

在本目录执行 `python3 -B pack_launcher.py` 重新打包，将输出的 SHA256 写入该模型 `model.yaml` 中对应的资产条目。
执行 `python3 -B pack_launcher.py --check` 校验归档成员和源文件是否一致。

2026-12-06 的八卡 H20-3e 验证使用 `gpuworks/gpuworks-runner:cuda13.0-h20-sglang0.5.23-r2`
和旧启动器 `9a04cdb8ae9a03da8c6b67e59351511931a3cb1858eda9f7bcf550812ad56cc5`。
当前归档仍需在相同硬件上复测对话和文本补全。

默认资产检查只使用 Python 标准库。要运行完整路由测试，请在已安装 `requirements-test.txt` 依赖的环境中进入本目录执行 `python3 -B -m unittest discover -p 'test_*.py'`。测试包括流式断连后关闭上游请求。

专用镜像沿用原摘要，目标标签为 `cuda13.0-sglang0.5.23.dsv41.h20-r2`。发布前请确认三个镜像源的新标签均指向原摘要。
