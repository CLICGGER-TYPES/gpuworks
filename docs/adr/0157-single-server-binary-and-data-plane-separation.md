# ADR 0157: 单一 `server` 静态二进制承载控制面、推理网关与控制台，并以转发面与通道边界保持可拆分性

日期：2026-12-21 · 状态：已接受

## 背景

`cmd/gpuworks` 将三类职责编译进同一个静态单二进制（`CGO_ENABLED=0`）：

1. **控制面**：节点纳管与会话中心（`hub`）、控制器对账（`controller`）、调度规划（`planning`）、部署用例（`deployment`）及管理 API（`/api/v1/*`）。
2. **推理网关（数据面）**：OpenAI 兼容推理入口（`/v1/*`）与声明路由入口（`/serve/<服务名>/*`，[ADR 0139](0139-template-declared-routes-and-deployment-address.md)），负责鉴权、路由选副本、优先级与繁忙婉拒（[ADR 0083](0083-busy-rejection-for-upstream-gateways.md)）、休眠唤醒挂起（[ADR 0059](0059-service-levels-and-the-residency-arbiter.md)）、PD 两阶段编排（[ADR 0028](0028-pd-disaggregated-deployment.md)）及逐请求观测（[ADR 0042](0042-gateway-request-records.md)、[ADR 0046](0046-gateway-request-traces.md)）。
3. **Web 控制台**：经 `go:embed` 内嵌的静态前端资源（`internal/server/webui/dist`）。

单二进制形态大幅简化了安装、证书配置、升级回滚（[ADR 0108](0108-upgrade-snapshots-hold-the-replica.md)）和中小规模集群的资源占用，但也带来一个架构风险：如果网关代码直接读取数据库句柄、共享控制面连接通道，或组合根把业务实现揉成一团，那么当推理流量规模或安全隔离要求必须把数据面拆成独立进程时，拆分成本将不可控。

## 决策

1. **当前阶段保持单一 `server` 静态二进制**，同进程交付控制面、推理网关与内嵌 Web UI；在控制面集群中各成员共享同一二进制，由入口将推理与读请求分发到就绪成员，由调度 leader 承载控制面写入与后台工作者（[ADR 0109](0109-member-serving-state.md)）。
2. **网关与控制面之间坚持显式代码接缝与通道隔离**，使推理网关在逻辑上已经是一个可独立装配的数据面组件，将来需要拆出独立进程时无需重写网关核心逻辑。

## 必须守住的不变量

- **`proxy/plane` 接口接缝**：`internal/server/proxy` 只能通过 `internal/server/proxy/plane` 的 `Source` 接口（`Snapshots`、`Lookups`、`Reports`、`ControlPlane`）获取路由行、鉴权与少量控制面能力，严禁直接持有 `*store.Store`、订阅事件总线、导入 `hub` 或引用适配包 `proxy/storeplane`（由 `proxy_store_handle_refs = 0`、`proxy_bus_hub_imports = 0`、`proxy_adapter_refs = 0` 守护）。
- **纯数据路由快照与去实体化**：路由表只基于带单调 `Generation` 的纯数据 `plane.Snapshot` 与变更通知构建；网关对 `store` 实体类型的残留引用由 `proxy_store_type_files` 棘轮只降不升，直至定义独立行类型并归零，使快照可跨进程/网络原样序列化传输。
- **双通道数据面隔离（[ADR 0024](0024-data-lane-no-ctrl-fallback.md)、[ADR 0064](0064-telemetry-stream-on-the-data-lane.md)、[ADR 0096](0096-inference-streams-survive-a-session-move.md)）**：推理 `tunnel`、遥测流与日志流一律走 `?lane=data`，永不回退到 `?lane=ctrl`；通道换新时旧数据通道退役而非强行中断在途推理流，避免数据面流量阻塞控制面心跳与指令。
- **凭据、错误契约与观测写入隔离**：推理令牌（`gw-...`）与管理面凭据（会话/JWT/`gwp_...`）严格不混用；逐请求记录写入独立的 `ux.db`（[ADR 0042](0042-gateway-request-records.md)），不占用控制面主库写事务。
- **薄组合根**：`internal/server/app` 只做装配与生命周期接线（由 `app_new_lines`、`app_run_lines`、`app_run_goroutines` 及硬性 `app_prod_lines` 上限守护），业务实现留在各自包内，确保未来可仅装配 `proxy` 与远端 `plane.Source` 构成独立网关二进制。

## 退出条件

满足以下任一条件时，应将推理网关（`/v1/*`、`/serve/*`）拆分为独立的数据面进程/二进制，并通过网络同步 `plane.Snapshot` 与回写状态：

1. **同进程资源争抢突破规模预算**：在 1000 节点 / 3000 实例规模下，推理代理流量（流式 SSE、大响应体、高并发连接）的 CPU、内存或 GC 抖动持续影响控制面节点心跳、对账延迟或 `/api/v1/readyz` 稳定性，且无法在同进程内通过背压与限流解决。
2. **数据面独立弹性伸缩成为刚需**：推理网关需要按吞吐或地域独立水平扩缩容（例如 > 10 Gbps 代理带宽、万级并发长连接或跨可用区边缘入口），而不应随之增加控制面集群或 Raft 成员数量。
3. **安全域隔离要求**：部署环境要求将对外暴露的推理入口置于 DMZ 或无权访问控制面主库、主密钥与管理会话的独立信任域。
4. **独立发布与零中断升级节奏**：控制面表结构升级或重启窗口（[ADR 0134](0134-schema-is-the-set-of-migration-markers.md)）需要与数据面推理转发完全解耦，做到控制面维护期间在途与新发推理请求不受影响。

## 不采用的方案

- **现在就拆分为多服务微服务架构**：在当前团队规模与目标用户场景下，会立刻引入额外的服务发现、配置分发、跨进程鉴权同步与升级编排复杂度，破坏单二进制开箱即用的核心优势。
- **直接依赖外部通用反向代理（如 Envoy/Nginx）完全替代内置网关**：GPUWorks 网关承载了按租户/模型路由、优先级排队、繁忙婉拒（[ADR 0083](0083-busy-rejection-for-upstream-gateways.md)）、休眠按需唤醒（[ADR 0059](0059-service-levels-and-the-residency-arbiter.md)）、PD 两阶段编排（[ADR 0028](0028-pd-disaggregated-deployment.md)）及流式 usage 采集（[ADR 0042](0042-gateway-request-records.md)）等强领域语义，不适合完全下沉给无状态通用代理。

## 后果

- 运维侧继续只需部署与升级单一 `server` 二进制，同时享受进程内调用的低延迟与零网络序列化开销。
- `proxy_store_handle_refs`、`proxy_bus_hub_imports`、`proxy_adapter_refs`、`proxy_store_type_files` 与 `app_prod_lines` 等架构门禁持续保证控制面与数据面边界不会随日常迭代腐化。
- 当业务触发退出条件时，可沿 `proxy/plane` 接缝平滑演进为独立数据面二进制，保留全部网关行为与测试套件。
