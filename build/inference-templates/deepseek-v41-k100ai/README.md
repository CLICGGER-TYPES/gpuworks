# K100 AI Engram compatibility

The DeepSeek-V4.1-Flash-1214 W4A8 template runs `prepare_engram.py` before
SGLang starts. Docker can deny `get_mempolicy` even when HSA IPC is available.
Only in that case, use the host memory policy for the shared Engram tables.
The script checks the allocator in the DTK 26.04 SGLang 0.5.18 r1 image
and prepares a container-local Python import path. The installed SGLang
files stay intact. Removing the container removes the generated files.

Run these commands from the repository root on Linux. The builder uses
the Python standard library and prints the SHA-256 and byte count for
`assets/k100-engram.tar.gz` in the model's `model.yaml`.

```sh
python3 -B build/inference-templates/deepseek-v41-k100ai/build.py
python3 -B build/inference-templates/deepseek-v41-k100ai/build.py --check
python3 -B -m unittest discover -s build/inference-templates/deepseek-v41-k100ai
```

When changing the image, review its allocator before updating the source
digest. Verify table sharing with Docker's default policy and check a repeated
prompt through the GPUWorks gateway.
