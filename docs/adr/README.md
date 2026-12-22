# 架构决策记录（ADR）

编号按创建时间递增，一经分配不再复用。部分被后续 ADR 取代的记录保留原文，在正文顶部标注取代关系；所述机制已从代码中删除、结论已由后续 ADR 承载的记录移到 `artifacts/archive/`，本索引保留编号并链接到原文，状态记为「已移出」。新增 ADR 取当前最大编号 +1，文件名 `NNNN-<kebab-slug>.md`，首行标题 `# ADR NNNN: <决策>`。

## ADR 0001

镜像校验采用「tag 拉取 + 事后比对」而非 digest 不可变引用

[决策原文](0001-image-digest-tag-pull-verify-after.md) · 2026-08-22

**状态** 校验部分已全部废止（image ID 三态 2026-08-23 移除，离线包 blob 比对 2026-10-08 随离线导入删除）；ref 强制带 tag 仍有效

## ADR 0002

RunSpec 覆盖采用「字段级编辑体验 + 实例整体快照存储」

[决策原文](../../artifacts/archive/2026-09-25-retired-adrs/0002-runspec-field-edit-snapshot-store.md) · 2026-08-22

**状态** 已移出（RunSpec 已删除，原则见 0020、0022）

## ADR 0003

压测引擎内置于二进制，不依赖外部工具与容器

[决策原文](0003-benchmark-engine-embedded-no-containers.md) · 2026-08-23

**状态** 有效

## ADR 0004

空 revision 表示跟随平台默认分支，不回填 main

[决策原文](0004-empty-revision-default-branch.md) · 2026-08-23

**状态** 有效

## ADR 0005

蓝图为一等实体，两级结构（蓝图×档位），manifest 同构分发

[决策原文](../../artifacts/archive/2026-09-25-retired-adrs/0005-blueprint-entity-and-catalog.md) · 2026-08-24

**状态** 已移出（被 0007、0009 取代）

## ADR 0006

保存加密 SSH 凭证以支持带外恢复

[决策原文](0006-out-of-band-recovery-ssh-credentials.md) · 2026-08-24

**状态** 有效；认证材料部分由 0035 修订

## ADR 0007

推理模板 schema v2：更名、镜像下沉芯片层、参数字典化反解、证据分级

[决策原文](../../artifacts/archive/2026-09-25-retired-adrs/0007-inference-template-schema-v2.md) · 2026-08-28

**状态** 已移出（被 0009、0020 取代）

## ADR 0008

芯片类与目录约定式量化门控，匹配从点名改为分班

[决策原文](../../artifacts/archive/2026-09-25-retired-adrs/0008-chip-class-catalog-gating.md) · 2026-08-30

**状态** 已移出（被 0009 取代）

## ADR 0009

扁平档位目录取代五层证据模型

[决策原文](0009-flat-spec-catalog.md) · 2026-09-01

**状态** 有效；args 列的内部拆分见 0020

## ADR 0010

推理目录采用模型同目录的可执行多文件包

[决策原文](0010-executable-inference-catalog-package.md) · 2026-09-01

**状态** 镜像不可变条款被 0017 取代；ImageDefaults 层被 0031 删除

## ADR 0011

同一原始模型的档位按来源隔离身份

[决策原文](0011-inference-spec-source-identity.md) · 2026-09-01

**状态** 有效

## ADR 0012

PublicURL 解析优先级

[决策原文](0012-public-url-resolution-order.md) · 2026-08-23

**状态** 被 0025 取代

## ADR 0013

容器命令拼装按镜像来源分「命令模式」三档

[决策原文](0013-image-command-mode.md) · 2026-08-24

**状态** 三种模式仍有效，manual 为 0020 的唯一例外通道；按镜像来源给默认值已被 0022、0031 取代

## ADR 0014

切分能力 ready 等于容器级探针通过

[决策原文](0014-partition-capability-framework.md) · 2026-08-25

**状态** 有效

## ADR 0015

试验场请求四层组合（协议定义×目录声明×引擎发现×用户覆盖）与专家模式

[决策原文](0015-playground-request-composition.md) · 2026-09-05

**状态** 已接受

## ADR 0016

模型分类为 operation 与输入模态的投影

[决策原文](../../artifacts/archive/2026-09-25-retired-adrs/0016-model-kinds-operation-input-projection.md) · 2026-09-06

**状态** 已移出（kinds 机制已删除）

## ADR 0017

内置目录镜像引用改为纯 tag，不再要求 digest 不可变引用

[决策原文](0017-embedded-catalog-image-tag-only.md) · 2026-09-07

**状态** 已接受

## ADR 0018

部署来源显式化，服务端只校验不替换用户选择

[决策原文](0018-explicit-deployment-acquisition.md) · 2026-09-07

**状态** 已接受；部署显式获取方式由 0048 取代

## ADR 0019

镜像目录只维护运行时事实，兼容性采用排序告警

[决策原文](0019-image-catalog-runtime-compatibility.md) · 2026-09-14

**状态** 已接受

## ADR 0020

启动配置单一事实源：一套字典化参数，命令模式是唯一特殊通道

[决策原文](0020-launch-config-single-source.md) · 2026-09-15

**状态** 已接受；2026-11-02 修订：字典解不出的模板参数透传并告警，不再拒绝导入

## ADR 0021

平台参数与引擎参数分离，展示的命令必须复制即用

[决策原文](0021-platform-params-copyable-command.md) · 2026-09-16

**状态** 已接受

## ADR 0022

部署启动配置归模板与显式选择，镜像不再提供可编辑默认层

[决策原文](0022-template-owned-deployment-launch.md) · 2026-09-19

**状态** 已接受；存量兼容与 `launch_contract` 标记被 0031 取代

## ADR 0023

多副本推理网关默认负载均衡，连接级失败重试

[决策原文](0023-inference-routing.md) · 2026-09-23

**状态** 已接受

## ADR 0024

数据面 lane 断开时不回退控制面，等待重连或返回可重试 503

[决策原文](0024-data-lane-no-ctrl-fallback.md) · 2026-09-24

**状态** 已接受；取代 `artifacts/archive/2026-09-08-tunnel-bandwidth/plan.md` §3.2

## ADR 0025

server 不管理自己的对外地址，地址由拿到它的一方给出

[决策原文](0025-server-holds-no-external-address.md) · 2026-09-27

**状态** 已接受；取代 0012；决策 1、2 与「后果」第 2 条由 0153 修订

## ADR 0026

网络决策集中在纯叶子包与一个服务，网络目录经接口注入

[决策原文](0026-network-module-boundary.md) · 2026-09-27

**状态** 已接受

## ADR 0027

RDMA 网络由推断加节点固定代替选择器，测试工具优先宿主机、其次内置

[决策原文](0027-rdma-network-inference.md) · 2026-09-28

**状态** 已接受；修订 0030 决策 1

## ADR 0028

PD 分离部署是一个部署加实例角色，两阶段由现有网关编排

[决策原文](0028-pd-disaggregated-deployment.md) · 2026-09-29

**状态** 已接受

## ADR 0029

每个部署都按 unit 对账：角色 → unit → rank，一套重试、整组失败与排空

[决策原文](0029-deployments-reconcile-as-units.md) · 2026-09-29

**状态** 已接受

## ADR 0030

节点网络是可附加的对象，每节点每角色的解析结果按需计算

[决策原文](0030-network-objects.md) · 2026-09-25

**状态** 已接受；原编号 0024，与 0024 数据面 lane 撞号，2026-09-30 改为 0030

## ADR 0031

镜像目录不承载启动配置，所有部署按同一套启动语义解释

[决策原文](0031-image-catalog-carries-no-launch-config.md) · 2026-10-01

**状态** 已接受；取代 0022 存量兼容部分

## ADR 0032

持久化事实默认用带类型的列，JSON 列只做整体读写的不透明快照

[决策原文](0032-typed-columns-json-as-opaque-snapshot.md) · 2026-10-01

**状态** 已接受

## ADR 0033

生命周期操作落到副本：排空状态、默认滚动重启、多个多机副本、睡眠意图在实例上

[决策原文](0033-replica-level-lifecycle.md) · 2026-09-30

**状态** 已接受

## ADR 0034

模型文件属于存储，共享存储上的模型文件只记一行

[决策原文](0034-model-files-belong-to-storages.md) · 2026-10-02

**状态** 已接受；修改 0018 的获取候选

## ADR 0035

server 持有一对平台 SSH 密钥，带外恢复优先用它，不再保存节点密码

[决策原文](0035-platform-ssh-key.md) · 2026-10-03

**状态** 已接受；修改 0006 的认证材料

## ADR 0036

callable 的命令行归模板，平台事实以模板变量给出

[决策原文](0036-callable-command-owned-by-template.md) · 2026-10-08

**状态** 已接受

## ADR 0037

试验场 HTML 预览在不透明源沙箱里运行，网络默认禁止、由管理员开关放开

[决策原文](0037-playground-html-preview-isolation.md) · 2026-10-08

**状态** 已接受

## ADR 0038

推理模板声明镜像来源，系统改写规则只作用于系统镜像

[决策原文](0038-template-image-sources.md) · 2026-10-08

**状态** 已接受；补充 0018 的镜像候选来源；决策 5 由 0048 取代；2026-12-09 修订：存量部署标记来源已过期并可显式刷新

## ADR 0039

推理指标的来源分层，观察配置由 server 唯一解析、运行中原地更新

[决策原文](0039-inference-metric-sources.md) · 2026-10-10

**状态** 已接受

## ADR 0040

服务端升级与官方目录走签名索引的多源发布通道，官方目录最后一次导入生效

[决策原文](0040-signed-multi-source-distribution.md) · 2026-10-11

**状态** 已接受，2026-12-14 跨渠道导入修订提议中

## ADR 0041

平台 API 令牌与 MCP 服务共用一种凭证

[决策原文](0041-platform-api-tokens-and-mcp.md) · 2026-10-11

**状态** 已接受；令牌范围与 MCP 只读由 0133 修订

## ADR 0042

网关为流式请求向 vLLM / SGLang 要 usage 并剥离多出的块，逐请求记录写独立的 ux.db

[决策原文](0042-gateway-request-records.md) · 2026-10-12

**状态** 已接受；修订推理指标计划 D4

## ADR 0043

服务健康由探测请求判断，监控不再用规则与阈值下结论

[决策原文](0043-health-by-probe-not-rules.md) · 2026-10-13

**状态** 已接受

## ADR 0044

Mac 节点的引擎以宿主机进程运行，镜像是 darwin 环境包

[决策原文](0044-mac-engines-as-host-processes.md) · 2026-10-14

**状态** 已接受

## ADR 0045

公网入口的连接器跑在独立的连接器服务里，不随 server 启停

[决策原文](0045-expose-connector-service.md) · 2026-10-14

**状态** 已接受

## ADR 0046

网关为每个请求建立 W3C trace context，trace id 写进请求记录，逐请求记录按 OTLP 导出

[决策原文](0046-gateway-request-traces.md) · 2026-10-15

**状态** 已接受；决策 3 由 0047 修订

## ADR 0047

PD 请求的 prefill 阶段由网关实测并单列，KV 传输只给聚合统计

[决策原文](0047-pd-request-breakdown.md) · 2026-10-15

**状态** 已接受；修订 0046 决策 3

## ADR 0048

镜像从哪里拉由节点的拉取设置决定，部署不再选来源

[决策原文](0048-pull-settings.md) · 2026-10-16

**状态** 已接受；取代 0018 的部署显式获取方式与 0038 决策 5

## ADR 0049

公网入口启用期间，server 信任来自本机的转发头

[决策原文](0049-expose-trusts-same-host-connector.md) · 2026-10-17

**状态** 已接受；补充 0045

## ADR 0050

来源规则同时覆盖模型站点，代理按标签配置，凭据按 host 统一

[决策原文](0050-model-pull-sources-and-proxies.md) · 2026-10-17

**状态** 已接受；取代 0048「后果」中模型下载规则留待后续的一条

## ADR 0051

agent 的启动配置记在 `<state>/gpuworks-agent.conf`，所有启动方式都只是 `run --state`

[决策原文](0051-agent-launch-configuration-file.md) · 2026-10-19

**状态** 已接受；决策 2 由 0153 修订

## ADR 0052

Kubernetes 是一种节点来源加一种运行时，卡按需向 kubelet 借用

[决策原文](0052-kubernetes-nodes.md) · 2026-10-19

**状态** 已接受

## ADR 0053

整个存储可浏览，只有 `files/` 与 `.gpuworks/apps/` 可写；上传先落暂存、成功后才回报，下载边打包边传

[决策原文](0053-storage-files.md) · 2026-10-21

**状态** 已接受

## ADR 0054

用户体验改进计划默认加入，日报发往托管日志服务；发布方通知走签名发布通道

[决策原文](0054-usage-report-and-notices.md) · 2026-10-22

**状态** 已接受；修订 0040 补充的开关取舍

## ADR 0055

长期统计与原始观测分开存储：一对象一行、在入库路径上累加、增量写入；Token 用量放主库，其余放 stats.db

[决策原文](0055-long-term-statistics.md) · 2026-10-22

**状态** 已接受

## ADR 0056

runveil 镜像拉取的连接数由按仓库 host 的预算自适应，慢连接按同伴相对判断

[决策原文](0056-image-pull-connection-budget.md) · 2026-10-27

**状态** 已接受

## ADR 0057

多机与 PD 的单元由平台自动放置，做法是把挑选结果写回单元

[决策原文](0057-units-placed-by-writing-the-pick-back.md) · 2026-10-28

**状态** 已接受；补充 0028、0029 的放置方式；2026-12-02 修订：手动多机副本不能跨厂商，跨架构只提醒，整代启动失败带上其他 rank 的最后输出

## ADR 0058

调度中心只执行运维事先下达的指令，休眠让出到每实例残留，节点失联重调度按运维改放置的方式进行

[决策原文](0058-scheduling-center-acts-through-operator-orders.md) · 2026-10-25

**状态** 已接受；补充 0033；决策 1 的“不抢占、不挂起请求”由 0059 修改

## ADR 0059

按服务等级共用 GPU：网关挂起请求等唤醒，驻留仲裁按一条让卡规则抢占

[决策原文](0059-service-levels-and-the-residency-arbiter.md) · 2026-10-28

**状态** 已接受；修改 0058；2026-10-29 修订：出让策略取代服务等级与闲置休眠，再修订：出让策略是唯一的选择，预设与自动休眠取消；2026-10-29 修订：新部署作为等卡方；启动预热由 0121 修订（2026-12-06）限定；2026-12-09 修订：卡上记的占用超过显存时仲裁按出让规则纠正，排空随任期结束

## ADR 0060

卡的健康只由硬件事实判定；事件类错误要有恢复的证据，人工干预优先

[决策原文](0060-card-health-from-hardware-facts.md) · 2026-11-01

**状态** 已接受；补充 0043

## ADR 0061

推理档位的显示名由人写在目录里，不再由前端拼出

[决策原文](0061-spec-display-names-written-by-hand.md) · 2026-11-02

**状态** 已接受；修改 0009

## ADR 0062

模板组件跟随主模型落到它所在的共享存储

[决策原文](0062-template-components-follow-the-primary-storage.md) · 2026-11-11

**状态** 已接受；补充 0034

## ADR 0063

从云账号接入的托管集群，经用户确认后由 server 用现发的短期 kubeconfig 应用接入 manifest，不保存凭据

[决策原文](0063-apply-to-cloud-clusters.md) · 2026-10-22

**状态** 已接受

## ADR 0064

指标与日志批次走数据通道上的遥测流（server 宣告能力位才启用），日志在 agent 侧有界缓冲、重连后补发

[决策原文](0064-telemetry-stream-on-the-data-lane.md) · 2026-11-13

**状态** 已接受；补充 0024

## ADR 0065

官方推理目录包按模型和档位容错读取：读不懂的跳过并报告，已有的记录保持原样；用户自己的导入保持严格

[决策原文](0065-official-catalog-read-tolerantly.md) · 2026-11-15

**状态** 已接受；补充 0040、0010

## ADR 0066

agent 的状态按所有者与生命周期成组，组合根只做接线

[决策原文](0066-agent-state-by-owner-and-lifetime.md) · 2026-11-15

**状态** 已接受；2026-12-04 修订：决策 7 的放宽理由写在 `arch-constraints.md` 的 `- 放宽` 记录

## ADR 0067

运行期失败与检查结果用码加参数表达（五个检查状态、UPPER_SNAKE 码、外部输出只在边界按文本识别），英文原文只作 fallback

[决策原文](0067-runtime-outcomes-as-codes.md) · 2026-11-14

**状态** 已接受；推广 API 层的 ProductError；2026-12-04 修订：老 agent 读入兼容按 0122 的支持窗口保留

## ADR 0068

带显存上限的分区按剩余显存与平台外进程共用一张卡（外部进程显存已知、留 5%/至少 4 GiB 余量；agent 在实例上卡后继续上报原有外部进程，按 `partition_safety_protocol` 2 级把关；整卡与会休眠的部署照旧拒绝）

[决策原文](0068-partitions-share-cards-with-foreign-processes-by-memory.md) · 2026-11-16

**状态** 已接受；补充 0060

## ADR 0069

KV 卸载后端是编译进来、按 (引擎, id) 划分的描述行：调用方只选 id，`kv_offload_backend` 是选择键（只在有可选行时发布），vLLM 的 `--kv-transfer-config` 只在一个组装点合成，PD 按 connector 判定

[决策原文](0069-kv-offload-backends.md) · 2026-11-16

**状态** 已接受；修订 0021；2026-12-07 修订：LMCache 的厂商白名单只留 NVIDIA

## ADR 0070

扩展分四层；单独构建的 server 只经 `cli.Options` 与 `app.Host` 组合，不拿 Store；开源代码只说可用性、不按版本名分支；扩展迁移记在 `namespace_migrations`，`server.yaml` 保留 `extensions:`

[决策原文](0070-extension-tiers-and-edition-boundary.md) · 2026-11-16

**状态** 已接受；补充 0040、0067；决策 1、10 被 0071 取代

## ADR 0071

可安装扩展：通用核心 + 签名插件包。免费由代码决定、热路径判断都在核心、插件经继承 fd 上的 `gwx/1` 推送带类型的表；信任链、掉线宽限与 extclock、本地管理员兜底；扩展路由挂在 `/api/v1/x/<名>/`

[决策原文](0071-installable-extensions.md) · 2026-11-17

**状态** 已接受；部分取代 0070；路由前缀已实现，插件宿主尚未实现；修订（2026-12-09）：决策 18 的插件存储复制（`storage.ha: shipped`）从未实现，集群上的做法见 0120

## ADR 0072

App 持有固定存储、reader/sink 与 exporter；每轮 Run 停止并排空，幂等 Close 最终释放；Hub 等待包含未认证握手的连接工作

[决策原文](0072-app-and-run-lifetimes.md) · 2026-11-18

**状态** 已接受；补充 0055

## ADR 0073

新推理 key 属当前用户；正用户批处理按用户可见，历史零用户按原 key 隔离，采用显式重新发放而不猜归属

[决策原文](0073-personal-inference-keys-and-batch-ownership.md) · 2026-11-18

**状态** 已接受

## ADR 0074

节点连接展示来自认证 session；旧 online 未重连显示 connecting，投影不写回调度事实，保留启动恢复宽限

[决策原文](0074-node-connection-state-from-sessions.md) · 2026-11-18

**状态** 已接受；2026-12-04 修订（产品负责人决定）：等待重连的节点上运行中的实例不让部署显示离线，含换主与控制面重启

## ADR 0075

Slurm 计算节点上卡归 Slurm，实例启动前用占位作业借卡，借到哪张用哪张、server 事后改绑；集群以条目接入，健康检查在每个节点引导 agent

[决策原文](0075-slurm-allocates-node-cards.md) · 2026-11-15

**状态** 已接受；补充 0052

## ADR 0076

按 rank 拆分的权重：spec 权重来源的 `subfolder` 写 `${GPUWORKS_NODE_RANK}`，创建时解析成每个 rank 一个模型制品（rank 0 即部署模型，其余绑定记入快照），下载、挂载、磁盘准入都按 rank

[决策原文](0076-rank-scoped-weights.md) · 2026-11-19

**状态** 已接受

## ADR 0077

托管的可写目录：推理模板以 `dirs`（`limit_bytes`）声明，与 KV 磁盘层同一机制、两种生命周期；节点在运行时挂载根下按部署（id + 创建秒）持有，跨实例重建保留；部署删除后 server 广播释放，离线节点经 hello 上报、重放回答；准入按 dirs 与 KV 磁盘上限之和加磁盘保留

[决策原文](0077-template-managed-writable-dirs.md) · 2026-11-19

**状态** 已接受

## ADR 0078

多机部署的每个 rank 带一份只读 peers 文件（`${GPUWORKS_PEERS_FILE}` 与同名 env，`proto.PeersFile`，字段沿用启动变量与网络词汇）：放置时由 server 生成、随期望状态保存，agent 写文件并只读挂载在归平台的 `/gpuworks` 下，按能力 `launch.peers_file` 下发

[决策原文](0078-multi-node-peers-file.md) · 2026-11-19

**状态** 已接受

## ADR 0079

引擎指标可在 API 端口之外的第二个端口上：模板写 `api.metrics.port: separate`（不写端口号），平台与 API 端口一起保留并以 `${GPUWORKS_METRICS_PORT}` 给出；端口随期望状态（`metrics_port`）与实例 `ports` 存下，取部署快照，headless rank 为 0；agent 改抓该端口；声明与变量必须成对（`CATALOG_METRICS_PORT_*`）

[决策原文](0079-engine-metrics-on-a-separate-port.md) · 2026-11-20

**状态** 已接受

## ADR 0080

集群引擎留在开源仓库、收进自己的包，经 `cli.Options` 以一个运行时值传给 server（零值是单机 SQLite，`cmd/gpuworks` 不链接 go-dqlite）；生产代码去掉 `dqlite` 构建标签与 15 个存根文件，接口取 `app` 的 `haRuntime` 与三个入口、`store` 的数据库后端、`cluster` 的两个构造；`nosqlite3` 改为统一的构建开关；分五步实施，未采纳整体移到企业仓库

[决策原文](0080-cluster-engine-behind-a-runtime-seam.md) · 2026-11-21

**状态** 已接受，尚未实施

## ADR 0081

插件路由按角色授权：路由在清单里声明 `access: role`（清单 schema 2），没有授予时只对平台管理员开放；角色与动作由两张特权授权表推送（`roles.bindings` 把用户 id 绑到角色，`roles.plugin_actions` 把角色绑到路由动作），角色名按键独占；在功能门之后按快照执行，拒绝回 403 `ACTION_NOT_ALLOWED`（ADR 0101 修订）；核心路由不在内

[决策原文](0081-role-gated-plugin-routes.md) · 2026-11-22

**状态** 已接受，尚未实施

## ADR 0082

厂商与运行时各有一个接缝：厂商的一切写在它自己的定义里（`accelerator` 的 `vendorSpec`），没声明的运行时与功能一律拒绝；`Probe` 的公共流程归 `gpu.probeCards`；厂商授予带类型的 `runtime.DeviceGrant`，各运行时驱动自己渲染；运行时驱动在 `runtime.Drivers()` 一处登记并声明容器看到哪些设备；编译期显式登记，不做运行时厂商插件

[决策原文](0082-vendor-and-runtime-seams.md) · 2026-11-24

**状态** 提议中

## ADR 0083

繁忙婉拒：模型请求带 `X-GPUWorks-If-Busy: reject` 时，GPUWorks 在选副本占位的同一步判断接不了就立即回 429 `MODEL_BUSY`（`Retry-After: 1`），不让前面的网关轮询负载；对外只承诺语义，口径是内部实现，第一版为所有可选副本上不低于本请求优先级的在途数都达到启动参数写明的运行位，拿不准（运行位未知、PD、多机、休眠、重发）就不婉拒，多 server 只会少算；`GET /v1/key` 给出令牌的优先级可达范围与各模型的调度能力、能否婉拒

[决策原文](0083-busy-rejection-for-upstream-gateways.md) · 2026-11-26

**状态** 已接受

## ADR 0084

扩展等级与判定准则：可扩展的东西分 L0 散落、L1 单一接缝、L2 数据开放、L3 代码开放，L1 是每种能力的默认要求，开放到 L2/L3 须在 ADR 的「扩展等级」一节逐条回答七条准则（已收敛、变化来自外部、热路径只开放成表、容器或宿主上执行须签名并由核心核对、真机验证须有依据、对无扩展的 server 有用或不变、愿意承担契约成本）；推送表种类改由注册表描述，`pushstate` 描述文件以外不再引用种类（`pushstate_kind_refs_outside_descriptors 0`），现有五种表逐字节不变地迁入；编译模块经 `app.Host` 在进程内推同一种表，新概念不再另加专用方法，能表达成数据的现有方法改为薄封装，判定函数类的（保持者、插入守卫、功能来源、按查看者的横幅）冻结；本 ADR 不开放任何新东西

[决策原文](0084-extension-levels-and-table-kind-registry.md) · 2026-11-27

**状态** 已接受，步骤 1、2 已实施

## ADR 0085

外部身份：插件或扩展模块做身份连接器，账号与会话属于核心；新表 `user_identities(source, subject)` 与 `users.disabled_at`；跳转式登录先经核心 `GET /api/v1/auth/sign-in/start` 设浏览器绑定 Cookie，连接器校验身份源后由核心签发绑定到该浏览器的一次性票据，核心 `GET /api/v1/auth/complete` 核对绑定后建会话（防登录 CSRF，不依赖 `Sec-Fetch-Site`/`Origin`）；连接器回调以 `CompleteSignIn` 或 `RefuseSignIn` 结尾，被拒时拒绝写进签名的一次性 Cookie，登录页从 `sign-in-options` 的 `refusal` 读出，只显示一个封闭集合里的码；密码式连接器在登录时被同步调用校验（LDAP）；按 `(source, subject)` 找或建用户，永不按用户名或邮箱自动链接，外部身份不能产生管理员，连接器不能停用、恢复、改名或踢下线管理员（`IDENTITY_PROTECTED_USER`）；停用立即删除会话并拒绝令牌与 API key（其他 server 进程最晚在 key 与令牌缓存的 TTL 内失效），连接器掉线不停用任何人；`auth.local_password: local_admin` 时只有本地管理员能用密码登录；连接器的起始与回调路由标为 `SignIn`，平台受限时照常可用（ADR 0088）

[决策原文](0085-external-identity-connectors.md) · 2026-11-27

**状态** 已接受，第 1、2 步已实施；决策 2 的唯一键由 0094 改为租户内（0094 第 1 步已实施）

## ADR 0086

ui-check 不为只新增错误码文案（`common` 的 `apiError.`，每种语言都新增、非变体、未被未改动源码字面引用）的 locale 改动走页面；这是有意的覆盖面收窄：控制台通用渲染服务端的码，同一 PR 让已有接口返回新码时新文案会出现在不再被走的现有页面上；保留文案长度预算、改到的页面照常走、定时运行走全部页面；walk 全部页面降到 5 分钟内、能从 experience 场景得出各页面渲染的码，或发现一次漏掉的布局问题时收回

[决策原文](0086-ui-check-skips-new-error-texts.md) · 2026-11-27

**状态** 已接受

## ADR 0088

扩展的公开路由在整台服务端受限时按方法分类：编译模块的 `AccessPublic` 路由（不认证、按地址限流、从不读写会话）与插件包的 `public` 路由，读照常、改动拒绝，被拒时直接回 403 与限制的码、不先鉴权；只有声明了 `RouteSpec.SignIn` 的编译模块路由（身份连接器的起始与回调，含 SAML 的 POST）在任何限制下放行；插件包的登录路由要升清单 schema，随 ADR 0085 第 3 步实施；收紧了此前插件包公开路由在任何限制下放行的做法

[决策原文](0088-extension-public-routes-under-a-platform-limit.md) · 2026-11-28

**状态** 已接受

## ADR 0090

Agent 升级改为有上限的并发：全平台占用（在途 + 保留期内的结果未知）最多 N = `DefaultSlots` = 8 个，单节点升级与批量升级共用；承载同一部署的节点（实例行、部署的 `node_id` 与 `node_ids`）至多一台占用名额，名额交给队列里下一台没被挡住的节点；领取是一条带条件的 UPDATE，同时判断全平台占用、批次占用、本节点与冲突节点；每个批次在有节点到达目标版本前上限为 1（先行节点失败或到截止时间未确认即放下一台），之后为 N；熔断按最近结算的 2 台；调度轮批量读部署分布、复用不超过 5 秒，名额占满时不读；派发与恢复只在调度领导者上运行（按 master 的代码每个成员都在跑派发轮），每个在途升级在 `agentupgrade` 自己的协程里排空与传输，重启与领导者变化按持久化的阶段处理；新建批次与单节点升级只被另一个批次的队列拒绝；批次对象以 `slots: {limit, in_use}` 取代 `blocked_by_item`（不兼容），排队节点给出 `wait`（`own_attempt_held`、`first_node_pending`、`conflicts_with`、`slots_full`）

[决策原文](0090-bounded-parallel-agent-upgrades.md) · 2026-12-01

**状态** 已接受，尚未合入；取代 GWKS-162 的逐台规则

## ADR 0091

整台服务端受限（只读或锁定）时，只缩减占用的写入照常放行：一张逐条点名的封闭清单（停止部署、删除部署、单机部署减少副本、删除节点、节点停止调度或驱逐、卡停止调度），不按方法推断；取决于请求体的路由由守卫按处理函数的解码方式读请求体（至多 256 KiB），读不出、解码不了或不是缩减就按改动拒绝；副本数由处理函数与存着的值比较，写入本来是比较并设置；多机部署的缩放与强制驱逐不在清单上；创建、启动、扩容、接入与恢复调度仍拒绝；契约测试 `TestReducingWritesAreServedUnderAnyPlatformLimit`

[决策原文](0091-reducing-writes-under-a-platform-limit.md) · 2026-12-01

**状态** 已接受；2026-12-04 修订：只读时另放行维护写入（设置、API key、唤醒），锁定不变

## ADR 0092

主机身份的 root 启动前步骤只运行固定路径上的系统工具：drop-in 只用 `/usr/bin/install` 与 `/bin/rm`：把 `/run/gpuworks` 设为 root 所有、0755，删掉 `gpuworks.service` 的副本目录 `host-identity.gpuworks.service` 处原有的目录或链接（不跟随）再重建为 root 所有、0755（每个单元一个目录，经 `Environment=` 告诉 server，server 启动时读一次），再把 `product_uuid`、`board_serial` 原样复制成 `root:<服务组>`、0440，服务账户能读不能改，源文件缺失时这一项未知；不再以 root 执行 server 二进制副本，删除 `gpuworks host-identity` 子命令，钩子换掉旧 drop-in 并删除旧副本，读取方在副本之后仍读旧版的 `host-identity.json`，副本和旧文件都只在属 root、整条路径组与其他人不可写时才采信；所有安装钩子写的 root 步骤同样只运行系统工具

[决策原文](0092-host-identity-root-steps-run-system-tools.md) · 2026-12-01

**状态** 已接受

## ADR 0093

单独构建的 server 经 `cli.Options.ServiceStoppedSteps` 给 `install` 加停服步骤：集群成员拒绝；`Check` 在改动之前只读执行，有事要做时 `install` 停服、核实监听地址已释放、做与 `upgrade` 同样的快照，再以服务账户（`Command.As`）执行 `Apply`，失败时服务停着并给出快照恢复步骤；`upgrade` 与控制台升级不执行停服步骤；副本库目录算已有数据库，交还属主时保持只有属主可访问；带集群运行时的构建拒绝 SQLite 主库时指明 `install --dir`；转换的判定与执行在 `store.InspectRuntimeSQLite`、`ConvertRuntimeSQLite`；单成员副本库在普通命令行上的三处缺口（维护命令 GWKS-603、GWKS-604，控制台升级快照 GWKS-605，`upgrade` 快照 GWKS-606）另立工单；2026-12-03 修订：企业版二进制的 `install` 与 `upgrade`（经停服步骤接缝执行目标版本的步骤）转换 SQLite 单机；已发布的二进制驱动的 `upgrade`、控制台上传与手工换二进制不转换，以构建映射的码拒绝并指向新包的 `install --dir`；开源版的 `upgrade` 与控制台上传不变，核心不新增产品码；取代决策 3、7 与「后果」最后一条，修订决策 2 两处，只在注册了停服步骤的构建里（`upgrade` 写未完成安装的记录；`install` 取升级锁并在写记录时删控制台升级标记）

[决策原文](0093-install-steps-with-the-service-stopped.md) · 2026-12-01

**状态** 已接受，2026-12-01 已实施；2026-12-03 修订提议中，核心部分 2026-12-04 已实施

## ADR 0094

租户是核心数据的归属边界：核心表分租户数据与平台数据，一行租户数据只属于一个租户，存在 `tenant_id` 列上，不用映射表；默认租户（id 1）永不删除，只有一个租户时行为不变；账号按租户各自独立，同一个人在两个租户是两个账号，用户名与 `(source, subject)` 租户内唯一（不可逆，先于代码定下）；跨租户管理员是默认租户里的账号，`local_admin` 只在默认租户；Store 的读写限定在一个租户内，按 id 读也带租户；不带租户的访问只有跨租户视图、按凭证定位、整台安装的维护三种，只经跨租户句柄，调用点列清单；API key 在第 2 步、会话等凭证在第 3 步各存租户；`tenant_id` 没有默认值、带 `CHECK (tenant_id > 0)`，第 1 步重建两张账号表让新库与升级来的库表定义相同，现有核心实体都写明归属并由预算检查，给实体加 `tenant_id` 的那一步改写对它 `AutoMigrate` 的历史迁移；检查分静态预算与整个测试套件的动态检查两层；第 1 步写核心标记 `tenancy`（版本 1），让 v26.12.0 起、早于第 1 步的版本拒绝启动；第 3 步把只按用户名找账号的入口都解析到默认租户、定 slug 格式，把标记提到版本 2，也给 `ux.db`、`stats.db` 写标记、提高版本；用量与独立存储的归属在第 2 步定；功能可用性按租户走表种类或单独的 ADR；不做一租户一库；现有核心实体类型按租户数据、平台数据与第 2 步分类三份封闭清单列出；新核心表写明归属、账号实体不新增全局唯一键（预算 `store_global_unique_account_keys`，按语法树计数）、租户数据的扩展契约范围以调用方为界

[决策原文](0094-tenant-as-ownership-scope.md) · 2026-12-01

**状态** 已接受，第 1 步已实施；决策 9 的四条约束已生效

## ADR 0095

控制面集群里数据库引用的关键文件，要等某个来源把它写进已发布的清单（多数回执）之后才是要求：之前是待复制，本成员还没收到时列清单略去、不算否定结论；来源自检把待复制类别条目的增减当作下一次完整同步的工作，不关闭成员；已发布路径上的字节缺失或不同、摘要不符、越出目录或经过链接、非普通文件、读不出，以及其他类别的任何差别仍然关闭；模型图标按内容命名、先原子写入再提交引用，已命名的字节不再改动；第 1 步只覆盖模型图标，离线镜像、评测文件、目录包连同引用覆盖检查是第 2 步（GWKS-609）；补充（2026-12-03）：接收方的每种拒绝带码，发布时被跳过、从未确认收到这份清单的成员回答「没收到」算待复制，与不可达同样不关闭来源成员（GWKS-616）；补充（2026-12-05）：评测的 `tokenizer_ref` 只有负载由 server 发起、且是托管形状（`artifact://tokenizer-*` 或 `benchmark-artifacts/tokenizer-*` 路径）的才是物料、保留原有检查，`engine:`、节点路径与形状不对的存量行不进清单，只由复制行本身得出、每个成员都一样的结论不关闭成员，server 发起的非托管存量行只告警，创建接口回 400 `BENCHMARK_TOKENIZER_NOT_MANAGED`（GWKS-782）；补充（2026-12-07）：评测明细是待复制类别，引用检查按来源判断，某个来源的清单没列出的明细引用对这个来源是待复制，清单列出的明细保留每一项检查（GWKS-865）；补充（2026-12-10）：一轮同步、探测、自检或资格确认期间成员列表变了是待复制，只有本成员离开列表才关闭，一轮的失败归入封闭的带类型结果集合，没人分类的失败照旧关闭但记 `unclassified`；加入在期限内等材料到齐，期限到了失败并返回 `CLUSTER_JOIN_MATERIALS_PENDING`，其他回答返回 `CLUSTER_JOIN_MATERIALS_NOT_READY`（GWKS-453）；补充（2026-12-11）：评测明细引用按名字在本成员目录里解析，引用里的目录不再关闭成员（GWKS-719）

[决策原文](0095-material-references-bind-through-publication.md) · 2026-12-01

**状态** 已接受，第 1 步与补充（2026-12-03）已实施；补充（2026-12-04，ADR 0120）随 ADR 0120 于 2026-12-05 接受，尚未实施；补充（2026-12-05，GWKS-782）产品负责人 2026-12-06 接受，已实施；补充（2026-12-07，GWKS-865）已接受，已实施；补充（2026-12-08，GWKS-893）提议中；决策 12 推广到离线镜像、目录包、评测明细与模型图标（GWKS-792）已实施；补充（2026-12-10，GWKS-453）产品负责人 2026-12-10 接受，已实施；决策 16 补充角色变化（2026-12-13，GWKS-1137）提议中；补充（2026-12-11，GWKS-719）提议中

## ADR 0096

数据通道换新时旧通道退役而不关闭：声明 `datalane.retire` 的 agent，被换下的数据通道不再开新流、`tunnel` 流跑到自然结束、其余种类立即 reset、server 那端零流时关闭，不设时限，每个 agent 至多 4 条退役中的通道；server 在被退役的通道上开 `lane.retire` 通知 agent 重拨；跨进程在途计数是已知缺口，另立 ADR

[决策原文](0096-inference-streams-survive-a-session-move.md) · 2026-12-02

**状态** 提议中；修订 0024 的旧通道关闭一处；2026-12-03 补充（退役通道只由 server 关闭，agent 不在零流时关）提议中

## ADR 0097

指定的运行时起不来时（如 kube 节点连不上 API server），agent 不建 engine：kube 一直重试（5 秒翻倍到 1 分钟），探测成功后以 `reexecAgent` 重启装上它，一次成功只重启一次；agent 在 `SysInfo.RuntimeGPUBlocked` 上报 `runtime_unreachable` 或 `runtime_setup_failed`（定义在 `internal/proto`，按错误类型分类），该字段含义放宽为「运行时无法运行实例」，server 用已有的平台停止调度（`runtime_gpu_blocked`）与评估的 `node_cordoned`，运行时起来后自动恢复；没有 engine 时删除回报 `removing` 加 `CONTAINER_RUNTIME_UNAVAILABLE`，从不报 `stopped`；期望状态不报失败，节点上的实例读取时带 `INSTANCE_NODE_RUNTIME_*` 提示；空的 `runtime_driver` 仍是「不知道」，老 agent 不受影响；不新增持久化事实

[决策原文](0097-agent-without-a-runtime-says-so.md) · 2026-12-02

**状态** 已接受，已实施

## ADR 0098

vLLM 原生 KV 卸载能做到哪一步由镜像版本声明，不由厂商定义：`matrix.yaml` 每档的 `capabilities.kv_offload` 经镜像清单写进 `images` 表四个带类型的列（内存层、磁盘层各为 supported/unsupported，是否需关 HMA，磁盘层最低内核），只有系统镜像行带声明、每次目录同步覆盖；最终命令里生效的层被声明为 unsupported 时 `ResolveLaunch` 返回 `KV_OFFLOAD_TIER_UNSUPPORTED_BY_IMAGE`（`image`、`tier`），需关 HMA 的镜像由平台注入 `--disable-hybrid-kv-cache-manager`（预览可见），与 `--no-disable-hybrid-kv-cache-manager` 冲突时返回 `KV_OFFLOAD_NEEDS_HMA_OFF`，磁盘层内核下限是调度过滤 `kv_disk_kernel_too_old`；未声明的镜像行为不变；首批声明海光 dtk26.04 vLLM 0.21.0 与 0.18.1、PPU hggc13.0 vLLM 0.23.0（GWKS-592、GWKS-594）

[决策原文](0098-kv-offload-capability-of-an-image.md) · 2026-12-02

**状态** 已接受

## ADR 0099

第 2 步的归属分类：部署、实例、API key、批处理、基准测试与用量行属于租户并存 `tenant_id`，部署另存 `owner_account_id`（创建它的账号，只用于上限与计量）；需求、调度计划、实例事件等子表取父行的租户，不加列、不重建；模型、镜像、模板、拉取设置等是所有租户共用的平台目录；`ClientRequestClaim` 删除；key 只能用本租户的部署，网关按（租户、服务名）路由；`ux.db`、`stats.db` 不加列，按租户的部署 id 读；修订 0094 决策 1 与决策 6 的历史迁移清单

[决策原文](0099-resource-ownership-classified.md) · 2026-12-02

**状态** 已接受，第 1、2、7 步已实施，其余尚未实施

## ADR 0100

账号有启用、停用、锁定三种状态：锁定只拒绝登录、管理会话与平台令牌，API key 照常可用，可带到期时间与封闭原因码；登录限流是另一种机制；租户可以停用，拒绝其登录、凭证与新工作，不停运行中的实例，默认租户不能停用；状态变化由核心接口或扩展的账号操作写入，不加判定钩子

[决策原文](0100-account-and-tenant-states.md) · 2026-12-02

**状态** 提议中

## ADR 0101

核心路由各自声明动作（`<资源>.<动词>`，82 个，带范围与级别）；核心按角色、是否默认租户与动作算出角色上限，默认租户的成员与今天逐字节相同；推送表 `actions.restrictions` 按租户、缺省成员回退与账号只收紧，平台管理员不受限；一个中间件判定，403 `ACTION_NOT_ALLOWED`（修订 0081 决策 6 的码）；扩展路由用同一判定；租户之内不按账号限制可见性

[决策原文](0101-action-authorization.md) · 2026-12-02

**状态** 已接受，第 1、2、4 步已实施，第 3、5 步部分实施；2026-12-11 修订：缺省成员回退行只作用于同一推送方没有给账号行的成员；2026-12-12 修订：更正上一修订，租户管理员仍受租户硬限制行与自己的账号行约束，角色按请求时判断，尚未实施

## ADR 0102

推送表 `count_limits` 按租户与账号给封闭维度的上限（卡、显存、部署、副本、key、批处理、网关在途与每分钟），取最小，核心自己计数，在创建、扩容、启动与网关处只拒绝新工作、从不驱逐；推送表 `resource_scope` 按租户限定可用的节点、模型、镜像与优先级类（其中 `nodes` 支持按账号进一步收窄），取交集；token 预算不在核心

[决策原文](0102-count-limits-and-resource-scope.md) · 2026-12-02

**状态** 提议中，2026-12-09 部分实施（按租户的 `cards`、`gpu_memory_mib`、`deployments` 计数上限，只由编译模块推）；2026-12-11 修订：`resource_scope` 的 `nodes` 可按账号收窄；2026-12-12 修订：选节点路由也按租户与账号范围之交过滤或标记节点；两次修订都尚未实施

## ADR 0103

计量事实：token 用量与新的 `card_time_hourly`（按租户、所属账号、部署与卡型，每分钟采样）都在主库，按使用时的归属记；整点小时在写出后关闭，关闭后不改；扩展按归属与时间分页读关闭的周期，主题 `metering_period`；定价不在核心；修订 0055 决策 5

[决策原文](0103-metering-facts.md) · 2026-12-02

**状态** 已接受（2026-12-09，负责人回答了 Q0–Q7），部分实施（步骤 1–2，步骤 6 部分）；补充（2026-12-04，ADR 0120）已确认；决策 2 于 2026-12-10 修订，决策 4、6 于 2026-12-13 修订

## ADR 0104

审计事件在核心管理写入的同一事务里追加（操作者、租户、动作、对象、结果、码、request_id），每条写入路由有契约测试；拒绝与写入之外的效果尽力记录；推理请求不审计；默认保留 180 天，另有大小上限（取值由测量定），接近时告警，到达后带锚点从最旧的一行删起，历史因此可能短于所设天数，更久的历史归档到库外；事件连成整台安装的一条哈希链，可校验、可导出（ADR 0071 决策 19）；租户内分页读、平台管理员跨租户读，扩展只能记自己的动作

[决策原文](0104-audit-events.md) · 2026-12-02

**状态** 提议中（2026-12-20 修订：改为由编译模块 `app.AuditStoreUser` 按需启用的 T1 核心审计底座，社区零值构建默认惰性、无开关与产品面；2026-12-22 按评审与产品负责人的决定订正）

## ADR 0105

受控动作：封闭清单上的写入可以先记为待批操作（`held_actions`，请求快照为具名类型），由推送表 `held_actions.rules` 决定挂起哪些、`held_actions.verdicts` 或核心路由裁决；批准后核心以原请求人身份重新运行用例并重新检查授权、上限、范围与状态；默认 7 天过期；没有扩展时什么都不挂起

[决策原文](0105-held-actions.md) · 2026-12-02

**状态** 提议中

## ADR 0106

控制面集群中不是 leader 的成员，观察得到 leader、但后台探测（成员通道上的 `GET /_member/reach`，每 2 秒一次，连续 2 次失败判定不通、1 次成功恢复）判定到它的成员通道不通时，`/api/v1/readyz` 和业务请求都立即回 503 `leader_unreachable`；观察不到 leader 时 readyz 不变，免得每次选举都让整个入口后端池掉线；不通超过一次选举后结束一次它中转的 agent 会话（期间观察到新 leader 则取消）、通道不通期间拒绝新的 agent 连接；探测失败只关闭转发连接池里的空闲连接；`/_member/` 路径在公开监听上回 404、不转发（GWKS-633）

[决策原文](0106-follower-readiness-follows-the-forward-path.md) · 2026-12-02

**状态** 已接受，已实施；决策 2 由 0109 决策 14 修订（GWKS-781），产品负责人 2026-12-05 合入（已接受），已实施（#583）；2026-12-05 补充（决策 6，探测的间隔与超时不随存储档位放大，全是被拒绝的失败时判定不早于一个 leader 观察有效期，GWKS-770）2026-12-06 接受，已实施；2026-12-08 更正（决策 6，本成员仍在接纳业务时旧列表不让接纳等授予，接纳用的授予一次一个，GWKS-913）产品负责人 2026-12-08 接受，已实施（#668）；2026-12-09 修订决策 3（结论比业务栈的重建活得长，GWKS-959）提议中，2026-12-09 已实施（#703）；2026-12-09 修订决策 3（延续下来的结论不计入 0109 决策 13 第 3 条，GWKS-969）提议中，2026-12-09 已实施（#708）

## ADR 0107

serve 之外打开主库的命令（`migrate`、`reset-password`、`plugin` 各子命令、追加子命令、卸载清单）按本构建的服务后端（`app.ServingBackend`）打开：副本库只开已有的单成员库、从不新建，服务运行时拒绝，root 执行时只给数据库进程降权到副本库属主；`store.OpenWith` 不在副本库旁新建 SQLite 文件；卸载清单的 `server.database` 读不出来时都带原因码

[决策原文](0107-maintenance-commands-open-the-served-backend.md) · 2026-12-02

**状态** 提议中，2026-12-02 已实施；2026-12-03 `support-bundle` 同样按服务后端打开（GWKS-653）；修订（2026-12-12）：SQLite 主库的清单快照碰上写入时在 10 秒上限内重试（最多 5 次），`server.database` 的每种 `unknown` 都带码，数值放进检查项的 `params`（GWKS-1056）

## ADR 0108

升级快照带上单成员副本库目录：用运行时锁与辅助程序的锁证明它停着才拷贝；`upgrade` 停服后拷贝，控制台升级由新版本第一次启动、打开数据库前补进快照（控制台升级协议升到 2，不够时 `SERVER_UPGRADE_CONSOLE_PROTOCOL_TOO_OLD`）；恢复数据在前、二进制最后，带副本库时先写恢复记录、整体换回、可重复，下一次启动做完被打断的恢复；只有 SQLite 的快照不写记录

[决策原文](0108-upgrade-snapshots-hold-the-replica.md) · 2026-12-02

**状态** 已接受，2026-12-03 已实施；2026-12-04 修订（辅助程序进快照，GWKS-698）2026-12-04 已实施；2026-12-08 修订（共享根目录的控制台拒绝原因 `shared_root`，GWKS-919）提议中，2026-12-09 已实施

## ADR 0109

成员服务状态：每个成员进程一个所有者，发布不可变快照（leader 与新鲜、持有、角色、成员通道、代际、资格确认、维护与启动阶段、数据目录余量）；订阅方按边沿醒来，取代各自的轮询；存活、就绪、业务准入是快照的纯函数，观察不到 leader 时 readyz 仍是 200；路径只在最外层分类一次；成员通道上转发的请求到不了成员专用的处理器；helper 只崩溃、靠服务单元恢复；余量 `critical` 时提前交出 leader，无处可交时管理写入 507、日志丢弃留标记

[决策原文](0109-member-serving-state.md) · 2026-12-02

**状态** 已接受，尚未实施；修订 0064、0096；2026-12-03 补充（自己让位立即发布、资格确认过期的宽限期）2026-12-03 已接受，宽限期由第 2b 步实施，自己让位立即发布尚未实施；2026-12-04 补充（决策 2 末段，后台工作者只在领导任期内运行、每个任期从新状态开始，GWKS-705）产品负责人 2026-12-04 合入（已接受），由第 2c 步实施；2026-12-04 补充（决策 10，资格确认时序由存储档位推出、readyz 不等续期、业务读取按检查时限截断）已实施（#483）；2026-12-04 补充（决策 11，没有答复的续期只在对等方仍回答时承接、过期只由成功的续期重开）产品负责人 2026-12-04 合入（已接受），已实施；2026-12-04 补充（决策 12，成员时钟以 leader 为参照测量，超过 30 s 关闭就绪）2026-12-04 已接受，由第 2d 步实施（GWKS-735）；2026-12-05 补充决策 13（带迁移的集群升级里，业务从真正停止到重新开放只用升级的拒绝代码：续期只被等待迁移的对等方挡住时、阶段回到 `serving` 到业务真正打开之间都回 `CLUSTER_UPGRADE_IN_PROGRESS`，GWKS-763）产品负责人 2026-12-05 合入（已接受），已实施（#552）；同日修订第 3 条（转发的成员还要等到 leader 的通道判通，按状态判断）产品负责人 2026-12-06 接受，已实施（#552）；2026-12-05 补充决策 14（失去多数的成员：本成员的数据库节点因失去多数联系而让位，或没有 leader 超过 max(选举超时, 2 s) 时，readyz 立即回 503 `no_known_leader`；业务库读取移到后台读取者，readyz 的回答不做 I/O；`slow-storage` 参考入口的检查超时改为 2 s；修订 0106 决策 2，GWKS-781）产品负责人 2026-12-05 合入（已接受），已实施（#583）；2026-12-05 补充（决策 4，业务关闭的成员上带令牌的 `/api/v1/healthz` 回这个状态的关闭拒绝，与 readyz 同一个代码）产品负责人 2026-12-06 接受，已实施；2026-12-05 补充决策 15（成员关闭时的 503 正文由纯文本改为产品错误 `CLUSTER_MEMBER_NOT_READY`，状态码与头不变，GWKS-769）产品负责人 2026-12-06 接受，尚未实施；2026-12-06 补充（决策 9，撤下时已接纳的请求最多排空 5 s、之后回带码的 503，GWKS-801）产品负责人 2026-12-07 接受，已实施；2026-12-06 补充（决策 9 一条，资格确认只因对等成员的法定数超时而失败时过期后照样拒绝，不在宽限期里接纳）产品负责人 2026-12-06 接受；2026-12-07 补充（决策 2 末段，只在 leader 上的工作者经 store 的任期视图访问数据库，任期的调用在任期结束后再延续一个最后写入的期限，`slow-storage` 的排空期限改为 7 s，GWKS-784）产品负责人 2026-12-08 接受，已实施；2026-12-08 修订（决策 2 末段：本机数据库节点判定失去 leader 时立即结束领导任期，GWKS-947）产品负责人 2026-12-08 决定，已实施（#691）；归属表 `benchmarks` 一行由 0124 新增，已实施；2026-12-07 补充决策 16（每个成员自己的 Raft 进度由它自己的数据库节点回答，`cluster-status` 逐个成员列出，GWKS-802）已接受，已实施；2026-12-07 补充（决策 17，关键文件方面只有否定结论关闭业务准入，发布、安装、接收新文件都不关闭，GWKS-800、GWKS-867）已接受，已实施；2026-12-08 补充（决策 18，成员到数据库的 SQL 连接存活上限固定 3 s，由 ALPN 名 `gpuworks-dqlite-sql` 区分，只有 Raft 连接随档位放大，GWKS-907）提议中，已随修复实施（#662）；2026-12-08 更正（决策 12 的清单补上部署事件的保留）已实施；2026-12-09 修订决策 12（时钟判定比业务栈的重建活得长，GWKS-958）提议中，已实施（#703）；2026-12-09 修订决策 13 第 3 条（重建后延续下来的通道结论在本期业务栈第一次计数探测之前不算，GWKS-969）提议中，已实施（#708）；2026-12-10 补充（决策 19，管理面不随业务代际拆装：邀请、成员与加入领取的路由常驻在注册监听上，一个进程一个注册监听，业务关闭期间以 root 在成员主机上执行 `gpuworks admin-session` 取得短时管理会话；解决 GWKS-1091、GWKS-1090）提议中；2026-12-12 修订决策 10（续期不再读没有变化的本机信任根文件，到期的重算在后台做）已接受，已实施；决策 4 的路径表、决策 10 的参考入口与决策 14 业务库读取不可用时的 503 由 0153 修订

## ADR 0110

会话迁移：会话只有一个幂等的 `End(reason)`，同步部分只关连接与通道（`register` 放锁后结束旧会话，晚于结束才挂上的通道按同一策略），存储 I/O 留在会话自己的协程；一张结束原因表定通道退役还是关闭与是否写离线（写 ctrl 流已关闭退役、30 s 写超时关闭）；旧 leader 由 0109 的领导处理器在边沿上 `EndSessions`，另有按 `SessionsVersion` 放行的 500 ms 兜底，不持有会话的成员不登记、不拨 `server_dial`；离线写经按节点的内存记录与重新登记互斥，并等一次结束之后开始的观察；数据通道不改走中继；每个 hub 计数打开与退役中的数据通道；线格式不变；修 GWKS-655；旧会话结束（连接关闭即记下）之后排空的报告按种类处理：事件类照写，状态类按已有的列与本会话上一份比较交换，能证明会重发的丢弃，不加持久化字段（决策 9，GWKS-661）；经成员通道中继的会话由 leader 每 1 s 在它自己的 yamux 上 ping、3 s 无回答即以 `relay_lost` 结束（数据通道关闭、开流等下一个会话），经成员通道的退役通道同样在不回答时关闭（直连的不变），成员通道两端的连接带数据库成员连接的 keepalive（不带 `TCP_USER_TIMEOUT`）、判为不通时关闭全部连接，入口成员在不通的判定上就结束中转的会话（决策 10，GWKS-708）；经成员通道到达的会话因连接结束而结束时不写离线、由过期清扫兜底，leader 进程内的中继改接时以 `leader_changed` 结束本地会话（决策 11，GWKS-746）；集群里直连会话因连接结束而结束时，离线写推迟一个重连宽限期（两端判死的时间差加 `Stretch(10 s)`），期间重新登记就不写，宽限期内 `last_seen_at` 记结束时刻，决策 3.5 的待写记录由它落实（决策 12，GWKS-786）

[决策原文](0110-session-migration.md) · 2026-12-02

**状态** 已接受，尚未实施；修订 0024、0096；2026-12-03 补充（`revoked`、不让开流等会话、宽限期中保留会话）2026-12-03 已接受，宽限期中保留会话由 ADR 0109 第 2b 步实施，其余尚未实施；2026-12-03 补充（旧会话结束之后排空的报告按种类处理，GWKS-661）已接受（按产品负责人授权的规则决定，经本地评审修订），尚未实施；2026-12-04 补充（决策 10，leader 自己判断中继会话的存活，GWKS-708；修订 0096、0106）按产品负责人的规则决定，与实现同一个 PR；2026-12-05 补充（决策 11，经成员通道到达的会话因连接结束而结束时不写离线，由过期清扫兜底；leader 进程内的中继改接时以 `leader_changed` 结束本地会话，GWKS-746）产品负责人 2026-12-05 接受，与实现同一个 PR；2026-12-05 补充（决策 12，集群里直连会话的离线写推迟一个重连宽限期，GWKS-786）产品负责人 2026-12-06 接受，已实施；2026-12-05 补充（决策 10.6，经成员通道的当前数据通道由 leader 自己判断，只看 leader 到转发成员这一段，不通时关闭并经 ctrl 通知 agent 重拨，新增 `data.lane_lost` 与 `data.ack` 的 `lane_id`，修订决策 5 的线格式不变，GWKS-770）2026-12-06 接受，已实施；2026-12-05 补充（决策 10.7，控制连接经成员通道、数据通道直连时同样检查当前数据通道，时限 10 s 由产品负责人 2026-12-05 决定，GWKS-783，S20）提议中；2026-12-07 补充（决策 11 第 6 项：正常停止的 leader 在 `Database.Close` 中断数据库进程之前交接，GWKS-765）产品负责人 2026-12-07 接受，已实施；2026-12-07 补充（决策 10.8，控制连接与数据通道都直连时同样检查当前数据通道，时限 3 s、只看 pong 与读到的字节，切断之后开出的请求在 5 s 内得到可重试的 503，GWKS-820）产品负责人 2026-12-07 接受（Q14；代理入口选 a），已实施（#592）；2026-12-08 补充（决策 10.9，数据通道的重拨在退役快速重试窗口之外被回 `stale_session` 时 agent 结束控制连接并重新登记，GWKS-807；含 GWKS-921：节点失去多数派的成员立即拒绝 agent 连接、agent 等数据通道 hello 的回答至多 10 s）提议中，与实现同一个 PR，已实施（#663）；2026-12-08 决策 10.7 被 10.8 取代（10.8 的适用范围扩到控制连接经成员通道、数据通道直连 leader 的组合，3 s，只看 pong 与读到的字节，GWKS-783，用户 2026-12-08 选 B），已实施（#663）；2026-12-09 的补充（决策 12.1 不服务成员通道的集群成员与单机 server 相同、不开宽限期，12.6 到期之后没有回答的观察不丢记录、继续等，12.8 的丢弃日志只记看到别的成员领导的一种，GWKS-981）修正决策 12 已实施行为的缺陷，提议中，与实现同一个 PR，已实施（#714）

## ADR 0112

server 的 systemd 单元改用 `KillMode=mixed`：`systemctl stop` 只给 server 发 SIGTERM，server 先排空请求、撤出成员，最后自己停数据库辅助程序，剩下的进程在 server 退出后由 systemd 以 SIGKILL 清理；修复集群成员与单成员副本库每次正常停止都以 `exit 1` 告终、优雅关闭被跳过的问题；不改「辅助程序意外退出 → server 退出」的规则；`TimeoutStopSec` 仍为 30 s，业务代际的停止时限改为 10 s（慢于 `slow-storage` 的档位，停止中取决于存储的时限按决策 10 随档位放大），时限内停不完的停止仍以非零退出；存量安装由升级自动处理：`cluster upgrade` 在每台停服之前写 `kill-mode.conf` drop-in，没有单元的成员先停 server，单机由 `install` 与 `upgrade` 重写的单元得到，第一个默认使用副本库的发行版本必须包含本 ADR；停辅助程序时记 `database node stopped`；单元测试从钉「没有 `KillMode`」改为钉 `KillMode=mixed`

[决策原文](0112-server-unit-kill-mode-mixed.md) · 2026-12-03

**状态** 提议中；决策 1–8 已实施（2026-12-03）；决策 9 已实施（2026-12-05），待产品负责人确认；决策 10 由产品负责人 2026-12-17 接受（GWKS-455）

## ADR 0113

卸载认得产品自己写的 drop-in：写入方经 `selfinstall.DropInOwner` 声明写过的 drop-in 名，单机（`host-identity`、企业版 `license-host-identity`）与成员（`kill-mode`、`license-host-identity`）各一个集合，`WriteDropIn` 写入时就核对，不另做记录；内容只能用封闭的允许清单（`[Service]`、`ExecStartPre=`、`KillMode=`、只取 1 到 4 位 `<正整数>s` 的 `TimeoutStopSec=`、不含三个旧版环境设置的 `Environment=`）；卸载只认单元旁 `gpuworks.service.d/` 里名字在集合中、内容在清单内的文件，`RemoveUnit` 成功之后删除，钩子之后删空目录（内容被改过也删，不与预期内容比对），其余 `.conf` 照旧拒绝并逐个列出；中断重试只在单元文件不存在且 systemd 答 `not-found` 时清理；存量安装无需迁移；`uninstall` 在 `adoptLayout` 之后拒绝集群成员，并给出手工步骤；修复开源版与企业版 systemd 安装都卸载不掉（GWKS-610）

[决策原文](0113-uninstall-removes-product-drop-ins.md) · 2026-12-03

**状态** 已接受，已实施；补充 0070、0092；2026-12-12 修订决策 2（允许清单加 `TimeoutStopSec=`，GWKS-455），产品负责人 2026-12-17 接受

## ADR 0114

管理 API 的请求体经一个入口严格解码：未知键、类型不对、同一个键写两次分别回 400 `REQUEST_FIELD_UNKNOWN`、`REQUEST_FIELD_TYPE`、`REQUEST_FIELD_DUPLICATE`，`params.field` 给出路径；开放字段由接口判断，放错位置的键回 `REQUEST_FIELD_MISPLACED` 并用 `params.use` 指出该写在哪里；只有请求严格，存量行按原样读、草稿可原样写回；通用上限 1 MiB，个别接口另设；agent 发来的请求体忽略未知键、不查重复键；不提供过渡开关；单机钉卡是各副本取卡的池（required ≤ pinned），多机要求度数等于每台钉卡数 × 节点数；修订（2026-12-04）：`container_overrides` 按 `deploy.ContainerOverrides` 严格解码

[决策原文](0114-management-request-body-contract.md) · 2026-12-03

**状态** 已接受，已实施

## ADR 0115

材料同步每组文件（最多 32 个、8 MiB）只做一次成员资格授权，授权、精确的对方检查与这组收据在同一个复制写事务里提交，取代逐文件的 `requireCurrentMaterialPeer`；接收端每个请求的授权不变；在受写入守卫检查的事务里进行；没有回答时按 `GrantClusterMembership` 的规则整段重做；退回逐文件的路径保留逐文件让出；新增 `ReadRemoteMaterialProgress`，在清单不齐时也能远程读出已发布的来源数与收据总数；授权诊断加 `material_receipt_grant`

[决策原文](0115-material-receipts-share-one-grant-per-group.md) · 2026-12-03

**状态** 已接受，已实施

## ADR 0116

已挂载存储的挂载选项过期：节点上报挂载时传的选项（`storage_node_states.mount_options` 一列），server 与期望值比较推出检查 `mount_options`（`pass`/`warn STORAGE_MOUNT_OPTIONS_OUTDATED`/`skip`/`na`），过期仍是 `ready`；`can_remount` 由 server 逐节点计算（在线、agent 支持、该节点无使用此存储的实例）随 DTO 下发；`POST /storages/{id}/remount` 一次性重新挂载，agent 在 `storageRuntime` 的每挂载点闸门上取独占（所有使用者登记前过闸门，等不到回可重试的 `STORAGE_REMOUNTING`）→ 重查在用 → 新选项试挂 → 卸载 → 挂载，失败停在原挂载可用，不回退旧选项；不自动重挂（GWKS-695）

[决策原文](0116-storage-remount-on-demand.md) · 2026-12-03

**状态** 提议中；2026-12-10 补充决策 5（节点间模型复制遇到重新挂载只重试一次，GWKS-1048），随修复实施

## ADR 0117

四层入口用 PROXY protocol 告诉 server 客户端是谁：新键 `proxy_protocol_from`（IP/CIDR，不能含回环、未指定地址与全网段）列出的来源必须发 v1/v2 头、其他来源发头即关闭并告警，本机命令经回环不受影响；头在 TLS 之前读，只改 `RemoteAddr`，`LocalAddr`、功能判定与同机信任仍按 socket；成员转发显式带上本成员解析出的客户端、对端与来源，leader 不再按自己的名单判（修 GWKS-703）；修订 0049 决策 3；企业版负责经 `cluster.yaml` 下发列表与入口文档（GWKS-643）；在使 server 看到入口地址的入口后面，入口必须经 PROXY protocol 或可信代理的 `X-Forwarded-For` 交出真实的客户端地址，否则所有人共用一个登录限流桶，这是部署要求（决策 11）

[决策原文](0117-proxy-protocol-from-tcp-entries.md) · 2026-12-04

**状态** 提议中；决策 1–9 已实施（#457），决策 10 的企业版部分尚未实施；2026-12-06 补充（决策 11，入口必须交出真实的客户端地址）产品负责人 2026-12-06 接受

## ADR 0118

评测明细先写同目录的暂存文件，连续性由暂存长度推出（非最后块固定 64 KiB，常量移到 `internal/proto`），不新增状态；只发布从 0 号块起连续、校验通过的完整流，缺块时发布能用的前缀并加 agent 已有的截断标记，没有前缀就不发布，两种都加运行警告 `BENCHMARK_DETAIL_PARTS_MISSING`；发布名带内容摘要，先写字节、再写引用（ADR 0095 决策 4），两个成员不会在同一个名字下存不同的字节；会话以 `leader_changed` 结束后本成员发布这个节点的暂存前缀；sink 装配时收尾暂存；读取在运行与点位结束而没有完整明细时推导出 `incomplete`，界面写明原因、时间线显示 / 发起条数与「再跑一次」，不给「重试」；下载接口对不完整的 gzip 一律 404；只带明细块的状态不再写复制库的 `benchmark_runs.progress`；修复 GWKS-691；补充（2026-12-11）：明细引用是发布名，只解析到这个运行与点位在本成员目录里的文件，API 不再回答成员上的路径（GWKS-719）

[决策原文](0118-benchmark-detail-publishes-only-whole-streams.md) · 2026-12-03

**状态** 已接受，已实施；取代 0110 决策 9（PR #407）的明细块一行与 G3、G8；补充（2026-12-11，GWKS-719）提议中

## ADR 0119

成员证书统一 365 天；剩余不足三分之一（约 122 天）时，成员用当前证书经成员路由 `POST /_cluster/certificate-renewal` 向数据库 leader 续期，leader 以多数确认的写入复核接纳、只按接纳记录签发，拒绝回 `CLUSTER_CERTIFICATE_RENEWAL_REFUSED`；新证书原子写入传输包、辅助程序与 `server.pem`，TLS 配置经回调在每次握手前重读，已建立的连接不受影响；`/api/v1/healthz` 成员答复加 `certificate_expires_at`；过期的成员用新邀请重新加入；根证书轮换不在范围内（GWKS-704）

[决策原文](0119-member-certificate-renewal.md) · 2026-12-04

**状态** 提议中，2026-12-04 已实施；2026-12-07 补充决策 7（仍在运行的成员证书过期时的回答），提议中，2026-12-05 已实施

## ADR 0120

控制面集群里只写在一个成员上的数据按类别处理：批处理文件按 ADR 0095 的物料模型复制（新类别 `batch-file`，待复制类别，0095 补充）：输入经成员传输先到多数成员再提交文件行（接收方检查余量），结果按 8 MiB 或 60 秒封段复制、已复制偏移由段列表推出、`checkpoint_offset` 含义不变，落后超过上限时降速，缺字节的 leader 按收据探测持有者取回而不挂起，存量文件在集群升级完成后接管，备份包含；评测分词器的新引用为与位置无关的 `artifact://<内容名>`、清单收录 `.tiktoken`，已有运行不改写、执行时解析旧路径，节点发起的负载在创建时拒绝，复制规则归 ADR 0095 第 2 步；诊断包留在原成员，列表扇出读取、下载经成员通道转发；日志、指标、请求记录原始数据每成员一份、读取扇出合并并标出缺口；服务质量、GPU 利用与调度活动汇总进复制库，随请求到达的增量由接收的成员相加，提交结果未知时按 ADR 0103 写出者行严格递增的 `last_flush_ms` 判断、不重复（0103 补充，其负责人 2026-12-09 已确认），调度活动由 leader 在每个任期开始时按复制库的事件重放后整小时写出，汇总清理只在 leader 上，存量按类别导入（保留期内的调度活动从事件重算）；卡时归 ADR 0103；插件包作为物料复制，进程在 leader 上由 GWKS-705 提供；`server.yaml` 里的业务设置在集群上进复制库、自动检查只提示，监听地址与重启在集群上拒绝；八个产品问题由产品负责人 2026-12-05 决定，均采纳建议（GWKS-712）

[决策原文](0120-member-local-data-in-a-cluster.md) · 2026-12-04

**状态** 已接受（2026-12-05）；补充决策 6.5（2026-12-09，GWKS-804）；第 1、2 步已实施（GWKS-796），第 3 步、决策 1.6 的输出与错误文件、第 5 步与第 6 步里决策 4.2 的日志、指标与请求记录读取已实施（GWKS-797），第 8 步已实施（GWKS-804），决策 5 与第 7 步本期以过渡代替（集群上拒绝插件的安装与升级，GWKS-804，修订 2026-12-09；完整方案见 GWKS-1019），其余尚未实施；产品负责人决定 1 在控制台接口上的答复修订为 500（产品负责人 2026-12-11，修订 2026-12-11）；补充 0095、0103（0103 的补充已由 0103 的负责人于 2026-12-09 确认）

## ADR 0121

推理容器的 CPU 与内存上限是带类型的启动事实：部署 > 模板 > 站点默认（按卡乘卡数） > 不限，部署与模板层 `-1` 表示明确不限；站点值是默认不是上限；server 在 `ResolveLaunch` 里解析，内存低于 CPU KV 层 + `cpu_offload_gb` 时拒绝；驱动按 `WorkloadSpec.Resources` 执行（docker/nerdctl `--cpus`/`--memory`，`--memory-swap` 等于 `--memory`，kube 写 `limits`），执行不了的节点以 agent 能力 `launch.resource_limits` 与原因码在调度时拒绝；`docker_args` 不再能写这些选项，存量全部换算或删除（迁移日志列出），迁移到 `deployments`/`inference_specs` 的带类型列；v1 不占节点容量，容量准入与 GWKS-292 宿主机预留一起另行设计；L1 休眠超出上限时拒绝或退回 L2；修订（2026-12-04）：部署的模板快照同样带这两个上限并参与迁移；修订（2026-12-05）：引擎进程开销在引擎档案给出之前按 0 计；修订（2026-12-06）：启动预热由 server 决定是否做，休眠指令期间引擎死掉按真实原因上报，启动阶段在上限处被杀不再重试

[决策原文](0121-container-cpu-and-memory-limits.md) · 2026-12-04

**状态** 提议中

## ADR 0122

兼容代码按 N-2 支持窗口保留：发布线（`vYY.M.PATCH` 里的 `YY.M`）在切分支时登记进 `scripts/release-lines.txt`，文件的 `building:` 写明这份代码构建的线（master 是 `next`，`release/R` 是 R）；窗口是构建线与比它老的两条已登记线，按版本号比较；每处兼容代码带 `compat: until vYY.M`（仍依赖它的最新已登记发布线），早于窗口即过期，在登记新线的 PR 里删除；`make check-compat-markers` 检查格式、已登记、未过期、`scripts/compat-sites.txt` 清单都带标记，并对比基线，清单行只能随代码一起删；落库旧数据由迁移处理；不加强制的最低版本检查

[决策原文](0122-compat-code-support-window.md) · 2026-12-04

**状态** 已接受（2026-12-04）；修订 0067；2026-12-11 修订：发布线的 `M` 是当年的序号，可以超过 12

## ADR 0123

模块经成员路由向其他成员流式发送大文件：`Host.ReceiveMemberFiles` 声明收件目录（数据目录之内）、上限与收下时的回调，`Host.SendMemberFile` 发送；文件以 SHA-256 命名，按 4 MiB 分片 `PUT /_member/file/<模块>/<sha256>`，每片先核对自己的 SHA-256 再追加，整份到齐后按名字再核对一次才交给模块；`HEAD` 回答已持有多少，中断、重启、换地址后从那里续传；不受材料同步 8 MiB 一组的约束，单个文件至多 4 GiB；取代 2026-11-22「经入口 `/dl/cluster/<sha256>` 带令牌按 Range 拉取」的分发方案，不新增公开路由；公开进度文档在表结构不变、成员运行不同构建时报 `rolling`（`GET /_member/build`）

[决策原文](0123-member-file-stream.md) · 2026-12-04

**状态** 已接受，已实施

## ADR 0124

评测运行在资源冲突时可以排队：新状态 `queued` 在 `pending` 之前；`conflict_policy` 取 `refuse`/`queue`/`start`，API 默认仍是 409，控制台默认排队，`allow_conflict` 等于 `start`（细化 0105 决策 8）；冲突的运行之间按 id 先来先到、v1 无优先级，规则是叶子包 `benchqueue` 的纯函数；准入在 `store` 的写事务里（创建时一次，准入循环每轮一次，条件更新防重复），准入时重新检查目标、重新取快照，变了记 `BENCHMARK_TARGET_CHANGED_WHILE_QUEUED`；最长等待是站点设置 `benchmark_queue`（默认 24 h，过期 `BENCHMARK_QUEUE_EXPIRED`）；准入循环与 server 发压执行体移到 `benchexec`，作为 `leaderterm.Leader("benchmarks", …)` 只在 leader 的任期里运行，任期状态是 `RunTerm` 的局部值、随任期丢弃，任期开始时把遗留的 `running` 写成 `BENCHMARK_SERVER_RESTARTED`、执行 `pending`，执行前以条件更新先占后做，`RecoverServerBenchmarkRuns` 不再在每个成员启动时调用（在 0109 归属表里加一行）；唯一新增的持久化事实是观测值 `admitted_at`，排队等待由它推导、为空时未知（GWKS-473）

[决策原文](0124-benchmark-runs-queue-on-conflict.md) · 2026-12-04

**状态** 已接受，已实施；2026-12-04 修订：经网关发压的排队运行在准入时检查存下的凭据，被拒绝时以 `BENCHMARK_CREDENTIAL_EXPIRED`（带 `reason`）失败

## ADR 0125

成员把自己的日志写与数据库主循环的停顿和本档位能容忍的时长（选举超时 ÷ 1.25，与安装建议同一条规则）比较并给出带码告警：读已有的 `health` 角色记录（辅助程序把日志写的写出门槛降到选举超时 × 4/5，同一企业版发布、需重建辅助程序，协议版本不变），15 个一分钟格的内存窗口，3 个超过的分钟成立、连续 15 分钟没有才解除；码 `CLUSTER_STALLS_EXCEED_TIER`（给出最终档位与每一步）、`CLUSTER_STALLS_TIER_RECORDED`（已记录、待重启）与 `CLUSTER_STALLS_TOO_LONG_FOR_ANY_TIER`；只是提示，不改就绪与业务；在带令牌的 healthz 显示，`cluster-status` 与控制台经注册监听上的新问答读取，集群级建议由 server 算出；建议档位的规则从企业仓库搬进 `storagetier.ForLongestStall` 与 `RollingSteps`，两个仓库共用；辅助程序启动后 90 s 内、等待集群升级期间及之后 75 s 内的记录不计入（GWKS-790）；soak 集群三次计划外选举的核对：一次两个跟随成员同时写盘停顿，两次 leader 主循环晚到；三个成员的存储同时停顿、超过任何档位时，产品的承诺止于 `CLUSTER_STALLS_TOO_LONG_FOR_ANY_TIER` 告警，其间的业务中断是环境的限制（决策 8）

[决策原文](0125-storage-stalls-against-the-election-timeout.md) · 2026-12-05

**状态** 已接受；开源仓库的部分已实施（#552），重启和升级中的停顿不计入（GWKS-790）已实施（#583），企业仓库的三处已实施（企业仓库 !114）；2026-12-06 补充（决策 8）产品负责人 2026-12-06 接受；2026-12-08 补充（决策 9，leader 停顿超过选举超时时交出领导，GWKS-913、GWKS-827）产品负责人 2026-12-08 决定，已实施（#668）

## ADR 0126

只由控制面回答的业务（模型列表与网关鉴权、登录、设置与本地配置、资源目录、key 与令牌、物料写入、插件、升级、体验环境、控制台读与诊断包、Kubernetes 与 Slurm、AI 助手与 MCP、估算、授权）不随「leader 与 agent 之间网络断开」「agent 主机网络抖动」另做高可用保证，38 格记为不适用；其中调用 agent 会话的路由按节点、部署、模型与镜像、诊断各行保证；每条路由归为 `control_plane`、`session_display`、`session` 之一，每个依赖成员归为 `read`、`call`、`none` 之一，由处理函数在包内引用图上的静态检查守护

[决策原文](0126-agent-network-events-outside-control-plane-only-businesses.md) · 2026-12-05

**状态** 已接受（产品负责人 2026-12-06），决策 3 已实施

## ADR 0127

节点间传输（镜像与模型）由协调它的进程或任期持有，持有就是存活，`updated_at` 不再作为存活依据（取代「两分钟内仍有进度则沿用」）；协调者不在时由持有目标节点会话的 server 接手（集群里是 leader）：镜像在重连、停顿检测与手动发起时，模型在任期开始、路由 tick 看到所等节点回来与手动发起时；接手不停原传输，先看结果是否已到，再按原源与限速重新发起，镜像只沿用 id 等于原 transfer id 的接收端，模型以原 id 用条件更新续传；沿用的接收端按进度判断存活，一整个确认等待没有进度即停掉并以新码 `PEER_TRANSFER_INTERRUPTED` 结束；源节点 1 分钟不回来同样以该码结束（镜像 `failed`、模型 `download_required`），可重试；结束了的任期忘掉全部 run、不写也不再开始传输，镜像的会话代际结束时协调者同样不写，唯一的例外是记下源节点对自己副本失败的说法的条件更新（决策 5，2026-12-12 修订，GWKS-1060），它随 server 的会话工作结束（GWKS-778、GWKS-779）

[决策原文](0127-peer-copy-ownership.md) · 2026-12-05

**状态** 已接受（产品负责人 2026-12-07 接受；GWKS-778、GWKS-779），已实施；2026-12-09 修订决策 5（其余结局用别的码，GWKS-1016）已实施；2026-12-10 修订决策 5（目标节点上报的失败与拒绝同样带码，GWKS-1048）提议中，2026-12-11 已实施；2026-12-12 修订决策 5 与决策 6（源节点因自己的副本没能发完时同样带码，记下它的条件更新是决策 6 的例外，GWKS-1060）提议中，随修复实施

## ADR 0128

部署新增带类型的列 `launch_config_changed_at`，带 `restart` 层变化的编辑写入；实例创建早于它且不在退役中即「仍在运行之前的配置」，由推导得出、不落库，经 `outdated_instances` 与实例的 `launch_config_outdated` 下发；实例落后时没有 `restart` 层变化的编辑也提供 `rolling`、`all`，`default_apply` 仍为 `none`；睡眠与唤醒不改变落后判断；迁移不回填（GWKS-740）

[决策原文](0128-unapplied-launch-configuration.md) · 2026-12-07

**状态** 已接受，已实施；2026-12-09 修订：已停止的退役行不算落后

## ADR 0129

部署自己写的容器参数默认不能取得宿主访问：按作者判断，只判断部署自己的 `container_overrides.docker_args` 与 `extra_mounts[].host_path`，模板层（`templates.manage`，平台管理员）与平台加的参数只警告；`docker_args` 拒绝的是参照 Pod Security Baseline 的封闭集合（`--privileged`、`--pid`、`--ipc`/`--uts`/`--userns`/`--cgroupns` 取宿主或其他容器、默认集合之外的 `--cap-add`、`no-new-privileges` 之外的 `--security-opt`、`--device`、`--device-cgroup-rule`、安全集合之外的 `--sysctl`、`--volumes-from`、`--cgroup-parent`、`--cidfile`、`--label-file`），挂载拒绝 `/etc`、`/proc`、`/run`、`/var/lib`、`/opt/gpuworks` 等受保护目录及其上级（按字面判断）；安全设置新增 `container_host_access`（默认关闭，平台管理员可开，管所有调用方）；码 `DOCKER_ARG_HOST_ACCESS_REFUSED`、`MOUNT_HOST_PATH_HOST_ACCESS_REFUSED` 与对应警告，取代 `DOCKER_ARG_PRIVILEGED`、`DOCKER_ARG_SHARED_PID`；已有部署照常运行，编辑可沿用存量项，克隆按新部署判断（GWKS-578）；2026-12-08 修订（GWKS-846）：请求 CDI 设备的注解（`cdi.k8s.io` 前缀，含 nerdctl 的 label）按决策 2 拒绝，其他注解只警告；部署环境变量分档，选卡变量由 agent 覆盖并警告「会被忽略」，NVIDIA 设备开关并入 `container_host_access`，昇腾 `ASCEND_VNPU_SPECS`、`ASCEND_RUNTIME_OPTIONS` 拒绝、`ASCEND_RUNTIME_MOUNTS`、`ASCEND_ALLOW_LINK` 警告；2026-12-15 修订（GWKS-965）：昇腾 `ASCEND_VNPU_SPECS`、`ASCEND_RUNTIME_OPTIONS` 在启动配置未写时不再写空值，模板或部署写的空值在组装启动配置时丢弃，镜像自带值保留

[决策原文](0129-container-host-access-refused-by-default.md) · 2026-12-07

**状态** 已接受，已实施

## ADR 0130

内置模板默认用官方 runner；只有模型首发镜像（官方无等价档、由引擎上游/芯片厂商/模型发布方发布、内容钉死）可以例外，例外按 digest 登记在 `seed/upstream_images.yaml` 并写 `migrate_when`（runner 档文法前缀），官方档进目录即迁移，由种子测试强制；公网可拉取对所有模板镜像生效，门禁扩到 `*.alibaba-inc.com`；不设总数预算，清单即棘轮（GWKS-474）

[决策原文](0130-template-images-outside-the-runner-line.md) · 2026-12-07

**状态** 提议中；2026-12-07 修订：条目可以在 digest 前保留上游 tag

## ADR 0131

整台服务端可以只禁止增长：`PlatformLimit.Growth` 在完整可用时拒绝一张逐条点名的增长写入清单（新建、克隆、启动、重启部署与副本，扩容与调大副本数或卡数的编辑，重试单元，驱逐，恢复调度，添加与接入节点及接入材料，云主机租用与改规格），其余写入照常；三条由处理函数与存储比较；`automation` 受限时跳过定时扩容、锁定时跳过定时唤醒；全部写入路由钉住增长判定；控制台清单 `access: "growth_refused"`

[决策原文](0131-growth-refused-platform-limit.md) · 2026-12-07

**状态** 已接受，已实施；2026-12-11 修订：从未接入过的节点，首次连接是增长，在握手里被拒

## ADR 0132

模型目录登记由 server 按 agent `model.inspect_dir` 报告的事实判定；`force` 按拒绝清单放行（只拒空目录与未完成的下载），拒绝时以 `forceable` 告诉控制台能否强制；越过的发现不落库，只随响应返回并记 server 日志；删除登记或导入的目录前经能检查的 agent 重新检查，不再是一个完整模型时只删记录、保留文件，老 agent 要求升级、不删；不保留 `model.register_path`

[决策原文](0132-model-directory-admission-decided-by-server.md) · 2026-12-07

**状态** 提议中

## ADR 0133

每条写路由登记影响等级（`read`/`recoverable`/`irreversible`）；平台令牌增加 `recoverable` 范围，`read` 令牌可调预演；助手以 `call_api` 读与预演、`change_api` 改，四种权限模式（`read_only`/`confirm`/`auto_recoverable`/`auto_all`），待确认的改动由控制台带回 `confirm_actions` 无状态确认；凭据、账号、安全与平台自身的写操作保留给控制台；MCP 按令牌范围列出 `change_api`

[决策原文](0133-assistant-and-token-changes-by-effect.md) · 2026-12-07

**状态** 已接受；补充（2026-12-09，GWKS-1020：终端只接受登录会话，交出接入令牌的 GET 记为不可恢复，带凭据的字段按 Offers 投影）已接受；补充（2026-12-10，GWKS-1021：动作的影响等级逐条登记、不低于其路由，只读与可恢复令牌不再被提供八个不可恢复的动作）已接受

## ADR 0134

数据库的表结构是迁移标记（版本号加名字）的集合：库的标记都是程序的迁移、程序还有没执行的（不论在哪个位置）即落后，按集合补上；集群升级的位置带标记摘要；`gpuworks database-migrations` 打印核心与各扩展模块的版本列表和摘要，发布索引增加 `database_migrations`，`downgrades_schema` 按列表判断；集群升级命令比较两个 server 的摘要，说不清时按「未知」处理、偏向有迁移，不当作不变（GWKS-940）

[决策原文](0134-schema-is-the-set-of-migration-markers.md) · 2026-12-08

**状态** 提议中

## ADR 0135

账号有可选的显示名 `users.display_name`：不唯一、不参与任何身份判断，管理员、身份连接器（`accounts.Profile.DisplayName`，建号与 `Upsert` 时写，管理员受保护）与未链接外部身份的本人可写，`dto.User` 与 `/auth/me` 带它；连接器可以以 `Accounts().OutcomeWithoutProvisioning` 加 `Host.FinishSignIn` 只为已链接的身份完成登录，没有链接时以 `IDENTITY_NOT_PROVISIONED` 拒绝、不建账号，供可用性只读时使用

[决策原文](0135-account-display-name-and-sign-in-without-provisioning.md) · 2026-12-07

**状态** 提议中

## ADR 0136

非默认租户的账号由核心路由管理（建号、设角色、重置密码），平台管理员在 `/users…` 上用 `?tenant_id=` 作用于各租户；登录页按路径 slug 确定租户，落点由连接器工单的租户决定；租户只停用不删除，slug 不可改；`host.accounts` 只增不改；扩展路由在声明范围之前一律是平台范围；0094 决策 7.4 的三条检查：维护命令查标记、独立库按 `tenancy` 版本比较（`DATA_FILE_AHEAD_OF_DATABASE`）、换二进制用 `SERVER_RELEASE_TOO_OLD_FOR_DATA` 拒绝 v26.12.0 之前；修订 0094 决策 8、9 的三处；模块经 `Host` 只读租户；平台管理员经 `tenants.manage` 建租户与改名，能建几个由 `tenant_capacity@1`（只由编译模块推送）决定，没有一方设定时只允许默认租户（409 `TENANT_CAPACITY_NOT_SET`），控制台的租户菜单与账号菜单里的租户按清单的 `tenants_available` 与 `tenant_shown` 显示（2026-12-13）

[决策原文](0136-tenant-accounts-sign-in-and-compatibility.md) · 2026-12-08

**状态** 已接受，决策 1、2、7、8、10、11 已实施；决策 11.4、11.7 于 2026-12-13 修订，11.8 到 11.10 同日新增

## ADR 0137

成员关系与集群代际：更换控制面成员先加后删、全程不少于三个投票成员，不做永久缩容（`--force` 只用于救灾），被移除成员停服务、数据目录保留并标记；成员关系、角色与准入只经 `MembershipChange` 改动，先从数据库成员中移除再吊销准入，可重复执行（预算 `cluster_membership_mutations_outside_change`）。加入时：对端回 404 是「没有应答」（子原因 `holds_no_copy`、`serves_no_route`），不投票；探测容忍不应答的成员，只要投票成员的多数应答；在三个投票成员旁当 spare 满 10 秒即算加入完成；没完成就退出的加入先放弃投票角色（GWKS-453）。恢复写入新的集群代际（`cluster_identities.generation`，迁移 311，加成员身份的 `generation`）；成员在开放业务之前的资格确认里经注册监听器的 `POST /_cluster/generation` 互问代际，看到同一集群 ID 下更高代际的成员锁存判定，以 `cluster_data_superseded`（`CLUSTER_DATA_SUPERSEDED`）关闭业务；旧数据目录上的成员可以选出 leader，但不对外服务；问不到任何代际更高的成员时察觉不到，入口按代际选成员是企业版的后续单；移除、更换与列出成员是 enrollment 监听上的管理路由，吊销在运行中对新握手生效、等每个成员确认（`revocation_undelivered`）；被移除成员的旧目录由 raft 投票规则挡住（`RetiredByVoteRule`），从拷贝或快照启动是禁止的运维操作（GWKS-933、GWKS-997、GWKS-1009、GWKS-1010）

[决策原文](0137-membership-and-cluster-generation.md) · 2026-12-09

**状态** 已接受；2026-12-10 补充（决策 19–24：先导入基准线再进入成员集合，没完成的加入不留在成员集合里，材料多数按投票成员计，更换是带回滚的一次操作，成员关系变更前先提交本任期条目，移除 leader 先交出 leadership；GWKS-1087、GWKS-1011、GWKS-848）提议中

## ADR 0138

每种资源一个按集合写的删除函数 `deleteXsTx(tx, ids, opt)`，单个是一个元素的集合，语句条数与集合大小无关，子资源调自己的集合函数；删除只有「立即」（一个写事务，200/204）与「标记」（根行上的删除中标记，回 202，属主按 `reapChunk` 分块收尾）两种形态，由路由决定、不按数据量切换；任何删除的任何一个事务持写者不超过 100 ms；「仍被使用」统一为 `InUseError`（按种类的可见列表、全租户计数、`deletable_with_*`），判定只在写事务里，通用 409 换成产品码；内存遗忘改为 `NodeDeleted` 订阅方；登记表 `store/deleters.go` 与三个测试、预算 `delete_routes_pending` 守住规则；`model_files(node_id)`、`image_nodes(node_id)` 加索引

[决策原文](0138-one-set-delete-per-resource.md) · 2026-12-08

**状态** 已接受，第 0–4 步已实施，第 9 步部分实施

## ADR 0139

callable 模板可在 `api.routes` 声明自带接口（`name`/`path`/`upstream`/`methods`，`/*` 前缀路由，精确优先、最长前缀次之，不得占用平台路径，只放行声明过的路径）；`api` 段可以只有路由；每个部署另有按路径寻址的地址 `/serve/<服务名>/<路径>`，可达声明的路由与 `/v1`；声明路由上的请求不读不改 body 与回复、照常选副本记账，路由以部署快照为准；`health_probe: responds` 让健康路径回 2xx–4xx 即就绪，只调度到声明 `launch.health_probe_responds` 的 agent；网关只在注册引擎或平台路径上接管 `priority`、`kv_transfer_params`

[决策原文](0139-template-declared-routes-and-deployment-address.md) · 2026-12-10

**状态** 已接受

## ADR 0140

推理模板关注芯片的目录解析、规范键与服务端校验（修订 0009 决策 8）：不放宽内置模板 `gpus` 谓词，短名与不改变谓词结果的别名在静态硬件目录层解析（延续 0009 决策 10–11）；厂商型号提示（多厂商同时命中返回空）、子品牌裁剪与额外匹配维度单一归口于 `internal/accelerator/<vendor>.go`；规范 `ChipKey`（`v1~<vendor>~<b64url>~<cc>~<arch>`）仅将厂商的额外匹配维度入键以对齐上报 `ArchID` 的国产实测卡，`v26.11`/`v26.12` 旧键经服务端迁移并在 `v26.14` 后退场；`GET /api/v1/inference-templates/chips/resolve` 仅作只读规划，校验规则归服务端且 7 个字段错误码在 `internal/server/messages` 声明（0067）

[决策原文](0140-watched-chips-and-catalog-resolution.md) · 2026-12-10

**状态** 提议中

## ADR 0143

多因子登录：方法清单只在叶子包 `mfa` 定义（今天只有 TOTP），`mfa_factors` 是「账号有哪些因子」的唯一事实，方法材料（TOTP 密钥加密存储、最后接受的步长）放各自的表；绑定了因子的账号密码正确后不建会话，返回一次性登录票据，`POST /api/v1/auth/login/mfa` 带票据与验证码完成登录；绑定与解绑要当前密码；管理员可重置别人的因子，`reset-password` 一并清除

[决策原文](0143-multi-factor-sign-in.md) · 2026-12-13

**状态** 已接受

## ADR 0144

推理档位按整体保存多机布局与 PD 策略

[决策原文](0144-template-layout-storage.md) · 2026-12-14

**状态** 提议中

## ADR 0147

集群此刻不能服务一个请求时只有一种答复 `messages.Refusal`，只表示「什么也没运行」：成员回 503（带码的 JSON 正文加 `retry`，可重试时带 `Retry-After`）只在请求没有运行时，可能已经运行的失败是 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN`，按请求的写入台账判定；码只在集群边界产生，业务处理器不翻译集群错误；业务请求在工作开始之前的等待不超过 W = 5 s；只读事务不排写入名额，数据库客户端的等待随调用方结束并跟随领导边沿；节点会话只有一个判定、一个时钟；长连接流在失去领导时结束，控制台只有一个由服务端数据驱动的重连策略；安装命令会重试

[决策原文](0147-one-cluster-refusal-and-console-reconnect.md) · 2026-12-10

**状态** 提议中

## ADR 0148

关键文件分两档：信任根（主密钥、成员身份与传输、SSH 主机密钥、agent 覆盖）照旧进已发布清单与资格确认，否定结论关闭成员，主密钥与成员身份的字节不出本成员；数据档（目录包、运行时资产、离线镜像、评测输入与明细、模型图标、批处理文件）不进清单与资格确认，资格确认不再读消费方的表；缺字节的成员按复制库推出的应有集合先从本机副本、再从持有者取回（目录包按包摘要），消费方取不到时这一次请求回可重试的 503 `MATERIAL_NOT_ON_THIS_MEMBER`（评测为 `BENCHMARK_TOKENIZER_UNAVAILABLE`），缺口只作信息显示、不进就绪结论；一轮中被改写的文件是待复制，传输策略是不复制、由写入方守卫的信任根；资格确认当场取回缺的清单；接收方中断时回 `MATERIAL_TRANSFER_INTERRUPTED`；收窄 ADR 0095 决策 1–3、5–8、12–17，ADR 0109 决策 17，ADR 0115，ADR 0120 决策 2.3、7.2，ADR 0137 决策 9（GWKS-1105、1107、1098、869、1092、884、941、1094、741、1055）

[决策原文](0148-data-materials-degrade-trust-roots-close.md) · 2026-12-10

**状态** 提议中；决策 1–4 部分实施（2026-12-14）；目前没有产品路径写离线镜像文件；写入方登记数据类新文件之前，全员在线时新文件最多两个完整同步到齐，登记后为一个

## ADR 0151

集群里每个构建一次与每个数据库一次的启动步骤归 leader

[决策原文](0151-start-steps-in-a-cluster.md) · 2026-12-16

**状态** 已接受（产品负责人 2026-12-17）

## ADR 0153

访问地址是一条复制的平台设置（`access_address`，只存 URL，管理员可改），保存前核对：可解析、不是成员自己的监听、成员版本一致、经它三次拿到本集群就绪成员签名的入口证明（`GET /api/v1/entry-proof`，回成员公钥与签名、不回证书）、落在成员上时恰好一个持有者，不通过回 409 逐项码；明文 `http` 只迁移本来就走明文的 agent，`https` 永不降为 `http`；控制台按 agent、控制台、网关三个功能分别预填；agent 经 `Registered` 与 `access.address` 收到期望地址与钉扎集合，先钉扎 TLS、经当前会话让 server 校验证明，之后才带令牌试拨并改写配置、重连，迁移记录存在 `access-address.json`，10 分钟确认期内登记不上、其后 10 分钟内旧地址可用才退回，退回有上限与退避，在线节点每秒至多 20 个；Kubernetes 与 Slurm 条目随之改写，产品管理的 Kubernetes 条目在试拨通过后自动重新应用清单，云账户的 Slurm 条目自动重新运行 setup；入口健康检查按 readyz 的回答分就绪、应答（带 `X-Gpuworks-Refusal` 的非持久拒绝 503，业务库读取不可用时也带 `business_reads_unavailable`）、无应答三类，参考 HAProxy（2.2 及以上）用 backup 服务器（GWKS-987）；成员之间的 9001、9002、9443 从不经访问地址；修订 0025 决策 1、2，0051 决策 2，0109 决策 4、10、14

[决策原文](0153-access-address-is-a-replicated-setting.md) · 2026-12-09

**状态** 已接受（产品负责人 2026-12-17；产品决定已于 2026-12-09 定）

## ADR 0154

成员注册监听增加机制中立的关闭态扩展通道（`POST /_cluster/x/<module>` 有界问答与 `POST /_cluster/x/<module>/stream` 单并发槽独立超时流式应答），通过 `app.ClosedMemberAnswerer` 与 `app.ClosedMemberStreamer` 可选模块接口提供，以集群 CA 与本机 `transport_policy.json` 验权、不依赖数据库主节点与开放业务，并在 `internal/server/app` 导出钉扎集群 CA 与对端公钥指纹的独立进程客户端（`AskClosedMember`、`StreamClosedMember`、`ClusterUpgradeStepOnPeer`、`DiscoverClusterPeers`）

[决策原文](0154-closed-member-extension-channel.md) · 2026-12-18

**状态** 已接受

## ADR 0155

控制面集群观测数据库（`metrics.db`、`logs.db`、`ux.db`、`stats.db`）的持久化与备份恢复：第一层采用按来源隔离的影子库（`obs-replicas/<origin>/`）环形双副本增量游标同步与仅回退扇出读取（在线成员应答时零重复计数），第二层 `stats.db` 保留在成员本地并在恢复与补齐时确定性合并；集群备份升级为默认开启的 v2 归档（`--exclude-observability` 可关闭，默认 4 GiB 上限，优先级 `stats` → `ux` → `metrics` → `logs`），通过注册监听 `POST /_cluster/observability/snapshot` 执行带磁盘余量检查的在线 `VACUUM INTO`，缺失项以非致命 `MissingObservability` 记录；恢复时本成员回主库、他成员落 `obs-replicas/`、`stats.db` 合并、`readyDataFiles` 同步检查副本 `ux.db`；副本存储余量严格从属于 dqlite 与主库（修订 0120 决策 4.1）

[决策原文](0155-observability-durability-and-backup.md) · 2026-12-19

**状态** 已接受

## ADR 0156

控制面持久化采用单机 SQLite（`glebarez/sqlite` + GORM）与集群 dqlite（`gpuworks-dqlite` 辅助进程 + 纯 Go 客户端），观测与长期分析数据留在独立本地 SQLite 库；通过窄消费接口、零 `*gorm.DB` 泄漏（`store_db_accessor_callers = 0`）、类型化列与不透明 JSON 快照（0032）、租户句柄（0094）与显式迁移集合（0134）保持可替换性，并约定触发外部 RDBMS 后端设计的退出条件

[决策原文](0156-sqlite-gorm-and-dqlite-persistence.md) · 2026-12-21

**状态** 已接受

## ADR 0157

当前阶段维持单一 `server` 静态二进制承载控制面、推理网关与内嵌 Web 控制台；通过 `proxy/plane` 接口接缝（`proxy_store_handle_refs = 0`、`proxy_bus_hub_imports = 0`、`proxy_adapter_refs = 0`）、纯数据路由快照（`proxy_store_type_files` 归零）、双通道数据面隔离（0024、0064、0096）、凭据/观测隔离与薄组合根（`app_prod_lines` 硬上限）保持可拆分性，并约定拆出独立推理数据面进程的退出条件

[决策原文](0157-single-server-binary-and-data-plane-separation.md) · 2026-12-21

**状态** 已接受

## ADR 0158

前端 Web 控制台以 Zeron + `ui-kit/` 封装层逐步退场存量 `antd`；通过前端不做业务判断、`ui_antd_import_files` 与 `ui/antd-inventory.json` 逐文件硬棘轮、测试改用可见语义/角色/`data-testid` 并新增 `ui_test_ant_selectors` 硬棘轮、共享构件必测（`ui_untested_shared_files = 0`）与扩展 SDK 边界（`ee_ui_internal_imports = 0`）守住组件库隔离，并约定 `antd` 清零收尾及底层组件库替换的退出条件

[决策原文](0158-frontend-ui-component-kit-isolation.md) · 2026-12-21

**状态** 已接受

## 编号沿革

说明：0012–0014 原分别与 0004、0004、0006 撞号，2026-09-03 整理时按创建顺序重新编号；历史提交信息与 MR 描述中的旧编号不再准确。原 0024（节点网络对象）同理，因与数据面 lane 的 0024 撞号，2026-09-30 改为 0030；此前引用「ADR 0024」指网络对象的文字已随之更新，`CLAUDE.md` 与 `todo.md` 中的「ADR 0024」指数据面 lane。2026-12-13 撤回了提议中的 0141（server 失守时节点守住自己的边界）与 0142（管理面的访问收紧），两份作为待办设计移出 ADR 目录，推进时另取新编号；0142 关于 TOTP 的决策 3 与 6 由 0143 取代。0141、0142 号不再使用。
