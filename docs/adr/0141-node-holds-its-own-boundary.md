# ADR 0141: server 失守时节点守住自己的边界：签名的 agent、节点本地策略、收窄的平台钥与可作废的凭据

日期：2026-12-11 · 状态：提议中（修订 [ADR 0035](0035-platform-ssh-key.md) 的轮换与「写入失败才保存凭据」、[ADR 0051](0051-agent-launch-configuration-file.md) 决策 2 的唯一写入方；在 [ADR 0129](0129-container-host-access-refused-by-default.md) 的 server 侧判断之外加一道 agent 侧判断；复用 [ADR 0040](0040-signed-multi-source-distribution.md) 的签名信封；批量动作按[批量操作的实现规则](../dev/batch-operations.md)）

## 背景

今天 agent 无条件信任 server：server 发来的任何指令，agent 都以自己的身份执行，而 systemd 下 agent 是 root。所以 server 主机一旦被拿到 root，全部节点的 root 也就一起丢了，并且在节点上看起来就是平台的正常运维。server 进程里能加的防护（二次验证、来源网段、审计表）都挡不住这种情况：已经是 root 的人可以直接改库、换 server 二进制，或者执行 `gpuworks reset-password`。

对 `github/master`（989cd960）逐条核对 server→agent 的入口后，下列能力在 agent 侧**没有任何检查**（行号见实现 PR 的审计记录）：

- **宿主机代码执行。**
  - 主机终端：`terminal` 流以 agent 的用户起 `/bin/bash -l`（`agent/terminal/session.go`）。会话策略只在 server 上（`TerminalSettings`）。
  - agent 升级：推送路径只核对 server 自己通告的 sha256（`agent/conn/upgrade.go` 的 `receiveBinary`），并且在替换之前就以 root 执行新二进制的 `version`；拉取路径下载 `/dl/<name>` 后执行 `smoke`。两条路径都没有签名。
  - 容器启动：`docker_args` 原样传给 docker、nerdctl 和 kube（`--privileged`、`--pid=host`、`--cap-add`、`-v /:/host` 都会被执行；agent 只剔除 `--gpus`、`--runtime` 和已授予的 `--device`）。`Mounts[].Source` 与 `ModelPath` 接受任意宿主路径，可读写。`HostNetwork` 让容器里的 root 直接连宿主机的回环服务。ADR 0129 的拒绝只在 server 的部署层做。
  - macOS 的 `hostproc` 直接把入口作为宿主进程运行（agent 以 LaunchDaemon 运行时就是 root）；udocker 用不了专用用户时退回 agent 自己的用户。
- **任意宿主文件读。** `fs.read_file`（512 KiB）、`fs.list`、`fs.stat`、`file.large_read`（64 MiB）、`model.read`（跟随符号链接）、`image.load_path`、`model.sync.send` 的源路径，都接受任意绝对路径。节点 token 所在的 `<state>/gpuworks-agent.conf`、`/etc/shadow`、SSH 私钥都能读到。
- **任意宿主写与删除。** `model.write` 的目标目录、`ModelFiles.Path` 都接受绝对路径（`agent/app/storagepath.go` 的 `resolveStorageTarget`）。server 设定的 `ModelsRoot` 与存储根也会成为 `model.evict` 的合法范围（`ModelsRoot=/` 之后删 `/etc` 能通过检查，判断只做 `filepath.Clean` 与前缀比较，不解析符号链接）。NFS 存储挂载 server 指定的导出到任意路径，不带 `nosuid`，存储路径的黑名单只在 server 上。
- **网络跳板与改写节点配置。** `tunnel` 拨 server 给的任意 `host:port`（`agent/conn/streams.go` 的 `handleTunnel`）；`bench.probe`、`net.probe`、`image.load_url`、`source.probe`、`model.sync.send` 也连 server 指定的地址，包括本机回环、链路本地与云元数据地址。server 下发的拉取代理被写进 `/etc/systemd/system/docker.service.d` 的 drop-in。
- **容器终端**进入的是 server 指定的任意容器 ID，不限于 gpuworks 自己的容器。

server 侧还有三处让失守的后果更难收拾：

- 平台 SSH 公钥写入节点时不带任何选项（`provision/sshauth.go` 的 `authorizeKeyScript`），持有私钥的人从任何地址都能得到完整的 shell。轮换（`POST /api/v1/ssh-key/rotate`）只换 server 那一行，节点上的旧公钥仍然有效（ADR 0035「权衡与后果」）。
- 写平台公钥失败时，server 回退保存用户给的密码或私钥（ADR 0035）。用口令登录得到的是完整的 shell，节点侧的任何约束都管不到它。
- 节点 token 明文保存在 `nodes.token`；server_dial 的 HMAC 密钥就是库里的 `TokenHash`（`proto.ServerDialNodeSecret`），所以拿到库的人可以从任何机器直接控制 server_dial 节点。现在没有一次性作废这些凭据的办法。

已有可复用的设施：ADR 0040 的签名信封（`internal/server/distribution/envelope.go`）；ADR 0051 的节点配置文件，只有本机的 `gpuworks-agent configure` 写；ADR 0129 的宿主访问分类器（`internal/server/deploy/host_access.go`）与按厂商声明的环境变量分档（`internal/accelerator`）。

## 决策

**目标与范围。** 目标不是「server 失守了集群也安全」：调度器失守，就一定能在 GPU 上跑负载，容器里的计算无法阻止。目标是四条：

- 拿不到节点宿主机 root；
- 不能冒充平台的合法运维；
- 节点上留下 server 改不了的记录；
- 事后凭据能全部作废。

做法是把信任锚放到 server 改不了的地方：节点上、发布签名上。

这四条只对**由安装脚本或 SSH 纳管装在宿主机上的 agent**（systemd、nohup、launchd）成立。下列节点不在保护范围内，节点页标出「不在节点边界保护范围内」，它们上报的策略摘要不显示为 `strict`：

- Kubernetes 节点：agent 是带 hostPID、hostPath 的特权 DaemonSet，server 持有清单与托管集群的 kubeconfig，能直接改镜像和状态目录；
- 云厂商租用的节点：server 持有的云厂商密钥能给实例挂 SSH 钥、重置密码（ADR 0035 的云厂商规则）。

1. **agent 只执行发布流水线签名的二进制。**
   - **流水线。** 新增一个 agent 构建 job，一次构建全部 `os/arch` 的 agent；随后一个在受保护环境（GitHub `distribution`，GitLab 的受保护发布 job）里运行的签名 job，签一份 **agent 清单**：版本、构建时刻，以及每个 `os/arch` 的 sha256 与大小；四个 server 构建 job 取用同一批 agent 与清单信封并内嵌。`.github/workflows/release.yml` 与 `.gitlab-ci.yml` 的 `.release-build` 同样改。
   - **两把钥、两个环境。** nightly 与 release 分开：release 钥放在只允许 `v*` tag 的受保护环境（GitHub 新建 `distribution-release`，GitLab 用受保护 tag 的发布 job），nightly 钥放在允许 master 的环境，所以 master 上的任何运行都签不出正式版。release 构建的 agent 只信 release 钥；nightly 构建的 agent 信 nightly 钥与 release 钥，所以 nightly 节点能升到正式版，正式节点不会被签过名的预览版替换。两把钥都与 ADR 0040 的目录签名钥分开，可以独立轮换。
   - **叶子包。** 信封格式与验签从 `internal/server/distribution` 移到叶子包 `internal/distsig`，server 与 agent 共用（agent 不依赖 server）。可信公钥表也在这个叶子包里，按渠道区分。
   - **验签在执行之前。** 流水线构建的 agent 带构建标记 `version.AgentTrust`（`release` 或 `nightly`，ldflags 注入）。推送与拉取两条升级路径都要求随二进制附上清单信封，并且**在文件设为可执行、被执行（`version`、`smoke`）之前**完成：验签，核对本机 `os/arch` 的 sha256 与大小。缺信封、验签失败、不在清单里，都拒绝替换并删除临时文件（`AGENT_BINARY_UNSIGNED`、`AGENT_BINARY_SIGNATURE_INVALID`、`AGENT_BINARY_NOT_IN_MANIFEST`），原 agent 继续运行并上报。
   - **防回退，下限在节点上、只升不降。** 下限记在 `<state>/agent-version-floor`（与策略文件分开，所有档位都有，属主是 agent 的用户），是这台节点接受的最低（版本、构建时刻）。比较按 ADR 0040 的规则：先比发布线与版本，nightly 的短提交号按构建时刻排序。agent 在自己确认启动成功（升级后注册成功、不再本地回退）之后，把它抬到自己的版本；低于它的推送与拉取以 `AGENT_BINARY_BELOW_TRUST_FLOOR` 拒绝。只有在节点上执行 `gpuworks-agent policy lower-floor <版本>` 才能降低。`strict` 下状态目录不在数据根内，server 写不到这个文件；`permissive` 下 server 本来就能写任意文件，下限只是防误操作。agent 另编进一个下限：第一个同时带决策 1 至 5 全部执行的发布（实施状态第 5 步完成时的版本），在那之前发布的签名 agent 不能推到已经越过它的节点上。
   - 本地与 PR CI 的构建不带 `AgentTrust`，行为与今天相同。它们在 hello 里上报 `trust: unsigned`，节点页标「开发构建，未验签」。流水线外的构建没有签名，server 推不进一个签过名的开发构建，所以这条豁免不能被用来绕过验签。
   - 首次安装是运维发起的，信任从安装那一刻开始，不在本 ADR 的保护范围内。

2. **节点本地策略：server 改不了的边界由节点自己执行。**
   - 策略文件 `<state>/gpuworks-agent-policy.conf`，属主是 agent 的用户（systemd 安装下为 root）、权限 `0600`，`KEY=value` 逐行，读写、校验与默认值由叶子包 `internal/agentpolicy` 定义一次。唯一的写入方是本机的 `gpuworks-agent policy set|show`（以 root 执行），agent 启动时读它，其余键改完要重启 agent，命令会提示。状态目录不属于、也不能被包含在决策 3 的数据根里，所以 server 经文件类入口写不到它。
   - `PROFILE=strict|permissive`。`permissive` 是长期支持的档位，不是兼容代码（ADR 0122 的支持窗口标记不适用）：它保持今天的能力，只有不影响任何产品流程的几条仍然生效：容器终端只进自己的容器、NFS 强制 `nosuid,nodev`、tunnel 与各类探测不连链路本地与云元数据地址、安全事件日志。文件不存在时按 `permissive`。`strict` 打开下表全部约束。

     | 键 | strict 默认 | 含义 |
     |---|---|---|
     | `HOST_TERMINAL` | `deny` | 是否允许打开主机终端 |
     | `CONTAINER_TERMINAL` | `allow` | 是否允许容器终端；不论取值都只进 agent 自己的容器（决策 5） |
     | `CONTAINER_ALLOW` | `net:host` | `strict` 下对容器宿主访问的例外，只能是分类器认识的项（决策 4） |
     | `DATA_ROOTS` | `<state>/models` | server 可以读、写、删、挂载的宿主目录，冒号分隔（决策 3） |
     | `DATA_ROOTS_WRITABLE` | 空 | 数据根中可以读写挂进容器的子集（决策 3） |
     | `NFS_EXPORTS` | 空（不允许） | server 可以挂载的 NFS 导出，`host:/path` 前缀列表 |
     | `IMAGE_PREFIXES` | 空（不限） | 允许运行的镜像前缀 |
     | `HOST_PROCESS_WORKLOADS` | `deny` | 是否允许以 agent 自己的用户运行的宿主进程负载（`hostproc`，以及 udocker 退回 agent 用户的情形）；`strict` 下 agent 的 euid 为 0 时只能是 `deny`。udocker 以专用的非 root 用户运行时不受这一项约束（见取舍）；负载的用户拥有状态目录时（非 root 的 agent），`policy set` 拒绝 `allow` |
     | `DOCKER_PROXY` | `local` | 拉取代理：`local` 下 agent 不写 docker 的代理 drop-in，节点上已有的 docker 配置原样保留，server 下发的代理被拒绝；`server` 照今天 |
     | `PLATFORM_SSH` | `restricted` | 平台钥在本机的形态：`restricted` 或 `off`（决策 6） |
     
   - agent 在 hello 里上报策略摘要（档位与每个键的取值）。server 只在节点在线时用它展示与预检，不落库；离线节点的预检结果为「未知」，以 agent 执行时的判断为准。
   - 拒绝时报 `NODE_POLICY_DENIED{capability, detail}`，码定义在 `internal/proto`（agent 与 server 共用）。`capability` 是封闭集合：`host_terminal`、`container_terminal`、`container_host_access`、`host_path`、`nfs_export`、`image`、`host_process`、`docker_proxy`、`network_target`、`platform_ssh`、`agent_version`。`detail` 是被拒的值（路径、选项、地址）。放行用的那一行 `gpuworks-agent policy set …` 由 server 生成、作为参数下发，控制台只展示；文档写明：这条建议也来自 server，执行前要自己看清楚放行的是什么。
   - 新装节点的安装脚本写 `PROFILE=strict`；`--policy permissive` 与 `--data-root DIR`（可重复）由运维在安装命令里显式给出。升级上来、没有策略文件的节点按 `permissive` 运行，节点页显示「未设节点策略」，并给出改成 `strict` 的命令。

3. **`strict` 下，server 给的每个宿主路径都必须落在数据根内。**
   - **数据根本身。** `policy set` 拒绝这样的根：等于 `/`；等于或包含状态目录、或下面的受保护目录之一；位于受保护目录之内。受保护目录：`/etc`、`/root`、`/home`、`/usr`、`/bin`、`/sbin`、`/lib`、`/lib32`、`/lib64`、`/libx32`、`/boot`、`/proc`、`/sys`、`/dev`、`/run`、`/var/run`、`/var/lib`，以及状态目录（`<state>/models` 是例外）。此外，根不能等于或包含任何账号的家目录（按 passwd），也不能包含 sshd 的 `AuthorizedKeysFile` 所在的路径：否则 server 能改写登录用户的 `authorized_keys`，把决策 6 收窄的平台钥换回完整 shell。家目录下面的子目录（如 `/home/<用户>/models`）可以作为根；agent 启动时对已设的根重新检查一次。
   - **按文件描述符解析，不先查后用。** agent 打开路径一律从数据根的目录 fd 出发，用 `openat2(RESOLVE_BENEATH)`（根内的符号链接照常解析，如 Hugging Face 缓存的布局；逃出根的被内核拒绝），内核不支持时逐级打开并在每一级核对仍在根内，之后的读、写、删、改名都对拿到的 fd 做。只接受普通文件与目录（`fstat` 判断），设备、FIFO、套接字一律拒绝。
   - **server 给的路径与地址用一个只能由检查构造的类型携带**（`agentpolicy.HostPath`、`agentpolicy.Target`），处理函数拿不到裸字符串。另有棘轮测试枚举全部 RPC、流与期望状态里带路径或地址字段的入口，新入口不经这两个类型就失败（同 `owners_test.go` 的所有者表）。
   - 约束的入口：
     - 读：`fs.read_file`、`fs.list`、`fs.stat`、`file.large_read`、`model.read`、`model.inspect_dir`、`image.load_path`、`image.preview_path`、`model.sync.send`、`image.sync.*` 与 `peer.relay.send` 的源路径、`storage.download`、`storage.scan`；
     - 写与删：`model.write` 的目标、`ModelFiles.Path`、`model.evict`、`model.cache.evict`、`storage.upload` 与解压、`storage.files.{delete,rename,mkdir,list}`、`image.runtime_copy`、`image.runtime_import`；
     - 根本身：server 下发的 `ModelsRoot`、本地存储路径、NFS 挂载点与 `storage.remount`。越界时期望状态的这一项被拒绝并上报，其余照常执行；
     - 容器：`Mounts[].Source`、`ModelPath`。读写的挂载请求只在源位于 `DATA_ROOTS_WRITABLE` 之内时接受，否则以 `NODE_POLICY_DENIED{host_path}` 拒绝（不悄悄改成只读）。所以只有可写子集里，容器才能种下符号链接与设备节点：agent 不把 server 给的路径字符串交给运行时：它按 fd 打开源（同上的解析），把 `/proc/self/fd/<N>` 绑定挂载到一个 root 所有的暂存目录 `/run/gpuworks/mnt/<实例>/<序号>`，再把暂存路径交给 docker、nerdctl；容器删除时卸载。暂存路径上没有容器能写的部件，所以核对与挂载之间不存在可以被换掉的符号链接。agent 自己的设备授予与运行时需要的挂载不经这个判断，因为它们不是 server 给的路径；
     - NFS：导出不在 `NFS_EXPORTS` 里时拒绝；不论档位一律加 `nosuid,nodev`。

4. **`strict` 下，容器参数在 agent 上再判断一次。**
   - ADR 0129 的分类器从 `internal/server/deploy` 移到叶子包 `internal/hostaccess`，server 与 agent 共用。分类范围：ADR 0129 决策 2 的选项、决策 8 中按厂商声明的设备与运行时环境变量档（经 `internal/accelerator`）、请求 CDI 设备的注解与标签（含 `WorkloadSpec.Labels`）、`HostNetwork`、数据根之外的挂载。
   - agent 对**最终的**参数判断，不区分作者：server 声称「这是模板写的」，agent 无法验证。命中且不在 `CONTAINER_ALLOW` 里的拒绝启动。`CONTAINER_ALLOW` 的项写成 `cap:<能力>`、`net:host`、`ipc:host` 等分类器认识的形式。
   - 加速卡已经是带类型的授予（`runtime.DeviceGrant`）。RDMA 今天是 server 追加的 `docker_args`（`deploy/compute_network.go` 的 `--device /dev/infiniband`、`--cap-add IPC_LOCK`、`--ulimit memlock=-1`）；本 ADR 把它改成同样带类型的授予，agent 只在自己探测到 RDMA 设备时接受，所以 `IPC_LOCK` 与 `/dev/infiniband` 不必作为 `CONTAINER_ALLOW` 的例外。server 指定 agent 没有探测到的设备时拒绝。
   - docker、nerdctl 走同一个判断；kube 的判断（privileged pod、hostPID、hostPath）只是纵深防御，kube 节点不在保护范围内。`hostproc` 由 `HOST_PROCESS_WORKLOADS` 决定；udocker 在 `strict` 下只以专用用户运行，用不了专用用户时拒绝而不退回 agent 的用户。
   - 镜像不在 `IMAGE_PREFIXES` 里的拒绝启动（列表为空时不限）。
   - 平台今天对每个部署都用 host 网络（`controller/deployment_launch.go` 固定 `HostNetwork: true`），所以 `strict` 的默认 `CONTAINER_ALLOW` 就是 `net:host`；去掉它，节点上的部署全部起不来。代价见取舍；改成桥接网络加端口映射是后续 ADR 的事，那之后默认值再收紧。
   - 部署在 `strict` 节点上会被拒时（模板带宿主访问参数、读写挂载在可写子集之外等），部署评估提前给出 `NODE_POLICY_DENIED` 与放行命令（决策 2 的预检）。改模板还是在节点上放行，由运维决定。

5. **网络目标、监听与容器终端的约束。**
   - `tunnel`：`strict` 下只连 agent 自己运行的实例发布的地址（本机端口或容器、pod 地址）。
   - `bench.probe`、`net.probe`、`image.load_url`、`source.probe`、`model.sync.send`：`strict` 下不连本机回环（自己实例的端口除外）。
   - 不论档位，以上入口都不连链路本地（`169.254.0.0/16`、`fe80::/10`）与云元数据地址。元数据地址是 `internal/agentpolicy` 里的一张显式清单（`169.254.169.254`、`100.100.100.200`、`fd00:ec2::254` 等），新增云厂商时在那里加。
   - 入站监听（`*.sync.listen`、`net.bench.start`、`rdma.bench.serve`）：`strict` 下只绑节点自己探测到的业务网卡地址，不绑 `0.0.0.0`，时长保持现有上限。
   - 容器终端：不论档位，只进 agent 自己的容器：运行时支持标签的，要带 agent 自己的所有者标签（`runtime/labels.go`）；不支持标签的（udocker），要在 agent 的实例记录里；以 `-` 开头的引用一律拒绝。
   - 节点之间与外网的目标照常允许（跨节点网络测试与模型同步需要它们），所以经节点向同一局域网的横向连接与数据外送仍然可能，见取舍。

6. **平台 SSH 公钥在节点上收窄，只能运行恢复动作。**（修订 ADR 0035）
   - **目标文件。** 平台钥写在纳管时的 SSH 登录用户的 `authorized_keys` 里；sshd 的 `AuthorizedKeysFile` 不是默认值时，按 `sshd -T` 给出的路径。agent 修改它时用 `O_NOFOLLOW` 打开，并核对属主是这个用户、权限不比 `0600` 宽，否则拒绝（`NODE_POLICY_DENIED{platform_ssh}`）。
   - **收窄形式。** `restrict,command="<state>/gpuworks-agent ssh-recover" <公钥> gpuworks@<主机>`；平台设置列了出口地址时，再加 `from="<地址列表>"`。安装结束前，server 在同一个 SSH 会话里写成这个形式。
   - **`ssh-recover`。** 读 `SSH_ORIGINAL_COMMAND`，只认 `probe`（输出 JSON：agent 版本、单元状态、单元所属的 server、是否运行）与 `restart`，其余一律拒绝并写安全事件（决策 9）。登录用户不是 root 时，需要一个 sudoers drop-in，只允许这个用户以 root 执行 `gpuworks-agent ssh-recover-privileged probe` 与 `… restart` 两条命令：新装时由安装脚本写，已装节点由 agent 在 `platform_key.apply` 时写（agent 为 root 时；内容固定、写前 `visudo -c` 校验，这是 agent 对宿主的一处写入，列进安全事件）。用户名不信 server：必须在 passwd 里、合 `[a-z_][a-z0-9_-]*` 的文法，并且就是正在修改的 `authorized_keys` 的属主，否则拒绝，同样写安全事件。agent 不是 root 的节点报告「重启不可用」，恢复只做探测。
   - **带外恢复**对收窄的节点只做探测与重启；需要重装 agent 时，由管理员当场提供凭据，用完即弃（决策 8）。
   - **已装节点的迁移与以后的改动**都经 agent 的 `platform_key.apply`。agent 把自己管理的行记在 `<state>/platform-keys.json`；第一次执行时，用 server 给出的全部已知平台钥本体（`active` 与 `retiring`）在文件里登记匹配的行。之后：
     - 公钥本体是平台钥、但不是确切收窄形式的行，替换成收窄形式（sshd 按第一条匹配的行生效，留着旧行就等于留着完整 shell）；
     - 只能添加收窄形式的行；
     - 只删 `platform-keys.json` 里登记过的行。

     所以失守的 server 经这个动作能得到的，最多就是收窄形式的恢复能力，而它经 agent 通道本来就有；运维自己的钥（不论注释写了什么）它删不掉。
   - `PLATFORM_SSH=off`：agent 删除自己登记的行，并拒绝 `platform_key.apply` 的添加。

7. **轮换闭环。**（修订 ADR 0035）
   - `platform_ssh_keys` 改为每把钥一行：状态（`active`、`retiring`）、创建与停用时刻，私钥仍加密保存。`retiring` 的私钥留着，用于给离线节点收尾。
   - 新表 `platform_key_node_states`：节点、钥、状态（`done`、`pending`、`failed`、`off`）、失败码与参数、更新时刻，`// Ownership: platform.`。这是新增的持久化事实：节点上哪一行是哪一代平台钥，无法从别处推出；节点删除时随之删除。
   - `POST /api/v1/ssh-key/rotate` 与 `PUT /api/v1/ssh-key` 生成或导入新钥后，以异步批次（远端 I/O）对每个在线节点发 `platform_key.apply{add: [新钥], remove: [全部旧钥本体]}`，agent 回报改动后的指纹集合，逐条记进上表。离线节点为 `pending`，上线后自动补做。
   - `GET /api/v1/ssh-key/rotation` 逐节点给出结果。全部节点完成后，`retiring` 的私钥自动删除；管理员也可以显式「放弃旧钥」，此时报告列出仍信任旧钥的节点。
   - 轮换作用于信任这把钥的全部节点，没有「选中几台节点轮换」的语义，所以它不是对一组所选资源的批量操作；逐条结果、部分失败不回滚、码加参数仍按批量操作规则。

8. **server 不再保存节点的 SSH 口令与私钥。**（修订 ADR 0035「写入失败才保存凭据」）
   - 写平台公钥失败时，纳管照常完成（节点靠 agent 管理），节点标为「带外恢复不可用」，并给出授权平台公钥的命令。
   - 已经保存的凭据不自动删除。节点列表与详情标出「已保存口令」（带外恢复接口已有 `has_password`），提供「清除已保存的凭据」动作；需要口令时（首次纳管、重装），口令只在这一次请求里使用。

9. **节点上留下 server 改不了的记录。**
   - agent 把安全事件写进单独的只追加文件 `<state>/security-events.log`（`O_APPEND`，按大小轮转、保留份数固定，不受 `debug.start` 与普通日志量影响），同时作为带 `security_event` 键的日志行进 journald（systemd 下）。`ssh-recover` 经本机 syslog 套接字写。
   - 记录的事件：主机终端与容器终端的打开与关闭（server 给出的用户名与来源地址）；升级的接受与拒绝（版本、sha256、钥 id）；`NODE_POLICY_DENIED`；`platform_key.apply` 的改动；节点 token 轮换；`ssh-recover` 的每次调用；策略文件的修改、版本下限的抬升与降低。
   - server 侧，平台钥的导入、轮换与放弃、节点 token 重签与作废、终端打开，与现有的 `"audit", true` 日志行同样写进进程日志。
   - 文档写明：要防住 server 主机失守，节点与 server 的日志都应转发到外部（journald 或 syslog 转发）。核心不内置 SIEM 外送，留给 ADR 0104 的扩展读取面。

10. **凭据能全部作废。**
    - **节点 token 重签。** `POST /api/v1/nodes/tokens/reissue`（平台管理员），范围按批量操作规则：所选节点 id，或由 server 按筛选条件重新求值的当前结果（带上限与 `expected_total`）；异步批次，逐条返回码加参数。
      - **两阶段：** server 先存待生效的哈希（`nodes.pending_token_hash`，新列；server_dial 节点同时据它算新的 HMAC 密钥），对在线节点发 `node_token.rotate{token}`。agent 只改 `gpuworks-agent.conf` 的 `TOKEN` 一行（ADR 0051 决策 2 唯一写入方之外的第二个写入方），然后以新 token 重连。确认之前 server 同时接受新旧两个；以新 token 认证成功即确认，旧的随之失效。回复丢了也不会把节点锁在外面。
      - **离线节点默认作废：** 批次参数 `offline: invalidate`（默认）立即让旧 token 失效，节点需要重新安装；`offline: reissue_on_reconnect` 在它上线认证成功后再重签。前者是失守之后的默认，因为第一个拿旧 token 连上来的可能就是攻击者。
      - 没有配置文件、token 仍在命令行里的老 agent（ADR 0051 决策 5）不能在线重签，按「作废，需重新安装」逐条报告。
    - **节点 token 不再明文保存。** 迁移清空 `nodes.token`，只留 `TokenHash`；节点详情的「再次复制」改为「重新生成」。今天读它的地方随之改：带外恢复的重装（`recovery/recovery.go`）先重签再带新 token 安装，节点诊断（`app/node_doctor.go`）的连接快照不再含 token。这挡得住只拿到库或备份的人冒充 agent；server_dial 的 HMAC 密钥仍等于 `TokenHash`，对这类节点能作废凭据的是重签。
    - **管理会话与平台 API token：** 「全部作废」动作。推理 API key、云厂商与拉取凭据由文档列为人工轮换项（厂商那边的密钥只能在厂商那边作废）。
    - **`master.key` 不轮换：** 已经拿到 root 的人手里有全部明文，换 `master.key` 作废不了它们；要作废的是凭据本身。
    - 文档新增「server 主机失守后的恢复」，按顺序列出上面的动作。

## 取舍

- **`strict` 会让一部分现有用法需要在节点上显式放行：** 模型放在 `<state>/models` 之外、模板带宿主访问参数、多机推理的 host 网络、NFS 存储、主机终端排障。这是有意的：server 能自己扩大的权限，也就是失守的 server 能扩大的权限。代价是第一次部署时多一步节点操作，由预检与拒绝码给出命令。
- **升级上来的节点保持 `permissive`：** 升级不改变行为，代价是存量节点在运维执行一行命令之前仍然暴露。默认翻转会让升级当天大量部署失败，所以选择提示而不是强制。
- **防回退的下限只升不降：** server 不能再把节点上的 agent 降回去，回滚 agent 要在节点上降低下限。agent 自己在升级未确认时的本地回退不受影响（下限在确认之后才抬升）。
- **首次安装仍信任 server 提供的安装脚本：** 安装由运维发起，且发生在策略存在之前。把首次安装纳入签名链，需要节点在安装前就拿到发布公钥，属于发行方式的改动，不在本 ADR。
- **host 网络的容器能连到宿主机回环上的服务：** 容器在 `strict` 下拿不到 root 与宿主路径，但和宿主机共用网络命名空间，本机只绑 `127.0.0.1` 的服务（数据库、调度器的面板）对它可达。这些服务要自己带认证，或者运维去掉 `net:host`（这时本节点不跑部署）。这一项在平台改用桥接网络之前无法收紧。
- **策略只在 agent 以 root 运行、负载以别的用户运行时成立：** 非 root 的 agent 与它的负载同一个用户时，负载能改写策略文件、下限文件与 `gpuworks-agent.conf`；这种节点本来也没有宿主 root 可守，节点页标出「策略对本节点的负载不成立」。
- **专用用户的 udocker 负载直接运行在宿主上：** 它拿不到 root，但能读宿主上所有人可读的文件、连宿主回环上的服务，与 host 网络的容器同一类剩余风险。
- **第一次登记平台钥时 server 已经失守：** server 可以把运维自己的一把钥列为「已知平台钥」，于是它被收窄或删除，运维被锁在 SSH 外面。这是可恢复的拒绝服务（经控制台或带外登录恢复），不提升权限。
- **局域网横向与数据外送：** 节点之间、节点到外网的连接照常允许，失守的 server 仍可以经节点探测同网段的其他主机，或把数据根里的模型发往别处。限制到「已验证的对端节点」需要节点之间的身份，留给以后。
- **`runtime.restart`、停止实例等动作仍可被滥用为拒绝服务：** 它们不提升权限，调度器失守本来就能停掉负载。
- **server_dial 的密钥仍由 server 持有：** 换成 agent 自己持有的 ed25519 身份，server 只存公钥，才能让「拿到库」不再等于「能直连 server_dial 节点」。这改变连接协议，留给后续 ADR。

## 后果

- 新码：`AGENT_BINARY_UNSIGNED`、`AGENT_BINARY_SIGNATURE_INVALID`、`AGENT_BINARY_NOT_IN_MANIFEST`、`AGENT_BINARY_BELOW_TRUST_FLOOR`、`NODE_POLICY_DENIED`（以上在 `internal/proto`），`PLATFORM_KEY_ROTATION_PENDING`、`NODE_TOKEN_REISSUE_PENDING`，各带 en/zh 文案。
- 新叶子包：`internal/distsig`、`internal/agentpolicy`、`internal/hostaccess`，由 `make check-architecture` 守护：它们不依赖 server，也不依赖 agent。
- 新的 agent 动作 `platform_key.apply`、`node_token.rotate`，与新子命令 `policy`、`ssh-recover`、`ssh-recover-privileged`，登记进 `owners_test.go` 的所有者表。
- 新的持久化事实：`platform_ssh_keys` 的状态列与多行、`platform_key_node_states`、`nodes.pending_token_hash`；`nodes.token` 清空。各自的迁移按迁移规约测试。
- 兼容代码按 ADR 0122 带支持窗口标记：对不验签的老 agent 的推送、不收窄的平台钥行格式、`nodes.token` 的读取。`permissive` 档不是兼容代码。
- 发布流水线（GitHub 与 GitLab）改为「agent 构建、签名、server 构建」三段，EE 的构建取用同一批 agent 与清单，或接入同样的签名 job（实施状态第 1 步与 EE 负责人确认）。

## 实施状态

未实施。顺序如下，每步一个 PR：

1. 发布签名：`internal/distsig`、两把钥、流水线三段、agent 两条升级路径在执行前验签、节点本地下限（此时下限只防回退到本步之前）。
2. 节点策略基础：`internal/agentpolicy`、`policy` 子命令、hello 上报与节点页展示、`NODE_POLICY_DENIED`；主机终端，容器终端只进自己的容器；安全事件日志（决策 9）。
3. 数据根：`HostPath`/`Target` 类型与棘轮测试、fd 解析、决策 3 的全部入口、NFS。
4. 容器参数：`internal/hostaccess`，RDMA 改为带类型的设备授予，各运行时的 agent 侧判断，部署评估的预检。
5. 网络目标与监听（决策 5）、`DOCKER_PROXY`；本步发布后把编进 agent 的下限设为这一版。
6. 平台钥收窄与轮换闭环（决策 6、7），不再保存口令（决策 8）。
7. 凭据作废（决策 10）与恢复文档。

每一步的测试：正常路径之外，覆盖被拒的路径（越界路径、符号链接与改名竞争、设备节点、被拒的选项与环境变量、未签名与签名不符的二进制、回退到下限以下、未签名的二进制从未被执行），并断言节点状态未被改动。节点侧的 fake 驱动与文件系统夹具按「测试夹具必须忠实」的规约实现。
