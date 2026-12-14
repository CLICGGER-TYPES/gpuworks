# Release Notes

This section records what each GPUWorks release adds, changes, fixes, and secures, newest first.
For upgrade steps, see [Upgrades and Version Compatibility](../how-to/upgrade-and-compatibility.md).

## Versions

| Version | Release date | Type | Highlights |
|---|---|---|---|
| [v26.13.0](v26.13.0.md) | TBD | First release of the line | The AI assistant and platform tokens change the platform by effect, host access written by a deployment refused by default, container CPU and memory limits, benchmark queueing, Ascend 950DT recognition |
| [v26.12.0](v26.12.0.md) | 2026-11-26 | First release of the line | Kubernetes and Slurm clusters connect as a whole, AMD and Kunlunxin accelerators, request priority, `/v1` requires an API key by default, save a deployment as an inference template |
| [v26.11.4](v26.11.4.md) | 2026-11-18 | Patch release | SGLang instances no longer retired as unresponsive during long prefills (decode no longer loses its prefill under PD disaggregation), official inference template catalog read tolerantly, template platform variables accept the `GPUWORKS_` prefix |
| [v26.11.3](v26.11.3.md) | 2026-11-12 | Patch release | Hygon cards reporting only `BW` match built-in templates, Hygon cards other than card 0 work under Docker/nerdctl, deployments no longer refused when the selected model and weight source disagree |
| [v26.11.2](v26.11.2.md) | 2026-11-08 | Patch release | Private-network sources work by default, storage paths no longer limited to default directories, local models deploy with inference templates, benchmark metrics corrected for reasoning models, Go 1.26.10 |
| [v26.11.1](v26.11.1.md) | 2026-11-04 | Patch release | Default vLLM and vLLM-Omni runners move to r4, Qwen3-0.6B deploys on V100, about 20 templates fixed from A100 runs, archives ship third-party license texts |
| [v26.11.0](v26.11.0.md) | 2026-11-03 | First release | First version of the 26.11 release line |

## Version Numbers

Release versions are written `vYY.M.PATCH`: `YY.M` is the release line, where `YY` is the year it was cut from master and `M` is its sequence number in that year (the first takes the month of the cut, each later one adds one and may exceed 12), and `PATCH` starts at 0.
Patch releases on a line are mostly bug fixes; a fix is merged into master first and then backported to the release branch.
The "Upgrade notes" section of each version page lists behavior changes to check. For the full rules on version numbers and publishing, see [Release and Embedded Assets](../dev/release.md#版本号).

## Downloading and Verifying

The one-line installer `get.sh` picks the fastest of `dl.gpuworks.ai`, Alibaba Cloud OSS, and Huawei Cloud OBS and checks the archive against `SHA256SUMS` before installing;
upgrades from the console read the ed25519-signed release index. For a manual download, archives live under `https://dl.gpuworks.ai/releases/<version>/`,
and `SHA256SUMS` in the same directory lists the checksum of each platform's archive. The download sources keep every release's archives permanently and the most recent 30 nightly builds.

<!-- translation-source-sha256: b15b632d1fffd668837bd63ef40a5fd5ac1ab4fb1443bb7fa67ef515cdbb4a1a # Release Notes -->

<!-- translation-source-sha256: 5e3ffceec6b135066bbc5b1700f0a18719f5d381d44ef2df2054995fde5e072c ## Versions -->

<!-- translation-source-sha256: aa7e3b044e7b8e647dbd381f34c26a845cfda4df594ed9941c686a6a5cd85436 ## Version Numbers -->

<!-- translation-source-sha256: eb06c57bf2a46137de22dad65edbdb35256e954664e8a5bedd6944afa74b35b1 ## Downloading and Verifying -->
