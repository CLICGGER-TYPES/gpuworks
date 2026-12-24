# GPUWorks 文档

这里收录 GPUWorks 控制面、计算节点、模型部署、推理网关、可观测性与运维管理的完整文档，内容随代码同步更新（中英文对应）。

## 从哪里开始

| 你是…… | 先读 |
|---|---|
| 第一次接触 GPUWorks | [从零启动并部署第一个模型](tutorials/getting-started.md)，再看[控制台页面导览](reference/web-ui-tour.md) |
| 在 Mac 上本地试用 | [在 Mac 上运行第一个本地模型](tutorials/mac-local-model.md) |
| 在 Windows WSL2 上本机试用 | [在 Windows WSL2 上用 Docker 运行 GPUWorks](how-to/wsl2-with-docker.md) |
| 要在生产上线 | [安装和升级控制面](how-to/install-server.md) → [生产环境部署](how-to/deploy-production.md) → [升级与版本兼容](how-to/upgrade-and-compatibility.md) |
| 要升级到新版本 | [发布说明](releases/README.md) → [升级与版本兼容](how-to/upgrade-and-compatibility.md) |
| 遇到问题 | [排障指南](how-to/troubleshooting.md) |
| 在选方案 | [怎么选：dGPU、sleep/wake、多机、副本、PD](explanation/choosing-features.md)、[典型部署拓扑](explanation/topologies.md) |
| 对接 API | [OpenAI 兼容网关](reference/openai-gateway.md)、[REST API 全量路由](reference/api.md) |
| 参与开发 | [开发者文档总览](dev/README.md) |

## 用户入口

### 教程（tutorials）

- [从零启动并部署第一个模型](tutorials/getting-started.md) — 约 10 分钟 · 单卡 Linux（入门必读）
- [在 Mac 上运行第一个本地模型](tutorials/mac-local-model.md) — 约 10 分钟 · Apple Silicon Mac
- [一张 GPU 跑两个模型：dGPU 与 sleep/wake](tutorials/one-gpu-two-models.md) — 约 15 分钟 · 单卡 NVIDIA
- [把一个模型服务从一副本扩到两副本](tutorials/scale-model-replicas.md) — 约 15 分钟 · 双节点 GPU
- [部署 PD 服务并观测请求链路](tutorials/first-pd-deployment.md) — 约 20 分钟 · 双节点 GPU
- [运行一次性能评测并读懂报告](tutorials/benchmark-concurrency.md) — 约 15 分钟 · 任一已就绪部署
- [定位一次回答慢的请求](tutorials/trace-slow-request.md) — 约 10 分钟 · 任一已就绪部署

### 操作指南（how-to）

**安装与接入**

- [安装和升级控制面](how-to/install-server.md)
- [接入节点、升级与卸载 agent](how-to/connect-nodes.md)
- [在 Windows WSL2 上用 Docker 运行 GPUWorks](how-to/wsl2-with-docker.md)
- [配置节点网络](how-to/configure-networks.md)
- [给控制台一个公网地址](how-to/expose-public-address.md)
- [生产环境部署](how-to/deploy-production.md)
- [升级与版本兼容](how-to/upgrade-and-compatibility.md)
- [租用云 GPU](how-to/rent-cloud-gpus.md)
- [接入 ZStack Cloud](how-to/onboard-zstack-cloud.md)
- [接入 Kubernetes 集群](how-to/connect-kubernetes.md)
- [接入公有云托管 Kubernetes（阿里云 ACK、DigitalOcean、Nebius）](how-to/connect-managed-kubernetes.md)
- [在阿里云 ACS 上部署 GPUWorks 并接入平头哥 PPU](how-to/aliyun-acs-ppu.md)
- [接入 Slurm 集群（含阿里云 E-HPC）](how-to/connect-slurm-nodes.md)

**模型与镜像**

- [使用存储：本地目录、NFS 与 NFS 加本地缓存](how-to/storages.md)
- [下载、缓存和节点间同步模型](how-to/download-and-sync-models.md)
- [在节点之间同步模型和镜像](how-to/peer-sync-models.md)
- [配置镜像与模型拉取：来源规则、代理、同步组与凭据](how-to/configure-pull-settings.md)
- [从 HTTP 文件服务器导入模型与镜像](how-to/import-from-http.md)
- [离线环境部署](how-to/deploy-offline.md)

**部署与推理**

- [部署模型、选卡与解释调度结果](how-to/deploy-models.md)
- [启用和排查 dGPU](how-to/dgpu.md)
- [让实例 sleep / wake](how-to/sleep-wake.md)
- [使用调度分析：定时计划、出让策略、唤醒等位](how-to/scheduling-center.md)
- [多机推理](how-to/multi-node-inference.md)
- [PD 分离部署](how-to/pd-disaggregation.md)
- [节点失联重调度](how-to/node-failover.md)
- [运行批处理任务：Batch API 与控制台](how-to/batch-api.md)
- [在昆仑 P800 上部署模型](how-to/kunlun-p800.md)
- [用 MinerU 连接远程视觉模型](how-to/use-mineru.md)

**运维与评测**

- [排障指南](how-to/troubleshooting.md)
- [查看指标与检索日志](how-to/monitor-and-logs.md)
- [查看用量分析](how-to/analyze-operations.md)
- [导出请求 trace 到 OpenTelemetry](how-to/export-request-traces.md)
- [运行评测并解读报告](how-to/benchmark.md)
- [使用 AI 助手](how-to/use-ai-helper.md)
- [通过 MCP 接入](how-to/use-mcp.md)
- [把部署另存为推理模板](how-to/save-deployment-as-template.md)
- [为推理模板声明引擎指标](how-to/declare-engine-metrics.md)

## 查表入口

### 参考（reference）

- [控制台页面导览](reference/web-ui-tour.md)
- [用户术语表](reference/glossary.md)
- [OpenAI 兼容网关](reference/openai-gateway.md)
- [REST API 全量路由](reference/api.md)
- [REST API 约定](reference/api-conventions.md)
- [CLI 与安装脚本](reference/cli.md)
- [配置与环境变量](reference/configuration.md)
- [控制面安装布局](reference/install-layout.md)（含节点上的 agent 配置文件）
- [安全默认值清单](reference/security.md)
- [审计事件的存储与哈希链](reference/audit-events.md)
- [GPU、探测、部署与 dGPU 支持矩阵](reference/support-matrix.md)
- [昇腾 CANN 组合矩阵](reference/ascend-support-matrix.md)
- [镜像目录与推理镜像家族](reference/image-families.md)
- [部署启动参数来源](reference/deployment-launch-sources.md)
- [推理目录 model.yaml 语法参考](reference/inference-catalog-spec.md)
- [可执行推理目录包](reference/inference-catalog-package.md)
- [请求时间线与阶段拆分](reference/request-timeline.md)
- [推理指标词表](reference/inference-metrics.md)
- [网络监控指标](reference/network-metrics.md)
- [插件协议与线上格式（gwx/1）](reference/plugin-protocol.md)
- [用户体验改进计划（用量报告）](reference/usage-report.md)

## 为什么这样设计

- [架构总览：server、agent 与 yamux](explanation/architecture.md)
- [怎么选：dGPU、sleep/wake、多机、副本、PD](explanation/choosing-features.md)
- [典型部署拓扑](explanation/topologies.md)
- [调度与显存估算](explanation/scheduling-and-estimation.md)
- [dGPU 的语义与边界](explanation/dgpu.md)
- [出让策略：几个部署怎样共用一批 GPU](explanation/service-levels.md)
- [请求优先级](explanation/request-priority.md)
- [部署启动配置的语义](explanation/launch-config.md)
- [runveil 与 udocker：无 docker 节点的容器运行时](explanation/runveil-and-udocker.md)
- [安全模型与信任边界](explanation/security-model.md)
- [控制面集群的行为与边界](explanation/control-plane-cluster.md)
- [SGLang 日志注入的行为与边界](explanation/sglang-logging.md)
- [架构决策记录（ADR）](adr/README.md)

## 发布说明

- [各版本发布说明](releases/README.md)：新增功能、行为变化、缺陷修复与升级须知，最新版本在前

## 开发者入口

- [开发者文档总览](dev/README.md)
- [代码地图：逐包职责](dev/code-map.md)
- [扩展点：模块契约与可安装扩展](dev/extensions.md)
- [接入一个新的加速卡厂商](dev/add-accelerator-vendor.md)
- [本地搭建](dev/setup.md)
- [测试指南与云端分层](dev/testing.md)
- [AMD 接入结构与硬件验收](dev/amd-hardware-validation.md)
- [评测信息与报告规范](dev/benchmark-reporting-standard.md)
- [逐请求引擎排队耗时的观测边界](dev/engine-queue-observation.md)
- [批量操作的实现规则](dev/batch-operations.md)
- [浏览器 E2E 测试规范](../test/e2e/browser-e2e-testing-standard.md)
- [发布与内嵌资产](dev/release.md)
- [贡献与文档落位](dev/contributing.md)
- [PR / MR 操作指南](dev/pull-requests.md)
- [工程台账](dev/ledgers/engineering-log.md)、[A100 缺陷台账](dev/ledgers/a100-verification-bug-registry.md)、[PPU 缺口台账](dev/ledgers/ppu-support-gaps.md)

## 文档落位规则

- 描述当前行为放 `docs/`（中文）与 `docs-en/`（对应相对路径的英文译文）；不可逆的架构取舍放 `docs/adr/`。
- 计划、验收和审计放独立的私有 `artifacts/` 仓库：进行中放 `work/<YYYY-MM-DD>-<主题>/`，收口后整个主题目录搬进 `archive/<YYYY-MM-DD>-<主题>/`，独立完成的调研放 `research/<YYYY-MM-DD>-<主题>/`；已解决的 TODO 按月归档放 `archive/todo-resolved/<YYYY-MM>.md`。正文只链接证据，不内联过程记录。计划文档的状态只写在文件自身的 YAML frontmatter 里，`artifacts/README.md` 与 `artifacts/.ignore` 由 `go run ./scripts/artifactsindex -write` 生成，不手改。
- 不在现行文档写 M 编号或仓库外相对路径。历史台账中的外部研究仓路径仅作为来源说明保留。
- `CLAUDE.md` 是开发规约的唯一权威；`CONTEXT.md` 是术语全集。本目录中的指南只展开做法并链接它们。
