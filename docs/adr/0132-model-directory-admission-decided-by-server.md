# ADR 0132: 模型目录登记由 server 按 agent 报告的事实判定，force 按拒绝清单放行，越过的发现只记日志，删除登记目录前重新检查，不保留 `model.register_path`

日期：2026-12-07 · 状态：提议中（GWKS-199）

## 背景

登记节点上已有的模型目录有三个入口：`POST /api/v1/models/local`、`POST /api/v1/models/{id}/register-path` 与共享存储的 `POST /api/v1/storages/{id}/import`。此前由 agent 的 `model.register_path` 一次完成检查与判定：识别出恰好一个完整模型入口、目录可读、没有未完成的下载时返回路径、大小与元数据，否则返回一段英文错误。server 对不支持它的老 agent 另有一条回退路径，经 `fs.read_file` 读 `config.json` 与 README。

GWKS-199 遇到识别规则误判的目录：Qwen-Image 这类 pipeline 的组件类在 GPUWorks 里没有校验契约，目录本身完好，却登记不了，运维也没有任何绕过方式。识别规则还会继续变化，每次误判都要等一个新版本才能登记。

同时，登记进来的目录在删除时被整目录删除（agent 的 `rpcModelEvict`，共享存储的 `storage.remove`），删除代码不区分目录是 GPUWorks 下载的还是运维登记的。

## 决策

1. **agent 只报告事实。** 新 RPC `model.inspect_dir` 返回 `modelmetadata.DirInspection`：路径、大小、识别报告与每条发现（`check`、`path`、`detail`）。目录内容有问题时它照样返回，只在目录不能检查时（不存在、不是目录、在指定的存储外）返回错误。
2. **server 判定。** 三个入口都经 `admitModelDir` 判定：不带 `force` 时只登记完整的目录（恰好一个完整的模型入口、目录非空、没有未完成的下载），否则返回 `MODEL_DIRECTORY_REJECTED`，参数 `findings` 列出全部发现，`forceable` 说明带 `force` 重试能否登记。控制台只在 `forceable` 为 true 时提供强制登记。
3. **force 按拒绝清单放行。** 带 `force` 时，只有 `forceRefuses` 列出的检查仍然拒绝：空目录（`empty_model_directory`）、未完成的下载（`unfinished_download`）和已知属于另一模型的组件（`model_component`）。其余发现，包括这个版本还不认识的检查，都作为警告放行。一个检查只在满足下列条件之一时加入清单：运维不需要 GPUWorks 改动就能在目录里消除它（删掉残留的 `.part`），或者越过它登记永远没有意义（目录里没有字节），或者该目录已由另一个模型拥有。
4. **越过的发现不落库。** 发现随登记响应返回（`registration_findings`），server 日志记一条 warn，写明节点、路径与越过的检查。越过了发现的登记不改写模型已有的元数据。目录本身完整时，带不带 `force` 结果相同。
5. **删除登记或导入的目录前重新检查。** 两个删除入口（`DELETE /api/v1/models/{id}/nodes/{uuid}`、`DELETE /api/v1/models/{id}/storages/{storage_id}`）对登记或导入来的、仍在磁盘上的目录先调 `model.inspect_dir`：仍是一个完整模型时照旧删除；不是时只删记录、保留文件，响应带 `files_kept: true`；目录已不在时只删记录（agent 以 `PATH_NOT_FOUND` 回答）；检查失败时返回 409，什么都不删。GPUWorks 自己写下的目录（下载、复制、缓存）不检查。本地检查保留所选存储根下的父模型上下文。共享存储上的检查与删除经同一个能检查的在线写节点；不支持 `model.inspect_dir` 的老 agent 判断不了目录归谁，所以节点或共享存储的写节点都是老 agent 时返回 409 `AGENT_UPGRADE_REQUIRED`，什么都不删：共享存储的导入与删除可能经不同节点，agent 也可能被回滚，「老 agent 不可能接受过强制登记」并不成立。
6. **不保留 `model.register_path`。** 新 server 遇到老 agent 时以 `AGENT_UPGRADE_REQUIRED` 要求升级，不再回退到读文件。新 agent 不再响应 `model.register_path`。

## 取舍

- **拒绝清单，而不是放行清单**：force 是给识别规则出错时用的。放行清单要为每一种新的误判改一次代码、发一个版本，正好失去了绕过的意义。代价是真正缺文件的目录（例如索引里列了却缺的分片）也能强制登记，缺的东西作为警告列出，部署时由引擎报错。
- **判定放在 server**：识别规则变化频繁，规则在 server 上只需升级一处；agent 报告的事实（有哪些文件、识别出什么）比规则稳定。代价是多一个 RPC，以及登记要求 agent 升级。
- **发现不落库**：按「新增持久化事实必须谨慎」，越过的发现只在响应与日志里。需要在模型详情里长期显示时另行决定。
- **删除前重新检查，而不是所有登记目录都只删记录**：普通登记的完整模型删除行为不变。代价是删除登记目录时多一次 RPC，强制登记的上级目录 GPUWorks 不会再删，要运维自己清理。边界：上级目录的根下直接放着一个模型的文件、子目录里还有别的模型时，检查结果是完整，删除时照旧删整个目录；这种目录不带 `force` 也能登记，是存量情形，目录之间的归属与重叠另行处理。只在子目录里放模型的上级目录（一个或多个）、HF cache 根目录都检查为不完整，删除时保留文件。检查与删除是两次 RPC，其间新放进目录的内容随目录一起删除。另一个代价：节点仍是老 agent 时，登记或导入来的目录要先升级 agent 才能删除文件。
- **不按 [ADR 0122](0122-compat-code-support-window.md) 保留 `model.register_path`**：只有比 agent 老的 server 才会调用它。[升级与版本兼容](../how-to/upgrade-and-compatibility.md#版本不一致时会怎样)对「老 server + 新 agent」要求先升级 server，计算节点页把高于 server 的 agent 标为「待对齐」，控制台的 agent 升级以 server 的版本为目标。保留它就要在 agent 里留着旧的单入口判定，等于登记规则在 agent 里还有一份副本，正是决策 1、2 要去掉的。ADR 0122 仍是提议中，它的登记文件与检查还没有实施。代价是 server 回滚期间，老 server 对新 agent 的登记以「未知方法」失败，直到 agent 对齐。

## 验证

- `TestAdmissionByMode`：同一组目录在两种模式下的判定，含这个版本不认识的检查；`forceable` 与带 `force` 的判定一致。
- `TestForceRefusesWhatItsListNames`：往 `forceRefuses` 加一项就足以让带 `force` 的登记拒绝它。
- `TestEntryPointsAdmitThroughTheDirectoryCheck`：三个入口都只检查一次、按同一判定登记或拒绝，拒绝时不写记录。
- `TestForcedRegistrationKeepsExistingMetadata`：越过发现的登记不改写已有元数据。
- `TestInspectingWithAnOlderAgentAsksForAnUpgrade`：老 agent 返回 `AGENT_UPGRADE_REQUIRED`。
- 删除：登记或导入的目录检查结果不完整时不调删除 RPC、记录删除且 `files_kept` 为 true；完整时照旧删除；下载来的目录不检查；老 agent 照旧删除；检查失败时 409 且不删记录。
- `TestForceRegistrationThroughRealAgent`（真实 agent）：强制登记与拒绝；强制登记一个装着两个模型的上级目录后删除，目录与其中文件都还在。
