# GPUWorks Documentation

Complete documentation for the GPUWorks control plane, compute nodes, model deployments, inference gateway, observability, and operations, kept in sync with the codebase in Chinese and English.

## Where to Start

| If You Are… | Read First |
|---|---|
| New to GPUWorks | [Install GPUWorks and Deploy Your First Model](tutorials/getting-started.md), then [Console Page Tour](reference/web-ui-tour.md) |
| Trying it locally on a Mac | [Run Your First Local Model on a Mac](tutorials/mac-local-model.md) |
| Trying it locally on Windows WSL2 | [Run GPUWorks on Windows WSL2 with Docker](how-to/wsl2-with-docker.md) |
| Going to production | [Install and Upgrade the Control Plane](how-to/install-server.md) → [Production Deployment](how-to/deploy-production.md) → [Upgrades and Version Compatibility](how-to/upgrade-and-compatibility.md) |
| Upgrading to a new version | [Release Notes](releases/README.md) → [Upgrades and Version Compatibility](how-to/upgrade-and-compatibility.md) |
| Having a problem | [Troubleshooting](how-to/troubleshooting.md) |
| Choosing an approach | [Choosing Between dGPU, Sleep/Wake, Multi-Node Inference, Replicas, and PD](explanation/choosing-features.md), [Typical Deployment Topologies](explanation/topologies.md) |
| Integrating with the API | [OpenAI-Compatible Gateway](reference/openai-gateway.md), [Complete REST API Routes](reference/api.md) |
| Contributing to development | [Developer Documentation Overview](dev/README.md) |

## User Documentation

### Tutorials

- [Install GPUWorks and Deploy Your First Model](tutorials/getting-started.md) — ~10 min · Single-GPU Linux (start here)
- [Run Your First Local Model on a Mac](tutorials/mac-local-model.md) — ~10 min · Apple Silicon Mac
- [Run Two Models on One GPU: dGPU and Sleep/Wake](tutorials/one-gpu-two-models.md) — ~15 min · Single NVIDIA GPU
- [Scale a Model Service from One Replica to Two](tutorials/scale-model-replicas.md) — ~15 min · Two GPU nodes
- [Deploy a PD Service and Observe the Request Path](tutorials/first-pd-deployment.md) — ~20 min · Two GPU nodes
- [Run a Performance Benchmark and Understand the Report](tutorials/benchmark-concurrency.md) — ~15 min · Any running deployment
- [Locate a Request with a Slow Response](tutorials/trace-slow-request.md) — ~10 min · Any running deployment

### How-To Guides

**Installation and Onboarding**

- [Install and Upgrade the Control Plane](how-to/install-server.md)
- [Connect Nodes and Upgrade or Uninstall the Agent](how-to/connect-nodes.md)
- [Run GPUWorks on Windows WSL2 with Docker](how-to/wsl2-with-docker.md)
- [Configure Node Networks](how-to/configure-networks.md)
- [Give the Console a Public Address](how-to/expose-public-address.md)
- [Production Deployment](how-to/deploy-production.md)
- [Upgrades and Version Compatibility](how-to/upgrade-and-compatibility.md)
- [Rent Cloud GPUs](how-to/rent-cloud-gpus.md)
- [Onboard ZStack Cloud](how-to/onboard-zstack-cloud.md)
- [Connect a Kubernetes Cluster](how-to/connect-kubernetes.md)
- [Connect Managed Kubernetes from a Public Cloud (Alibaba Cloud ACK, DigitalOcean, Nebius)](how-to/connect-managed-kubernetes.md)
- [Deploy GPUWorks on Alibaba Cloud ACS with T-Head PPU](how-to/aliyun-acs-ppu.md)
- [Connect a Slurm Cluster (Including Alibaba Cloud E-HPC)](how-to/connect-slurm-nodes.md)

**Models and Images**

- [Use Storage: Local Directories, NFS, and NFS with Local Cache](how-to/storages.md)
- [Download, Cache, and Sync Models Between Nodes](how-to/download-and-sync-models.md)
- [Sync Models and Images Between Nodes](how-to/peer-sync-models.md)
- [Configure Image and Model Pulls: Source Rules, Proxies, Sync Groups, and Credentials](how-to/configure-pull-settings.md)
- [Import Models and Images from an HTTP File Server](how-to/import-from-http.md)
- [Deploy in an Offline Environment](how-to/deploy-offline.md)

**Deployment and Inference**

- [Deploy Models, Select GPUs, and Interpret Scheduling Results](how-to/deploy-models.md)
- [Enable and Troubleshoot dGPU](how-to/dgpu.md)
- [Put Instances to Sleep and Wake Them](how-to/sleep-wake.md)
- [Use Scheduling Analysis: Schedules, Yield Policies, and Waiting Wakes](how-to/scheduling-center.md)
- [Multi-Node Inference](how-to/multi-node-inference.md)
- [PD Disaggregation Deployment](how-to/pd-disaggregation.md)
- [Reschedule Replicas on Node Loss](how-to/node-failover.md)
- [Run Batches: the Batch API and the Console](how-to/batch-api.md)
- [Deploy Models on Kunlun P800](how-to/kunlun-p800.md)
- [Connect MinerU to a Remote Vision Model](how-to/use-mineru.md)

**Operations and Benchmarking**

- [Troubleshooting](how-to/troubleshooting.md)
- [View Metrics and Search Logs](how-to/monitor-and-logs.md)
- [View Usage Analytics](how-to/analyze-operations.md)
- [Export Request Traces to OpenTelemetry](how-to/export-request-traces.md)
- [Run Benchmarks and Interpret Reports](how-to/benchmark.md)
- [Use the AI Assistant](how-to/use-ai-helper.md)
- [Connect Through MCP](how-to/use-mcp.md)
- [Save a Deployment as an Inference Template](how-to/save-deployment-as-template.md)
- [Declare Engine Metrics for Inference Templates](how-to/declare-engine-metrics.md)

## Lookup Documentation

### Reference

- [Console Page Tour](reference/web-ui-tour.md)
- [User Glossary](reference/glossary.md)
- [OpenAI-Compatible Gateway](reference/openai-gateway.md)
- [Complete REST API Routes](reference/api.md)
- [REST API Conventions](reference/api-conventions.md)
- [CLI and Installation Scripts](reference/cli.md)
- [Configuration and Environment Variables](reference/configuration.md)
- [Control Plane Installation Layout](reference/install-layout.md) (including agent configuration files on nodes)
- [Security Defaults Checklist](reference/security.md)
- [Audit Event Storage and Hash Chain](reference/audit-events.md)
- [GPU, Detection, Deployment, and dGPU Support Matrix](reference/support-matrix.md)
- [Ascend CANN Combination Matrix](reference/ascend-support-matrix.md)
- [Image Catalog and Inference Image Families](reference/image-families.md)
- [Sources of Deployment Launch Parameters](reference/deployment-launch-sources.md)
- [Inference Catalog model.yaml Syntax Reference](reference/inference-catalog-spec.md)
- [Executable Inference Catalog Package](reference/inference-catalog-package.md)
- [Request Timeline and Stage Breakdown](reference/request-timeline.md)
- [Inference Metrics Glossary](reference/inference-metrics.md)
- [Network Monitoring Metrics](reference/network-metrics.md)
- [Plugin Protocol and Wire Formats (gwx/1)](reference/plugin-protocol.md)
- [User Experience Improvement Program (Usage Report)](reference/usage-report.md)

## Why It Is Designed This Way

- [Architecture Overview: Server, Agent, and yamux](explanation/architecture.md)
- [Choosing Between dGPU, Sleep/Wake, Multi-Node Inference, Replicas, and PD](explanation/choosing-features.md)
- [Typical Deployment Topologies](explanation/topologies.md)
- [Scheduling and GPU Memory Estimation](explanation/scheduling-and-estimation.md)
- [dGPU Semantics and Boundaries](explanation/dgpu.md)
- [Yield Policy: How Deployments Share a Set of GPUs](explanation/service-levels.md)
- [Request Priority](explanation/request-priority.md)
- [Deployment Launch Configuration Semantics](explanation/launch-config.md)
- [runveil and udocker: Container Runtimes for Nodes Without Docker](explanation/runveil-and-udocker.md)
- [Security Model and Trust Boundaries](explanation/security-model.md)
- [Control-Plane Cluster Behaviour and Limits](explanation/control-plane-cluster.md)
- [SGLang Log Injection: Behavior and Boundaries](explanation/sglang-logging.md)
- [Architecture Decision Records (ADRs)](adr/README.md)

## Release Notes

- [Release notes for each version](releases/README.md): new features, behavior changes, bug fixes, and upgrade notes, newest first

## Developer Documentation

- [Developer Documentation Overview](dev/README.md)
- [Code Map: Package Responsibilities](dev/code-map.md)
- [Extension Points: The Module Contract and Installable Extensions](dev/extensions.md)
- [Adding a New Accelerator Vendor](dev/add-accelerator-vendor.md)
- [Local Setup](dev/setup.md)
- [Testing Guide and Cloud Test Tiers](dev/testing.md)
- [AMD Integration and Hardware Validation](dev/amd-hardware-validation.md)
- [Benchmark Information and Reporting Standards](dev/benchmark-reporting-standard.md)
- [Observability Limits of Per-Request Engine Queue Time](dev/engine-queue-observation.md)
- [Rules for Batch Operations](dev/batch-operations.md)
- [Browser E2E Testing Standards](../test/e2e/browser-e2e-testing-standard.md)
- [Releases and Embedded Assets](dev/release.md)
- [Contributing and Document Placement](dev/contributing.md)
- [PR / MR Workflow](dev/pull-requests.md)
- [Engineering Log](dev/ledgers/engineering-log.md), [A100 Bug Registry](dev/ledgers/a100-verification-bug-registry.md), [PPU Support Gap Register](dev/ledgers/ppu-support-gaps.md)

## Document Placement Rules

- Put descriptions of current behavior in `docs/` (Chinese) and `docs-en/` (matching relative English paths); put irreversible architectural trade-offs in `docs/adr/`.
- Put plans, acceptance records, and audits in the separate private `artifacts/` repository: ongoing work goes in `work/<YYYY-MM-DD>-<topic>/`. Once complete, move the entire topic directory into `archive/<YYYY-MM-DD>-<topic>/`. Put independently completed research in `research/<YYYY-MM-DD>-<topic>/`; archive resolved TODOs by month in `archive/todo-resolved/<YYYY-MM>.md`. Link to evidence in the main text instead of embedding process records. Record a plan document's status only in its own YAML frontmatter. `artifacts/README.md` and `artifacts/.ignore` are generated by `go run ./scripts/artifactsindex -write`; do not edit them manually.
- Do not use M numbers or relative paths outside the repository in current documentation. External research repository paths in historical logs are retained only as source references.
- `CLAUDE.md` is the sole authority for development conventions; `CONTEXT.md` is the complete glossary. Guides in this directory only expand on procedures and link to those files.

<!-- translation-source-sha256: e5382ec3bb60caf60aa1a07fc1e0a1596de23c1d5a5974486fd7388ed45ab516 # GPUWorks Documentation -->

<!-- translation-source-sha256: e3e65ed71dd9ac3bb9e8387740c4125fba5132bbac7bc1a1b3683c727c2ee5fd ## Where to Start -->

<!-- translation-source-sha256: 4a56da8048b441a66e760e7c6ea5c1ceb14d9ef5ffe32c1eac1237842f811878 ## User Documentation -->

<!-- translation-source-sha256: 63d7675f3ab06c05cadcdbc3b84a996ad9c408ea9701e3d669b06da46ff15040 ### Tutorials -->

<!-- translation-source-sha256: 5eae0d355f91af4cc91ba99b90e60d7bc4510131a485f6c77f22d5d904e433d6 ### How-To Guides -->

<!-- translation-source-sha256: 8d3c224c2ec4f00a7edbbdad803facd684252fecf0567782d348880c2844fe4c ## Lookup Documentation -->

<!-- translation-source-sha256: 9d35fa6ea98dca198d8ff2b1defa93cdfb00f1ce5b9629d41dcaa3a45c838bdb ### Reference -->

<!-- translation-source-sha256: 3a69a84db877553f8a4a38022a8e1bcebf220058f496509a9f52ae0715e31224 ## Why It Is Designed This Way -->

<!-- translation-source-sha256: 51ca17b50a9e4d6b765cd07edb97987efbb50065558fac90c490198271464fcc ## Release Notes -->

<!-- translation-source-sha256: a096c4546561415f29fc4fdbf6620470b0c551e04e3fc30c62cdfcf6e6011438 ## Developer Documentation -->

<!-- translation-source-sha256: 92d81bf6002b15cfa2d20226fb51a7edecbd6301910d3b8cc33702dd1477dc51 ## Document Placement Rules -->
