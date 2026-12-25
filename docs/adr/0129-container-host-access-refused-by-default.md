# ADR 0129: 部署自己写的容器参数默认不能取得宿主访问，平台管理员可以在安全设置里放行

日期：2026-12-07 · 状态：已接受（GWKS-578；产品负责人 2026-12-07 决定：默认拒绝，平台管理员可以放行，并合入），已实施；2026-12-08 修订（GWKS-846；产品负责人决定：请求 CDI 设备的注解按决策 2 拒绝、其他注解只警告，部署环境变量按决策 8 分档）；2026-12-15 修订（GWKS-965：昇腾平台自管的两个键不再写空值）；2026-12-23 修订（产品负责人决定：默认租户之外的部署不能使用宿主路径，开关不放行，见决策 9；同日另决定：docker 参数按启动时实际执行的参数判断，`--use-api-socket` 加入决策 2 的集合）；2026-12-24 修订（负责人决定：默认租户也拒绝既不是选项、也不是选项的值的 docker 参数；同日另决定：写在一层最后、缺了值的取值选项也拒绝，见决策 2 与决策 6）

## 背景

部署的 `container_overrides` 有两处由写部署的人直接决定容器怎么跑：`docker_args`（原样追加到 `docker run` / `nerdctl run`）和 `extra_mounts[].host_path`（把宿主机目录挂进容器）。2026-11-23 起 `--privileged` 和 `--pid` 不再被拒绝，只在评估时给出警告（`DOCKER_ARG_PRIVILEGED`、`DOCKER_ARG_SHARED_PID`），v26.12.0 包含这次改动。当时的理由是「部署和模板只由管理员写」。

这个前提不成立：

- 创建、编辑、克隆部署要的是 `deployments.create` / `deployments.update`，成员级别（`internal/server/auth/action_vocabulary.go`），不是管理员。只有模板（`templates.manage`）和设置（`settings.manage`）要求平台管理员。
- [ADR 0085](0085-external-identity-connectors.md) 规定外部身份首次登录时自动建的账号角色是 `user`。外部身份登录启用后，能登录的人都能创建部署。

能创建部署的人因此可以让推理容器以特权运行、进入宿主机的 PID 命名空间，或把 `/etc`、`/var/run/docker.sock` 挂进来。这等于拿到 GPU 节点的 root：读写宿主机磁盘，读同节点其他部署的容器、模型权重和环境变量，读节点上 agent 的凭据。11-23 之前被拒绝的也只有五种字面写法，`--cap-add SYS_ADMIN`、`--security-opt seccomp=unconfined`、`--device /dev/sda`、`--userns=host`、`--volumes-from`，以及 `extra_mounts` 挂 `/etc` 或 docker socket（挂载校验只拦 `/` 和 `..`），一直都能写进来。

## 决策

1. **只判断部署自己写的那一层，按作者判断，不按选项判断。**
   - 判断的是请求里部署自己的 `container_overrides.docker_args` 和 `container_overrides.extra_mounts[].host_path`。这两处的作者是有 `deployments.create` / `deployments.update` 的人，成员就可以。
   - 不判断模板层的 `docker_args`。模板只能由平台管理员导入、克隆、删除（`templates.manage`），内置模板随发布评审。内置模板确实需要其中几项：DeepSeek V4.1 Flash 的档位用 `--security-opt seccomp=unconfined`（引擎用 io_uring 读 Engram 分片，docker 默认的 seccomp 拒绝 `io_uring_setup`），另一个档位用 `--ipc=host`。
   - 不判断平台自己加的参数：计算网络的 RDMA 选项（`--cap-add IPC_LOCK`、RDMA 设备）、Engram 共享内存的 `IPC_LOCK`、`memlock_unlimited`，以及厂商驱动以带类型的 `runtime.DeviceGrant` 授予的加速卡（[接入一个新的加速卡厂商](../dev/add-accelerator-vendor.md)）。它们来自平台的带类型字段，不是谁在字符串里写的。
   - 模板层写了下面任何一项、或者设置已经放行时，评估照样对每一项给出警告（决策 5），只是不拒绝。
   - 因此在默认设置（开关关闭）下，内置的 DeepSeek V4.1 Flash 档位仍能部署，评估只给警告；部署自己写同样的参数则被拒绝。实现用一条测试同时钉住这两点，参数取自内置模板实际发布的 `docker_args`。

2. **`docker_args` 里拒绝的选项是一个封闭集合。** 分类参照 Kubernetes Pod Security Standards 的 Baseline 档，加上 docker 独有的几个等价写法和 nerdctl 独有的选项。判断的是启动时实际执行的参数，不是一行一行的原文：以选项开头的一行在第一个空格处拆成两个参数，所以 `--init --privileged` 是两个选项，后一个照样判断；接在取值选项后面的行也一样（`--label` 的下一行写 `--label --privileged`，docker 把前一半当值、后一半当选项）。拆出来的后一半确定是前一个选项的值时不当选项看（`--ulimit memlock=-1:-1`、`--health-cmd curl -f x`）。例外是 `--gpus`、`--runtime`、`--device`：agent 按文本在参数里找这三个，不看它是不是前一个选项的值（去掉 `--gpus`、`--runtime` 连同后面一个参数，udocker 挂载每个 `--device` 的路径），所以写成值（`--label --device=/root`）照样当选项判断。Kubernetes 运行时驱动会去掉值两端的引号，所以 `--ipc="host"` 按 `host` 判断。值可以写在 `=` 后、同一行空格后或下一项；`--privileged`、`--rootfs`、`--use-api-socket` 是开关，只看 `=` 后的值，所以 `--privileged false` 仍算特权。错误和警告里的 `arg` 是原文那一行。已管选项的校验（`ValidateDockerArgs`）用同样的读法，部署层和模板层、所有租户都一样：

   | 选项 | 什么时候拒绝 | 为什么（Baseline 类别） |
   |---|---|---|
   | `--privileged` | 除了 `--privileged=false` | 全部设备、全部能力，不受 seccomp/AppArmor 约束（特权容器） |
   | `--use-api-socket`（docker） | 除了 `--use-api-socket=false` | docker 把节点的 API socket 和镜像仓库凭据挂进容器，拿到 socket 就等于拿到宿主机的 root（宿主路径） |
   | `--pid` | 任何值（`host`、`container:<名字>`） | 能看到并给宿主机或另一个容器的进程发信号，能读它们的 `/proc/<pid>/environ`（宿主命名空间） |
   | `--ipc` | `host`、`container:<名字>` | 共用宿主机或另一个容器的共享内存与信号量，包括其他部署的 `/dev/shm`（宿主命名空间）。`private`、`shareable`、`none` 不受限；要更大的 `/dev/shm` 用 `shm_bytes` |
   | `--uts`、`--userns`、`--cgroupns` | `host` | 加入宿主机的 UTS、用户、cgroup 命名空间；`--userns=host` 让容器绕过 daemon 的 userns-remap，容器里的 root 就是宿主机 root（宿主命名空间）。推理引擎都用不到 |
   | `--cap-add` | docker 默认能力集合之外的任何能力，以及 `ALL`；大小写和 `CAP_` 前缀不影响判断 | Baseline 只允许 docker 默认的那 13 项（`AUDIT_WRITE`、`CHOWN`、`DAC_OVERRIDE`、`FOWNER`、`FSETID`、`KILL`、`MKNOD`、`NET_BIND_SERVICE`、`SETFCAP`、`SETGID`、`SETPCAP`、`SETUID`、`SYS_CHROOT`）。`SYS_ADMIN` 近于 root，`DAC_READ_SEARCH` 可以用 `open_by_handle_at` 逃出容器，`SYS_PTRACE`、`SYS_MODULE`、`NET_ADMIN` 同理（能力） |
   | `--security-opt` | 除了 `no-new-privileges`（`=true`、`:true` 或不带值） | `seccomp=`、`apparmor=`、`label=`、`systempaths=unconfined` 都会换掉或去掉平台依赖的约束，自定义 profile 还是节点上的文件（seccomp、AppArmor、SELinux、`/proc` 挂载类型） |
   | `--device`、`--device-cgroup-rule` | 任何值 | 把宿主机设备直接交给容器，如 `/dev/sda` 就是宿主机整盘。加速卡由平台按设备授予（宿主路径、特权） |
   | `--sysctl` | Baseline 安全集合之外的键 | Baseline 只允许 `kernel.shm_rmid_forced`、`net.ipv4.ip_local_port_range`、`net.ipv4.ip_unprivileged_port_start`、`net.ipv4.tcp_syncookies`、`net.ipv4.ping_group_range`、`net.ipv4.ip_local_reserved_ports`、`net.ipv4.tcp_keepalive_time`、`net.ipv4.tcp_fin_timeout`、`net.ipv4.tcp_keepalive_intvl`、`net.ipv4.tcp_keepalive_probes`（sysctl） |
   | `--volumes-from` | 任何值 | 挂上另一个容器的全部卷，即同节点其他部署的数据（宿主路径与卷隔离） |
   | `--cgroup-parent` | 任何值 | 容器放到平台的 cgroup 层级之外，绕过 [ADR 0121](0121-container-cpu-and-memory-limits.md) 的上限和计量（隔离） |
   | `--cidfile`、`--label-file`、`--pidfile`（nerdctl） | 任何值 | agent 以 root 调用 docker / nerdctl CLI，这几个选项让它在宿主机上写或读任意路径的文件 |
   | `--rootfs`（nerdctl） | 除了 `--rootfs=false` | 第一个参数不再是镜像，而是宿主机上的目录，直接作为容器的根文件系统；写 `/` 容器的根就是宿主机的根（宿主路径） |
   | `--init-binary`（nerdctl） | 任何值 | 把宿主机上任意路径的文件挂进容器作为 init 进程（宿主路径） |
   | `--log-driver`（nerdctl） | `binary://` 开头的值 | nerdctl 以 root 在宿主机上执行这个路径的程序作为日志驱动（宿主路径） |
   | `--log-opt`（nerdctl） | `log-path=` | json-file 日志驱动在宿主机上的这个路径创建、轮转文件（宿主路径） |
   | `--annotation`，以及 `--label`/`-l` | 键名请求 CDI 设备：第一个 `/` 之前的前缀以 `cdi.k8s.io` 结尾（`cdi.k8s.io/<名字>`、`nvidia.cdi.k8s.io/<名字>`），不分大小写 | 运行时按 CDI 注解注入设备：nvidia 运行时和 containerd 的 CRI 读 `cdi.k8s.io/` 开头的注解，一行就能拿到整机的 GPU，越过平台按设备的授予（宿主设备）。nerdctl 把容器的 label 原样作为 OCI 注解交给运行时，所以 label 在 nerdctl 上就是注解；nerdctl 1.7 没有 `--annotation`，只能这样写。docker 的 `--annotation` 没有短写法 |

   - 已经被拒绝的不变：`--network`/`--net`、`-v`/`--mount`、`--env-file` 等平台已管的选项，仍按原来的码拒绝，不论设置怎么放。
   - 既不是选项、也不是选项的值的参数（多出来的一个词，或 `--`）在哪一层都不能写，不论设置怎么放（2026-12-24）。docker 不会把它读成选项。它由 `ValidateDockerArgs` 和已管选项一起判断，码 `DOCKER_ARG_NOT_AN_OPTION`，参数 `arg`（原文那一行）、`argument`（那个参数）；默认租户之外沿用决策 9 的码。
     - 平台认识的选项按 docker 的读法：开关后面的词不是它的值（`--init x`、`--privileged false`），取值的选项后面那一个参数是它的值，写什么都不拒绝，`--` 也算。
     - 平台不认识的选项可能是开关，也可能取值，所以紧跟在它后面的一个词按值放过，再后面的词拒绝；用 `=` 写了值的，后面的词就拒绝。紧跟着的 `--` 不当作值，照样拒绝；确实要把 `--` 作为值的，用 `=` 写。
   - 平台认识的取值选项写在一层的最后、后面没有值（`["--hostname"]`）时，在哪一层都不能写，不论设置怎么放（2026-12-24）。否则它会把后一层或平台追加的下一个参数当成自己的值，后面的参数就全部读错。同样由 `ValidateDockerArgs` 判断，码 `DOCKER_ARG_VALUE_MISSING`，参数 `arg`（原文那一行）、`option`（那个选项）；平台已管的选项沿用原来的码；默认租户之外，不写值时本来就被拒绝的选项（如 `--ulimit`、`--device`、`--sysctl`）沿用决策 9 的码，其余用这个码。
     - 平台不认识的选项写在最后时，分不清是开关还是缺了值，照常接受。
     - 它前面是平台不认识的选项时，也当作选项判断（`["--later-option", "--hostname"]` 拒绝）；确实是前一个选项的值的，用 `=` 写。
   - 不在集合里的选项照常接受，例如 `--ulimit`、`--oom-*`、`--cpuset-cpus`、`--user`、`--group-add`、`--tmpfs`、`--add-host`、`--dns*`、`--init`、`--read-only`、`--cap-drop`、`--device-read-bps` 一类只限速的选项。它们不把宿主机或别的部署交给容器；资源压力归 ADR 0121 与宿主机预留（GWKS-292）。
   - nerdctl `run` 的选项逐个核对过，核对结果写在实现 PR 里。以后发现 docker 或 nerdctl 有新的选项能取得宿主访问，就加进同一个分类器和本表，并修订本 ADR。
   - 其他注解不在集合里，只警告（`DOCKER_ARG_ANNOTATION`，参数 `arg`），部署层和模板层都给。
     - 来历：产品负责人 2026-12-08 先选了所有注解只警告。同日看到实测后改为拒绝请求 CDI 设备的注解：在一台 docker 29、默认运行时为 nvidia 的节点上，`--gpus device=0` 加一行 `--annotation cdi.k8s.io/x=nvidia.com/gpu=all`，容器拿到了全部 8 张卡。在默认运行时为 runc 的 docker 29 节点上同一行没有效果；docker 19.03 不认这个参数。
     - 边界：键名不带 CDI 前缀的注解不注入设备。这是按 nvidia 运行时（`annotation-prefixes` 默认只有 `cdi.k8s.io/`）和 containerd CRI 的默认行为判断的；站点自己给运行时配了别的注解前缀的，不在这个判断里。
     - NVIDIA toolkit 的 `swarm-resource` 设置会让一个具名的环境变量优先于 `NVIDIA_VISIBLE_DEVICES` 选卡。它默认为空，站点自己配了它的，同样不在这里的判断内。
     - 不在判断里的还有镜像自己的 `LABEL`：nerdctl 把它同样作为注解交给运行时。这和镜像自带的 `ENV` 一样，server 看不到。

3. **`extra_mounts` 的宿主路径受保护的目录。** `host_path` 按字面清理后（`path.Clean`，节点上的符号链接不解析），等于、在里面，或者是下面某个目录的上级（比如 `/var`、`/opt`），就拒绝：

   | 目录 | 为什么 |
   |---|---|
   | `/etc` | 宿主机配置：`passwd`/`shadow`、`sudoers`、cron、systemd unit |
   | `/root` | root 的家目录，包括 `.ssh/authorized_keys` |
   | `/boot` | 内核与 initramfs |
   | `/proc`、`/sys` | 宿主机的内核接口，比如写 `/proc/sys/kernel/core_pattern` 就能在宿主机上执行代码 |
   | `/dev` | 宿主机设备 |
   | `/run`、`/var/run` | 运行时的 socket（`docker.sock`、`containerd.sock`，rootless 的 `/run/user/<uid>/docker.sock`）与 systemd |
   | `/var/lib` | 容器运行时（docker、containerd、kubelet）的状态，也就是其他容器的文件系统，以及 agent 的 udocker 状态 |
   | `/usr`、`/bin`、`/sbin`、`/lib`、`/lib32`、`/lib64`、`/libx32` | 宿主机的程序与库，改了就是以 root 执行 |
   | `/opt/gpuworks`（`/opt/gpuworks/models` 及其下面不算） | root 安装的 agent 的状态目录：agent 程序、节点凭据和日志；`models` 是默认的模型目录 |

   - `/` 和带 `..` 的路径与现在一样，无条件拒绝，与设置无关。
   - 这一条只按路径字面判断。节点上有一个指向 `/etc` 的符号链接、agent 装在非标准状态目录、或 `/home/<用户>/.ssh` 这类不在表里的目录，都拦不住，见「取舍」。

4. **放行是平台安全设置里的一个开关，默认关闭。**
   - 安全设置（`store.SecurityPolicy`，`GET`/`PATCH /api/v1/security/settings`，写要 `settings.manage`，即平台管理员）加一个布尔字段 `container_host_access`，默认 `false`。
   - 关闭时，决策 2、3 里的项在创建、编辑、克隆时拒绝，评估作为字段错误报告。打开时全部接受，对每一项给出警告。
   - 开关管所有部署和所有调用方，管理员自己创建也一样。没有按角色豁免：否则同一个部署合不合规，就取决于最后是谁编辑的，成员编辑管理员建的部署会莫名其妙地失败或成功。
   - 只有一个开关，不按类别分。表里每一类单独就足以拿到宿主机，分开开关并不更安全，只会让管理员以为开一类比开全部风险小。
   - 读不到设置时：请求里没有这些项就不读设置；有这些项而设置读取失败，回内部错误（500），不当作「管理员没放行」，也不当作放行。
   - 持久化：这是管理员做出的决定，从现有数据推不出来，所以必须存。它作为一个键加进已有的 `security` 设置值。这个值整体读写，对应唯一的具名类型 `store.SecurityPolicy`，数据库不按其中的字段查询。字段缺失时按零值读，零值就是关闭，所以旧数据不用迁移，加一条旧数据测试。不新增路由。

5. **码与参数（[ADR 0067](0067-runtime-outcomes-as-codes.md)）。**
   - 拒绝：`DOCKER_ARG_HOST_ACCESS_REFUSED`，参数 `arg`（原文那一项）、`option`（选项名）；`MOUNT_HOST_PATH_HOST_ACCESS_REFUSED`，参数 `host_path`、`protected`（命中的受保护目录）。评估把它们分别报在 `container_docker_args` 和 `container_mount_rows` 上，一次列出全部，不只报第一项。创建、编辑和克隆回 400，码与参数同评估。
   - 警告：`DOCKER_ARG_HOST_ACCESS`（`arg`、`option`）和 `MOUNT_HOST_PATH_HOST_ACCESS`（`host_path`、`protected`），给模板层写的项、设置放行后接受的项，以及编辑时沿用的项（决策 6）。
   - `DOCKER_ARG_PRIVILEGED`、`DOCKER_ARG_SHARED_PID` 两个警告由 `DOCKER_ARG_HOST_ACCESS` 取代，不再产生。它们只出现在评估响应里，不落库，读它们的控制台和 server 同版本发布，没有跨版本的读者。
   - 四个码在 `internal/server/messages` 声明，同一改动补 en/zh 文案。文案说明问题和出路：去掉这一项，或请平台管理员在「设置 → 安全」里允许容器取得宿主访问。

6. **已有的部署和升级。**
   - 已存的行不重新校验（[ADR 0114](0114-management-request-body-contract.md) 决策 6）。已经带着这些项的部署照常运行；重启、唤醒、扩缩、节点替换、休眠都按存下的启动配置执行，不再判断。在运行时拒绝，会让升级直接停掉在跑的推理，而操作员什么都没做。拒绝只发生在写入时。
   - 编辑（`PUT /api/v1/deployments/{id}` 及其评估预览）可以保留存量行里已经有的项，比较时按含义（选项名加规范化的值，挂载按清理后的路径），写法换了也算同一项；新加的项按决策 4 判断；删掉总是可以。保留的项在预览里给出警告。反过来要求「编辑时必须先删掉」也挡不住什么：部署本来就带着这些项在跑，这样做只会把和它无关的编辑（换模型参数、改健康检查）挡在门外。
   - 平台已管的选项没有沿用：存量行里写了它们的，不论在行首还是行中，编辑时要去掉，否则拒绝；克隆同样拒绝。2026-12-23 之前行中的已管选项（如 `--init --network=host`）没有被发现，带着它的部署启动时不因此被拒绝，重启、唤醒、扩缩照旧执行；写在行首的仍和以前一样启动不了。`--ipc=host` 写在行中（或值带引号）又设了 `shm_bytes` 的也一样：编辑时要去掉其中一个，克隆拒绝，模板层写的 `--ipc=host` 也算；已有部署照旧启动，不再写共享内存大小，因为容器用的是宿主机的 `/dev/shm`。模板同理：导入（包括从在线渠道导入）和克隆模板时按这条规则拒绝，已经存下的模板包仍可读取，集群成员之间照常复制。既不是选项、也不是选项的值的参数也按这一条处理：编辑时要去掉，克隆拒绝，带着它的已有部署启动时不因此被拒绝。写在一层最后、缺了值的取值选项同样处理。
   - 克隆（`POST /api/v1/deployments/{id}/clone`）建的是新部署，原部署的行里有这些项而设置关闭时拒绝。现在克隆直接复制行、不经过创建的校验，所以要在这里单独判断。
   - 「部署导出为模板」本身只是读；要导入成模板仍然需要 `templates.manage`，导入后属于模板层，只警告。
   - 升级说明写明：升级后开关为关闭；已有部署不受影响，但成员不能再新建或克隆这类部署；要继续允许，由平台管理员打开开关。
   - 控制面集群滚动升级期间，还没升级的成员接到的写请求不做这项判断。窗口只有滚动升级那么长，不另做处理。

7. **规则由 server 判断，控制台只负责显示。** 分类器是 `internal/server/deploy` 里的纯函数，创建、评估、编辑、克隆都调用 `internal/server/deployment` 里同一个入口，编辑的 api 处理函数只做调用。宿主访问的分类器与已管选项的校验（`ValidateDockerArgs`）是两个函数：后者仍由部署层和模板层（inferencecatalog）共用，一层拒绝的另一层也拒绝；模板层只用前者产生警告，不拒绝。控制台不保存选项清单：部署表单显示 server 返回的字段错误和警告，安全设置页显示 server 返回的开关值并提交修改（「前端不做业务判断」）。

8. **部署自己的环境变量（GWKS-846）。** 部署的 `container_overrides.env` 和镜像自带的 `ENV` 里，有几类键由厂商的容器运行时或运行库读取，决定容器拿到哪些设备，或改变运行时挂进来的东西。哪些键属于哪个厂商、属于哪一档，写在 `internal/accelerator` 里该厂商自己的定义中（[接入一个新的加速卡厂商](../dev/add-accelerator-vendor.md)）；server 按所有厂商的并集判断，因为评估时不一定知道部署会落在哪个厂商的节点上。按作者判断与决策 1 相同：模板层写的只警告。

   | 档 | 键 | 部署层 | agent |
   |---|---|---|---|
   | 选卡 | NVIDIA 的 `NVIDIA_VISIBLE_DEVICES`；海光的 `HCU_VISIBLE_DEVICES`、`VHCU_VISIBLE_DEVICES`；AMD 的 `AMD_VISIBLE_DEVICES` 与 `DOCKER_RESOURCE_` 开头的键；昇腾的 `ASCEND_VISIBLE_DEVICES` | 接受，评估警告「会被忽略」（`ENV_IGNORED`，参数 `key`） | 每次启动由平台写值，部署、模板、镜像写的都被覆盖：NVIDIA 在 docker 与 nerdctl 上写 `NVIDIA_VISIBLE_DEVICES=void`（显卡由 `--gpus` 授予，docker 把它的值追加在最后）；按 `--device` 授卡的海光、AMD 固定使用普通运行时（`runc`），节点的默认运行时是厂商运行时也不读这些键，与昆仑相同。nerdctl 上的昇腾不用固定：nerdctl 不读 containerd CRI 的 `default_runtime_name`，不带 `--runtime` 时本来就用 runc。2026-12-08 在一台 CRI 默认运行时为 ascend 的 nerdctl 节点上实测，默认运行时与 `--runtime runc` 拿到的设备和驱动文件相同 |
   | 设备开关 | NVIDIA 的 `NVIDIA_MOFED`、`NVIDIA_GDS`、`NVIDIA_NVSWITCH`、`NVIDIA_GDRCOPY`、`NVIDIA_IMEX_CHANNELS` | 并入决策 4 的开关：关闭时拒绝（`ENV_HOST_ACCESS_REFUSED`，参数 `key`），打开时接受并警告（`ENV_HOST_ACCESS`） | 启动配置里没有这个键时写关闭值（`disabled`，IMEX 写 `void`），盖掉镜像自带的；启动配置里有的（模板写的，或者经开关放行、或者存量沿用的部署值）照用 |
   | 运行时选项（第一档） | 昇腾的 `ASCEND_VNPU_SPECS`（在宿主机上切出 vNPU）、`ASCEND_RUNTIME_OPTIONS`（`VIRTUAL`、`NODRV` 改变挂进来的东西） | 拒绝，没有开关（`ENV_PLATFORM_OWNED_REFUSED`，参数 `key`）；模板层写的和编辑时沿用的只警告（`ENV_PLATFORM_OWNED`） | 启动配置里没有这个键时不写，写了空值也当作没写、组装启动配置时去掉，镜像自带的值保留：ascend-docker-runtime 在 `ASCEND_VNPU_SPECS` 已设置（空值也算）且同时指定 `ASCEND_VISIBLE_DEVICES` 时创建任务失败（GWKS-965）；这两个键只有它读，nerdctl 和 Kubernetes 上没人读 |
   | 运行时选项（第二档） | 昇腾的 `ASCEND_RUNTIME_MOUNTS`、`ASCEND_ALLOW_LINK` | 接受，评估警告（`ENV_VENDOR_RUNTIME_OPTION`，参数 `key`）：挂载清单本身由节点管理员放在 `/etc/ascend-docker-runtime.d/` | 不改 |

   - Kubernetes 上不写 `NVIDIA_VISIBLE_DEVICES=void`，这不是遗漏：pod 里没有 `--gpus`，所选的卡就写在这个变量里交给节点的 NVIDIA 运行时，写 `void` 会让 pod 一张卡都拿不到；部署自己写的值同样被所选的卡覆盖（工作负载自己写的 `void`/`none` 保留）。固定普通运行时在 pod 里也不写，kubelet 的默认运行时本来就是普通的。
   - 实例没有分到卡时，NVIDIA 节点在 docker 和 nerdctl 上同样写 `NVIDIA_VISIBLE_DEVICES=void`，并给启动配置里没写的设备开关写关闭值（GWKS-903）。原因：节点的默认运行时是 nvidia 时，不授卡的容器会拿到镜像 `NVIDIA_VISIBLE_DEVICES` 写的全部卡，2026-12-08 实测拿到 8 张。调度目前总会给实例至少一张卡，所以这一条是纵深防御。Kubernetes 上同样不写，理由同上一条。
   - 选卡这一档不设开关：哪些卡给哪个部署从来由调度决定，没有需要放行的场景。设备开关是把宿主设备交给容器，性质与决策 2 的 `--device` 相同，所以跟它用同一个开关。昇腾第一档改变宿主机状态或别的租户能用的卡，平台的昇腾 dGPU 用 vcann-rt，用不到运行时自己的 vNPU，所以直接拒绝。合入前确认过高可用测试环境没有在用；现场没有确认，产品负责人决定以此为准，遇到第一个昇腾 vNPU 用户时补验，出了问题再改。
   - 已有的部署按决策 6：设备开关与第一档的存量项编辑时可以沿用（预览警告），克隆按新部署判断。选卡这一档是 agent 每次启动时的行为，下次启动（重启、唤醒、扩缩、节点替换）起只看到平台授予的卡。
   - 关闭值属于授卡，不属于部署的环境变量：agent 把它们放在授卡里，由运行时驱动在启动容器时写进去（docker、nerdctl 和 Kubernetes），不写进工作负载的 env。这样 agent 实际运行的 env 和 server 算出的一致。udocker 自己挂设备，不经厂商运行时，所以不写。
   - 没有安全关闭值的平台自管键不写。2026-12-15 修订：昇腾的 `ASCEND_VNPU_SPECS`、`ASCEND_RUNTIME_OPTIONS` 原来写空值盖掉镜像自带的，但 ascend-docker-runtime 把已设置的 `ASCEND_VNPU_SPECS`（空值也当 vNPU 模板名解析）与 `ASCEND_VISIBLE_DEVICES` 同时出现当作错误，prestart 钩子以 exit 1 结束，docker 报 127，节点上所有部署失败（GWKS-965 实测）。这两个键只有该运行时读，所以不再写，模板或部署写了空值也当作没写、组装启动配置时去掉；镜像自带值的情况失去这层掩盖，由部署层的拒绝和模板层的警告继续约束。
   - 码在 `internal/server/messages` 声明，同一改动补 en/zh 文案；评估把拒绝报在 `container_env_rows` 上，一次列出全部。

9. **默认租户之外的部署不使用节点（2026-12-23，产品负责人决定）。** 节点属于平台，不属于任何租户（[ADR 0136](0136-tenant-accounts-sign-in-and-compatibility.md)），同一个节点上跑着不同租户的容器。所以部署的租户不是默认租户时，它自己的 `container_overrides` 里下面每一项都拒绝，`container_host_access` 打开也不放行：

   | 项 | 码 | 参数 |
   |---|---|---|
   | 决策 2 的每一项、不在已知安全清单里的选项，以及值里写了节点路径的其他 docker 参数 | `DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED` | `arg`、`option` |
   | 任何 `host_path`，不只是决策 3 的目录，`/opt/gpuworks/models` 也算 | `MOUNT_HOST_PATH_TENANT_REFUSED` | `host_path` |
   | 任何命名卷（`volume`） | `MOUNT_VOLUME_TENANT_REFUSED` | `volume` |
   | 决策 8 的设备开关 | `ENV_HOST_ACCESS_TENANT_REFUSED` | `key` |
   | 决策 8 的平台自管键 | `ENV_PLATFORM_OWNED_REFUSED`（不变） | `key` |

   - 看的是部署自己的租户，新建和克隆时是调用方的租户。默认租户的部署和平台管理员在默认租户里的操作，一条都不变。
   - docker 参数按一份已知安全的选项清单判断（`internal/server/deploy` 的 `tenantDockerOptions`）：清单之外的选项一律拒绝，不论带不带值，所以 docker 或 nerdctl 以后新增的选项默认被拒绝。清单里的选项再看值：绝对路径、`./`、`../`、`~/` 开头的路径，`unix://` 之类的本机地址，写在 `键=值` 里也算，都拒绝；label 与注解也看，因为运行时会读它们。例外是路径在容器里的 `--workdir`、`--tmpfs`、`--health-cmd`，以及网络地址。既不是选项、也不是选项的值的参数同样拒绝。这份清单只回答选项会不会碰到节点。市场模板和它的部署还要问选项是否运行程序、影响加载哪些代码、改变域名解析或把日志发往别处，所以另有一份更窄的无害清单（`harmlessLaunchOptions`）：不在其中的选项是要接受的风险，往本清单新增的选项在那里判断之前也算风险。
   - `--log-opt` 的键也用清单：指明证书等文件的键由节点上的 daemon 打开，相对路径同样指向节点，所以这些键不论值怎么写都拒绝；使用节点云凭据的键和不认识的键也拒绝。
   - 有意不进清单的还有：`--link`（按名字连到另一个容器）、`--volume-driver`（节点上的插件）、按宿主设备限速的 `--device-read-bps` 一类，以及 `--privileged`、`--ulimit`、`--security-opt` 的任何写法。后三个的效果取决于节点的运行时，而创建时不一定知道部署会调度到哪种节点，所以按最严的一种判断。需要不限 memlock 时，由模板规格的 `memlock_unlimited` 给出。决策 2 里关于这些选项照常接受的说法，是默认租户的规则。
   - 命名卷一起拒绝：容器运行时按名字在整个节点上共用卷，不按租户分开。按租户给卷名加前缀能隔开，但会改变已有卷的名字，也需要谁来清理的规则；有租户需要持久目录时另行设计。
   - 编辑不沿用存量项（与决策 6 不同）：部署里已经写着的项不是租户的许可，编辑时要一起删掉，否则拒绝；克隆同样拒绝。已经在跑的部署照决策 6 不动，重启、唤醒、扩缩不重新判断。
   - 仍然可用：按 `model_id` 挂载已注册的模型（目录由平台决定、只读），模板层的参数（决策 1），平台自己加的参数。决策 8 里选卡与 `ASCEND_RUNTIME_MOUNTS`、`ASCEND_ALLOW_LINK` 两档不变。
   - 判断在同一个入口（决策 7），创建、编辑、克隆回 400，评估把每一项报在对应的字段上，一次列出全部。新码不复用旧码，因为旧码的文案让人去找平台管理员打开开关，而这里没有开关。

## 取舍

- **按作者判断 vs 每一层都判断。** 连模板层一起拒绝，内置的 DeepSeek V4.1 Flash 档位在默认设置下就部署不了；何况模板只有平台管理员能写，判断模板层只是让管理员挡住自己。按作者判断也意味着：管理员导入的模板如果带着这些项，任何能部署的成员选它就能用到。这是管理员审核模板时的责任，评估的警告会把每一项列出来。
- **拒绝清单 vs 允许清单。** `docker_args` 本来就是给特殊镜像留的出口，用允许清单会拒掉大量与宿主访问无关、平台却没有逐个认识的选项。拒绝清单的代价是 docker 或 nerdctl 以后新增的危险选项会漏过去，所以有决策 2 最后一条的维护规则。
- **宿主路径按字面判断 vs 在节点上解析。** server 不知道节点上的符号链接，也不知道每个节点 agent 的状态目录；要在节点上解析，就得把放行开关下发给 agent，让 agent 在挂载前再判断一次，涉及 agent 协议和 N-2 兼容（[ADR 0122](0122-compat-code-support-window.md)）。本 ADR 先挡住直接写出来的路径；节点侧解析留作后续，开新单跟踪。`/home` 不在表里，因为模型和缓存目录常常放在那里；家目录里的 `.ssh` 同样留给节点侧解析。
- **全站开关 vs 按部署审批或按租户设置。** 按部署审批（管理员逐个批准）和按租户的开关（[ADR 0099](0099-resource-ownership-classified.md) 之后）都更细，但都要新的状态和流程。v1 先用一个全站开关；需要更细时，在这个开关之下再加，不改变默认拒绝。
- **编辑时沿用存量 vs 要求先删掉。** 见决策 6。沿用不会扩大风险：成员加不了新的项，克隆也受判断。
- **在全站列出带这些项的已有部署。** 没有做：放在部署列表或首页提醒里，就要在每次列表请求时解码所有部署的 `container_overrides`，与 1000 节点 / 3000 实例的规模约束冲突，除非另做按版本缓存的派生索引。v1 只在编辑预览里提示，升级说明告诉管理员这一变化；需要全站视图时另开单。
- **设备选择的环境变量：agent 覆盖 vs server 拒绝。** 只在 server 拒绝挡不住镜像自带的 `ENV`（平台自己的 CUDA runner 镜像就写了 `NVIDIA_VISIBLE_DEVICES=all`），所以选卡由 agent 每次启动时覆盖，server 只警告。固定普通运行时的代价：一个靠默认的厂商运行时挂驱动库的节点，固定后会缺库；合入前在真实节点上确认没有这种站点。2026-12-08 在海光节点上实测，默认运行时与 `runc` 拿到的设备、`/opt/hyhal` 和驱动库都相同；AMD 没有可用的节点，没有实测；产品负责人决定按代码和推理合入：AMD 与海光同属 ROCm 一系，都按 `--device` 授卡。遇到第一个 AMD 站点时补验，出了问题再改。
- **注解：只拒绝请求 CDI 设备的 vs 全部拒绝 vs 全部只警告。** 全部只警告是 2026-12-08 先选的，实测一行注解就拿到整机的卡后改掉。全部拒绝会挡掉与设备无关、镜像确实需要的注解。所以只拒绝请求 CDI 设备的那一类：它和 `--device` 一样是把宿主设备交给容器，走同一个开关。

## 后果

- 默认设置下，成员和管理员都不能再在部署自己的 `docker_args` 或挂载里写决策 2、3 的项。需要的站点由平台管理员打开 `container_host_access`。
- 已有的这类部署照常运行；编辑可以保留，克隆被拒绝，直到管理员打开开关。
- 新增四个码，两个旧警告码不再产生。文档要改的有：[部署启动参数来源](../reference/deployment-launch-sources.md)「docker 参数里不允许的项」、[推理模板规范](../reference/inference-catalog-spec.md)的 `docker_args` 一行、[安全](../reference/security.md)、[API 参考](../reference/api.md)的安全设置一行（随后 `make api-docs`）、[控制台导览](../reference/web-ui-tour.md)的安全卡片，以及各页的英文译本。
- 修订（决策 8、决策 2 最后一条）新增 `ENV_HOST_ACCESS_REFUSED`、`ENV_PLATFORM_OWNED_REFUSED` 两个拒绝码和 `ENV_HOST_ACCESS`、`ENV_PLATFORM_OWNED`、`ENV_IGNORED`、`ENV_VENDOR_RUNTIME_OPTION`、`DOCKER_ARG_ANNOTATION` 五个警告码；请求 CDI 设备的注解用决策 2 已有的 `DOCKER_ARG_HOST_ACCESS_REFUSED`/`DOCKER_ARG_HOST_ACCESS`；部署里写选卡变量的，下次启动起只看到平台授予的卡。
- 修订（决策 9）新增 `DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED`、`MOUNT_HOST_PATH_TENANT_REFUSED`、`MOUNT_VOLUME_TENANT_REFUSED`、`ENV_HOST_ACCESS_TENANT_REFUSED` 四个拒绝码；默认租户之外的部署要用节点上的文件，改为由平台管理员注册成模型，再按 `model_id` 挂载。
