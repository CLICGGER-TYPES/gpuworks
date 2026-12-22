# Release Notes

This section records what each GPUWorks release adds, changes, fixes, and secures, newest first.
For upgrade steps, see [Upgrades and Version Compatibility](../how-to/upgrade-and-compatibility.md).

```infographic {height="300px"}
infographic sequence-timeline-simple
data
  title GPUWorks Release Timeline
  items
    - label v26.11.0
      desc First GA release (2026-11-03), start of the 26.11 line
    - label v26.11.1–4
      desc Patch updates: r4 runners, Hygon multi-GPU, SGLang long prefill fix
    - label v26.12.0
      desc Kubernetes & Slurm clusters, AMD & Kunlunxin, request priority, /v1 auth default
    - label v26.13.0
      desc TOTP MFA, access-address convergence, effect-graded AI changes, Moore Threads/Iluvatar/MetaX & container limits
```

## Versions

| Version | Release date | Type | Highlights |
|---|---|---|---|
| [v26.13.0](v26.13.0.md) | 2026-12-20 | First release of the line | Account two-step verification (TOTP MFA), verified platform access address with automatic agent convergence, effect-graded AI assistant and platform token changes, default host-access refusal, container CPU/memory limits, benchmark queueing, watched-chip & cross-channel template import, Moore Threads MTT S4000 / Iluvatar MR-V100 / MetaX MXC550 / Ascend 950DT, and DeepSeek-V4.1-Flash-1214 / Qwen4 / Muse Glimmer 1.5 templates |
| [v26.12.0](v26.12.0.md) | 2026-11-26 | First release of the line | Kubernetes and Slurm clusters connect as a whole, AMD and Kunlunxin accelerators, request priority, `/v1` requires an API key by default, save a deployment as an inference template |
| [v26.11.4](v26.11.4.md) | 2026-11-18 | Patch release | SGLang instances no longer retired as unresponsive during long prefills (decode no longer loses its prefill under PD disaggregation), official inference template catalog read tolerantly, template platform variables accept the `GPUWORKS_` prefix |
| [v26.11.3](v26.11.3.md) | 2026-11-12 | Patch release | Hygon cards reporting only `BW` match built-in templates, Hygon cards other than card 0 work under Docker/nerdctl, deployments no longer refused when the selected model and weight source disagree |
| [v26.11.2](v26.11.2.md) | 2026-11-08 | Patch release | Private-network sources work by default, storage paths no longer limited to default directories, local models deploy with inference templates, benchmark metrics corrected for reasoning models, Go 1.26.10 |
| [v26.11.1](v26.11.1.md) | 2026-11-04 | Patch release | Default vLLM and vLLM-Omni runners move to r4, Qwen3-0.6B deploys on V100, about 20 templates fixed from A100 runs, archives ship third-party license texts |
| [v26.11.0](v26.11.0.md) | 2026-11-03 | First release | First version of the 26.11 release line |
{.full-width}

## Version Numbers

Release versions are written `vYY.M.PATCH`: `YY.M` is the release line, where `YY` is the year it was cut from master and `M` is its sequence number in that year (the first takes the month of the cut, each later one adds one and may exceed 12), and `PATCH` starts at 0.
Patch releases on a line are mostly bug fixes; a fix is merged into master first and then backported to the release branch.
The "Upgrade notes" section of each version page lists behavior changes to check. For the full rules on version numbers and publishing, see [Release and Embedded Assets](../dev/release.md#版本号).

## Downloading and Verifying

The one-line installer `get.sh` picks the fastest of `dl.gpuworks.ai`, Alibaba Cloud OSS, and Huawei Cloud OBS and checks the archive against `SHA256SUMS` before installing;
upgrades from the console read the ed25519-signed release index. For a manual download, archives live under `https://dl.gpuworks.ai/releases/<version>/`,
and `SHA256SUMS` in the same directory lists the checksum of each platform's archive. The download sources keep every release's archives permanently and the most recent 30 nightly builds.

<!-- translation-source-sha256: e9d092719533d6ab170ce160269b658015d508b8231c1bef84a339f7223b5bb7 # Release Notes -->

<!-- translation-source-sha256: ba44412789026ed6c7963d716477810a8da466957406aff515a3696cced7b46e ## Versions -->

<!-- translation-source-sha256: aa7e3b044e7b8e647dbd381f34c26a845cfda4df594ed9941c686a6a5cd85436 ## Version Numbers -->

<!-- translation-source-sha256: eb06c57bf2a46137de22dad65edbdb35256e954664e8a5bedd6944afa74b35b1 ## Downloading and Verifying -->

<!-- translation-localized-code-block: 2a1c8eeecf059ac82709ae7590dc0a8e1508391959a6063f362581af1225aaf4 3571987ee5dae341386e62925345d32f7beb9da2837ade66d03c2d8d26363b7e -->
